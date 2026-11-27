//go:build !windows

package store

import (
	"io"
	"log/slog"
	"testing"
)

func TestFSKindOnLocalFS(t *testing.T) {
	// t.TempDir() 在本地盘上，不应被识别为网络文件系统
	if k := fsKind(t.TempDir()); k != "" {
		t.Fatalf("临时目录被误判为 %s", k)
	}
}

func TestCheckDataDirAllowsLocal(t *testing.T) {
	if err := CheckDataDir(t.TempDir(), false); err != nil {
		t.Fatalf("本地目录不应被拦截: %v", err)
	}
}

func TestCheckDataDirAllowFlagBypasses(t *testing.T) {
	// allow=true 时无论什么文件系统都放行（用户显式承担风险）
	if err := CheckDataDir(t.TempDir(), true); err != nil {
		t.Fatalf("allow=true 应放行: %v", err)
	}
}

func TestCheckDataDirMissingPathIsNotFatal(t *testing.T) {
	// 目录还不存在时 Statfs 失败，应视为"查不出来"而非"网络盘"
	if err := CheckDataDir("/nonexistent-path-for-oneoss-test", false); err != nil {
		t.Fatalf("不存在的路径不应阻断: %v", err)
	}
}

func TestWarnRootsNilLogger(t *testing.T) {
	// 不能因为 logger 为 nil 而 panic
	WarnRoots(t.TempDir(), nil)
	WarnRoots(t.TempDir(), slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func TestFSKindFromMagic(t *testing.T) {
	cases := map[uint32]string{
		0x6969:     "NFS",
		0xFF534D42: "SMB/CIFS",
		0xFE534D42: "SMB/CIFS",
		0xEF53:     "", // ext4
		0x794C7630: "", // overlayfs（Docker 存储驱动）
		0x01021994: "", // tmpfs
	}
	for magic, want := range cases {
		if got := fsKindFromMagic(magic); got != want {
			t.Fatalf("magic 0x%X 期望 %q 实际 %q", magic, want, got)
		}
	}
}
