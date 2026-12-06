package admin

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"fmt"

	"oneoss/internal/config"
	"oneoss/internal/store"
)

func newPolicyAdmin(t *testing.T, ttl, idle, remember time.Duration, proxies []string) *Admin {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, err := InitPassword(st, "initial-pass-1234"); err != nil {
		t.Fatalf("初始化密码失败: %v", err)
	}
	cfg := config.Default()
	cfg.AdminAuthMode = "form"
	cfg.AdminAddr = "0.0.0.0:9101"
	cfg.AdminUser = "admin"
	cfg.ReauthMinutes = 15
	auth, err := NewAuthenticator(AuthConfig{
		Mode:           "form",
		User:           "admin",
		SessionTTL:     ttl,
		SessionIdle:    idle,
		RememberTTL:    remember,
		TrustedProxies: proxies,
	}, st)
	if err != nil {
		t.Fatal(err)
	}
	return New(st, cfg, time.Now(), NewActivity(10), auth,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func loginReq(a *Admin, remember bool, remote, xff string) *httptest.ResponseRecorder {
	return loginReqPass(a, "initial-pass-1234", remember, remote, xff)
}

func loginReqPass(a *Admin, password string, remember bool, remote, xff string) *httptest.ResponseRecorder {
	body, _ := json.Marshal(map[string]any{
		"username": "admin", "password": password, "remember": remember,
	})
	req := httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = remote
	if xff != "" {
		req.Header.Set("X-Forwarded-For", xff)
	}
	rec := httptest.NewRecorder()
	a.ServeHTTP(rec, req)
	return rec
}

func sessionCookie(rec *httptest.ResponseRecorder) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookieName {
			return c
		}
	}
	return nil
}

func TestInitPasswordRejectsShort(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, err := InitPassword(st, "short"); !errors.Is(err, ErrPasswordTooWeak) {
		t.Fatalf("短密码应被拒绝，实际 err=%v", err)
	}
	if ok, err := InitPassword(st, "12345678"); err != nil || !ok {
		t.Fatalf("8 位密码应可初始化: ok=%v err=%v", ok, err)
	}
}

func TestRememberMeCookiePolicy(t *testing.T) {
	a := newPolicyAdmin(t, time.Hour, time.Minute, 48*time.Hour, nil)

	rec := loginReq(a, false, "192.168.1.50:1000", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("登录应成功: %d %s", rec.Code, rec.Body.String())
	}
	sess := sessionCookie(rec)
	if sess == nil {
		t.Fatal("未下发会话 Cookie")
	}
	if !sess.Expires.IsZero() {
		t.Fatalf("未勾选记住我时应是会话 Cookie，实际 Expires=%v", sess.Expires)
	}

	rec = loginReq(a, true, "192.168.1.50:1000", "")
	sess = sessionCookie(rec)
	if sess == nil || sess.Expires.IsZero() {
		t.Fatal("勾选记住我后应下发持久 Cookie")
	}
	if d := time.Until(sess.Expires); d < 47*time.Hour || d > 49*time.Hour {
		t.Fatalf("记住我有效期应约 48h，实际 %v", d)
	}
}

func TestSessionIdleTimeout(t *testing.T) {
	a := newPolicyAdmin(t, time.Hour, 200*time.Millisecond, time.Hour, nil)
	rec := loginReq(a, false, "192.168.1.50:1000", "")
	cookies := rec.Result().Cookies()

	// 20ms 内仍可用
	if r := doJSON(t, a, http.MethodGet, "/api/keys", nil, cookies); r.Code != http.StatusOK {
		t.Fatalf("刚登录应可用，实际 %d", r.Code)
	}
	time.Sleep(300 * time.Millisecond)
	if r := doJSON(t, a, http.MethodGet, "/api/keys", nil, cookies); r.Code != http.StatusUnauthorized {
		t.Fatalf("空闲超时后应 401，实际 %d", r.Code)
	}
}

func TestRememberSessionSkipsIdleTimeout(t *testing.T) {
	a := newPolicyAdmin(t, time.Hour, 30*time.Millisecond, 2*time.Hour, nil)
	rec := loginReq(a, true, "192.168.1.50:1000", "")
	cookies := rec.Result().Cookies()
	time.Sleep(60 * time.Millisecond)
	if r := doJSON(t, a, http.MethodGet, "/api/keys", nil, cookies); r.Code != http.StatusOK {
		t.Fatalf("记住我会话不应被空闲超时踢出，实际 %d", r.Code)
	}
}

func TestSessionAbsoluteTTL(t *testing.T) {
	a := newPolicyAdmin(t, 200*time.Millisecond, 0, time.Hour, nil)
	rec := loginReq(a, false, "192.168.1.50:1000", "")
	cookies := rec.Result().Cookies()
	time.Sleep(300 * time.Millisecond)
	if r := doJSON(t, a, http.MethodGet, "/api/keys", nil, cookies); r.Code != http.StatusUnauthorized {
		t.Fatalf("绝对过期后应 401，实际 %d", r.Code)
	}
}

// 未配置受信代理时，客户端伪造的 X-Forwarded-For 必须被忽略，
// 否则每次换一个 XFF 就能无限猜密码。
func TestXFFSpoofDoesNotBypassLockout(t *testing.T) {
	a := newPolicyAdmin(t, time.Hour, time.Minute, time.Hour, nil)
	for i := 0; i < loginMaxFails; i++ {
		rec := loginReqPass(a, "wrong-password", false, "192.168.1.50:1000", fmt.Sprintf("10.0.0.%d", i+1))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("第 %d 次失败应 401，实际 %d", i+1, rec.Code)
		}
	}
	rec := loginReqPass(a, "wrong-password", false, "192.168.1.50:1000", "10.0.0.99")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("换 XFF 仍应处于锁定状态，实际 %d %s", rec.Code, rec.Body.String())
	}
}

// 受信代理场景：取代理追加的最后一跳，而不是客户端可写的第一跳。
func TestXFFTrustedProxyUsesLastHop(t *testing.T) {
	a := newPolicyAdmin(t, time.Hour, time.Minute, time.Hour, []string{"192.168.1.0/24"})
	for i := 0; i < loginMaxFails; i++ {
		rec := loginReqPass(a, "wrong-password", false, "192.168.1.50:1000", fmt.Sprintf("10.0.0.%d", i+1)+", 203.0.113.9")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("第 %d 次失败应 401，实际 %d", i+1, rec.Code)
		}
	}
	if rec := loginReqPass(a, "wrong-password", false, "192.168.1.50:1000", "10.0.0.99, 203.0.113.9"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("同一真实来源应已锁定，实际 %d", rec.Code)
	}
	if rec := loginReqPass(a, "wrong-password", false, "192.168.1.50:1000", "10.0.0.99, 203.0.113.10"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("不同真实来源不应被连带锁定，实际 %d", rec.Code)
	}
}

func TestCrossSiteOriginRejected(t *testing.T) {
	a := newPolicyAdmin(t, time.Hour, time.Minute, time.Hour, nil)
	rec := loginReq(a, false, "192.168.1.50:1000", "")
	cookies := rec.Result().Cookies()

	req := httptest.NewRequest(http.MethodPost, "/api/logout", nil)
	req.RemoteAddr = "192.168.1.50:1000"
	req.Host = "nas.local:9101"
	req.Header.Set("Origin", "http://evil.example")
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rr := httptest.NewRecorder()
	a.ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("跨站 Origin 应 403，实际 %d %s", rr.Code, rr.Body.String())
	}

	req = httptest.NewRequest(http.MethodPost, "/api/logout", nil)
	req.RemoteAddr = "192.168.1.50:1000"
	req.Host = "nas.local:9101"
	req.Header.Set("Origin", "http://nas.local:9101")
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rr = httptest.NewRecorder()
	a.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("同源 Origin 应放行，实际 %d %s", rr.Code, rr.Body.String())
	}
}

func TestSecurityHeaders(t *testing.T) {
	a := newPolicyAdmin(t, time.Hour, time.Minute, time.Hour, nil)
	rec := doJSON(t, a, http.MethodGet, "/api/session", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("session 应 200，实际 %d", rec.Code)
	}
	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "script-src 'self'") || !strings.Contains(csp, "frame-ancestors 'self'") {
		t.Fatalf("CSP 不符合预期: %q", csp)
	}
	if got := rec.Header().Get("Referrer-Policy"); got != "no-referrer" {
		t.Fatalf("Referrer-Policy=%q", got)
	}
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options=%q", got)
	}
}

func TestSensitiveOperationRequiresRecentLogin(t *testing.T) {
	a := newPolicyAdmin(t, time.Hour, time.Minute, time.Hour, nil)
	rec := loginReq(a, false, "192.168.1.50:1000", "")
	cookies := rec.Result().Cookies()
	token := sessionCookie(rec).Value

	// 把登录时间往前拨，模拟登录很久之后的操作
	a.Form.sessions.mu.Lock()
	e := a.Form.sessions.data[token]
	e.loginAt = time.Now().Add(-time.Hour)
	a.Form.sessions.data[token] = e
	a.Form.sessions.mu.Unlock()

	r := doJSON(t, a, http.MethodPost, "/api/keys", map[string]any{"label": "x"}, cookies)
	if r.Code != http.StatusForbidden {
		t.Fatalf("敏感操作应要求重新登录，实际 %d %s", r.Code, r.Body.String())
	}
	if !strings.Contains(r.Body.String(), `"reauth"`) {
		t.Fatalf("应返回 reauth 错误码: %s", r.Body.String())
	}
}

func TestNonJSONWriteRejected(t *testing.T) {
	a := newPolicyAdmin(t, time.Hour, time.Minute, time.Hour, nil)
	rec := loginReq(a, false, "192.168.1.50:1000", "")
	cookies := rec.Result().Cookies()

	req := httptest.NewRequest(http.MethodPost, "/api/keys", strings.NewReader(`{"label":"x"}`))
	req.RemoteAddr = "192.168.1.50:1000"
	req.Header.Set("Content-Type", "text/plain")
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rr := httptest.NewRecorder()
	a.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("非 JSON 写请求应 415，实际 %d %s", rr.Code, rr.Body.String())
	}
}

func TestGatewayWithTCPRejected(t *testing.T) {
	cfg := config.Default()
	cfg.AdminAddr = "0.0.0.0:9101"
	cfg.AdminAuthMode = "gateway"
	if err := cfg.Validate(); err == nil {
		t.Fatal("gateway + TCP 监听应被拒绝")
	}
}
