package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"sort"
	"sync"
	"syscall"
	"time"
)

// Discovery 在局域网内周期性广播本机存在并监听其他 ClipSync 实例的宣告。
// 同一链路层域内的所有 ClipSync 实例都会互相可见，供用户配对或换 IP 后自动重连。
type Discovery struct {
	cfg    *Config
	infoFn func() (deviceID, name string, port int)
	port   int
	period time.Duration

	mu             sync.Mutex
	outConn        net.Conn
	listen         *net.UDPConn
	lastProbeReply time.Time
}

// NewDiscovery 构造发现器；端口必须与现有 TCP 同步端口区分开。
func NewDiscovery(cfg *Config, port int) *Discovery {
	return &Discovery{
		cfg:    cfg,
		port:   port,
		period: 5 * time.Second,
	}
}

func (d *Discovery) selfInfo() (deviceID, name string, port int) {
	if d.infoFn != nil {
		return d.infoFn()
	}
	return d.cfg.DeviceID, d.cfg.Name, d.cfg.Port
}

// Announce 是 UDP 广播中携带的宣告消息。DeviceID 用于区分不同的 ClipSync 实例；
// Probe 为 true 时表示发送方主动请求在线设备立刻应答一次宣告（用于 UI「立即扫描」毫秒级响应）。
type Announce struct {
	Ver      int    `json:"ver"`
	Name     string `json:"name"`
	Port     int    `json:"port"`
	DeviceID string `json:"device_id"`
	Probe    bool   `json:"probe,omitempty"`
}

// ScanNow 立即发送一条带 Probe 标志的广播，令本机被看见的同时触发局域网在线设备立即回复。
func (d *Discovery) ScanNow() {
	d.broadcast(true)
}

// AnnounceNow 立即广播一次本机状态（不请求其它设备回复），用于修改本机名称等场景。
func (d *Discovery) AnnounceNow() {
	d.broadcast(false)
}

// Run 启动广播+监听循环；ctx 取消时退出。
func (d *Discovery) Run(ctx context.Context, onSeen func(remoteAddr *net.UDPAddr, a Announce)) error {
	dialer := net.Dialer{}
	out, err := dialer.DialContext(ctx, "udp", fmt.Sprintf("255.255.255.255:%d", d.port))
	if err != nil {
		return fmt.Errorf("打开广播套接字失败: %w", err)
	}
	if c, ok := out.(*net.UDPConn); ok {
		_ = c.SetWriteBuffer(4096)
	}
	d.mu.Lock()
	d.outConn = out
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		d.outConn = nil
		d.mu.Unlock()
		_ = out.Close()
	}()

	addr := &net.UDPAddr{IP: net.IPv4zero, Port: d.port}
	lc := net.ListenConfig{Control: func(network, address string, c syscall.RawConn) error {
		return c.Control(func(fd uintptr) {
			_ = setSockoptReuseAddr(fd)
		})
	}}
	pc, err := lc.ListenPacket(ctx, "udp4", addr.String())
	if err != nil {
		return fmt.Errorf("监听发现端口 %d 失败: %w", d.port, err)
	}
	ln, ok := pc.(*net.UDPConn)
	if !ok {
		pc.Close()
		return fmt.Errorf("监听发现端口 %d 返回非 UDP 套接字", d.port)
	}
	d.listen = ln
	defer ln.Close()
	log.Printf("局域网发现已启用：UDP %d（每 %s 广播一次）", d.port, d.period)

	go d.broadcastLoop(ctx)

	buf := make([]byte, 1500)
	for {
		_ = ln.SetReadDeadline(time.Now().Add(2 * time.Second))
		select {
		case <-ctx.Done():
			return nil
		default:
		}
		n, from, err := ln.ReadFromUDP(buf)
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			select {
			case <-ctx.Done():
				return nil
			default:
			}
			log.Printf("discovery read: %v", err)
			continue
		}
		var a Announce
		if err := json.Unmarshal(buf[:n], &a); err != nil {
			continue
		}
		if a.Ver != 1 || a.DeviceID == "" {
			continue
		}
		selfID, _, _ := d.selfInfo()
		// 严格按唯一 DeviceID 过滤自身广播包，不再依赖启动时静态采集的 ownIPs：
		// 避免开机未联网、Wi-Fi 切换、DHCP 地址复用或同机虚拟机/WSL 共用 IP 时误丢合法设备包。
		if a.DeviceID == selfID {
			continue
		}
		onSeen(from, a)
		if a.Probe && d.allowProbeReply() {
			go d.replyProbe(from)
		}
	}
}

func (d *Discovery) allowProbeReply() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if time.Since(d.lastProbeReply) < 800*time.Millisecond {
		return false
	}
	d.lastProbeReply = time.Now()
	return true
}

func (d *Discovery) replyProbe(target *net.UDPAddr) {
	payload, ok := d.marshalAnnounce(false)
	if !ok {
		return
	}
	// 先向探测发起方单播回复（穿透性最好、延迟最低），再补一次子网广播让同网段节点同步刷新。
	if target != nil && target.IP != nil {
		conn, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: target.IP, Port: d.port})
		if err == nil {
			_ = conn.SetWriteDeadline(time.Now().Add(time.Second))
			_, _ = conn.Write(payload)
			_ = conn.Close()
		}
	}
	d.broadcastPayload(payload)
}

func (d *Discovery) broadcastLoop(ctx context.Context) {
	t := time.NewTicker(d.period)
	defer t.Stop()
	// 启动立即探测一次，既宣告自身上线，也让在线对端立刻回包而无需等满一个周期。
	d.broadcast(true)
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			d.broadcast(false)
		}
	}
}

func (d *Discovery) marshalAnnounce(probe bool) ([]byte, bool) {
	selfID, name, port := d.selfInfo()
	if selfID == "" || port <= 0 {
		return nil, false
	}
	payload, err := json.Marshal(&Announce{
		Ver:      1,
		Name:     name,
		Port:     port,
		DeviceID: selfID,
		Probe:    probe,
	})
	if err != nil {
		return nil, false
	}
	return payload, true
}

func (d *Discovery) broadcast(probe bool) {
	payload, ok := d.marshalAnnounce(probe)
	if !ok {
		return
	}
	d.broadcastPayload(payload)
}

func (d *Discovery) broadcastPayload(payload []byte) {
	for _, t := range d.broadcastTargets() {
		d.sendTo(t.local, t.bcast, payload)
	}
	d.mu.Lock()
	out := d.outConn
	d.mu.Unlock()
	if out == nil {
		return
	}
	_ = out.SetWriteDeadline(time.Now().Add(2 * time.Second))
	_, _ = out.Write(payload)
}

// bcastTarget 记录一块网卡的本地 IPv4 与其子网定向广播地址。
type bcastTarget struct{ local, bcast net.IP }

func (d *Discovery) broadcastTargets() []bcastTarget {
	var out []bcastTarget
	ifaces, err := net.Interfaces()
	if err != nil {
		return out
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		if iface.Flags&net.FlagBroadcast == 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			n, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip4 := n.IP.To4()
			if ip4 == nil {
				continue
			}
			mask := n.Mask
			if len(mask) != 4 {
				continue
			}
			if mask[0] == 0xff && mask[1] == 0xff && mask[2] == 0xff && mask[3] == 0xff {
				continue
			}
			bc := make(net.IP, 4)
			for i := 0; i < 4; i++ {
				bc[i] = ip4[i] | ^mask[i]
			}
			out = append(out, bcastTarget{local: ip4, bcast: bc})
		}
	}
	return out
}

func (d *Discovery) sendTo(local, dst net.IP, payload []byte) {
	if local == nil || dst == nil {
		return
	}
	conn, err := net.DialUDP("udp4", &net.UDPAddr{IP: local, Port: 0}, &net.UDPAddr{IP: dst, Port: d.port})
	if err != nil {
		return
	}
	defer conn.Close()
	_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	_, _ = conn.Write(payload)
}

// ------------------------------------------------------------------
// DiscoveredPeerSet：维护一份「当前在线被发现的对端」快照，供 Engine 和 UI 使用。
// ------------------------------------------------------------------

// DiscoveredPeer 是 UI 上展示的一条发现记录，key 为设备唯一身份 DeviceID。
type DiscoveredPeer struct {
	DeviceID string    `json:"device_id"`
	Name     string    `json:"name"`
	Addr     string    `json:"addr"`
	LastSeen time.Time `json:"last_seen"`
}

// DiscoveredPeerSet 线程安全地保存发现到的对端。
type DiscoveredPeerSet struct {
	mu    sync.Mutex
	peers map[string]*DiscoveredPeer // key = device_id
}

// NewDiscoveredPeerSet 构造一个空集合。
func NewDiscoveredPeerSet() *DiscoveredPeerSet {
	return &DiscoveredPeerSet{
		peers: make(map[string]*DiscoveredPeer),
	}
}

// Upsert 记录一次发现；如果设备是新增的、名称变更或地址有变化则返回对应标志。
func (s *DiscoveredPeerSet) Upsert(id, name, addr string) (newPeer bool, changed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.peers[id]
	if !ok {
		s.peers[id] = &DiscoveredPeer{DeviceID: id, Name: name, Addr: addr, LastSeen: time.Now()}
		return true, true
	}
	p.LastSeen = time.Now()
	if name != "" && p.Name != name {
		p.Name = name
		changed = true
	}
	if addr != "" && p.Addr != addr {
		p.Addr = addr
		changed = true
	}
	return false, changed
}

// Get 返回指定 deviceID 的最新记录。
func (s *DiscoveredPeerSet) Get(id string) (DiscoveredPeer, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.peers[id]
	if !ok {
		return DiscoveredPeer{}, false
	}
	return *p, true
}

// FindByAddr 按 host:port 查找已发现记录。
func (s *DiscoveredPeerSet) FindByAddr(addr string) (DiscoveredPeer, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.peers {
		if p.Addr == addr {
			return *p, true
		}
	}
	return DiscoveredPeer{}, false
}

// Snapshot 返回所有已发现对端的快照，按 name 排序。
func (s *DiscoveredPeerSet) Snapshot() []DiscoveredPeer {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]DiscoveredPeer, 0, len(s.peers))
	for _, p := range s.peers {
		out = append(out, *p)
	}
	sortPeersByName(out)
	return out
}

// EvictStale 把超过 ttl 没见过的设备从集合里删除，返回被移除的 deviceID 列表。
func (s *DiscoveredPeerSet) EvictStale(ttl time.Duration) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var removed []string
	now := time.Now()
	for id, p := range s.peers {
		if now.Sub(p.LastSeen) > ttl {
			delete(s.peers, id)
			removed = append(removed, id)
		}
	}
	return removed
}

func sortPeersByName(peers []DiscoveredPeer) {
	sort.Slice(peers, func(i, j int) bool {
		if peers[i].Name != peers[j].Name {
			return peers[i].Name < peers[j].Name
		}
		return peers[i].DeviceID < peers[j].DeviceID
	})
}

// setSockoptReuseAddr 跨平台设置 SO_REUSEADDR（具体实现见 discovery_unix.go / discovery_windows.go）。
func setSockoptReuseAddr(fd uintptr) error {
	return setSockoptReuseAddrImpl(fd)
}
