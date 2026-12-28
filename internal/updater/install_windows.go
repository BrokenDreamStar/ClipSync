//go:build windows

package updater

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
)

// Windows 产物是 ZIP 压缩包（内含无版本号的 ClipSync.exe）：
// 下载并校验 ZIP 后直接将 ClipSync.exe 解压到运行目录的 `<目标>.new`，
// 再走同目录换名替换（旧 .exe → .exe.old、.new → 原 .exe）。
// Windows 不能覆盖运行中的 exe，但可以同目录改名。

// platformSupported：便携 EXE 任何位置都可替换。
func platformSupported() error {
	if _, err := executablePath(); err != nil {
		return errUnsupportedInstall
	}
	return nil
}

// platformInstall 把暂存 ZIP 里的 ClipSync.exe 直接解压到目标同目录并换名就位，
// 返回以原路径重启的命令。
func platformInstall(tmpPath string, asset *Asset, m *Manifest) (relaunchSpec, error) {
	// ZIP 用完即清（失败路径同样清理，不在 updates 目录留下暂存包）。
	defer removeQuietly(tmpPath)

	target, err := executablePath()
	if err != nil {
		return relaunchSpec{}, err
	}
	staged := target + ".new"
	if err := extractWindowsExe(tmpPath, staged); err != nil {
		return relaunchSpec{}, fmt.Errorf("无法在程序目录写入新版本（%s）：%v。请检查运行用户对该目录的写权限与剩余空间", target, err)
	}
	if err := swapInPlace(staged, target); err != nil {
		return relaunchSpec{}, err
	}
	return relaunchSpec{cmd: target, args: os.Args[1:]}, nil
}

// verifyAssetHeader 核对暂存 ZIP 及内部 ClipSync.exe 的 MZ 魔数，
// 挡住 HTML 错误页 / 错误平台的包 / 打包异常的压缩包。
func verifyAssetHeader(path string) error {
	return verifyWindowsZip(path)
}

// platformCleanup 清理上次更新留下的 .exe.old 回滚点与意外中断残留的 .exe.new 暂存文件。
func platformCleanup() {
	target, err := executablePath()
	if err != nil {
		return
	}
	// 旧进程可能还没退干净，删不掉就留着下次启动再清。
	removeQuietly(target + ".old")
	removeQuietly(target + ".new")
}

// CREATE_NO_WINDOW：powershell 子进程不闪控制台窗口。
const createNoWindow = 0x08000000

// spawnRelaunch 挂起一个 detached 的 PowerShell helper：
// 等本进程退出（引擎停完端口已释放）后再 Start-Process 新版本。
func spawnRelaunch(spec relaunchSpec) error {
	pid := os.Getpid()
	script := fmt.Sprintf(
		`while (Get-Process -Id %d -ErrorAction SilentlyContinue) { Start-Sleep -Milliseconds 300 }`,
		pid)
	if len(spec.args) > 0 {
		script += fmt.Sprintf(`; Start-Process -FilePath '%s' -ArgumentList %s`,
			psQuote(spec.cmd), psArgList(spec.args))
	} else {
		script += fmt.Sprintf(`; Start-Process -FilePath '%s'`, psQuote(spec.cmd))
	}
	cmd := exec.Command("powershell", "-NoProfile", "-Command", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNoWindow}
	if err := cmd.Start(); err != nil {
		return err
	}
	// 不 Wait：helper 的生命周期长于本进程。
	_ = cmd.Process.Release()
	return nil
}

// psQuote 把值包成 PowerShell 单引号串（内部 ' 双写转义）。
func psQuote(s string) string {
	return strings.ReplaceAll(s, "'", "''")
}

// psArgList 把参数拼成 -ArgumentList 的值：'a','b'。
func psArgList(args []string) string {
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = "'" + psQuote(a) + "'"
	}
	return strings.Join(quoted, ",")
}
