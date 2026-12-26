package engine

import (
	"bufio"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
)

// MessageKind distinguishes clipboard content and control types.
type MessageKind string

const (
	KindText   MessageKind = "text"
	KindImage  MessageKind = "image"  // Data 为 PNG 编码
	KindPing   MessageKind = "ping"   // 心跳，不承载内容
	KindUnpair MessageKind = "unpair" // 已鉴权通道上的主动解除配对通知
)

// Message is the unit exchanged between peers.
type Message struct {
	Kind MessageKind `json:"kind"`
	From string      `json:"from"`
	Data []byte      `json:"data"`
}

// 握手类型：区分「已配对后的同步连接」「同步鉴权明确拒绝」与「配对通道」。
const (
	HandshakeSync       = "sync"
	HandshakeSyncReject = "sync_reject"
	HandshakePair       = "pair"
)

// SyncRejectUnpaired 表示接收方没有该对端的有效配对记录或密钥不匹配。
const SyncRejectUnpaired = "unpaired"

// handshake 在 TCP 建连后立即交换，用于身份确认与鉴权。
type handshake struct {
	Type     string `json:"type"`             // sync | sync_reject | pair
	Name     string `json:"name"`             // 本机显示名
	DeviceID string `json:"device_id"`        // 本机设备身份
	Port     int    `json:"port,omitempty"`   // 本机同步监听端口（pair 与 sync 均携带，供对方刷新回连地址）
	Token    string `json:"token,omitempty"`  // sync 握手：与对端之间的共享密钥
	Nonce    string `json:"nonce,omitempty"`  // pair 握手：双方交换随机数以派生一致的 6 位核对码
	Reason   string `json:"reason,omitempty"` // sync_reject 原因（如 "unpaired"）
}

// pairResponse 是配对通道上「接收方」回复发起方的确认帧。
type pairResponse struct {
	Accept   bool   `json:"accept"`
	Name     string `json:"name"`             // 接收方显示名
	DeviceID string `json:"device_id"`        // 接收方设备身份
	Port     int    `json:"port"`             // 接收方同步端口
	Secret   string `json:"secret,omitempty"` // accept 时携带的共享密钥
	Reason   string `json:"reason,omitempty"` // reject 时的说明
}

// derivePairCode 基于双方身份与握手随机盐对称派生 6 位十进制核对码。
// 发起方与接收方对调参数顺序会得到完全相同的 6 位数字；任一方缺失 Nonce（旧版兼容）时返回空串。
func derivePairCode(idA, nonceA, idB, nonceB string) string {
	if nonceA == "" || nonceB == "" {
		return ""
	}
	left := idA + ":" + nonceA
	right := idB + ":" + nonceB
	if left > right {
		left, right = right, left
	}
	sum := sha256.Sum256([]byte(left + "|" + right))
	code := binary.BigEndian.Uint32(sum[:4]) % 1_000_000
	return fmt.Sprintf("%06d", code)
}

// writeMessage frames a message with a 4-byte big-endian length prefix.
func writeMessage(w io.Writer, m *Message) error {
	return writeJSON(w, m)
}

// writeHandshake 把握手帧写入连接。
func writeHandshake(conn net.Conn, h *handshake) error {
	return writeJSON(conn, h)
}

// writeJSON 序列化 v 并以长度前缀帧写入。
func writeJSON(w io.Writer, v any) error {
	payload, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return writeRawFrame(w, payload)
}

// writeRawFrame 写入一段已序列化的负载（4 字节长度前缀 + 负载）。
// 供广播场景复用：同一消息只需序列化一次，再向每个对端写同一份字节。
func writeRawFrame(w io.Writer, payload []byte) error {
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(payload)))
	if _, err := w.Write(lenBuf[:]); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}

// readMessage reads one length-prefixed message; returns io.EOF on clean close.
func readMessage(r *bufio.Reader) (*Message, error) {
	var m Message
	if err := readJSON(r, &m, 256<<20); err != nil { // 256MB 上限，防异常包
		return nil, err
	}
	return &m, nil
}

// readHandshake 读取握手帧。
func readHandshake(r *bufio.Reader) (*handshake, error) {
	var h handshake
	if err := readJSON(r, &h, 4096); err != nil {
		return nil, err
	}
	return &h, nil
}

// readPairResponse 读取配对确认帧。
func readPairResponse(r *bufio.Reader) (*pairResponse, error) {
	var p pairResponse
	if err := readJSON(r, &p, 4096); err != nil {
		return nil, err
	}
	return &p, nil
}

// readJSON 读取一条长度前缀帧，并用 max 字节上限防止异常大包，再反序列化到 v。
func readJSON(r *bufio.Reader, v any, max uint32) error {
	var lenBuf [4]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		return err
	}
	n := binary.BigEndian.Uint32(lenBuf[:])
	if n > max {
		return fmt.Errorf("帧过大: %d 字节", n)
	}
	payload := make([]byte, n)
	if _, err := io.ReadFull(r, payload); err != nil {
		return err
	}
	return json.Unmarshal(payload, v)
}
