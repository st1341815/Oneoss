//go:build !windows

package store

import (
	"fmt"
	"log/slog"

	"golang.org/x/sys/unix"
)

// 文件系统 magic。SMB 与 CIFS 同值，不重复定义。
const (
	magicNFS  = 0x6969     // NFS_SUPER_MAGIC
	magicSMB  = 0xFF534D42 // CIFS / SMB1
	magicSMB2 = 0xFE534D42 // SMB2
)

// fsKindFromMagic 把 statfs 的 f_type 映射成人类可读的名字。
// 抽成纯函数是为了可单测——真实挂载 NFS 才能覆盖到 fsKind 的完整路径。
func fsKindFromMagic(magic uint32) string {
	switch magic {
	case magicNFS:
		return "NFS"
	case magicSMB, magicSMB2:
		return "SMB/CIFS"
	}
	return ""
}

// fsKind 返回目录所在文件系统的类型名；非网络文件系统返回空串。
func fsKind(dir string) string {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return ""
	}
	// 显式转 uint32：Statfs_t.Type 在部分平台是有符号的，
	// 直接比较高位 magic（0xFF534D42）会因符号扩展而永远不相等。
	return fsKindFromMagic(uint32(st.Type))
}

// CheckDataDir 在 store.Open 之前调用。
//
// bbolt 依赖 flock，而 NFS/SMB 上的 flock 语义不可靠（部分实现退化成
// 本地锁），并发写会静默损坏 meta.db。这类损坏不会当场报错，等到发现时
// 数据已经不可读了，所以宁可拒绝启动。
func CheckDataDir(dir string, allow bool) error {
	if allow {
		return nil
	}
	if k := fsKind(dir); k != "" {
		return fmt.Errorf(
			"数据目录 %s 位于 %s 上：bbolt 的 flock 在此类文件系统上不可靠，"+
				"并发写会损坏 meta.db。请把数据卷放在本地磁盘；"+
				"确需如此请设置 OSS_ALLOW_NETWORK_FS=1", dir, k)
	}
	return nil
}

// WarnRoots 只警告不阻断。
//
// 目录桶挂网络盘是合理用法（用户就是要 SMB 里能看见文件），
// 性能与一致性由底层协议保证，不应该替用户做决定。
func WarnRoots(dir string, logger *slog.Logger) {
	if logger == nil {
		return
	}
	if k := fsKind(dir); k != "" {
		logger.Warn("目录桶根位于网络文件系统上，性能与一致性由底层协议保证",
			"dir", dir, "fs", k)
	}
}
