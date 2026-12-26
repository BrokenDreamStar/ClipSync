//go:build windows

package clipboard

// Windows 使用自研纯 Go（Win32 syscall）后端：
// 事件驱动监听（AddClipboardFormatListener）+ 原生 PNG 直传 + 全格式 DIB 解码。
func selectBackend() (backend, error) {
	return newWindowsBackend()
}
