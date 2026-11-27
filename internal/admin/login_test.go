package admin

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"oneoss/internal/config"
	"oneoss/internal/store"
)

// newFormAdmin 构造一个 form 模式的管理端，密码已初始化为 "initial-pass-1234"。
func newFormAdmin(t *testing.T) (*Admin, *store.Store) {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	if created, err := InitPassword(st, "initial-pass-1234"); err != nil || !created {
		t.Fatalf("初始化密码失败: created=%v err=%v", created, err)
	}

	cfg := config.Default()
	cfg.AdminAuthMode = "form"
	cfg.AdminAddr = "0.0.0.0:9101"
	cfg.AdminUser = "admin"

	auth, err := NewAuthenticator(AuthConfig{Mode: "form", User: cfg.AdminUser}, st)
	if err != nil {
		t.Fatal(err)
	}
	a := New(st, cfg, time.Now(), NewActivity(10), auth, slog.New(slog.NewTextHandler(io.Discard, nil)))
	return a, st
}

func doJSON(t *testing.T, a *Admin, method, path string, body any, cookies []*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = strings.NewReader(string(b))
	}
	req := httptest.NewRequest(method, path, rdr)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.RemoteAddr = "192.168.1.50:12345"
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	a.ServeHTTP(rec, req)
	return rec
}

func TestFormLoginFlow(t *testing.T) {
	a, _ := newFormAdmin(t)

	// 1) 未登录访问业务接口 → 401，且不带 WWW-Authenticate（否则浏览器会弹原生窗）
	rec := doJSON(t, a, http.MethodGet, "/api/keys", nil, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("未登录应 401，实际 %d", rec.Code)
	}
	if rec.Header().Get("WWW-Authenticate") != "" {
		t.Fatal("form 模式不应设置 WWW-Authenticate")
	}

	// 2) 密码错误 → 401
	rec = doJSON(t, a, http.MethodPost, "/api/login",
		map[string]string{"username": "admin", "password": "wrong"}, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("错误密码应 401，实际 %d", rec.Code)
	}

	// 3) 用户名错误 → 401
	rec = doJSON(t, a, http.MethodPost, "/api/login",
		map[string]string{"username": "root", "password": "initial-pass-1234"}, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("错误用户名应 401，实际 %d", rec.Code)
	}

	// 4) 正确凭据 → 200 + 会话 Cookie
	rec = doJSON(t, a, http.MethodPost, "/api/login",
		map[string]string{"username": "admin", "password": "initial-pass-1234"}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("正确密码应 200，实际 %d %s", rec.Code, rec.Body.String())
	}
	cookies := rec.Result().Cookies()
	var sess *http.Cookie
	for _, c := range cookies {
		if c.Name == sessionCookieName {
			sess = c
		}
	}
	if sess == nil {
		t.Fatal("登录后未下发会话 Cookie")
	}
	if !sess.HttpOnly {
		t.Fatal("会话 Cookie 必须是 HttpOnly")
	}

	// 5) 带 Cookie 访问业务接口 → 200
	rec = doJSON(t, a, http.MethodGet, "/api/keys", nil, cookies)
	if rec.Code != http.StatusOK {
		t.Fatalf("已登录应 200，实际 %d", rec.Code)
	}

	// 6) session 端点反映已认证
	rec = doJSON(t, a, http.MethodGet, "/api/session", nil, cookies)
	var body map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body["authed"] != true || body["authMode"] != "form" {
		t.Fatalf("session 字段不对: %v", body)
	}

	// 7) 登出后会话失效
	rec = doJSON(t, a, http.MethodPost, "/api/logout", nil, cookies)
	if rec.Code != http.StatusOK {
		t.Fatalf("登出应 200，实际 %d", rec.Code)
	}
	rec = doJSON(t, a, http.MethodGet, "/api/keys", nil, cookies)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("登出后应 401，实际 %d", rec.Code)
	}
}

func TestChangePassword(t *testing.T) {
	a, _ := newFormAdmin(t)

	login := func(pass string) (*httptest.ResponseRecorder, []*http.Cookie) {
		rec := doJSON(t, a, http.MethodPost, "/api/login",
			map[string]string{"username": "admin", "password": pass}, nil)
		return rec, rec.Result().Cookies()
	}

	_, cookies := login("initial-pass-1234")

	// 1) 旧密码错误 → 401
	rec := doJSON(t, a, http.MethodPost, "/api/password",
		map[string]string{"oldPassword": "wrong", "newPassword": "brand-new-pass-99"}, cookies)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("旧密码错误应 401，实际 %d", rec.Code)
	}

	// 2) 新密码太短 → 400
	rec = doJSON(t, a, http.MethodPost, "/api/password",
		map[string]string{"oldPassword": "initial-pass-1234", "newPassword": "short"}, cookies)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("短密码应 400，实际 %d", rec.Code)
	}

	// 3) 正常修改 → 200
	rec = doJSON(t, a, http.MethodPost, "/api/password",
		map[string]string{"oldPassword": "initial-pass-1234", "newPassword": "brand-new-pass-99"}, cookies)
	if rec.Code != http.StatusOK {
		t.Fatalf("改密码应 200，实际 %d %s", rec.Code, rec.Body.String())
	}

	// 4) 改完旧会话必须失效
	rec = doJSON(t, a, http.MethodGet, "/api/keys", nil, cookies)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("改密码后旧会话应失效，实际 %d", rec.Code)
	}

	// 5) 旧密码不能再登录
	rec, _ = login("initial-pass-1234")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("旧密码应失效，实际 %d", rec.Code)
	}

	// 6) 新密码可以登录
	rec, newCookies := login("brand-new-pass-99")
	if rec.Code != http.StatusOK {
		t.Fatalf("新密码应可登录，实际 %d", rec.Code)
	}
	if rec = doJSON(t, a, http.MethodGet, "/api/keys", nil, newCookies); rec.Code != http.StatusOK {
		t.Fatalf("新会话应可用，实际 %d", rec.Code)
	}
}

// 连续失败达到阈值后应锁定，避免在线爆破。
func TestLoginLockout(t *testing.T) {
	a, _ := newFormAdmin(t)

	for i := 0; i < loginMaxFails; i++ {
		rec := doJSON(t, a, http.MethodPost, "/api/login",
			map[string]string{"username": "admin", "password": "wrong"}, nil)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("第 %d 次失败应 401，实际 %d", i+1, rec.Code)
		}
	}

	// 达到阈值后即使密码正确也应被拒
	rec := doJSON(t, a, http.MethodPost, "/api/login",
		map[string]string{"username": "admin", "password": "initial-pass-1234"}, nil)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("锁定后应 429，实际 %d %s", rec.Code, rec.Body.String())
	}
}

// form 模式下静态资源必须允许未认证访问，否则浏览器拿到 401 JSON，
// 前端根本没机会渲染登录页。敏感数据都在 /api/ 下。
func TestFormModeServesStaticWithoutAuth(t *testing.T) {
	a, _ := newFormAdmin(t)

	for _, path := range []string{"/", "/assets/app.js", "/assets/app.css"} {
		rec := doJSON(t, a, http.MethodGet, path, nil, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s 未认证应 200，实际 %d", path, rec.Code)
		}
	}

	// API 仍然必须认证
	if rec := doJSON(t, a, http.MethodGet, "/api/keys", nil, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("/api/keys 未认证应 401，实际 %d", rec.Code)
	}
}

// basic 模式保持原行为：静态资源也要求认证，靠浏览器弹窗。
func TestBasicModeRequiresAuthForStatic(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cfg := config.Default()
	cfg.AdminAuthMode = "basic"
	cfg.AdminAddr = "0.0.0.0:9101"
	cfg.AdminUser = "admin"
	cfg.AdminPassword = "0123456789ab"
	auth, err := NewAuthenticator(AuthConfig{Mode: "basic", User: "admin", Password: "0123456789ab"}, st)
	if err != nil {
		t.Fatal(err)
	}
	a := New(st, cfg, time.Now(), NewActivity(10), auth, slog.New(slog.NewTextHandler(io.Discard, nil)))

	rec := doJSON(t, a, http.MethodGet, "/", nil, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("basic 模式静态资源应 401，实际 %d", rec.Code)
	}
	if rec.Header().Get("WWW-Authenticate") == "" {
		t.Fatal("basic 模式应设置 WWW-Authenticate")
	}
}
