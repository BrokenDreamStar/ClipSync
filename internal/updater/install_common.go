package updater

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// renameFile 默认走 os.Rename；抽成包内变量便于单测模拟跨盘符 / 跨文件系统
// 换名失败（Windows ERROR_NOT_SAME_DEVICE / Linux EXDEV）与回滚路径。
var renameFile = os.Rename

// relaunchSpec 是新版本的启动命令，由各平台 platformInstall 返回，
// spawnRelaunch 在旧进程退出后执行它。
type relaunchSpec struct {
	cmd  string
	args []string
}

// platformInstall 是各平台（install_<goos>.go）的安装入口约定：
// 把已下载并校验过的产物装到运行位置，返回重启命令。
// tmpPath 指向暂存文件；安装成功后暂存路径不再存在（已换名 / 已清理）。
//
// 头部魔数校验（verifyAssetHeader）与残留清理（platformCleanup）
// 也在各平台文件里实现 —— 都强依赖平台产物格式。
//
// 新增平台函数时必须同步补齐其他平台的实现（见 AGENTS.md「已知坑」）。

// swapInPlace 用下载好的文件替换目标文件（单文件产物：Windows EXE / Linux AppImage）。
//
// 顺序：
//  1. 先把 tmpPath 就位到目标同目录的 `<目标>.new`（同盘直接 Rename 零拷贝；
//     跨盘符/跨挂载点时退化为流式拷贝 + Sync 落盘）。这一步发生在动原程序之前，
//     即使目标目录无写权限或磁盘空间不足，也不会破坏当前可执行文件。
//  2. 同目录内换名：旧文件 → `<目标>.old`，`<目标>.new` → 目标。第二条改名
//     失败时回滚，保证不会出现「旧文件没了、新文件也没就位」的空窗。
//
// 目标正在运行不影响改名（POSIX 与 Windows 都允许，Windows 不能覆盖
// 运行中的 exe 但可以改名）。.old 保留到新版本启动成功后由 platformCleanup 清理
// —— 新版本起不来时它就是回滚点。
func swapInPlace(tmpPath, targetPath string) error {
	mode := os.FileMode(0o755)
	if fi, err := os.Stat(targetPath); err == nil {
		mode = fi.Mode().Perm()
	}

	staged := targetPath + ".new"
	copied, err := stageToSameDir(tmpPath, staged, mode)
	if err != nil {
		return fmt.Errorf("无法在程序目录写入新版本（%s）：%v。请检查运行用户对该目录的写权限与剩余空间", targetPath, err)
	}
	swapped := false
	defer func() {
		if !swapped {
			removeQuietly(staged)
		}
	}()

	// Windows 没有 POSIX 可执行位（文件权限恒为 0666/0444），不需要 chmod；
	// Unix 上还原原可执行文件的权限位（含 +x，不受 umask 影响）。
	if runtime.GOOS != "windows" {
		if err := os.Chmod(staged, mode); err != nil {
			if fi, statErr := os.Stat(staged); statErr != nil || fi.Mode().Perm()&0o100 == 0 {
				return fmt.Errorf("无法设置安装包可执行位：%w", err)
			}
		}
	}

	backup := targetPath + ".old"
	removeQuietly(backup)
	if err := renameSameDir(targetPath, backup); err != nil {
		return fmt.Errorf("无法替换程序文件（%s）：%v。请检查运行用户对该目录的写权限", targetPath, err)
	}
	if err := renameSameDir(staged, targetPath); err != nil {
		// 回滚，避免目录里既没有原程序也没有新程序
		_ = renameSameDir(backup, targetPath)
		return fmt.Errorf("写入新版本失败：%v", err)
	}
	swapped = true
	if copied {
		// 跨盘拷贝路径下原暂存文件仍在 updates 目录，成功后顺手清掉。
		removeQuietly(tmpPath)
	}
	return nil
}

// stageToSameDir 把暂存文件就位到目标同目录的 dst（通常是 `<目标>.new`）。
// 同盘/同文件系统时直接 Rename（零拷贝）；跨盘符（Windows C: → D: 报
// ERROR_NOT_SAME_DEVICE）、跨挂载点（Linux EXDEV）或源文件被杀软只读扫描占用
// 导致 Rename 失败时，自动退化为流式拷贝落盘。
func stageToSameDir(src, dst string, mode os.FileMode) (copied bool, err error) {
	if filepath.Clean(src) == filepath.Clean(dst) {
		return false, nil
	}
	removeQuietly(dst)
	if err := renameFile(src, dst); err == nil {
		return false, nil
	}
	if err := copyFile(src, dst, mode); err != nil {
		return false, err
	}
	return true, nil
}

// copyFile 把 src 流式拷贝到新文件 dst，先 Sync 落盘再 Close；
// 任一步失败都先关闭句柄再删掉半成品 dst（Windows 不能删除仍打开的文件）。
func copyFile(src, dst string, mode os.FileMode) (retErr error) {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	// 确保新建文件带写权限（Windows 若传入无写位的 mode 会标成只读，
	// 影响后续换名/清理）；Unix 的精确权限由调用方随后 Chmod 补齐。
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode|0o200)
	if err != nil {
		return err
	}
	defer func() {
		if retErr != nil {
			_ = out.Close()
			removeQuietly(dst)
		}
	}()

	if _, err := io.Copy(out, in); err != nil {
		return err
	}
	if err := out.Sync(); err != nil {
		return err
	}
	return out.Close()
}

// renameSameDir 在同目录内换名。Windows 上刚写完的 EXE 可能被杀软
// （如 Windows Defender）短暂占用扫描，遇到失败做几次短退避重试。
func renameSameDir(oldpath, newpath string) error {
	err := renameFile(oldpath, newpath)
	if err == nil || runtime.GOOS != "windows" {
		return err
	}
	for _, delay := range []time.Duration{
		100 * time.Millisecond,
		200 * time.Millisecond,
		300 * time.Millisecond,
		500 * time.Millisecond,
	} {
		time.Sleep(delay)
		if err = renameFile(oldpath, newpath); err == nil {
			return nil
		}
	}
	return err
}

// executablePath 返回当前可执行文件的绝对路径。
func executablePath() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	if abs, err := filepath.Abs(exe); err == nil {
		exe = abs
	}
	return exe, nil
}

// errUnsupportedInstall 是平台安装器不可用时的统一口径。
var errUnsupportedInstall = errors.New("当前运行方式不支持自更新，请到发布页手动下载")

const (
	// windowsExeEntryName 是 Windows 发布 ZIP 内唯一预期的可执行文件名
	//（无版本号，与 macOS DMG 内的 ClipSync.app 对齐）。
	windowsExeEntryName = "ClipSync.exe"

	// maxExtractedExeBytes 是解压单个 Windows EXE 的安全上限，防损坏/恶意 ZIP 耗尽磁盘。
	maxExtractedExeBytes = 512 << 20
)

// findWindowsZipExe 在发布 ZIP 根目录查找 ClipSync.exe（精确匹配普通文件，
// 不做模糊匹配，防目录项或路径穿越条目）。
func findWindowsZipExe(r *zip.ReadCloser) (*zip.File, error) {
	for _, f := range r.File {
		if f.Name == windowsExeEntryName && !f.FileInfo().IsDir() {
			return f, nil
		}
	}
	return nil, fmt.Errorf("安装包中缺少 %s，无法安装", windowsExeEntryName)
}

// verifyWindowsZip 核对下载的 Windows 压缩包结构与内部 ClipSync.exe 的 MZ 魔数，
// 挡住 HTML 错误页、错误平台的包或打包异常的压缩包。
func verifyWindowsZip(zipPath string) error {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return fmt.Errorf("下载的文件不是有效的 Windows 压缩包（可能被代理或镜像替换），已放弃安装")
	}
	defer zr.Close()

	entry, err := findWindowsZipExe(zr)
	if err != nil {
		return err
	}
	rc, err := entry.Open()
	if err != nil {
		return fmt.Errorf("读取安装包内的 %s 失败：%w", windowsExeEntryName, err)
	}
	defer rc.Close()

	var head [2]byte
	if _, err := io.ReadFull(rc, head[:]); err != nil {
		return fmt.Errorf("读取安装包头失败：%w", err)
	}
	if !bytes.Equal(head[:], []byte("MZ")) {
		return fmt.Errorf("压缩包内的 %s 不是 Windows 可执行格式，已放弃安装", windowsExeEntryName)
	}
	return nil
}

// extractWindowsExe 从 Windows 发布 ZIP 直接解压 ClipSync.exe 到 dstPath
//（通常是 `<目标>.new`，直接落盘在程序同目录，避免跨盘二次拷贝），
// 先 Sync 落盘再 Close；任一步失败都先关闭句柄再清理半成品。
func extractWindowsExe(zipPath, dstPath string) (retErr error) {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return fmt.Errorf("打开更新压缩包失败：%w", err)
	}
	defer zr.Close()

	entry, err := findWindowsZipExe(zr)
	if err != nil {
		return err
	}
	rc, err := entry.Open()
	if err != nil {
		return fmt.Errorf("读取安装包内的 %s 失败：%w", windowsExeEntryName, err)
	}
	defer rc.Close()

	removeQuietly(dstPath)
	out, err := os.OpenFile(dstPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	defer func() {
		if retErr != nil {
			_ = out.Close()
			removeQuietly(dstPath)
		}
	}()

	n, err := io.Copy(out, io.LimitReader(rc, maxExtractedExeBytes+1))
	if err != nil {
		return err
	}
	if n > maxExtractedExeBytes {
		return fmt.Errorf("安装包解压体积异常（超过 %d MB），已放弃安装", maxExtractedExeBytes>>20)
	}
	if err := out.Sync(); err != nil {
		return err
	}
	return out.Close()
}

// resolveLinuxTarget 解析 Linux 下应被替换的程序路径：
// 运行在 AppImage 中时优先取 $APPIMAGE（os.Executable 指向只读 FUSE 挂载内的
// /tmp/.mount_.../usr/bin/ClipSync，无法直接替换），否则回退到 exeFn（executablePath）。
func resolveLinuxTarget(appimageEnv string, exeFn func() (string, error)) (string, error) {
	if p := strings.TrimSpace(appimageEnv); p != "" {
		if resolved, err := filepath.EvalSymlinks(p); err == nil {
			p = resolved
		}
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		return p, nil
	}
	return exeFn()
}
