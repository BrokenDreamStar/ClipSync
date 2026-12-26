package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"image/png"
	"log"
	"net"
	"reflect"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"clipsync/internal/clipboard"
)

// HistoryItem 是一条剪贴板同步记录。
type HistoryItem struct {
	ID      string      `json:"id"`
	Kind    MessageKind `json:"kind"`
	From    string      `json:"from"`
	Size    int         `json:"size"`
	Time    time.Time   `json:"time"`
	Preview string      `json:"preview,omitempty"` // 文本预览（截断）
	Data    []byte      `json:"-"`                 // 完整内容
}

const (
	// historyMax 是历史记录条数上限。
	historyMax = 100
	// maxRetainedBytes 是历史记录在内存中的总字节上限（用于限制大量大图长期常驻）。
	maxRetainedBytes = 128 << 20 // 128 MiB
	// echoCheckWindow 是本端写入剪贴板后，watcher 读回内容时判断「是否缩回自己写入的图片」的时间窗。
	echoCheckWindow = 3 * time.Second
	// pairRequestTimeout 是配对请求等待对方确认的最长时间。
	pairRequestTimeout = 90 * time.Second
	// discoveryOnlineTTL 是局域网发现设备的在线存活判定时间（广播周期 5s 的 4 倍）。
	discoveryOnlineTTL = 20 * time.Second
)

// PeerState 是带实时在线与鉴权状态的对端快照（供前端直接使用，不再按 IP 二次查询）。
type PeerState struct {
	Peer
	Online bool `json:"online"`
}

// OutgoingPair 描述本机正在发起、等待对方确认的一条出站配对请求。
type OutgoingPair struct {
	DeviceID string `json:"device_id"`
	Name     string `json:"name"`
	Addr     string `json:"addr"`
	Code     string `json:"code"` // 握手建立后派生出的 6 位核对码
}

type outgoingPairSession struct {
	state  OutgoingPair
	cancel context.CancelFunc
}

// Engine 是同步核心：剪贴板监听、广播、接收、历史记录、局域网发现与配对。
type Engine struct {
	cfgMu      sync.RWMutex
	cfg        *Config
	cfgPath    string
	listenPort int // 当前服务端实际监听的 TCP 端口（修改配置未重启前保持实际监听端口不变）

	lnMu    sync.Mutex
	ln      net.Listener
	stopped atomic.Bool

	hub    *Hub
	dialer *Dialer
	disc   *Discovery
	discCh chan discoveredEvent

	mu               sync.Mutex
	lastHash         string
	lastImageFP      [32]byte
	hasImageFP       bool
	lastImageWriteAt time.Time

	histMu     sync.Mutex
	history    []*HistoryItem
	totalBytes int
	nextSeq    int

	listenersMu sync.RWMutex
	listeners   map[topic][]func()

	discCtx    context.Context
	discCancel context.CancelFunc

	discovered *DiscoveredPeerSet

	// pairMu 保护 pendingIncoming 与 outgoingPair。
	pairMu          sync.Mutex
	pendingIncoming map[string]*pendingPair
	outgoingPair    *outgoingPairSession
}

// pendingPair 记录一条等待用户确认的入站配对请求。
type pendingPair struct {
	req       IncomingPairRequest
	createdAt time.Time
	ch        chan pairDecision
	replaced  chan struct{}
}

// pairDecision 是配对确认的结果，由用户点击或双方互点产生，handlePairConn 消费并写回网络。
type pairDecision struct {
	accept       bool
	secret       string
	reason       string
	alreadySaved bool       // 已由互点另一通道落盘时置 true，避免重复触发
	done         chan error // 非 nil 时回传最终网络写出结果
}

type discoveredEvent struct {
	id   string
	name string
	addr string
}

// IncomingPairRequest 是一条待确认的入站配对请求。
type IncomingPairRequest struct {
	DeviceID string
	Name     string
	Host     string
	Port     int
	Code     string
}

// PairRequest 是暴露给前端的一条待确认配对请求。
type PairRequest struct {
	DeviceID string    `json:"device_id"`
	Name     string    `json:"name"`
	Addr     string    `json:"addr"`
	Code     string    `json:"code"`
	Time     time.Time `json:"time"`
}

type topic int

const (
	TopicHistory      topic = iota // 历史新增
	TopicPeers                     // 已配对对端 / 在线或鉴权状态变化
	TopicDiscovered                // 局域网发现变化
	TopicConfig                    // 配置变更
	TopicPairRequest               // 入站配对请求变化（新增 / 处理完成 / 对方取消 / 超时）
	TopicOutgoingPair              // 出站配对进度变化（发起 / 获得 6 位核对码 / 结束）
)

// Subscribe 订阅 topic 上的状态变化；返回的 cancel 用于取消订阅。
func (e *Engine) Subscribe(t topic, fn func()) (cancel func()) {
	e.listenersMu.Lock()
	if e.listeners == nil {
		e.listeners = make(map[topic][]func())
	}
	e.listeners[t] = append(e.listeners[t], fn)
	e.listenersMu.Unlock()
	cancel = func() {
		e.listenersMu.Lock()
		defer e.listenersMu.Unlock()
		listeners := e.listeners[t]
		for i, l := range listeners {
			if reflect.ValueOf(l).Pointer() == reflect.ValueOf(fn).Pointer() {
				e.listeners[t] = append(listeners[:i], listeners[i+1:]...)
				return
			}
		}
	}
	return cancel
}

// publish 在调用方不持业务锁时调用；触发订阅者异步执行。
func (e *Engine) publish(t topic) {
	e.listenersMu.RLock()
	listeners := append([]func(){}, e.listeners[t]...)
	e.listenersMu.RUnlock()
	for _, fn := range listeners {
		go fn()
	}
}

func NewEngine(cfg *Config, cfgPath string) *Engine {
	ctx, cancel := context.WithCancel(context.Background())
	port := 0
	if cfg != nil {
		port = cfg.Port
	}
	return &Engine{
		cfg:             cfg,
		cfgPath:         cfgPath,
		listenPort:      port,
		hub:             NewHub(),
		dialer:          NewDialer(),
		discovered:      NewDiscoveredPeerSet(),
		pendingIncoming: make(map[string]*pendingPair),
		discCh:          make(chan discoveredEvent, 64),
		discCtx:         ctx,
		discCancel:      cancel,
		listeners:       make(map[topic][]func()),
	}
}

func (e *Engine) selfInfo() (deviceID, name string, listenPort int) {
	e.cfgMu.RLock()
	defer e.cfgMu.RUnlock()
	if e.cfg == nil {
		return "", "", e.listenPort
	}
	port := e.listenPort
	if port <= 0 {
		port = e.cfg.Port
	}
	return e.cfg.DeviceID, e.cfg.Name, port
}

func (e *Engine) setListenPort(port int) {
	e.cfgMu.Lock()
	e.listenPort = port
	e.cfgMu.Unlock()
}

func (e *Engine) setListener(ln net.Listener) {
	e.lnMu.Lock()
	e.ln = ln
	e.lnMu.Unlock()
}

func (e *Engine) isStopped() bool {
	return e.stopped.Load()
}

func hashOf(data []byte) string {
	sum := sha256.Sum256(data)
	return string(sum[:])
}

// Start 启动服务端、对端连接、本机剪贴板监听和局域网发现。
func (e *Engine) Start() {
	e.hub.OnConnect = e.onPeerConnected
	e.hub.OnDisconnect = e.onPeerDisconnected

	go StartServer(e)
	go e.watchClipboard()

	for _, p := range e.PeersSnapshot() {
		e.dialer.StartOrWake(e, p.ID)
	}

	e.disc = NewDiscovery(e.cfg, DiscoveryPort)
	e.disc.infoFn = e.selfInfo
	go func() {
		err := e.disc.Run(e.discCtx, func(remote *net.UDPAddr, a Announce) {
			host := remote.IP.String()
			addr := net.JoinHostPort(host, strconv.Itoa(a.Port))
			select {
			case e.discCh <- discoveredEvent{id: a.DeviceID, name: a.Name, addr: addr}:
			default:
			}
		})
		if err != nil {
			log.Printf("discovery: %v", err)
		}
	}()
	go e.discoveryLoop()
}

// Stop 关闭服务端监听、发现与全部拨号循环；用于程序退出。
func (e *Engine) Stop() {
	e.stopped.Store(true)
	e.CancelPair()
	if e.discCancel != nil {
		e.discCancel()
	}
	e.lnMu.Lock()
	if e.ln != nil {
		_ = e.ln.Close()
		e.ln = nil
	}
	e.lnMu.Unlock()
	e.dialer.StopAll(e.hub)
}

func (e *Engine) saveConfigLocked() error {
	if e.cfgPath == "" || e.cfg == nil {
		return nil
	}
	return e.cfg.Save(e.cfgPath)
}

// discoveryLoop 处理发现事件：刷新在线设备、自动修复对端 IP 变更并即时唤醒离线重连。
func (e *Engine) discoveryLoop() {
	evictTicker := time.NewTicker(5 * time.Second)
	defer evictTicker.Stop()
	for {
		select {
		case <-e.discCtx.Done():
			return
		case ev := <-e.discCh:
			e.handleDiscovery(ev.id, ev.name, ev.addr)
		case <-evictTicker.C:
			if removed := e.discovered.EvictStale(discoveryOnlineTTL); len(removed) > 0 {
				e.publish(TopicDiscovered)
			}
		}
	}
}

func (e *Engine) handleDiscovery(id, name, addr string) {
	newPeer, changed := e.discovered.Upsert(id, name, addr)
	if newPeer {
		log.Printf("发现设备上线: %s (%s) @ %s", name, id, addr)
	}
	if newPeer || changed {
		e.publish(TopicDiscovered)
	}

	// 检查该设备是否已配对：刷新最新地址/名称；若当前尚未连接且未被对方拒绝鉴权，立即唤醒重连。
	var peerChanged bool
	var shouldWake bool

	e.cfgMu.Lock()
	if p := e.cfg.PeerByID(id); p != nil {
		if addr != "" && p.Addr != addr {
			old := p.Addr
			p.Addr = addr
			peerChanged = true
			log.Printf("已刷新对端 %s 的地址: %s -> %s", p.Name, old, addr)
		}
		if name != "" && p.Name != name {
			p.Name = name
			peerChanged = true
		}
		if peerChanged {
			_ = e.saveConfigLocked()
		}
		shouldWake = !p.AuthFailed
	}
	e.cfgMu.Unlock()

	if peerChanged {
		e.publish(TopicPeers)
	}
	if shouldWake && !e.hub.IsConnected(id) {
		e.dialer.StartOrWake(e, id)
	}
}

// ConnectedPeers 返回当前在线对端名列表。
func (e *Engine) ConnectedPeers() []string {
	return e.hub.names()
}

// CfgSnapshot 返回当前配置的深拷贝快照，供 UI 只读展示，彻底隔离并发修改。
func (e *Engine) CfgSnapshot() *Config {
	e.cfgMu.RLock()
	defer e.cfgMu.RUnlock()
	if e.cfg == nil {
		return nil
	}
	cp := *e.cfg
	cp.Peers = make([]Peer, len(e.cfg.Peers))
	copy(cp.Peers, e.cfg.Peers)
	return &cp
}

// Cfg 返回配置快照（保持对外签名兼容）。
func (e *Engine) Cfg() *Config {
	return e.CfgSnapshot()
}

// PeerByID 线程安全地按 ID 查询已配对对端的值拷贝。
func (e *Engine) PeerByID(id string) (Peer, bool) {
	e.cfgMu.RLock()
	defer e.cfgMu.RUnlock()
	if e.cfg == nil {
		return Peer{}, false
	}
	p := e.cfg.PeerByID(id)
	if p == nil {
		return Peer{}, false
	}
	return *p, true
}

func (e *Engine) lookupPeerForSync(remoteID, remoteName string) (Peer, bool) {
	e.cfgMu.RLock()
	defer e.cfgMu.RUnlock()
	if e.cfg == nil {
		return Peer{}, false
	}
	if p := e.cfg.PeerByID(remoteID); p != nil {
		return *p, true
	}
	// 仅对无 ID 的极早期遗留记录允许按名字匹配，避免名字碰撞绕过 ID 绑定。
	if p := e.cfg.PeerByName(remoteName); p != nil && p.ID == "" {
		return *p, true
	}
	return Peer{}, false
}

// PeersSnapshot 返回所有已配对对端及其按 DeviceID 精确匹配的实时在线状态。
func (e *Engine) PeersSnapshot() []PeerState {
	onlineIDs := e.hub.ConnectedIDs()
	e.cfgMu.RLock()
	defer e.cfgMu.RUnlock()
	if e.cfg == nil {
		return nil
	}
	out := make([]PeerState, 0, len(e.cfg.Peers))
	for _, p := range e.cfg.Peers {
		out = append(out, PeerState{
			Peer:   p,
			Online: onlineIDs[p.ID],
		})
	}
	return out
}

// IsPeerOnline 按对端唯一 DeviceID 判断是否已建立同步连接。
func (e *Engine) IsPeerOnline(deviceID string) bool {
	return e.hub.IsConnected(deviceID)
}

// IsAddrOnline 判断某对端地址是否在线（优先通过配置反查 DeviceID 精确判断，兜底按远程 IP）。
func (e *Engine) IsAddrOnline(addr string) bool {
	e.cfgMu.RLock()
	var id string
	if e.cfg != nil {
		if p := e.cfg.PeerByAddr(addr); p != nil {
			id = p.ID
		}
	}
	e.cfgMu.RUnlock()
	if id != "" && e.hub.IsConnected(id) {
		return true
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	return e.hub.isHostOnline(host)
}

// GetOutgoingPair 返回当前进行中的出站配对状态；无进行中请求时返回 nil。
func (e *Engine) GetOutgoingPair() *OutgoingPair {
	e.pairMu.Lock()
	defer e.pairMu.Unlock()
	if e.outgoingPair == nil {
		return nil
	}
	cp := e.outgoingPair.state
	return &cp
}

// CancelPair 取消当前正在等待确认的出站配对请求。
func (e *Engine) CancelPair() {
	e.pairMu.Lock()
	sess := e.outgoingPair
	e.pairMu.Unlock()
	if sess != nil && sess.cancel != nil {
		sess.cancel()
	}
}

// PairWith 向指定地址发起一次配对（手动输入 IP:Port 入口）。
// 不再因历史记录中存在同 IP 的旧条目而直接短路跳过，确保对端重装或单方解配后可正常重配。
func (e *Engine) PairWith(addr string) (Peer, error) {
	addr = normalizePeer(addr)
	if !validPeer(addr) {
		return Peer{}, fmt.Errorf("地址格式应为 host:port")
	}
	var targetID, targetName string
	if dp, ok := e.discovered.FindByAddr(addr); ok {
		targetID = dp.DeviceID
		targetName = dp.Name
	} else {
		targetName = addr
	}
	return e.initiatePair(addr, targetID, targetName)
}

// PairDiscovered 向已发现设备（按 deviceID）发起配对；若设备已离线但存在于已配对列表，也支持按最近地址重配。
func (e *Engine) PairDiscovered(deviceID string) (Peer, error) {
	if dp, ok := e.discovered.Get(deviceID); ok {
		return e.initiatePair(dp.Addr, dp.DeviceID, dp.Name)
	}
	if p, ok := e.PeerByID(deviceID); ok && p.Addr != "" {
		return e.initiatePair(p.Addr, p.ID, p.Name)
	}
	return Peer{}, fmt.Errorf("未发现该设备，请先确认对方在线并点击立即扫描")
}

func (e *Engine) initiatePair(addr, targetID, targetName string) (Peer, error) {
	// 快捷互点：若对方已经向本机发来了待确认的入站配对请求，用户在本机点击「配对」等同于直接同意。
	if targetID != "" && e.hasPendingIncoming(targetID) {
		if err := e.RespondPairRequest(targetID, true); err == nil {
			if p, ok := e.PeerByID(targetID); ok {
				return p, nil
			}
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), pairRequestTimeout)
	sess := &outgoingPairSession{
		state: OutgoingPair{
			DeviceID: targetID,
			Name:     targetName,
			Addr:     addr,
		},
		cancel: cancel,
	}

	e.pairMu.Lock()
	if e.outgoingPair != nil {
		e.pairMu.Unlock()
		cancel()
		return Peer{}, errors.New("已有正在进行的配对请求，请先完成或取消当前请求")
	}
	e.outgoingPair = sess
	e.pairMu.Unlock()
	e.publish(TopicOutgoingPair)

	defer func() {
		cancel()
		e.pairMu.Lock()
		if e.outgoingPair == sess {
			e.outgoingPair = nil
		}
		e.pairMu.Unlock()
		e.publish(TopicOutgoingPair)
	}()

	peer, err := requestPair(ctx, e, addr, func(remoteID, remoteName, code string) {
		e.pairMu.Lock()
		if e.outgoingPair == sess {
			e.outgoingPair.state.DeviceID = remoteID
			if remoteName != "" {
				e.outgoingPair.state.Name = remoteName
			}
			e.outgoingPair.state.Code = code
		}
		e.pairMu.Unlock()
		e.publish(TopicOutgoingPair)

		// 双方几乎同时互点「配对」：若本机 DeviceID 较小，主动用新密钥放行对方的入站配对连接。
		localID, _, _ := e.selfInfo()
		if localID != "" && localID < remoteID {
			e.tryResolveMutualIncoming(remoteID, "")
		}
	})
	if err != nil {
		return Peer{}, err
	}

	peer.AuthFailed = false
	e.addPeerRecord(peer)
	// 若同时还有一条来自该设备的并发入站配对挂起（本机 ID 较大的一侧），用刚刚商定好的同一份密钥一并放行，
	// 使双方两端的发起调用全部以同一共享密钥平滑成功返回。
	e.tryResolveMutualIncoming(peer.ID, peer.Secret)
	return *peer, nil
}

// PairAddr 作为发起方向 addr 发起一次配对并返回对端（供命令行 -add-peer 使用）。
func PairAddr(cfg *Config, addr string, timeout time.Duration) (*Peer, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	tmp := NewEngine(cfg, "")
	return requestPair(ctx, tmp, addr, func(_, remoteName, code string) {
		if code != "" {
			fmt.Printf("正在与 %s 配对，核对码：%s（请在对方设备上确认）\n", remoteName, code)
		}
	})
}

// addPeerRecord 把一次配对成功产生的对端写入配置并立即启动/唤醒同步连接。
func (e *Engine) addPeerRecord(peer *Peer) {
	if peer == nil || peer.ID == "" {
		return
	}
	cp := *peer
	cp.AuthFailed = false

	e.cfgMu.Lock()
	e.cfg.UpsertPeer(cp)
	_ = e.saveConfigLocked()
	e.cfgMu.Unlock()

	e.dialer.StartOrWake(e, cp.ID)
	log.Printf("已配对对端: %s (%s) @ %s", cp.Name, cp.ID, cp.Addr)
	e.publish(TopicPeers)
	e.publish(TopicDiscovered)
}

func (e *Engine) markPeerAuthFailed(peerID, remoteName string) {
	var changed bool
	e.cfgMu.Lock()
	if p := e.cfg.PeerByID(peerID); p != nil {
		if !p.AuthFailed {
			p.AuthFailed = true
			changed = true
		}
		if remoteName != "" && p.Name != remoteName {
			p.Name = remoteName
			changed = true
		}
		if changed {
			_ = e.saveConfigLocked()
		}
	}
	e.cfgMu.Unlock()
	if changed {
		e.publish(TopicPeers)
		e.publish(TopicDiscovered)
	}
}

func (e *Engine) clearPeerAuthFailed(peerID, remoteName string) {
	var changed bool
	e.cfgMu.Lock()
	if p := e.cfg.PeerByID(peerID); p != nil {
		if p.AuthFailed {
			p.AuthFailed = false
			changed = true
		}
		if remoteName != "" && p.Name != remoteName {
			p.Name = remoteName
			changed = true
		}
		if changed {
			_ = e.saveConfigLocked()
		}
	}
	e.cfgMu.Unlock()
	if changed {
		e.publish(TopicPeers)
	}
}

// handleRemoteUnpair 在已鉴权的同步连接上收到对方主动发来的解除配对消息时移除本机记录。
func (e *Engine) handleRemoteUnpair(remoteID string) {
	e.cfgMu.Lock()
	removed := e.cfg.RemovePeerMatch(remoteID)
	if len(removed) > 0 {
		_ = e.saveConfigLocked()
	}
	e.cfgMu.Unlock()

	for _, p := range removed {
		e.dialer.StopPeer(p.ID, e.hub)
	}
	if len(removed) > 0 {
		e.publish(TopicPeers)
		e.publish(TopicDiscovered)
	}
}

// RemovePeer 删除对端（支持传 DeviceID 或 Addr），若当前在线则先通过鉴权连接通知对方同步解除。
func (e *Engine) RemovePeer(idOrAddr string) error {
	e.cfgMu.Lock()
	removed := e.cfg.RemovePeerMatch(idOrAddr)
	if len(removed) == 0 {
		e.cfgMu.Unlock()
		return fmt.Errorf("对端不存在")
	}
	saveErr := e.saveConfigLocked()
	e.cfgMu.Unlock()
	if saveErr != nil {
		return saveErr
	}

	_, localName, _ := e.selfInfo()
	for _, p := range removed {
		if p.ID != "" && e.hub.IsConnected(p.ID) {
			_ = e.hub.SendControl(p.ID, &Message{Kind: KindUnpair, From: localName})
		}
		if p.ID != "" {
			e.dialer.StopPeer(p.ID, e.hub)
		} else {
			e.hub.closeByAddr(p.Addr)
		}
		log.Printf("已解除配对: %s (%s @ %s)", p.Name, p.ID, p.Addr)
	}
	e.publish(TopicPeers)
	e.publish(TopicDiscovered)
	return nil
}

// RemovePeerByName 通过名字删除对端。
func (e *Engine) RemovePeerByName(name string) error {
	e.cfgMu.RLock()
	var id string
	if e.cfg != nil {
		if p := e.cfg.PeerByName(name); p != nil {
			id = p.ID
			if id == "" {
				id = p.Addr
			}
		}
	}
	e.cfgMu.RUnlock()
	if id == "" {
		return fmt.Errorf("名为 %s 的对端未配对", name)
	}
	return e.RemovePeer(id)
}

// Discovered 返回当前发现的在线设备快照（按 name 排序）。
func (e *Engine) Discovered() []DiscoveredPeer {
	return e.discovered.Snapshot()
}

// IsPaired 判断 name 是否已在有效配对列表中。
func (e *Engine) IsPaired(name string) bool {
	e.cfgMu.RLock()
	defer e.cfgMu.RUnlock()
	if e.cfg == nil {
		return false
	}
	p := e.cfg.PeerByName(name)
	return p != nil && p.ID != "" && !p.AuthFailed
}

// ScanNow 立刻探测并广播一次本机存在，触发局域网在线设备毫秒级回复。
func (e *Engine) ScanNow() {
	if e.disc != nil {
		e.disc.ScanNow()
	}
}

// ---- 入站配对请求与双方互点自动配对 ----

func (e *Engine) hasPendingIncoming(deviceID string) bool {
	e.pairMu.Lock()
	_, ok := e.pendingIncoming[deviceID]
	e.pairMu.Unlock()
	return ok
}

// GetPairRequests 返回所有待确认的入站配对请求。
func (e *Engine) GetPairRequests() []PairRequest {
	_, _, listenPort := e.selfInfo()
	e.pairMu.Lock()
	defer e.pairMu.Unlock()
	out := make([]PairRequest, 0, len(e.pendingIncoming))
	for _, pp := range e.pendingIncoming {
		port := pp.req.Port
		if port <= 0 || port >= 65536 {
			port = listenPort
		}
		out = append(out, PairRequest{
			DeviceID: pp.req.DeviceID,
			Name:     pp.req.Name,
			Addr:     net.JoinHostPort(pp.req.Host, strconv.Itoa(port)),
			Code:     pp.req.Code,
			Time:     pp.createdAt,
		})
	}
	return out
}

// RespondPairRequest 同意（accept=true）或拒绝（accept=false）一条入站配对请求。
// 只有在确认响应真实成功写入 TCP 连接后才落盘配对记录，防止对方已断线时出现单边假配对。
func (e *Engine) RespondPairRequest(deviceID string, accept bool) error {
	e.pairMu.Lock()
	pp, ok := e.pendingIncoming[deviceID]
	e.pairMu.Unlock()
	if !ok {
		e.publish(TopicPairRequest)
		return fmt.Errorf("该配对请求已过期或已被对方取消")
	}

	doneCh := make(chan error, 1)
	var decision pairDecision
	if accept {
		if pp.req.Host == "" {
			return fmt.Errorf("无法确定对方网络地址")
		}
		decision = pairDecision{
			accept: true,
			secret: newID(),
			done:   doneCh,
		}
	} else {
		decision = pairDecision{
			accept: false,
			reason: "对方拒绝了配对请求",
			done:   doneCh,
		}
	}

	select {
	case pp.ch <- decision:
	default:
		return fmt.Errorf("该配对请求正在处理中")
	}

	select {
	case err := <-doneCh:
		return err
	case <-time.After(12 * time.Second):
		return errors.New("发送配对确认响应超时")
	}
}

// isMutualOutgoingTarget 判断本机当前是否正在主动向 req 对应的同一台设备发起出站配对。
func (e *Engine) isMutualOutgoingTargetLocked(req IncomingPairRequest) bool {
	if e.outgoingPair == nil {
		return false
	}
	st := e.outgoingPair.state
	if st.DeviceID != "" && st.DeviceID == req.DeviceID {
		return true
	}
	if req.Host != "" && st.Addr != "" {
		if h, _, err := net.SplitHostPort(st.Addr); err == nil && h == req.Host {
			return true
		}
	}
	return false
}

// tryResolveMutualIncoming 在双方同时互点「配对」时放行挂起的入站配对请求，确保两端拿到同一份密钥。
func (e *Engine) tryResolveMutualIncoming(remoteID, agreedSecret string) {
	e.pairMu.Lock()
	pp := e.pendingIncoming[remoteID]
	e.pairMu.Unlock()
	if pp == nil {
		return
	}
	secret := agreedSecret
	alreadySaved := secret != ""
	if secret == "" {
		secret = newID()
	}
	select {
	case pp.ch <- pairDecision{accept: true, secret: secret, alreadySaved: alreadySaved}:
	default:
	}
}

// awaitAndFinishIncomingPair 注册并等待入站配对请求的最终决策（用户确认 / 双方互点 / 对方取消 / 超时）。
// 注意：不再对「已配对过的 DeviceID」无条件免确认回传旧密钥，杜绝局域网伪造 UDP 广播中的 DeviceID 窃取密钥。
func (e *Engine) awaitAndFinishIncomingPair(conn net.Conn, req IncomingPairRequest, peerClosed <-chan struct{}) {
	localID, localName, listenPort := e.selfInfo()

	pp := &pendingPair{
		req:       req,
		createdAt: time.Now(),
		ch:        make(chan pairDecision, 1),
		replaced:  make(chan struct{}),
	}

	e.pairMu.Lock()
	mutualAndSmaller := e.isMutualOutgoingTargetLocked(req) && localID != "" && localID < req.DeviceID
	if !mutualAndSmaller {
		if old, exists := e.pendingIncoming[req.DeviceID]; exists {
			close(old.replaced)
		}
		e.pendingIncoming[req.DeviceID] = pp
	}
	e.pairMu.Unlock()

	if mutualAndSmaller {
		// 双方同时互点「配对」，由 DeviceID 较小的一侧统一生成唯一密钥立即应答，无需再弹框。
		e.finishPairConn(conn, req, pairDecision{accept: true, secret: newID()}, localID, localName, listenPort)
		return
	}

	e.publish(TopicPairRequest)

	cleanupPending := func() {
		var removed bool
		e.pairMu.Lock()
		if cur, ok := e.pendingIncoming[req.DeviceID]; ok && cur == pp {
			delete(e.pendingIncoming, req.DeviceID)
			removed = true
		}
		e.pairMu.Unlock()
		if removed {
			e.publish(TopicPairRequest)
		}
	}

	timer := time.NewTimer(pairRequestTimeout)
	defer timer.Stop()

	select {
	case d := <-pp.ch:
		cleanupPending()
		err := e.finishPairConn(conn, req, d, localID, localName, listenPort)
		if d.done != nil {
			d.done <- err
		}

	case <-peerClosed:
		// 发起方点击了取消或断开了网络连接：立即撤下弹窗，不残留失效请求。
		cleanupPending()

	case <-pp.replaced:
		// 同一设备发来了更新的配对连接，旧连接静默退出。
		return

	case <-timer.C:
		cleanupPending()
		_ = e.finishPairConn(conn, req, pairDecision{
			accept: false,
			reason: "等待对方确认超时",
		}, localID, localName, listenPort)
	}
}

func (e *Engine) finishPairConn(
	conn net.Conn,
	req IncomingPairRequest,
	d pairDecision,
	localID, localName string,
	listenPort int,
) error {
	resp := pairResponse{
		Accept:   d.accept,
		Name:     localName,
		DeviceID: localID,
		Port:     listenPort,
		Secret:   d.secret,
		Reason:   d.reason,
	}
	_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if err := writeJSON(conn, &resp); err != nil {
		return fmt.Errorf("发送配对确认失败（对方可能已取消或断线）: %w", err)
	}
	if d.accept && !d.alreadySaved {
		port := req.Port
		if port <= 0 || port >= 65536 {
			port = listenPort
		}
		e.addPeerRecord(&Peer{
			ID:     req.DeviceID,
			Name:   req.Name,
			Addr:   net.JoinHostPort(req.Host, strconv.Itoa(port)),
			Secret: d.secret,
		})
	}
	return nil
}

// SaveConfig 更新并持久化基本配置（本机名称即时生效并重新广播；监听端口写入配置于下次重启生效，不破坏当前广播端口）。
func (e *Engine) SaveConfig(name string, port int) error {
	var nameChanged bool
	e.cfgMu.Lock()
	if name != "" && e.cfg.Name != name {
		e.cfg.Name = name
		nameChanged = true
	}
	if port > 0 && port < 65536 {
		e.cfg.Port = port
	}
	err := e.saveConfigLocked()
	e.cfgMu.Unlock()
	if err != nil {
		return err
	}
	if nameChanged && e.disc != nil {
		e.disc.AnnounceNow()
	}
	e.publish(TopicConfig)
	return nil
}

// ValidTheme 判断主题偏好取值是否合法（dark / light / system）。
func ValidTheme(t string) bool {
	switch t {
	case "dark", "light", "system":
		return true
	}
	return false
}

// SetTheme 更新界面主题偏好并持久化（即时生效，无需重启）。
func (e *Engine) SetTheme(theme string) error {
	if !ValidTheme(theme) {
		return fmt.Errorf("未知主题: %s", theme)
	}
	e.cfgMu.Lock()
	e.cfg.Theme = theme
	err := e.saveConfigLocked()
	e.cfgMu.Unlock()
	if err != nil {
		return err
	}
	e.publish(TopicConfig)
	return nil
}

// SetStartMinimized 更新「启动时最小化到任务栏」偏好并持久化（下次启动生效）。
func (e *Engine) SetStartMinimized(enable bool) error {
	e.cfgMu.Lock()
	e.cfg.StartMinimized = enable
	err := e.saveConfigLocked()
	e.cfgMu.Unlock()
	if err != nil {
		return err
	}
	e.publish(TopicConfig)
	return nil
}

// onPeerConnected 在握手成功后由 Hub（锁外）回调，用真实远端 IP + 握手中声明的监听端口刷新对端记录。
func (e *Engine) onPeerConnected(name, deviceID, host string, remotePort int) {
	var changed bool
	e.cfgMu.Lock()
	p := e.cfg.PeerByID(deviceID)
	if p == nil && deviceID == "" {
		p = e.cfg.PeerByName(name)
	}
	if p != nil {
		if name != "" && p.Name != name {
			p.Name = name
			changed = true
		}
		if host != "" {
			portStr := portOf(p.Addr)
			if remotePort > 0 && remotePort < 65536 {
				portStr = strconv.Itoa(remotePort)
			}
			newAddr := net.JoinHostPort(host, portStr)
			if p.Addr != newAddr {
				p.Addr = newAddr
				changed = true
			}
		}
		if changed {
			_ = e.saveConfigLocked()
		}
	}
	e.cfgMu.Unlock()
	e.publish(TopicPeers)
}

func (e *Engine) onPeerDisconnected(name, deviceID, host string) {
	_ = name
	_ = host
	e.publish(TopicPeers)
	// 连接断开后立刻唤醒该对端的重连循环，无需干等 5s 定时器。
	if deviceID != "" {
		e.dialer.Wake(deviceID)
	}
}

func portOf(addr string) string {
	_, port, err := net.SplitHostPort(addr)
	if err != nil || port == "" {
		return strconv.Itoa(defaultConfig().Port)
	}
	return port
}

func (e *Engine) onMessage(m *Message) {
	if m.Kind == KindPing || m.Kind == KindUnpair {
		return
	}
	h := hashOf(m.Data)
	e.mu.Lock()
	same := h == e.lastHash
	e.mu.Unlock()
	if same {
		return
	}
	var imgFP *[32]byte
	if m.Kind == KindImage {
		if fp, err := imageFP(m.Data); err == nil {
			imgFP = &fp
		}
	}
	e.mu.Lock()
	e.lastHash = h
	if imgFP != nil {
		e.lastImageFP = *imgFP
		e.hasImageFP = true
		e.lastImageWriteAt = time.Now()
	}
	e.mu.Unlock()
	if err := writeClipboard(m.Kind, m.Data); err != nil {
		log.Printf("写入剪贴板失败: %v", err)
		return
	}
	e.record(m)
	e.publish(TopicHistory)
	log.Printf("已接收 %s 来自 %s (%d 字节)", m.Kind, m.From, len(m.Data))
}

// CopyLocal 把历史记录内容写回本机剪贴板并广播给对端。
func (e *Engine) CopyLocal(id string) error {
	item := e.findHistory(id)
	if item == nil {
		return fmt.Errorf("记录不存在")
	}
	var imgFP *[32]byte
	if item.Kind == KindImage {
		if fp, err := imageFP(item.Data); err == nil {
			imgFP = &fp
		}
	}
	e.mu.Lock()
	e.lastHash = hashOf(item.Data)
	if imgFP != nil {
		e.lastImageFP = *imgFP
		e.hasImageFP = true
		e.lastImageWriteAt = time.Now()
	}
	e.mu.Unlock()
	if err := writeClipboard(item.Kind, item.Data); err != nil {
		return err
	}
	_, localName, _ := e.selfInfo()
	e.hub.Broadcast(&Message{Kind: item.Kind, From: localName, Data: item.Data})
	return nil
}

func (e *Engine) watchClipboard() {
	ctx := context.Background()
	chText := clipboard.Watch(ctx, clipboard.FmtText)
	chImage := clipboard.Watch(ctx, clipboard.FmtImage)
	for {
		var data []byte
		var kind MessageKind
		select {
		case data = <-chText:
			kind = KindText
		case data = <-chImage:
			kind = KindImage
		}
		if len(data) == 0 {
			continue
		}
		e.mu.Lock()
		h := hashOf(data)
		echo := h == e.lastHash
		recentWrite := kind == KindImage && e.hasImageFP && time.Since(e.lastImageWriteAt) < echoCheckWindow
		e.mu.Unlock()
		if !echo && recentWrite {
			if fp, err := imageFP(data); err == nil {
				e.mu.Lock()
				echo = fp == e.lastImageFP
				e.mu.Unlock()
			}
		}
		e.mu.Lock()
		e.lastHash = h
		e.mu.Unlock()
		if echo {
			continue
		}
		_, localName, _ := e.selfInfo()
		e.hub.Broadcast(&Message{Kind: kind, From: localName, Data: data})
		e.record(&Message{Kind: kind, From: localName, Data: data})
		e.publish(TopicHistory)
		log.Printf("已发送 %s (%d 字节)", kind, len(data))
	}
}

func imageFP(data []byte) ([32]byte, error) {
	var out [32]byte
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		return out, err
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return out, fmt.Errorf("空图片")
	}
	hasher := sha256.New()
	var head [16]byte
	binary.BigEndian.PutUint32(head[0:4], uint32(w))
	binary.BigEndian.PutUint32(head[4:8], uint32(h))
	hasher.Write(head[:])
	sx := w / 32
	if sx < 1 {
		sx = 1
	}
	sy := h / 32
	if sy < 1 {
		sy = 1
	}
	var px [16]byte
	for y := b.Min.Y; y < b.Max.Y; y += sy {
		for x := b.Min.X; x < b.Max.X; x += sx {
			r, g, bl, a := img.At(x, y).RGBA()
			binary.BigEndian.PutUint32(px[0:4], r)
			binary.BigEndian.PutUint32(px[4:8], g)
			binary.BigEndian.PutUint32(px[8:12], bl)
			binary.BigEndian.PutUint32(px[12:16], a)
			hasher.Write(px[:])
		}
	}
	copy(out[:], hasher.Sum(nil))
	return out, nil
}

// ---- 剪贴板历史 ----

func (e *Engine) record(m *Message) {
	e.histMu.Lock()
	defer e.histMu.Unlock()
	e.nextSeq++
	n := len(m.Data)
	item := &HistoryItem{
		ID:   fmt.Sprintf("%d", e.nextSeq),
		Kind: m.Kind,
		From: m.From,
		Size: n,
		Time: time.Now(),
		Data: m.Data,
	}
	if m.Kind == KindText {
		item.Preview = truncateRunes(string(m.Data), 120)
	}
	if len(e.history) < historyMax {
		e.history = append(e.history, nil)
	}
	copy(e.history[1:], e.history[:len(e.history)-1])
	e.history[0] = item
	e.totalBytes += n
	e.trimHistory()
}

func (e *Engine) trimHistory() {
	for len(e.history) > 1 && (len(e.history) > historyMax || e.totalBytes > maxRetainedBytes) {
		tail := e.history[len(e.history)-1]
		e.totalBytes -= tail.Size
		e.history = e.history[:len(e.history)-1]
	}
}

func truncateRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	count := 0
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size <= 1 {
			i++
			continue
		}
		if count == n {
			return s[:i]
		}
		count++
		i += size
	}
	return s
}

func (e *Engine) History() []*HistoryItem {
	e.histMu.Lock()
	defer e.histMu.Unlock()
	out := make([]*HistoryItem, len(e.history))
	copy(out, e.history)
	return out
}

func (e *Engine) HistoryData(id string) ([]byte, bool) {
	item := e.findHistory(id)
	if item == nil {
		return nil, false
	}
	return item.Data, true
}

func (e *Engine) findHistory(id string) *HistoryItem {
	e.histMu.Lock()
	defer e.histMu.Unlock()
	for _, item := range e.history {
		if item.ID == id {
			return item
		}
	}
	return nil
}
