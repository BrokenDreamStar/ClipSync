package engine

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"sync"
	"time"
)

type peerDialLoop struct {
	cancel context.CancelFunc
	wakeCh chan struct{}
}

// Dialer 按对端唯一 DeviceID（而非易变的 IP:Port）维护常驻重连循环：
//   - 对端已通过任一方向（主动或入站）在线时自动挂起，彻底消除每 5s 的冗余拨号；
//   - 对端明确拒绝鉴权（AuthFailed）时自动暂停，等待用户重新配对或对方恢复；
//   - 对端断开、换 IP 或局域网发现广播到达时可通过 Wake 毫秒级立即重连。
type Dialer struct {
	mu    sync.Mutex
	loops map[string]*peerDialLoop // key = peer.ID
}

func NewDialer() *Dialer {
	return &Dialer{loops: make(map[string]*peerDialLoop)}
}

// StartOrWake 确保指定 peerID 的拨号协程已启动；若已在运行则立即唤醒一次重连检查。
func (d *Dialer) StartOrWake(e *Engine, peerID string) {
	if peerID == "" {
		return
	}
	d.mu.Lock()
	if existing, ok := d.loops[peerID]; ok {
		d.mu.Unlock()
		select {
		case existing.wakeCh <- struct{}{}:
		default:
		}
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	loop := &peerDialLoop{
		cancel: cancel,
		wakeCh: make(chan struct{}, 1),
	}
	d.loops[peerID] = loop
	d.mu.Unlock()

	go d.runLoop(ctx, loop, e, peerID)
}

// Wake 唤醒指定对端的重连循环（未启动则忽略）。
func (d *Dialer) Wake(peerID string) {
	if peerID == "" {
		return
	}
	d.mu.Lock()
	loop := d.loops[peerID]
	d.mu.Unlock()
	if loop != nil {
		select {
		case loop.wakeCh <- struct{}{}:
		default:
		}
	}
}

func (d *Dialer) runLoop(ctx context.Context, loop *peerDialLoop, e *Engine, peerID string) {
	defer func() {
		d.mu.Lock()
		if cur, ok := d.loops[peerID]; ok && cur == loop {
			delete(d.loops, peerID)
		}
		d.mu.Unlock()
	}()

	// 启动错峰：DeviceID 较大的一方先谦让 650ms，使常规双向可达的局域网里由较小 ID 方单次建连成功；
	// 若较小 ID 方因防火墙/NAT 无法连入，650ms 后本方即主动拨出补位，双向均可建立连接。
	localID, _, _ := e.selfInfo()
	if localID > peerID {
		select {
		case <-ctx.Done():
			return
		case <-time.After(650 * time.Millisecond):
		}
	}

	backoff := time.Second
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		peer, ok := e.PeerByID(peerID)
		if !ok {
			return
		}

		// 已在线（无论哪一侧拨通）、尚无地址、或已被对端拒绝鉴权时不盲目拨号。
		if peer.Addr == "" || peer.AuthFailed || e.hub.IsConnected(peerID) {
			backoff = time.Second
			select {
			case <-ctx.Done():
				return
			case <-loop.wakeCh:
				continue
			case <-time.After(5 * time.Second):
				continue
			}
		}

		dialer := net.Dialer{Timeout: 4 * time.Second}
		start := time.Now()
		conn, err := dialer.DialContext(ctx, "tcp", peer.Addr)
		if err == nil {
			handleConn(conn, e, true, &peer)
		}
		if ctx.Err() != nil {
			return
		}

		// 若连接曾稳定存活超过 3 秒后才断开，立即以最短退避重连；否则指数退避至 5s 上限。
		if err == nil && time.Since(start) > 3*time.Second {
			backoff = 500 * time.Millisecond
		} else {
			backoff *= 2
			if backoff > 5*time.Second {
				backoff = 5 * time.Second
			}
		}
		jitter := time.Duration(rand.IntN(200)) * time.Millisecond

		select {
		case <-ctx.Done():
			return
		case <-loop.wakeCh:
			backoff = time.Second
		case <-time.After(backoff + jitter):
		}
	}
}

// StopPeer 停止指定对端（按 peerID）的重连循环并断开其活动连接。
func (d *Dialer) StopPeer(peerID string, hub *Hub) {
	if peerID == "" {
		return
	}
	d.mu.Lock()
	loop, ok := d.loops[peerID]
	if ok {
		delete(d.loops, peerID)
	}
	d.mu.Unlock()
	if ok {
		loop.cancel()
	}
	if hub != nil {
		hub.closeByID(peerID)
	}
}

// StopAll 停止所有重连循环并关闭全部连接（用于程序退出）。
func (d *Dialer) StopAll(hub *Hub) {
	d.mu.Lock()
	loops := make([]*peerDialLoop, 0, len(d.loops))
	for id, loop := range d.loops {
		loops = append(loops, loop)
		delete(d.loops, id)
	}
	d.mu.Unlock()
	for _, loop := range loops {
		loop.cancel()
	}
	if hub != nil {
		hub.closeAll()
	}
}

// requestPair 作为「发起方」在 ctx 约束下向 addr 发起一次配对请求并等待对方确认。
// 握手成功后立刻通过 onHandshake 回调本轮派生的 6 位核对码与对端信息，便于前端实时展示。
func requestPair(
	ctx context.Context,
	e *Engine,
	addr string,
	onHandshake func(remoteID, remoteName, code string),
) (*Peer, error) {
	dialer := net.Dialer{Timeout: 5 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, errors.New("已取消配对")
		}
		return nil, fmt.Errorf("连接 %s 失败: %w", addr, err)
	}
	defer conn.Close()

	// ctx 取消或超时时立即关闭连接，解除阻塞读。
	stopClose := context.AfterFunc(ctx, func() {
		_ = conn.Close()
	})
	defer stopClose()

	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}

	reader := bufio.NewReader(conn)
	localID, localName, listenPort := e.selfInfo()
	nonceA := newID()

	if err := writeHandshake(conn, &handshake{
		Type:     HandshakePair,
		Name:     localName,
		DeviceID: localID,
		Port:     listenPort,
		Nonce:    nonceA,
	}); err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, errors.New("已取消配对")
		}
		return nil, fmt.Errorf("发送配对请求失败: %w", err)
	}

	hs, err := readHandshake(reader)
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, errors.New("已取消配对")
		}
		return nil, fmt.Errorf("读取对端响应失败: %w", err)
	}
	if hs.Type != HandshakePair {
		return nil, fmt.Errorf("对端 %s 未启用配对协议", addr)
	}
	if hs.DeviceID == "" || hs.DeviceID == localID {
		return nil, errors.New("不能与本机（或具有相同 DeviceID 的设备）配对")
	}

	code := derivePairCode(localID, nonceA, hs.DeviceID, hs.Nonce)
	if onHandshake != nil {
		onHandshake(hs.DeviceID, hs.Name, code)
	}

	resp, err := readPairResponse(reader)
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, errors.New("已取消配对")
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, errors.New("等待对方确认超时")
		}
		return nil, fmt.Errorf("对方已关闭连接或网络中断")
	}
	if !resp.Accept {
		reason := resp.Reason
		if reason == "" {
			reason = "对方拒绝了配对请求"
		}
		return nil, fmt.Errorf("%s", reason)
	}

	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	port := resp.Port
	if port <= 0 || port >= 65536 {
		port = listenPort
	}
	remoteID := resp.DeviceID
	if remoteID == "" {
		remoteID = hs.DeviceID
	}
	remoteName := resp.Name
	if remoteName == "" {
		remoteName = hs.Name
	}
	return &Peer{
		ID:     remoteID,
		Name:   remoteName,
		Addr:   net.JoinHostPort(host, fmt.Sprintf("%d", port)),
		Secret: resp.Secret,
	}, nil
}
