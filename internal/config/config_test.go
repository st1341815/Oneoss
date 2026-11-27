package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDefault(t *testing.T) {
	c := Default()
	if c.GatewayPrefix != "/" {
		t.Fatalf("Docker 默认前缀应为 /，实际 %q", c.GatewayPrefix)
	}
	if c.AdminAuthMode != "form" || c.AdminUser != "admin" {
		t.Fatalf("管理端默认值不对: %+v", c)
	}
	if c.RootsDir != "/buckets" {
		t.Fatalf("RootsDir 默认应为 /buckets，实际 %q", c.RootsDir)
	}
	if c.DeleteMode != "delete" {
		t.Fatalf("DeleteMode 默认应为 delete，实际 %q", c.DeleteMode)
	}
}

func TestLoadFileAndEnv(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "oss.json")
	body := `{
		"port": 9200,
		"gateway_prefix": "/app/oneoss",
		"data_dir": "/tmp/oss-data",
		"admin_addr": "0.0.0.0:9201",
		"admin_password": "0123456789ab"
	}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.Port != 9200 || c.DataDir != "/tmp/oss-data" {
		t.Fatalf("文件值未生效: %+v", c)
	}
	if c.GatewayPrefix != "/app/oneoss" {
		t.Fatalf("前缀归一化失败: %q", c.GatewayPrefix)
	}

	// env 覆盖文件
	t.Setenv("OSS_PORT", "9300")
	t.Setenv("OSS_ADMIN_PASSWORD", "abcdefghijkl")
	c2, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if c2.Port != 9300 {
		t.Fatalf("env 未覆盖文件: port=%d", c2.Port)
	}
	if c2.AdminPassword != "abcdefghijkl" {
		t.Fatalf("env 未覆盖密码: %q", c2.AdminPassword)
	}
}

func TestGatewayPrefixNormalize(t *testing.T) {
	cases := map[string]string{
		"":             "/",
		"/":            "/",
		"app/oneoss":   "/app/oneoss",
		"/app/oneoss":  "/app/oneoss",
		"/app/oneoss/": "/app/oneoss",
		"///app/x///":  "/app/x",
	}
	for in, want := range cases {
		t.Run(in, func(t *testing.T) {
			t.Setenv("OSS_GATEWAY_PREFIX", in)
			c, err := Load("")
			if err != nil {
				t.Fatal(err)
			}
			if c.GatewayPrefix != want {
				t.Fatalf("输入 %q 期望 %q 实际 %q", in, want, c.GatewayPrefix)
			}
		})
	}
}

func TestValidate(t *testing.T) {
	// Validate 的密码校验只针对 basic 模式；form 模式的密码存在数据库里。
	base := func() Config {
		c := Default()
		c.AdminAddr = "0.0.0.0:9101"
		c.AdminAuthMode = "basic"
		c.AdminPassword = "0123456789ab"
		return c
	}

	t.Run("合法配置", func(t *testing.T) {
		if err := base().Validate(); err != nil {
			t.Fatalf("不应报错: %v", err)
		}
	})

	t.Run("不监听管理端时跳过校验", func(t *testing.T) {
		c := Default()
		c.AdminAddr = ""
		c.AdminPassword = ""
		if err := c.Validate(); err != nil {
			t.Fatalf("AdminAddr 为空不应校验凭据: %v", err)
		}
	})

	t.Run("空密码", func(t *testing.T) {
		c := base()
		c.AdminPassword = ""
		if err := c.Validate(); err == nil {
			t.Fatal("空密码应报错")
		}
	})

	t.Run("短密码", func(t *testing.T) {
		c := base()
		c.AdminPassword = "short"
		if err := c.Validate(); err == nil {
			t.Fatal("短密码应报错")
		}
	})

	t.Run("token 太短", func(t *testing.T) {
		c := base()
		c.AdminAuthMode = "token"
		c.AdminToken = "short"
		if err := c.Validate(); err == nil {
			t.Fatal("短 token 应报错")
		}
	})

	t.Run("未知认证模式", func(t *testing.T) {
		c := base()
		c.AdminAuthMode = "oidc"
		if err := c.Validate(); err == nil {
			t.Fatal("未知模式应报错")
		}
	})

	t.Run("负数上传上限", func(t *testing.T) {
		c := base()
		c.MaxUploadSize = -1
		if err := c.Validate(); err == nil {
			t.Fatal("负数应报错")
		}
	})
}

func TestEffectiveRootAllow(t *testing.T) {
	c := Default()
	if got := c.EffectiveRootAllow(); len(got) != 1 || got[0] != "/buckets" {
		t.Fatalf("应回落到 RootsDir: %v", got)
	}

	c.RootAllow = []string{"/mnt/a", "/mnt/b"}
	if got := c.EffectiveRootAllow(); len(got) != 2 {
		t.Fatalf("显式白名单未生效: %v", got)
	}

	c.RootsDir = ""
	c.RootAllow = nil
	if got := c.EffectiveRootAllow(); got != nil {
		t.Fatalf("两者都空应返回 nil: %v", got)
	}
}

func TestSplitList(t *testing.T) {
	got := splitList(" /a , /b ;/a;; ")
	if len(got) != 2 || got[0] != "/a" || got[1] != "/b" {
		t.Fatalf("切分/去重失败: %v", got)
	}
}
