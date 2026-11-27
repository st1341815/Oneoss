//go:build windows

package store

import "log/slog"

// Windows 上没有可靠的"这个盘符是不是网络映射"的判定方式
// （GetDriveType 需要额外的 syscall 且对 SUBST/符号链接不可靠），
// 因此不做检测，全部放行。文档里提示用户不要把数据目录放在网络盘。
func CheckDataDir(dir string, allow bool) error { return nil }

// WarnRoots 在 Windows 上不做任何事。
func WarnRoots(dir string, logger *slog.Logger) {}
