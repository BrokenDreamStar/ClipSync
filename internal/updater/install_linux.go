//go:build linux

package updater

import (
	"bytes"
	"fmt"
	"os"
)

// Linux 产物是单文件 AppImage（或裸二进制）：与 Windows 同款换名替换。
// 运行中的 AppImage 持有的是旧 inode 的 squashfs 挂载，替换磁盘文件互不影响；
// 新版本以同一路径启动，XDG autostart 里记录的 $APPIMAGE 路径继续有效。

// linuxInstallTarget 返回 Linux 下待替换的可执行文件路径：
// AppImage 环境优先取 $APPIMAGE（与 autostart_linux.go 一致），裸二进制回退到自身路径。
func linuxInstallTarget() (string, error) {
	return resolveLinuxTarget(os.Getenv("APPIMAGE"), executablePath)
}

// platformSupported 报告当前运行方式能否自更新。
func platformSupported() error {
	if _, err := linuxInstallTarget(); err != nil {
		return errUnsupportedInstall
	}
	return nil
}

// platformInstall 把暂存的 AppImage 换名就位，返回以原路径重启的命令。
func platformInstall(tmpPath string, asset *Asset, m *Manifest) (relaunchSpec, error) {
	target, err := linuxInstallTarget()
	if err != nil {
		return relaunchSpec{}, err
	}
	if err := swapInPlace(tmpPath, target); err != nil {
		return relaunchSpec{}, err
	}
	return relaunchSpec{cmd: target, args: os.Args[1:]}, nil
}

// verifyAssetHeader 核对暂存文件的 ELF 魔数。
// sha256 已经校验过内容，这里再挡一道「下载到的是错误平台的文件」。
func verifyAssetHeader(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	var head [4]byte
	if _, err := f.Read(head[:]); err != nil {
		return fmt.Errorf("读取安装包头失败：%w", err)
	}
	if !bytes.Equal(head[:], []byte("\x7fELF")) {
		return fmt.Errorf("下载的文件不是 Linux 可执行格式（可能被代理或镜像替换），已放弃安装")
	}
	return nil
}

// platformCleanup 清理上次更新留下的 .old 回滚点与意外中断残留的 .new 暂存文件。
func platformCleanup() {
	target, err := linuxInstallTarget()
	if err != nil {
		return
	}
	// 删不掉就算了（旧进程可能还没退干净），下次启动再清。
	removeQuietly(target + ".old")
	removeQuietly(target + ".new")
}
