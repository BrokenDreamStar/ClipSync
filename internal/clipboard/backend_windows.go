//go:build windows

package clipboard

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"runtime"
	"sync"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	// Win32 标准剪贴板格式。
	cfBitmap      uintptr = 2
	cfDIB         uintptr = 8
	cfUnicodeText uintptr = 13
	cfDIBV5       uintptr = 17

	// GlobalAlloc 标志：GMEM_MOVEABLE | GMEM_ZEROINIT。
	gmemMoveable uintptr = 0x0042

	// Win32 窗口消息与定时器常量。
	wmDestroy         uint32 = 0x0002
	wmClose           uint32 = 0x0010
	wmTimer           uint32 = 0x0113
	wmClipboardUpdate uint32 = 0x031D
	wmAppExec         uint32 = 0x8001

	timerIDCoalesce uintptr = 1
	timerIDRetry    uintptr = 2
	timerIDFallback uintptr = 3

	// 剪贴板连续写入合并窗口（如 QQNT / Electron 分步写入多格式时等其写完再读）。
	coalesceDelayMs = 35
	// 首次读取未拿到目标内容（如延迟渲染尚未就绪或对方刚清空正要塞入）时的单次补读延迟。
	retryDelayMs = 120
	// 兜底序列号巡检间隔（仅读整数序列号，不开剪贴板，防极端环境下 WM_CLIPBOARDUPDATE 被第三方钩子吞掉）。
	fallbackPollMs = 1500

	// 剪贴板单次读取内存上限，防止异常应用声明超大块耗尽内存。
	maxClipboardTextBytes  = 64 << 20  // 64 MiB
	maxClipboardImageBytes = 256 << 20 // 256 MiB
)

var (
	user32   = windows.NewLazySystemDLL("user32.dll")
	kernel32 = windows.NewLazySystemDLL("kernel32.dll")
	gdi32    = windows.NewLazySystemDLL("gdi32.dll")

	procRegisterClassExW              = user32.NewProc("RegisterClassExW")
	procCreateWindowExW               = user32.NewProc("CreateWindowExW")
	procDestroyWindow                 = user32.NewProc("DestroyWindow")
	procDefWindowProcW                = user32.NewProc("DefWindowProcW")
	procGetMessageW                   = user32.NewProc("GetMessageW")
	procTranslateMessage              = user32.NewProc("TranslateMessage")
	procDispatchMessageW              = user32.NewProc("DispatchMessageW")
	procPostQuitMessage               = user32.NewProc("PostQuitMessage")
	procPostMessageW                  = user32.NewProc("PostMessageW")
	procSetTimer                      = user32.NewProc("SetTimer")
	procKillTimer                     = user32.NewProc("KillTimer")
	procAddClipboardFormatListener    = user32.NewProc("AddClipboardFormatListener")
	procRemoveClipboardFormatListener = user32.NewProc("RemoveClipboardFormatListener")
	procGetClipboardSequenceNumber    = user32.NewProc("GetClipboardSequenceNumber")
	procOpenClipboard                 = user32.NewProc("OpenClipboard")
	procCloseClipboard                = user32.NewProc("CloseClipboard")
	procEmptyClipboard                = user32.NewProc("EmptyClipboard")
	procGetClipboardData              = user32.NewProc("GetClipboardData")
	procSetClipboardData              = user32.NewProc("SetClipboardData")
	procIsClipboardFormatAvailable    = user32.NewProc("IsClipboardFormatAvailable")
	procCountClipboardFormats         = user32.NewProc("CountClipboardFormats")
	procRegisterClipboardFormatW      = user32.NewProc("RegisterClipboardFormatW")
	procGetDC                         = user32.NewProc("GetDC")
	procReleaseDC                     = user32.NewProc("ReleaseDC")

	procGlobalAlloc      = kernel32.NewProc("GlobalAlloc")
	procGlobalFree       = kernel32.NewProc("GlobalFree")
	procGlobalLock       = kernel32.NewProc("GlobalLock")
	procGlobalUnlock     = kernel32.NewProc("GlobalUnlock")
	procGlobalSize       = kernel32.NewProc("GlobalSize")
	procGetModuleHandleW = kernel32.NewProc("GetModuleHandleW")
	procRtlMoveMemory    = kernel32.NewProc("RtlMoveMemory")

	procGetObjectW = gdi32.NewProc("GetObjectW")
	procGetDIBits  = gdi32.NewProc("GetDIBits")
)

type wndClassExW struct {
	size       uint32
	style      uint32
	wndProc    uintptr
	clsExtra   int32
	wndExtra   int32
	instance   uintptr
	icon       uintptr
	cursor     uintptr
	background uintptr
	menuName   *uint16
	className  *uint16
	iconSm     uintptr
}

type winMsg struct {
	hwnd    uintptr
	message uint32
	wParam  uintptr
	lParam  uintptr
	time    uint32
	ptX     int32
	ptY     int32
}

type gdiBitmap struct {
	bmType       int32
	bmWidth      int32
	bmHeight     int32
	bmWidthBytes int32
	bmPlanes     uint16
	bmBitsPixel  uint16
	bmBits       uintptr
}

type winSub struct {
	format Format
	ch     chan []byte
	ctx    context.Context
}

type writeJob struct {
	format Format
	data   []byte
	done   chan error
}

// windowsBackend 通过隐藏消息窗口（HWND_MESSAGE）+ AddClipboardFormatListener
// 实现零轮询事件驱动监听，并在同一专用 OS 线程上串行完成剪贴板读写：
//   - 读取图片时优先直接取注册格式 "PNG" / "image/png"（保留无损原图与透明度），
//     回退顺序为 CF_DIBV5 -> CF_DIB -> CF_BITMAP（GetDIBits）；
//   - 写入图片时同时写入 "PNG" 与 CF_DIBV5，兼顾现代应用透明粘贴与传统 Win32 应用兼容；
//   - OpenClipboard 采用退避重试而非死循环忙等，避免与 QQNT / 截图工具争抢剪贴板锁。
type windowsBackend struct {
	mu   sync.Mutex
	subs []*winSub
	last map[Format][]byte

	startOnce sync.Once
	startErr  error
	readyCh   chan struct{}
	doneCh    chan struct{}

	hwnd    uintptr
	cfPNG   uintptr
	cfMime  uintptr
	writeCh chan writeJob

	// 以下字段仅在消息泵所在的专用 OS 线程内访问。
	lastSeenSeq  uint32
	lastWriteSeq uint32
	retriedSeq   uint32
}

var (
	winCallbackOnce sync.Once
	winCallbackPtr  uintptr
	activeWinMu     sync.RWMutex
	activeWinMap    = map[uintptr]*windowsBackend{}
)

func getWndProcCallback() uintptr {
	winCallbackOnce.Do(func() {
		winCallbackPtr = syscall.NewCallback(globalClipWndProc)
	})
	return winCallbackPtr
}

func globalClipWndProc(hwnd uintptr, msg uint32, wParam, lParam uintptr) uintptr {
	activeWinMu.RLock()
	b := activeWinMap[hwnd]
	activeWinMu.RUnlock()
	if b != nil {
		return b.handleWndMsg(hwnd, msg, wParam, lParam)
	}
	ret, _, _ := procDefWindowProcW.Call(hwnd, uintptr(msg), wParam, lParam)
	return ret
}

func newWindowsBackend() (backend, error) {
	b := &windowsBackend{
		last:    make(map[Format][]byte),
		readyCh: make(chan struct{}),
		doneCh:  make(chan struct{}),
		writeCh: make(chan writeJob, 8),
	}
	if err := b.ensureStarted(); err != nil {
		return nil, err
	}
	return b, nil
}

func (b *windowsBackend) ensureStarted() error {
	b.startOnce.Do(func() {
		go b.loop()
		<-b.readyCh
	})
	return b.startErr
}

func (b *windowsBackend) Watch(ctx context.Context, f Format) <-chan []byte {
	if err := b.ensureStarted(); err != nil {
		log.Printf("Windows 剪贴板监听启动失败: %v", err)
		return nil
	}
	ch := make(chan []byte, 4)
	sub := &winSub{format: f, ch: ch, ctx: ctx}

	b.mu.Lock()
	b.subs = append(b.subs, sub)
	b.mu.Unlock()

	go func() {
		<-ctx.Done()
		b.removeSub(sub)
	}()
	return ch
}

func (b *windowsBackend) Write(f Format, data []byte) error {
	if err := b.ensureStarted(); err != nil {
		return err
	}
	job := writeJob{
		format: f,
		data:   append([]byte(nil), data...),
		done:   make(chan error, 1),
	}
	select {
	case b.writeCh <- job:
	case <-b.doneCh:
		return errors.New("Windows 剪贴板后端已关闭")
	}
	_, _, _ = procPostMessageW.Call(b.hwnd, uintptr(wmAppExec), 0, 0)
	select {
	case err := <-job.done:
		return err
	case <-b.doneCh:
		return errors.New("Windows 剪贴板后端已关闭")
	}
}

func (b *windowsBackend) Shutdown() {
	b.mu.Lock()
	hwnd := b.hwnd
	b.mu.Unlock()
	if hwnd != 0 {
		_, _, _ = procPostMessageW.Call(hwnd, uintptr(wmClose), 0, 0)
		select {
		case <-b.doneCh:
		case <-time.After(2 * time.Second):
		}
	}
}

func (b *windowsBackend) removeSub(target *winSub) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i, s := range b.subs {
		if s == target {
			b.subs = append(b.subs[:i], b.subs[i+1:]...)
			return
		}
	}
}

func registerFormat(name string) uintptr {
	p, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return 0
	}
	id, _, _ := procRegisterClipboardFormatW.Call(uintptr(unsafe.Pointer(p)))
	return id
}

func getSequenceNumber() uint32 {
	r, _, _ := procGetClipboardSequenceNumber.Call()
	return uint32(r)
}

func (b *windowsBackend) loop() {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer close(b.doneCh)

	b.cfPNG = registerFormat("PNG")
	b.cfMime = registerFormat("image/png")

	hInst, _, _ := procGetModuleHandleW.Call(0)
	className, _ := syscall.UTF16PtrFromString("ClipSyncClipboardListenerWindow")
	wc := wndClassExW{
		size:      uint32(unsafe.Sizeof(wndClassExW{})),
		wndProc:   getWndProcCallback(),
		instance:  hInst,
		className: className,
	}
	// RegisterClassExW 若已注册过会返回 0（ERROR_CLASS_ALREADY_EXISTS），不影响后续 CreateWindowExW。
	_, _, _ = procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))

	// HWND_MESSAGE = (HWND)-3（位模式在 32/64 位下均为 ^uintptr(2)）。
	const hwndMessage = ^uintptr(2)
	hwnd, _, createErr := procCreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(className)),
		0,
		0, 0, 0, 0,
		hwndMessage,
		0,
		hInst,
		0,
	)
	if hwnd == 0 {
		b.startErr = fmt.Errorf("创建 Windows 剪贴板消息窗口失败: %w", createErr)
		close(b.readyCh)
		return
	}

	b.mu.Lock()
	b.hwnd = hwnd
	b.mu.Unlock()

	activeWinMu.Lock()
	activeWinMap[hwnd] = b
	activeWinMu.Unlock()
	defer func() {
		activeWinMu.Lock()
		delete(activeWinMap, hwnd)
		activeWinMu.Unlock()
	}()

	b.lastSeenSeq = getSequenceNumber()
	if ok, _, addErr := procAddClipboardFormatListener.Call(hwnd); ok == 0 {
		log.Printf("AddClipboardFormatListener 失败，回退至序列号巡检: %v", addErr)
	} else {
		defer procRemoveClipboardFormatListener.Call(hwnd)
	}

	// 启动轻量级序列号兜底定时器（只比对整数，无锁竞争）。
	_, _, _ = procSetTimer.Call(hwnd, timerIDFallback, fallbackPollMs, 0)
	defer procKillTimer.Call(hwnd, timerIDFallback)

	close(b.readyCh)

	var m winMsg
	for {
		ret, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		// GetMessageW 返回 0 表示 WM_QUIT，-1 表示错误。
		if int32(ret) <= 0 {
			return
		}
		_, _, _ = procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		_, _, _ = procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}
}

func (b *windowsBackend) handleWndMsg(hwnd uintptr, msg uint32, wParam, lParam uintptr) uintptr {
	switch msg {
	case wmClipboardUpdate:
		// 合并短时间内的连续剪贴板变更事件，避免在对方写入中途抢锁。
		_, _, _ = procSetTimer.Call(hwnd, timerIDCoalesce, coalesceDelayMs, 0)
		return 0

	case wmTimer:
		switch wParam {
		case timerIDCoalesce:
			_, _, _ = procKillTimer.Call(hwnd, timerIDCoalesce)
			b.onClipboardCheck(hwnd, false)
		case timerIDRetry:
			_, _, _ = procKillTimer.Call(hwnd, timerIDRetry)
			b.onClipboardCheck(hwnd, true)
		case timerIDFallback:
			if getSequenceNumber() != b.lastSeenSeq {
				_, _, _ = procSetTimer.Call(hwnd, timerIDCoalesce, coalesceDelayMs, 0)
			}
		}
		return 0

	case wmAppExec:
		b.drainWrites(hwnd)
		return 0

	case wmClose:
		_, _, _ = procDestroyWindow.Call(hwnd)
		return 0

	case wmDestroy:
		_, _, _ = procPostQuitMessage.Call(0)
		return 0
	}

	ret, _, _ := procDefWindowProcW.Call(hwnd, uintptr(msg), wParam, lParam)
	return ret
}

func (b *windowsBackend) drainWrites(hwnd uintptr) {
	for {
		select {
		case job := <-b.writeCh:
			job.done <- b.performWrite(hwnd, job.format, job.data)
		default:
			return
		}
	}
}

// withOpenClipboard 带退避重试地打开剪贴板，彻底消除死循环忙等导致的 100% CPU 与抢锁失败。
func withOpenClipboard(hwnd uintptr, fn func() error) error {
	var lastErr error
	for attempt := 0; attempt < 15; attempt++ {
		r, _, err := procOpenClipboard.Call(hwnd)
		if r != 0 {
			defer procCloseClipboard.Call()
			return fn()
		}
		lastErr = err
		time.Sleep(time.Duration(5+attempt*4) * time.Millisecond)
	}
	return fmt.Errorf("打开 Windows 剪贴板超时: %w", lastErr)
}

func (b *windowsBackend) performWrite(hwnd uintptr, f Format, data []byte) error {
	err := withOpenClipboard(hwnd, func() error {
		if r, _, err := procEmptyClipboard.Call(); r == 0 {
			return fmt.Errorf("清空剪贴板失败: %w", err)
		}
		if len(data) == 0 {
			return nil
		}
		switch f {
		case FmtText:
			return setClipboardUnicodeText(data)
		case FmtImage:
			return b.setClipboardImage(data)
		default:
			return fmt.Errorf("未知剪贴板格式: %v", f)
		}
	})
	if err != nil {
		return err
	}
	// CloseClipboard 之后立刻记录最新序列号与内容指纹，抑制本机自写回声。
	seq := getSequenceNumber()
	b.lastWriteSeq = seq
	b.lastSeenSeq = seq
	b.remember(f, data)
	return nil
}

func (b *windowsBackend) onClipboardCheck(hwnd uintptr, isRetry bool) {
	// 先把排队中的写入处理完，避免误把本端写入前后状态混淆。
	b.drainWrites(hwnd)

	seq := getSequenceNumber()
	if seq == 0 || seq == b.lastSeenSeq {
		return
	}
	if seq == b.lastWriteSeq {
		b.lastSeenSeq = seq
		return
	}

	needText, needImg := b.activeFormats()
	if !needText && !needImg {
		b.lastSeenSeq = seq
		return
	}

	var (
		textData    []byte
		imgData     []byte
		hasAnyFmt   bool
		openClipErr error
	)

	openClipErr = withOpenClipboard(hwnd, func() error {
		cnt, _, _ := procCountClipboardFormats.Call()
		hasAnyFmt = cnt > 0
		if !hasAnyFmt {
			return nil
		}
		if needImg && b.anyImageFormatAvailable() {
			imgData = b.readImageLocked()
		}
		if needText && isFormatAvailable(cfUnicodeText) {
			textData = readUnicodeTextLocked()
		}
		return nil
	})

	if openClipErr != nil {
		// 对方正占用剪贴板：未重试过则稍后补读一次。
		if !isRetry && b.retriedSeq != seq {
			b.retriedSeq = seq
			_, _, _ = procSetTimer.Call(hwnd, timerIDRetry, retryDelayMs, 0)
		}
		return
	}

	// 剪贴板非空（或正处于多步写入/延迟渲染过渡期）但暂未读出任何有效文本/图像：允许单次延迟补读。
	if len(imgData) == 0 && len(textData) == 0 && hasAnyFmt && !isRetry && b.retriedSeq != seq {
		if b.anyImageFormatAvailable() || isFormatAvailable(cfUnicodeText) {
			b.retriedSeq = seq
			_, _, _ = procSetTimer.Call(hwnd, timerIDRetry, retryDelayMs, 0)
			return
		}
	}

	b.lastSeenSeq = seq

	if len(imgData) > 0 {
		b.deliver(FmtImage, imgData)
	}
	if len(textData) > 0 {
		b.deliver(FmtText, textData)
	}
}

func (b *windowsBackend) activeFormats() (wantText, wantImg bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, s := range b.subs {
		if s.format == FmtText {
			wantText = true
		} else if s.format == FmtImage {
			wantImg = true
		}
	}
	return
}

func isFormatAvailable(cf uintptr) bool {
	if cf == 0 {
		return false
	}
	r, _, _ := procIsClipboardFormatAvailable.Call(cf)
	return r != 0
}

func (b *windowsBackend) anyImageFormatAvailable() bool {
	return isFormatAvailable(b.cfPNG) ||
		isFormatAvailable(b.cfMime) ||
		isFormatAvailable(cfDIBV5) ||
		isFormatAvailable(cfDIB) ||
		isFormatAvailable(cfBitmap)
}

// copyGlobalMem 在剪贴板已打开的前提下安全读取指定格式的 HGLOBAL 字节副本。
func copyGlobalMem(cf uintptr, maxBytes int) ([]byte, bool) {
	if !isFormatAvailable(cf) {
		return nil, false
	}
	hMem, _, _ := procGetClipboardData.Call(cf)
	if hMem == 0 {
		return nil, false
	}
	sz, _, _ := procGlobalSize.Call(hMem)
	if sz == 0 || sz > uintptr(maxBytes) {
		return nil, false
	}
	ptr, _, _ := procGlobalLock.Call(hMem)
	if ptr == 0 {
		return nil, false
	}
	defer procGlobalUnlock.Call(hMem)

	buf := make([]byte, int(sz))
	procRtlMoveMemory.Call(uintptr(unsafe.Pointer(&buf[0])), ptr, sz)
	return buf, true
}

// writeGlobalMem 分配 GMEM_MOVEABLE 内存块并拷贝数据，成功后所有权移交给 SetClipboardData。
func setGlobalClipboardData(cf uintptr, payload []byte) error {
	if cf == 0 || len(payload) == 0 {
		return errors.New("空剪贴板格式或空负载")
	}
	hMem, _, allocErr := procGlobalAlloc.Call(gmemMoveable, uintptr(len(payload)))
	if hMem == 0 {
		return fmt.Errorf("GlobalAlloc(%d) 失败: %w", len(payload), allocErr)
	}
	ptr, _, lockErr := procGlobalLock.Call(hMem)
	if ptr == 0 {
		procGlobalFree.Call(hMem)
		return fmt.Errorf("GlobalLock 失败: %w", lockErr)
	}
	procRtlMoveMemory.Call(ptr, uintptr(unsafe.Pointer(&payload[0])), uintptr(len(payload)))
	procGlobalUnlock.Call(hMem)

	v, _, setErr := procSetClipboardData.Call(cf, hMem)
	if v == 0 {
		procGlobalFree.Call(hMem)
		return fmt.Errorf("SetClipboardData(%d) 失败: %w", cf, setErr)
	}
	return nil
}

func readUnicodeTextLocked() []byte {
	raw, ok := copyGlobalMem(cfUnicodeText, maxClipboardTextBytes)
	if !ok || len(raw) < 2 {
		return nil
	}
	n := len(raw) / 2
	u16 := make([]uint16, 0, n)
	for i := 0; i+1 < len(raw); i += 2 {
		ch := binary.LittleEndian.Uint16(raw[i : i+2])
		if ch == 0 {
			break
		}
		u16 = append(u16, ch)
	}
	if len(u16) == 0 {
		return nil
	}
	return []byte(string(utf16.Decode(u16)))
}

func setClipboardUnicodeText(text []byte) error {
	u16, err := syscall.UTF16FromString(string(text))
	if err != nil {
		// 含有孤立 NUL 字节时手工编码并剔除中间 NUL，避免整段写入失败。
		clean := bytes.ReplaceAll(text, []byte{0}, nil)
		u16 = utf16.Encode([]rune(string(clean)))
		u16 = append(u16, 0)
	}
	buf := make([]byte, len(u16)*2)
	for i, v := range u16 {
		binary.LittleEndian.PutUint16(buf[i*2:i*2+2], v)
	}
	return setGlobalClipboardData(cfUnicodeText, buf)
}

func (b *windowsBackend) readImageLocked() []byte {
	// 1. 优先读取原生无损 PNG 注册格式（QQNT、浏览器、Snipaste、Win11 截图工具等均会提供），
	//    无需经过 DIB 重编码，完整保留透明通道与原始字节。
	for _, cf := range []uintptr{b.cfPNG, b.cfMime} {
		if raw, ok := copyGlobalMem(cf, maxClipboardImageBytes); ok {
			if pngBytes, valid := extractValidPNG(raw); valid {
				return pngBytes
			}
		}
	}

	// 2. 依次尝试 CF_DIBV5 与 CF_DIB（兼容正/负高度、32/24/16/8 位、GDI 全零 Alpha 与 BI_BITFIELDS）。
	for _, cf := range []uintptr{cfDIBV5, cfDIB} {
		if raw, ok := copyGlobalMem(cf, maxClipboardImageBytes); ok {
			if pngBytes, err := decodeDIBToPNG(raw); err == nil && len(pngBytes) > 0 {
				return pngBytes
			}
		}
	}

	// 3. 兜底：若剪贴板只有 GDI HBITMAP（CF_BITMAP），经 GetDIBits 导出 32 位位图再转 PNG。
	if isFormatAvailable(cfBitmap) {
		if pngBytes, err := readHBitmapToPNG(); err == nil && len(pngBytes) > 0 {
			return pngBytes
		}
	}
	return nil
}

func readHBitmapToPNG() ([]byte, error) {
	hBmp, _, _ := procGetClipboardData.Call(cfBitmap)
	if hBmp == 0 {
		return nil, errors.New("CF_BITMAP 句柄为空")
	}
	var bm gdiBitmap
	got, _, _ := procGetObjectW.Call(hBmp, unsafe.Sizeof(bm), uintptr(unsafe.Pointer(&bm)))
	if got == 0 || bm.bmWidth <= 0 || bm.bmHeight == 0 {
		return nil, errors.New("GetObjectW 读取 HBITMAP 尺寸失败")
	}
	w := int(bm.bmWidth)
	h := int(bm.bmHeight)
	if h < 0 {
		h = -h
	}
	if w > maxDIBDimension || h > maxDIBDimension || int64(w)*int64(h) > 64*1024*1024 {
		return nil, fmt.Errorf("HBITMAP 尺寸超限: %dx%d", w, h)
	}

	hdc, _, _ := procGetDC.Call(0)
	if hdc == 0 {
		return nil, errors.New("GetDC(0) 失败")
	}
	defer procReleaseDC.Call(0, hdc)

	const headerLen = 40
	imageBytes := w * h * 4
	raw := make([]byte, headerLen+imageBytes)
	binary.LittleEndian.PutUint32(raw[0:4], headerLen)
	binary.LittleEndian.PutUint32(raw[4:8], uint32(int32(w)))
	binary.LittleEndian.PutUint32(raw[8:12], uint32(int32(h)))
	binary.LittleEndian.PutUint16(raw[12:14], 1)
	binary.LittleEndian.PutUint16(raw[14:16], 32)
	binary.LittleEndian.PutUint32(raw[16:20], biRGB)
	binary.LittleEndian.PutUint32(raw[20:24], uint32(imageBytes))

	lines, _, _ := procGetDIBits.Call(
		hdc,
		hBmp,
		0,
		uintptr(h),
		uintptr(unsafe.Pointer(&raw[headerLen])),
		uintptr(unsafe.Pointer(&raw[0])),
		0, // DIB_RGB_COLORS
	)
	if lines == 0 {
		return nil, errors.New("GetDIBits 提取像素失败")
	}
	return decodeDIBToPNG(raw)
}

func (b *windowsBackend) setClipboardImage(pngData []byte) error {
	dibV5, err := encodePNGToDIBV5(pngData)
	if err != nil {
		return err
	}
	// 同时挂载原生 "PNG" 与标准 CF_DIBV5：
	// - 支持 "PNG" 的现代应用（QQNT、微信、浏览器、Office 等）直接拿到无损 PNG 与透明通道；
	// - 传统 Win32 应用通过 CF_DIBV5（及系统自动合成的 CF_DIB / CF_BITMAP）无缝粘贴。
	if b.cfPNG != 0 {
		_ = setGlobalClipboardData(b.cfPNG, pngData)
	}
	if b.cfMime != 0 {
		_ = setGlobalClipboardData(b.cfMime, pngData)
	}
	return setGlobalClipboardData(cfDIBV5, dibV5)
}

func (b *windowsBackend) remember(f Format, data []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.last[f] = append([]byte(nil), data...)
}

func (b *windowsBackend) deliver(f Format, data []byte) {
	b.mu.Lock()
	if bytes.Equal(b.last[f], data) {
		b.mu.Unlock()
		return
	}
	b.last[f] = append([]byte(nil), data...)
	targets := make([]chan []byte, 0, len(b.subs))
	ctxs := make([]context.Context, 0, len(b.subs))
	for _, s := range b.subs {
		if s.format == f {
			targets = append(targets, s.ch)
			ctxs = append(ctxs, s.ctx)
		}
	}
	b.mu.Unlock()

	for i, ch := range targets {
		select {
		case ch <- data:
		case <-ctxs[i].Done():
		}
	}
}
