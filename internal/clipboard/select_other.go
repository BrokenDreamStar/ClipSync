//go:build !linux && !windows

package clipboard

// macOS 等非 Linux / Windows 平台使用 golang.design/x/clipboard。
func selectBackend() (backend, error) {
	return newGoDesignBackend()
}
