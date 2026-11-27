package admin

import (
	"encoding/base64"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"oneoss/internal/config"
	"oneoss/internal/store"
)

func reqWithBasic(user, pass string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/api/keys", nil)
	if user != "" || pass != "" {
		token := base64.StdEncoding.EncodeToString([]byte(user + ":" + pass))
		r.Header.Set("Authorization", "Basic "+token)
	}
	return r
}

func TestBasicAuth(t *testing.T) {
	const pass = "correct-horse-battery"
	a := basicAuth{user: "admin", pass: pass}

	t.Run("正确凭据", func(t *testing.T) {
		id, ok := a.Identify(reqWithBasic("admin", pass))
		if !ok {
			t.Fatal("应认证通过")
		}
		if !id.Admin || id.Via != "basic" || id.Name != "admin" {
			t.Fatalf("身份错误: %+v", id)
		}
	})

	t.Run("密码错误", func(t *testing.T) {
		if _, ok := a.Identify(reqWithBasic("admin", "wrong")); ok {
			t.Fatal("错误密码不应通过")
		}
	})

	t.Run("用户名错误", func(t *testing.T) {
		if _, ok := a.Identify(reqWithBasic("root", pass)); ok {
			t.Fatal("错误用户名不应通过")
		}
	})

	t.Run("无凭据", func(t *testing.T) {
		if _, ok := a.Identify(reqWithBasic("", "")); ok {
			t.Fatal("无凭据不应通过")
		}
	})

	t.Run("Challenge 带 WWW-Authenticate", func(t *testing.T) {
		w := httptest.NewRecorder()
		a.Challenge(w)
		if got := w.Header().Get("WWW-Authenticate"); !strings.HasPrefix(got, "Basic ") {
			t.Fatalf("缺少 WWW-Authenticate: %q", got)
		}
	})
}

func TestTokenAuth(t *testing.T) {
	const tok = "0123456789abcdef0123456789abcdef"
	a := tokenAuth{token: tok}

	mk := func(h string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/api/keys", nil)
		if h != "" {
			r.Header.Set("Authorization", h)
		}
		return r
	}

	if id, ok := a.Identify(mk("Bearer " + tok)); !ok || id.Via != "bearer" {
		t.Fatalf("正确 token 应通过: %+v ok=%v", id, ok)
	}
	if _, ok := a.Identify(mk("Bearer wrong")); ok {
		t.Fatal("错误 token 不应通过")
	}
	if _, ok := a.Identify(mk("Basic " + tok)); ok {
		t.Fatal("非 Bearer 前缀不应通过")
	}
	if _, ok := a.Identify(mk("")); ok {
		t.Fatal("无 header 不应通过")
	}
}

func TestGatewayAuth(t *testing.T) {
	g := gatewayAuth{}

	r := httptest.NewRequest(http.MethodGet, "/api/keys", nil)
	r.Header.Set("X-Trim-Username", "boss")
	r.Header.Set("X-Trim-Userid", "1000")
	r.Header.Set("X-Trim-Isadmin", "true")
	id, ok := g.Identify(r)
	if !ok || !id.Admin || id.Via != "gateway" || id.Name != "boss" {
		t.Fatalf("网关头身份解析错误: %+v ok=%v", id, ok)
	}

	// 无头 + 非 dev：不通过
	if _, ok := g.Identify(httptest.NewRequest(http.MethodGet, "/api/keys", nil)); ok {
		t.Fatal("无头不应通过")
	}

	// dev 模式 + loopback：通过
	gDev := gatewayAuth{devMode: true}
	r2 := httptest.NewRequest(http.MethodGet, "/api/keys", nil)
	r2.RemoteAddr = "127.0.0.1:54321"
	if id, ok := gDev.Identify(r2); !ok || !id.Admin {
		t.Fatalf("dev loopback 应通过: %+v ok=%v", id, ok)
	}

	// dev 模式 + 非 loopback（模拟 Docker bridge）：不通过
	r3 := httptest.NewRequest(http.MethodGet, "/api/keys", nil)
	r3.RemoteAddr = "172.17.0.1:54321"
	if _, ok := gDev.Identify(r3); ok {
		t.Fatal("非 loopback 不应通过（这正是 Docker bridge 下 OSS_DEV 失效的原因）")
	}
}

func TestNewAuthenticator(t *testing.T) {
	cases := []struct {
		name string
		cfg  AuthConfig
		want bool // true = 应成功
	}{
		{"basic 正常", AuthConfig{Mode: "basic", User: "a", Password: "0123456789ab"}, true},
		{"空模式默认走 form（无 store 报错）", AuthConfig{Mode: "", User: "a", Password: "0123456789ab"}, false},
		{"basic 空密码", AuthConfig{Mode: "basic", User: "a"}, false},
		{"basic 短密码", AuthConfig{Mode: "basic", User: "a", Password: "short"}, false},
		{"basic 空用户名", AuthConfig{Mode: "basic", Password: "0123456789ab"}, false},
		{"token 正常", AuthConfig{Mode: "token", Token: strings.Repeat("x", 32)}, true},
		{"token 太短", AuthConfig{Mode: "token", Token: "short"}, false},
		{"gateway", AuthConfig{Mode: "gateway"}, true},
		{"未知模式", AuthConfig{Mode: "oidc"}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := NewAuthenticator(c.cfg, nil)
			if (err == nil) != c.want {
				t.Fatalf("err=%v want=%v", err, c.want)
			}
		})
	}
}

func TestEndpoint(t *testing.T) {
	newAdmin := func(t *testing.T, deployment string) *Admin {
		t.Helper()
		st, err := store.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		cfg := config.Default()
		cfg.Port = 9100
		if deployment == "fnos" {
			cfg.SocketPath = "/tmp/x.sock"
		}
		return &Admin{Cfg: cfg, Store: st, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	}

	t.Run("docker 用浏览器 Host（修复 172.x 容器地址）", func(t *testing.T) {
		a := newAdmin(t, "docker")
		req := httptest.NewRequest(http.MethodGet, "/api/overview", nil)
		req.Host = "192.168.1.10:9101"
		if got := a.endpoint(req); got != "http://192.168.1.10:9100" {
			t.Fatalf("期望 http://192.168.1.10:9100 实际 %s", got)
		}
	})

	t.Run("docker 主机名", func(t *testing.T) {
		a := newAdmin(t, "docker")
		req := httptest.NewRequest(http.MethodGet, "/api/overview", nil)
		req.Host = "nas.local:9101"
		if got := a.endpoint(req); got != "http://nas.local:9100" {
			t.Fatalf("期望 http://nas.local:9100 实际 %s", got)
		}
	})

	t.Run("docker 回环不当作对外地址", func(t *testing.T) {
		a := newAdmin(t, "docker")
		for _, h := range []string{"127.0.0.1:9101", "localhost:9101"} {
			req := httptest.NewRequest(http.MethodGet, "/api/overview", nil)
			req.Host = h
			got := a.endpoint(req)
			if strings.Contains(got, "127.0.0.1") || strings.Contains(got, "localhost") {
				t.Fatalf("回环 %s 不应作为对外地址，实际 %s", h, got)
			}
		}
	})

	t.Run("显式配置优先", func(t *testing.T) {
		a := newAdmin(t, "docker")
		if err := a.Store.SaveSettings(store.Settings{PublicEndpoint: "https://s3.example.com"}); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodGet, "/api/overview", nil)
		req.Host = "192.168.1.10:9101"
		if got := a.endpoint(req); got != "https://s3.example.com" {
			t.Fatalf("显式配置应优先，实际 %s", got)
		}
	})
}

// OSS_PUBLIC_ENDPOINT 必须真正生效：此前 config 读了但 endpoint()
// 只查数据库设置，导致这个环境变量完全无效。
func TestEndpointEnvOverrides(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.Default()
	cfg.Port = 9100
	cfg.PublicEndpoint = "https://s3.example.com"
	a := &Admin{Cfg: cfg, Store: st, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}

	req := httptest.NewRequest(http.MethodGet, "/api/overview", nil)
	req.Host = "192.168.1.10:9101"
	if got := a.endpoint(req); got != "https://s3.example.com" {
		t.Fatalf("env 应优先于 Host，实际 %s", got)
	}
	if got := a.publicEndpoint(); got != "https://s3.example.com" {
		t.Fatalf("publicEndpoint() 应返回 env 值，实际 %s", got)
	}
}
