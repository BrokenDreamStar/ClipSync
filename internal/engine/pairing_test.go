package engine

import (
	"context"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"
)

// startTestServer 在回环地址上启动一个监听端口，返回其 host:port 与停止函数。
func startTestServer(t *testing.T, e *Engine) (string, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	e.cfgMu.Lock()
	e.cfg.Port = port
	e.listenPort = port
	e.cfgMu.Unlock()
	e.hub.OnConnect = e.onPeerConnected
	e.hub.OnDisconnect = e.onPeerDisconnected
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go handleConn(conn, e, false, nil)
		}
	}()
	return fmt.Sprintf("127.0.0.1:%d", port), func() {
		_ = ln.Close()
		e.Stop()
	}
}

func waitPending(t *testing.T, e *Engine, timeout time.Duration) PairRequest {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if reqs := e.GetPairRequests(); len(reqs) > 0 {
			return reqs[0]
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("等待配对请求超时")
	return PairRequest{}
}

func waitCondition(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("等待条件超时: %s", desc)
}

func TestPairingAcceptEndToEndAndVerificationCode(t *testing.T) {
	cfgA := &Config{Name: "A", DeviceID: "idA"}
	cfgB := &Config{Name: "B", DeviceID: "idB"}
	eA := NewEngine(cfgA, "")
	eB := NewEngine(cfgB, "")
	addrA, stopA := startTestServer(t, eA)
	defer stopA()
	_, stopB := startTestServer(t, eB)
	defer stopB()

	var peer Peer
	var err error
	done := make(chan struct{})
	go func() {
		defer close(done)
		peer, err = eB.PairWith(addrA)
	}()

	req := waitPending(t, eA, 5*time.Second)
	if req.DeviceID != "idB" || req.Name != "B" {
		t.Fatalf("收到意外请求: %+v", req)
	}
	if len(req.Code) != 6 {
		t.Fatalf("接收方未生成 6 位核对码: %q", req.Code)
	}

	// 发起方 OutgoingPair 快照中的 6 位核对码必须与接收方完全一致。
	waitCondition(t, 2*time.Second, "发起方获得核对码", func() bool {
		out := eB.GetOutgoingPair()
		return out != nil && out.Code != ""
	})
	outSnap := eB.GetOutgoingPair()
	if outSnap == nil || outSnap.Code != req.Code {
		t.Fatalf("双端 6 位核对码不一致: 发起方=%+v, 接收方=%s", outSnap, req.Code)
	}

	if err := eA.RespondPairRequest(req.DeviceID, true); err != nil {
		t.Fatalf("RespondPairRequest: %v", err)
	}

	<-done
	if err != nil {
		t.Fatalf("B 发起配对失败: %v", err)
	}
	if peer.ID != "idA" || peer.Name != "A" || peer.Secret == "" {
		t.Fatalf("B 得到的对端数据异常: %+v", peer)
	}
	pa, ok := eA.PeerByID("idB")
	if !ok {
		t.Fatal("A 未记录对端 B")
	}
	if pa.Secret != peer.Secret {
		t.Fatalf("双端密钥不一致: A=%s B=%s", pa.Secret, peer.Secret)
	}

	// 配对完成后两端应自动建立同步连接。
	waitCondition(t, 3*time.Second, "双端自动同步建连", func() bool {
		return eA.IsPeerOnline("idB") && eB.IsPeerOnline("idA")
	})
}

func TestPairingReject(t *testing.T) {
	cfgA := &Config{Name: "A", DeviceID: "idA"}
	cfgB := &Config{Name: "B", DeviceID: "idB"}
	eA := NewEngine(cfgA, "")
	eB := NewEngine(cfgB, "")
	addrA, stopA := startTestServer(t, eA)
	defer stopA()
	defer eB.Stop()

	done := make(chan struct{})
	var err error
	go func() {
		defer close(done)
		_, err = eB.PairWith(addrA)
	}()

	req := waitPending(t, eA, 5*time.Second)
	if err := eA.RespondPairRequest(req.DeviceID, false); err != nil {
		t.Fatalf("RespondPairRequest: %v", err)
	}
	<-done
	if err == nil {
		t.Fatal("拒绝后 B 不应配对成功")
	}
	if _, ok := eA.PeerByID("idB"); ok {
		t.Fatal("拒绝后 A 不应记录对端")
	}
}

// TestPairingInitiatorCancel 验证发起方点击取消配对后，接收方挂起的待确认请求会立即自动清除。
func TestPairingInitiatorCancel(t *testing.T) {
	cfgA := &Config{Name: "A", DeviceID: "idA"}
	cfgB := &Config{Name: "B", DeviceID: "idB"}
	eA := NewEngine(cfgA, "")
	eB := NewEngine(cfgB, "")
	addrA, stopA := startTestServer(t, eA)
	defer stopA()
	defer eB.Stop()

	done := make(chan struct{})
	var pairErr error
	go func() {
		defer close(done)
		_, pairErr = eB.PairWith(addrA)
	}()

	_ = waitPending(t, eA, 5*time.Second)
	eB.CancelPair()

	<-done
	if pairErr == nil {
		t.Fatal("取消后 PairWith 应返回取消错误")
	}
	waitCondition(t, 2*time.Second, "接收方挂起请求自动清理", func() bool {
		return len(eA.GetPairRequests()) == 0
	})
}

// TestPairingSimultaneousMutualClick 验证双方同时向对方点击「配对」不会死锁或密钥冲突，而是自动完成配对且密钥一致。
func TestPairingSimultaneousMutualClick(t *testing.T) {
	cfgA := &Config{Name: "Mac", DeviceID: "device-001"}
	cfgB := &Config{Name: "Win", DeviceID: "device-999"}
	eA := NewEngine(cfgA, "")
	eB := NewEngine(cfgB, "")
	addrA, stopA := startTestServer(t, eA)
	defer stopA()
	addrB, stopB := startTestServer(t, eB)
	defer stopB()

	eA.handleDiscovery("device-999", "Win", addrB)
	eB.handleDiscovery("device-001", "Mac", addrA)

	var wg sync.WaitGroup
	var errA, errB error
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, errA = eA.PairDiscovered("device-999")
	}()
	go func() {
		defer wg.Done()
		_, errB = eB.PairDiscovered("device-001")
	}()
	wg.Wait()

	if errA != nil || errB != nil {
		t.Fatalf("双方同时互点配对失败: errA=%v, errB=%v", errA, errB)
	}
	pa, okA := eA.PeerByID("device-999")
	pb, okB := eB.PeerByID("device-001")
	if !okA || !okB || pa.Secret == "" || pa.Secret != pb.Secret {
		t.Fatalf("同时互点后密钥不一致: A=%+v, B=%+v", pa, pb)
	}
	waitCondition(t, 3*time.Second, "互点配对后同步连接建立", func() bool {
		return eA.IsPeerOnline("device-999") && eB.IsPeerOnline("device-001")
	})
}

// TestPairingBlocksSpoofedKnownDeviceID 验证局域网攻击者伪造已配对的 DeviceID 发起 pair 握手时，
// 服务端绝不会免确认回吐既有共享密钥，必须挂起等待本机用户确认。
func TestPairingBlocksSpoofedKnownDeviceID(t *testing.T) {
	cfgA := &Config{
		Name:     "Victim",
		DeviceID: "victim-id",
		Peers: []Peer{
			{ID: "trusted-id", Name: "TrustedMac", Addr: "192.168.1.50:9250", Secret: "top-secret-key"},
		},
	}
	eA := NewEngine(cfgA, "")
	addrA, stopA := startTestServer(t, eA)
	defer stopA()

	// 伪造者自称 DeviceID = "trusted-id" 发起配对握手，企图在无用户确认下骗取 top-secret-key。
	spoofCfg := &Config{Name: "Spoofer", DeviceID: "trusted-id"}
	spoofEngine := NewEngine(spoofCfg, "")
	ctx, cancel := context.WithTimeout(context.Background(), 350*time.Millisecond)
	defer cancel()

	_, err := requestPair(ctx, spoofEngine, addrA, nil)
	if err == nil {
		t.Fatal("安全漏洞：伪造已配对 DeviceID 竟在未经用户确认时直接拿到了密钥！")
	}
	p, _ := eA.PeerByID("trusted-id")
	if p.Secret != "top-secret-key" || p.Addr != "192.168.1.50:9250" {
		t.Fatalf("原有配对记录不应被未授权请求篡改: %+v", p)
	}
}

// TestSameNameAndOneWayFirewallConnect 验证：
// 1. 两台同名设备可以正常建连（修复旧版 Name < remoteName 恒假死锁）；
// 2. 即使较小 ID 的一方完全无法主动拨通较大 ID 的一方（模拟 Windows 防火墙单向拦截），
//    较大 ID 一方主动拨出的连接也会被保留并正常工作（修复旧版强行丢弃单向可用连接）。
func TestSameNameAndOneWayFirewallConnect(t *testing.T) {
	cfgA := &Config{Name: "Desktop", DeviceID: "aaa-smaller"}
	cfgB := &Config{Name: "Desktop", DeviceID: "zzz-larger"}
	eA := NewEngine(cfgA, "")
	eB := NewEngine(cfgB, "")

	// 只启动 A 的监听端口，B 不监听（模拟 B 入站被 Windows 防火墙彻底阻断，只有 B->A 单向可达）。
	addrA, stopA := startTestServer(t, eA)
	defer stopA()
	defer eB.Stop()

	cfgA.Peers = []Peer{{ID: "zzz-larger", Name: "Desktop", Addr: "127.0.0.1:1", Secret: "shared-sec"}}
	cfgB.Peers = []Peer{{ID: "aaa-smaller", Name: "Desktop", Addr: addrA, Secret: "shared-sec"}}

	// 仅启动双端拨号：A 拨 127.0.0.1:1 必然失败，B 拨 addrA 单向成功。
	eA.dialer.StartOrWake(eA, "zzz-larger")
	eB.dialer.StartOrWake(eB, "aaa-smaller")

	waitCondition(t, 4*time.Second, "同名设备在单向防火墙下成功建连", func() bool {
		return eA.IsPeerOnline("zzz-larger") && eB.IsPeerOnline("aaa-smaller")
	})
}

// TestUnpairOnlineAndOffline 验证：
// 1. 在线删除对端时，对方会收到 KindUnpair 并同步移除配对记录；
// 2. 离线删除对端时，对方重连收到 HandshakeSyncReject 后会标记 AuthFailed=true 并停止盲拨。
func TestUnpairOnlineAndOffline(t *testing.T) {
	// 场景 1：在线双向同步解除
	cfgA := &Config{Name: "A", DeviceID: "idA"}
	cfgB := &Config{Name: "B", DeviceID: "idB"}
	eA := NewEngine(cfgA, "")
	eB := NewEngine(cfgB, "")
	addrA, stopA := startTestServer(t, eA)
	defer stopA()
	addrB, stopB := startTestServer(t, eB)
	defer stopB()

	cfgA.Peers = []Peer{{ID: "idB", Name: "B", Addr: addrB, Secret: "s1"}}
	cfgB.Peers = []Peer{{ID: "idA", Name: "A", Addr: addrA, Secret: "s1"}}
	eA.dialer.StartOrWake(eA, "idB")
	eB.dialer.StartOrWake(eB, "idA")

	waitCondition(t, 3*time.Second, "初始同步连接建立", func() bool {
		return eA.IsPeerOnline("idB") && eB.IsPeerOnline("idA")
	})

	if err := eA.RemovePeer("idB"); err != nil {
		t.Fatalf("RemovePeer: %v", err)
	}
	waitCondition(t, 3*time.Second, "在线对端 B 自动同步移除配对记录", func() bool {
		_, ok := eB.PeerByID("idA")
		return !ok && !eB.IsPeerOnline("idA")
	})

	// 场景 2：离线单方删除后重连被拒 -> 标记 AuthFailed
	cfgC := &Config{
		Name:     "C",
		DeviceID: "idC",
		Peers:    []Peer{{ID: "idA", Name: "A", Addr: addrA, Secret: "stale-secret"}},
	}
	eC := NewEngine(cfgC, "")
	defer eC.Stop()
	eC.dialer.StartOrWake(eC, "idA")

	waitCondition(t, 3*time.Second, "离线被删方 C 重连后标记 AuthFailed", func() bool {
		p, ok := eC.PeerByID("idA")
		return ok && p.AuthFailed
	})
}
