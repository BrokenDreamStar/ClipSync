package engine

import (
	"bufio"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"sync"
	"time"
)

const (
	// glareWindow 是两端几乎同时互拨（cross-dial）时的仲裁时间窗：
	// 若已有连接在 2 秒内刚刚建立且方向相反，两端统一保留「DeviceID 较小一方发起」的那条连接；
	// 超过该窗口再收到新连接则说明旧连接已半开僵死（如对方休眠唤醒/重启/换网），直接以新替旧。
	glareWindow = 2 * time.Second

	// syncPingInterval 与 syncReadTimeout 配合实现快速死连接检测。
	syncPingInterval = 15 * time.Second
	syncReadTimeout  = 45 * time.Second
)

// peerConn 封装一条对端连接，并带写锁以串行化同一连接上的帧写入。
type peerConn struct {
	conn        net.Conn
	name        string
	deviceID    string
	outgoing    bool
	connectedAt time.Time
	wmu         sync.Mutex
}

// Hub 管理所有已连接的「已配对」对端，并负责广播剪贴板内容。
// 以对端 deviceID 作为连接的唯一键，同名设备也不会互相覆盖。
type Hub struct {
	mu    sync.Mutex
	conns map[string]*peerConn
	// OnConnect / OnDisconnect 在锁外回调，供 Engine 维护对端地址与通知前端刷新。
	OnConnect    func(name, deviceID, host string, port int)
	OnDisconnect func(name, deviceID, host string)
}

func NewHub() *Hub {
	return &Hub{conns: make(map[string]*peerConn)}
}

func setTCPKeepAlive(conn net.Conn) {
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetKeepAlive(true)
		_ = tc.SetKeepAlivePeriod(15 * time.Second)
	}
}

// tryAdd 尝试接纳一条通过鉴权的同步连接：
//   - 当前无该对端连接时：无论主动拨出还是被动入站一律接纳（解决单向防火墙/NAT/同名设备无法建连）；
//   - 当前已有该对端连接且处于同时互拨窗口（glareWindow）内、方向相反时：按双方唯一的 DeviceID
//     确定性保留同一条连接，另一条温和放弃，消除双连接同时互踢或反复震荡；
//   - 已有连接建立已久（> glareWindow）时：判定旧连接为半开死连接，立即关闭旧连接并接纳新连接。
func (h *Hub) tryAdd(deviceID, name string, conn net.Conn, outgoing bool, localDeviceID string, remotePort int) (*peerConn, bool) {
	pc := &peerConn{
		conn:        conn,
		name:        name,
		deviceID:    deviceID,
		outgoing:    outgoing,
		connectedAt: time.Now(),
	}

	var oldToClose *peerConn
	var onConnect func(name, deviceID, host string, port int)

	h.mu.Lock()
	if old, ok := h.conns[deviceID]; ok {
		if old.outgoing != outgoing &&
			time.Since(old.connectedAt) < glareWindow &&
			localDeviceID != "" &&
			localDeviceID != deviceID {
			preferOutgoing := localDeviceID < deviceID
			if old.outgoing == preferOutgoing {
				h.mu.Unlock()
				return nil, false
			}
		}
		oldToClose = old
	}
	h.conns[deviceID] = pc
	onConnect = h.OnConnect
	h.mu.Unlock()

	if oldToClose != nil {
		_ = oldToClose.conn.Close()
	}
	if onConnect != nil {
		if host, _, err := net.SplitHostPort(conn.RemoteAddr().String()); err == nil {
			onConnect(name, deviceID, host, remotePort)
		}
	}
	log.Printf("对端已连接: %s (%s, outgoing=%v)", name, conn.RemoteAddr(), outgoing)
	return pc, true
}

func (h *Hub) remove(deviceID string, pc *peerConn) {
	var onDisconnect func(name, deviceID, host string)

	h.mu.Lock()
	if cur, ok := h.conns[deviceID]; ok && cur == pc {
		delete(h.conns, deviceID)
		onDisconnect = h.OnDisconnect
	}
	h.mu.Unlock()

	if onDisconnect != nil {
		host, _, err := net.SplitHostPort(pc.conn.RemoteAddr().String())
		if err != nil {
			host = ""
		}
		onDisconnect(pc.name, deviceID, host)
		log.Printf("对端已断开: %s", pc.name)
	}
}

// IsConnected 按唯一 deviceID 判断对端当前是否在线。
func (h *Hub) IsConnected(deviceID string) bool {
	if deviceID == "" {
		return false
	}
	h.mu.Lock()
	_, ok := h.conns[deviceID]
	h.mu.Unlock()
	return ok
}

// ConnectedIDs 返回当前在线对端的 deviceID 集合。
func (h *Hub) ConnectedIDs() map[string]bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make(map[string]bool, len(h.conns))
	for id := range h.conns {
		out[id] = true
	}
	return out
}

// names 返回当前在线对端名列表。
func (h *Hub) names() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]string, 0, len(h.conns))
	for _, pc := range h.conns {
		out = append(out, pc.name)
	}
	return out
}

// isHostOnline 判断是否存在远程 IP 匹配的已连接对端（保留供旧接口兼容）。
func (h *Hub) isHostOnline(host string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, pc := range h.conns {
		if remote, _, err := net.SplitHostPort(pc.conn.RemoteAddr().String()); err == nil && remote == host {
			return true
		}
	}
	return false
}

// SendControl 向指定在线对端发送一条控制消息（如 KindUnpair），不广播给其他节点。
func (h *Hub) SendControl(deviceID string, m *Message) error {
	h.mu.Lock()
	pc := h.conns[deviceID]
	h.mu.Unlock()
	if pc == nil {
		return fmt.Errorf("对端不在线")
	}
	pc.wmu.Lock()
	defer pc.wmu.Unlock()
	_ = pc.conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	return writeMessage(pc.conn, m)
}

// closeByID 精确断开指定 deviceID 的对端连接。
func (h *Hub) closeByID(deviceID string) {
	if deviceID == "" {
		return
	}
	var pc *peerConn
	var onDisconnect func(name, deviceID, host string)

	h.mu.Lock()
	if cur, ok := h.conns[deviceID]; ok {
		pc = cur
		delete(h.conns, deviceID)
		onDisconnect = h.OnDisconnect
	}
	h.mu.Unlock()

	if pc != nil {
		_ = pc.conn.Close()
		if onDisconnect != nil {
			host, _, _ := net.SplitHostPort(pc.conn.RemoteAddr().String())
			onDisconnect(pc.name, deviceID, host)
		}
	}
}

// closeByAddr 断开远程地址匹配的对端连接（兼容仅有地址无 ID 的兜底清理）。
func (h *Hub) closeByAddr(addr string) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	var closed []*peerConn
	var onDisconnect func(name, deviceID, host string)

	h.mu.Lock()
	onDisconnect = h.OnDisconnect
	for deviceID, pc := range h.conns {
		if remote, _, err := net.SplitHostPort(pc.conn.RemoteAddr().String()); err == nil && remote == host {
			closed = append(closed, pc)
			delete(h.conns, deviceID)
		}
	}
	h.mu.Unlock()

	for _, pc := range closed {
		_ = pc.conn.Close()
		if onDisconnect != nil {
			onDisconnect(pc.name, pc.deviceID, host)
		}
	}
}

// closeAll 关闭全部活动连接（用于引擎停止）。
func (h *Hub) closeAll() {
	h.mu.Lock()
	conns := make([]*peerConn, 0, len(h.conns))
	for id, pc := range h.conns {
		conns = append(conns, pc)
		delete(h.conns, id)
	}
	h.mu.Unlock()

	for _, pc := range conns {
		_ = pc.conn.Close()
	}
}

// Broadcast 把消息发给所有在线对端。
func (h *Hub) Broadcast(m *Message) {
	payload, err := json.Marshal(m)
	if err != nil {
		log.Printf("广播序列化失败: %v", err)
		return
	}
	h.mu.Lock()
	conns := make(map[string]*peerConn, len(h.conns))
	for deviceID, pc := range h.conns {
		conns[deviceID] = pc
	}
	h.mu.Unlock()

	var wg sync.WaitGroup
	for deviceID, pc := range conns {
		wg.Add(1)
		go func(deviceID string, pc *peerConn) {
			defer wg.Done()
			pc.wmu.Lock()
			defer pc.wmu.Unlock()
			_ = pc.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if err := writeRawFrame(pc.conn, payload); err != nil {
				log.Printf("发送到 %s 失败: %v", pc.name, err)
				_ = pc.conn.Close()
				h.remove(deviceID, pc)
			}
		}(deviceID, pc)
	}
	wg.Wait()
}

// StartServer 监听端口，接收对端连接。每条连接在独立 goroutine 中处理。
func StartServer(e *Engine) {
	_, _, cfgPort := e.selfInfo()
	addr := fmt.Sprintf(":%d", cfgPort)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Fatalf("监听 %s 失败: %v", addr, err)
	}
	if tcpAddr, ok := ln.Addr().(*net.TCPAddr); ok && tcpAddr.Port > 0 {
		e.setListenPort(tcpAddr.Port)
	}
	e.setListener(ln)
	log.Printf("服务端已监听 %s", ln.Addr())
	for {
		conn, err := ln.Accept()
		if err != nil {
			if e.isStopped() {
				return
			}
			log.Printf("accept: %v", err)
			continue
		}
		go handleConn(conn, e, false, nil)
	}
}

// handleConn 处理一条连接：先区分是「配对」还是「同步」，再走各自逻辑。
// outgoing 表示这是本机主动拨号的连接；peer 在主动拨号时携带本机侧的对端快照。
func handleConn(conn net.Conn, e *Engine, outgoing bool, peer *Peer) {
	defer conn.Close()
	setTCPKeepAlive(conn)
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	reader := bufio.NewReader(conn)

	localID, localName, listenPort := e.selfInfo()

	var hs *handshake
	if outgoing {
		if err := writeHandshake(conn, &handshake{
			Type:     HandshakeSync,
			Name:     localName,
			DeviceID: localID,
			Port:     listenPort,
			Token:    peerSecret(peer),
		}); err != nil {
			log.Printf("发送握手失败: %v", err)
			return
		}
		var err error
		hs, err = readHandshake(reader)
		if err != nil {
			log.Printf("读取对端握手失败: %v", err)
			return
		}
		if hs.Type == HandshakeSyncReject {
			// 仅当对端明确自报的 DeviceID 与目标 Peer.ID 一致时才标记「对方已解除配对」，
			// 防止旧 IP 被局域网内第三台 ClipSync 设备（DHCP 复用）接管后误判原对端解除了配对。
			if peer != nil && peer.ID != "" && hs.DeviceID == peer.ID {
				log.Printf("对端 %s (%s) 拒绝鉴权 (%s)，标记需重新配对", hs.Name, hs.DeviceID, hs.Reason)
				e.markPeerAuthFailed(peer.ID, hs.Name)
			}
			return
		}
	} else {
		var err error
		hs, err = readHandshake(reader)
		if err != nil {
			return
		}
	}

	// 配对请求走专用通道（仅接收方分支进入）。
	if hs.Type == HandshakePair {
		if !outgoing {
			e.handlePairConn(conn, reader, hs)
		}
		return
	}

	if hs.Type != HandshakeSync || hs.DeviceID == "" || hs.DeviceID == localID {
		return
	}

	remoteID := hs.DeviceID
	remoteName := hs.Name
	peerRec, found := e.lookupPeerForSync(remoteID, remoteName)
	if !found || peerRec.Secret == "" || peerRec.Secret != hs.Token {
		if !outgoing {
			// 明确告知拨号方鉴权不通过（例如本机已删除该配对），让对方停止每 5s 盲拨并提示重新配对。
			_ = conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
			_ = writeHandshake(conn, &handshake{
				Type:     HandshakeSyncReject,
				Name:     localName,
				DeviceID: localID,
				Reason:   SyncRejectUnpaired,
			})
		}
		log.Printf("对端 %s (%s) 鉴权失败，拒绝连接", remoteName, conn.RemoteAddr())
		return
	}

	// 主动拨号时同样校验服务端返回的身份与密钥一致，防止连错 DHCP 漂移后的陌生设备。
	if outgoing && peer != nil && peer.ID != "" && remoteID != peer.ID {
		log.Printf("目标地址 %s 实际设备身份 (%s) 与预期 (%s) 不符，放弃连接", conn.RemoteAddr(), remoteID, peer.ID)
		return
	}

	if !outgoing {
		if err := writeHandshake(conn, &handshake{
			Type:     HandshakeSync,
			Name:     localName,
			DeviceID: localID,
			Port:     listenPort,
			Token:    peerRec.Secret,
		}); err != nil {
			log.Printf("回复同步握手失败: %v", err)
			return
		}
	}

	// 鉴权成功：若此前曾因异常被标为鉴权失败，立即恢复正常状态。
	e.clearPeerAuthFailed(remoteID, remoteName)

	_ = conn.SetDeadline(time.Time{})
	pc, accepted := e.hub.tryAdd(remoteID, remoteName, conn, outgoing, localID, hs.Port)
	if !accepted {
		log.Printf("合并与 %s 的并发重复连接", remoteName)
		return
	}
	defer e.hub.remove(remoteID, pc)

	// 心跳：每 15 秒发一次 ping，连接退出时通过 done 立即回收协程，绝不泄漏。
	done := make(chan struct{})
	defer close(done)
	go func() {
		ticker := time.NewTicker(syncPingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				_, curName, _ := e.selfInfo()
				pc.wmu.Lock()
				_ = pc.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
				err := writeMessage(pc.conn, &Message{Kind: KindPing, From: curName})
				pc.wmu.Unlock()
				if err != nil {
					_ = pc.conn.Close()
					return
				}
			}
		}
	}()

	for {
		_ = conn.SetReadDeadline(time.Now().Add(syncReadTimeout))
		msg, err := readMessage(reader)
		if err != nil {
			return
		}
		switch msg.Kind {
		case KindPing:
			continue
		case KindUnpair:
			// 已通过共享密钥鉴权的连接上收到对端主动解除配对通知：同步清理本机记录。
			log.Printf("收到对端 %s (%s) 的主动解除配对通知", remoteName, remoteID)
			e.handleRemoteUnpair(remoteID)
			return
		default:
			e.onMessage(msg)
		}
	}
}

func peerSecret(p *Peer) string {
	if p == nil {
		return ""
	}
	return p.Secret
}

// handlePairConn 处理配对通道（接收方视角）。
func (e *Engine) handlePairConn(conn net.Conn, reader *bufio.Reader, hs *handshake) {
	localID, localName, listenPort := e.selfInfo()
	if hs.DeviceID == "" || hs.DeviceID == localID {
		_ = writeHandshake(conn, &handshake{
			Type:     HandshakePair,
			Name:     localName,
			DeviceID: localID,
			Port:     listenPort,
		})
		_ = writeJSON(conn, &pairResponse{
			Accept:   false,
			Name:     localName,
			DeviceID: localID,
			Port:     listenPort,
			Reason:   "不能与具有相同 DeviceID 的设备配对",
		})
		return
	}

	nonceB := newID()
	code := derivePairCode(localID, nonceB, hs.DeviceID, hs.Nonce)

	// 回复本方身份与随机盐，使发起方立刻算出相同的 6 位核对码并展示给用户。
	if err := writeHandshake(conn, &handshake{
		Type:     HandshakePair,
		Name:     localName,
		DeviceID: localID,
		Port:     listenPort,
		Nonce:    nonceB,
	}); err != nil {
		log.Printf("回复配对握手失败: %v", err)
		return
	}

	// 清除握手期的 10s 短超时，进入等待用户确认阶段。
	_ = conn.SetDeadline(time.Time{})

	req := IncomingPairRequest{
		DeviceID: hs.DeviceID,
		Name:     hs.Name,
		Port:     hs.Port,
		Code:     code,
	}
	if host, _, err := net.SplitHostPort(conn.RemoteAddr().String()); err == nil {
		req.Host = host
	}

	// 监听发起方是否在中途取消或断开 TCP 连接：一旦对方关闭套接字，立即撤下待确认弹窗。
	peerClosed := make(chan struct{})
	go func() {
		_, _ = reader.Peek(1)
		close(peerClosed)
	}()

	e.awaitAndFinishIncomingPair(conn, req, peerClosed)
}
