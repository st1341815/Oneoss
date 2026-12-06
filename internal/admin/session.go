package admin

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"

	"oneoss/internal/store"
)

// 会话与登录相关的常量。
const (
	sessionCookieName = "oneoss_session"

	// 默认策略：登录后 12 小时绝对过期，30 分钟无操作自动失效。
	// 勾选「记住我」才换成 7 天持久 Cookie（见 Login 的 remember 参数）。
	defaultSessionTTL  = 12 * time.Hour
	defaultSessionIdle = 30 * time.Minute
	defaultRememberTTL = 7 * 24 * time.Hour

	// 防爆破：同一来源连续失败 5 次，锁定 15 分钟。
	loginMaxFails = 5
	loginLockFor  = 15 * time.Minute

	// 失败计数表的上限：防止有人用随机 X-Forwarded-For 撑爆内存。
	maxTrackedLoginKeys = 4096

	// 改密码的强度下限。真正的强度靠用户，这里只挡住明显的弱口令。
	minPasswordLen = 8
)

var (
	ErrBadCredentials  = errors.New("用户名或密码不正确")
	ErrLoginLocked     = errors.New("尝试次数过多，请稍后再试")
	ErrPasswordTooWeak = errors.New("新密码至少 8 位")
	ErrPasswordSame    = errors.New("新密码不能与当前密码相同")
	ErrNoPassword      = errors.New("尚未设置管理端密码")
)

// ---------------------------------------------------------------- 会话

type sessionEntry struct {
	user     string
	expires  time.Time
	loginAt  time.Time
	lastSeen time.Time
	// remember 会话不套用空闲超时：用户显式选择「记住我」，就意味着
	// 接受 7 天持久 Cookie 的风险，否则 30 分钟不操作就得重新登录，
	// 与「7 天内免登录」的承诺不一致。
	remember bool
}

// sessionStore 是进程内的会话表。
//
// 重启容器后会话失效需要重新登录——个人自用场景下这个取舍换来的是
// 零额外表结构与零清理任务。
type sessionStore struct {
	mu   sync.Mutex
	data map[string]sessionEntry
}

func newSessionStore() *sessionStore {
	return &sessionStore{data: make(map[string]sessionEntry)}
}

func (s *sessionStore) create(user string, ttl time.Duration, remember bool) (string, time.Time) {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	token := base64.RawURLEncoding.EncodeToString(b)
	now := time.Now()
	exp := now.Add(ttl)
	s.mu.Lock()
	// 顺手清理过期项，避免长时间运行后无限增长
	for k, v := range s.data {
		if now.After(v.expires) {
			delete(s.data, k)
		}
	}
	s.data[token] = sessionEntry{user: user, expires: exp, loginAt: now, lastSeen: now, remember: remember}
	s.mu.Unlock()
	return token, exp
}

// get 校验绝对过期与空闲超时，并刷新 lastSeen。
// idle <= 0 表示不启用空闲超时。
func (s *sessionStore) get(token string, idle time.Duration, now time.Time) (sessionEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.data[token]
	if !ok {
		return sessionEntry{}, false
	}
	if now.After(e.expires) {
		delete(s.data, token)
		return sessionEntry{}, false
	}
	if !e.remember && idle > 0 && now.Sub(e.lastSeen) > idle {
		delete(s.data, token)
		return sessionEntry{}, false
	}
	e.lastSeen = now
	s.data[token] = e
	return e, true
}

func (s *sessionStore) drop(token string) {
	s.mu.Lock()
	delete(s.data, token)
	s.mu.Unlock()
}

// dropAll 在改密码后调用：让所有既有会话立即失效。
func (s *sessionStore) dropAll() {
	s.mu.Lock()
	s.data = make(map[string]sessionEntry)
	s.mu.Unlock()
}

// ---------------------------------------------------------------- 受信代理

// proxyTrust 记录允许提供 X-Forwarded-* 的代理地址。
// loopback 永远受信（本机 nginx / SSH 隧道场景），其余必须显式配置。
type proxyTrust struct {
	nets []*net.IPNet
}

func parseProxyTrust(list []string) (proxyTrust, error) {
	var p proxyTrust
	for _, raw := range list {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		if strings.Contains(s, "/") {
			_, n, err := net.ParseCIDR(s)
			if err != nil {
				return p, fmt.Errorf("无效的受信代理网段 %q: %w", s, err)
			}
			p.nets = append(p.nets, n)
			continue
		}
		ip := net.ParseIP(s)
		if ip == nil {
			return p, fmt.Errorf("无效的受信代理地址 %q", s)
		}
		mask := net.CIDRMask(32, 32)
		if ip.To4() == nil {
			mask = net.CIDRMask(128, 128)
		}
		p.nets = append(p.nets, &net.IPNet{IP: ip, Mask: mask})
	}
	return p, nil
}

func (p proxyTrust) contains(host string) bool {
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	for _, n := range p.nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

func (p proxyTrust) trusted(host string) bool {
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return true
	}
	return p.contains(host)
}

func remoteHost(r *http.Request) string {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// ---------------------------------------------------------------- 防爆破

type failState struct {
	count int
	first time.Time
	until time.Time
}

type loginLimiter struct {
	mu    sync.Mutex
	fails map[string]*failState
}

func newLoginLimiter() *loginLimiter {
	return &loginLimiter{fails: make(map[string]*failState)}
}

// blocked 判断来源是否处于锁定期。
func (l *loginLimiter) blocked(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	st, ok := l.fails[key]
	if !ok {
		return false
	}
	now := time.Now()
	// until 为零值表示"还没触发锁定"，不能当成"锁定期已过"，
	// 否则每次登录前都会把计数清空，防爆破形同虚设。
	if !st.until.IsZero() && now.After(st.until) {
		delete(l.fails, key)
		return false
	}
	return st.count >= loginMaxFails
}

// fail 记一次失败，达到阈值后开始锁定。
func (l *loginLimiter) fail(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	st, ok := l.fails[key]
	if !ok {
		st = &failState{first: now}
		l.fails[key] = st
	} else if !st.until.IsZero() && now.After(st.until) {
		// 上一轮锁定期已过：清零重新计数
		st.count = 0
		st.until = time.Time{}
		st.first = now
	}
	st.count++
	if st.count >= loginMaxFails {
		st.until = now.Add(loginLockFor)
	}
	// 表超过上限时先清过期项，仍然超限就淘汰最早的一条。
	// 不做淘汰的话，伪造随机 XFF 可以把进程内存撑爆。
	if len(l.fails) > maxTrackedLoginKeys {
		l.sweepLocked(now)
	}
	if len(l.fails) > maxTrackedLoginKeys {
		l.evictOldestLocked()
	}
}

// sweepLocked 清理已经彻底过期的失败记录。调用方必须持有锁。
func (l *loginLimiter) sweepLocked(now time.Time) {
	for k, st := range l.fails {
		expiredLock := !st.until.IsZero() && now.After(st.until.Add(loginLockFor))
		staleCount := st.until.IsZero() && now.Sub(st.first) > 24*time.Hour
		if expiredLock || staleCount {
			delete(l.fails, k)
		}
	}
}

func (l *loginLimiter) evictOldestLocked() {
	var oldestKey string
	var oldest time.Time
	for k, st := range l.fails {
		if oldestKey == "" || st.first.Before(oldest) {
			oldestKey, oldest = k, st.first
		}
	}
	if oldestKey != "" {
		delete(l.fails, oldestKey)
	}
}

// reset 在登录成功后清空计数。
func (l *loginLimiter) reset(key string) {
	l.mu.Lock()
	delete(l.fails, key)
	l.mu.Unlock()
}

// ---------------------------------------------------------------- 表单认证

// formAuth 用登录页 + HttpOnly Cookie 会话替代浏览器的 Basic 弹窗。
type formAuth struct {
	sessions    *sessionStore
	limiter     *loginLimiter
	store       *store.Store
	ttl         time.Duration
	idle        time.Duration
	rememberTTL time.Duration
	proxies     proxyTrust
	forceSecure bool
}

func newFormAuth(st *store.Store, cfg AuthConfig) (*formAuth, error) {
	proxies, err := parseProxyTrust(cfg.TrustedProxies)
	if err != nil {
		return nil, err
	}
	f := &formAuth{
		sessions:    newSessionStore(),
		limiter:     newLoginLimiter(),
		store:       st,
		ttl:         cfg.SessionTTL,
		idle:        cfg.SessionIdle,
		rememberTTL: cfg.RememberTTL,
		proxies:     proxies,
		forceSecure: cfg.ForceSecureCookie,
	}
	if f.ttl <= 0 {
		f.ttl = defaultSessionTTL
	}
	if f.idle < 0 {
		f.idle = defaultSessionIdle
	}
	if f.rememberTTL <= 0 {
		f.rememberTTL = defaultRememberTTL
	}
	return f, nil
}

func (f *formAuth) Identify(r *http.Request) (Identity, bool) {
	c, err := r.Cookie(sessionCookieName)
	if err != nil || c.Value == "" {
		return Identity{}, false
	}
	e, ok := f.sessions.get(c.Value, f.idle, time.Now())
	if !ok {
		return Identity{}, false
	}
	return Identity{Name: e.user, UID: "0", Admin: true, Via: "session", LoginAt: e.loginAt}, true
}

// Challenge 刻意留空：设置 WWW-Authenticate 会让浏览器弹原生对话框，
// 而表单模式要的是前端跳转到自己的登录页。
func (f *formAuth) Challenge(w http.ResponseWriter) {}

// Login 校验凭据并签发会话 Cookie。
// remember=false 时下发会话 Cookie（关浏览器即失效），服务端仍受 12 小时上限约束；
// remember=true 时才下发 7 天持久 Cookie。
func (f *formAuth) Login(w http.ResponseWriter, r *http.Request, user, pass string, remember bool) error {
	key := f.clientKey(r)
	if f.limiter.blocked(key) {
		return ErrLoginLocked
	}
	hash, ok, err := f.store.AdminPassword()
	if err != nil {
		return err
	}
	if !ok {
		return ErrNoPassword
	}
	if err := bcrypt.CompareHashAndPassword([]byte(hash), []byte(pass)); err != nil {
		f.limiter.fail(key)
		return ErrBadCredentials
	}
	f.limiter.reset(key)

	ttl := f.ttl
	cookie := &http.Cookie{
		Name:     sessionCookieName,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   f.secureCookie(r),
	}
	if remember {
		ttl = f.rememberTTL
		cookie.Expires = time.Now().Add(ttl)
	}
	token, _ := f.sessions.create(user, ttl, remember)
	cookie.Value = token
	http.SetCookie(w, cookie)
	return nil
}

// Logout 丢弃当前会话。
func (f *formAuth) Logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookieName); err == nil {
		f.sessions.drop(c.Value)
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   f.secureCookie(r),
	})
}

// ChangePassword 校验旧密码后写入新哈希，并让所有会话失效。
func (f *formAuth) ChangePassword(r *http.Request, oldPass, newPass string) error {
	if len(newPass) < minPasswordLen {
		return ErrPasswordTooWeak
	}
	if newPass == oldPass {
		return ErrPasswordSame
	}
	key := f.clientKey(r)
	if f.limiter.blocked(key) {
		return ErrLoginLocked
	}
	hash, ok, err := f.store.AdminPassword()
	if err != nil {
		return err
	}
	if !ok {
		return ErrNoPassword
	}
	if err := bcrypt.CompareHashAndPassword([]byte(hash), []byte(oldPass)); err != nil {
		f.limiter.fail(key)
		return ErrBadCredentials
	}
	newHash, err := bcrypt.GenerateFromPassword([]byte(newPass), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	if err := f.store.SetAdminPassword(string(newHash)); err != nil {
		return err
	}
	f.limiter.reset(key)
	f.sessions.dropAll()
	return nil
}

// clientKey 用于失败计数：只有请求来自受信代理时才看 X-Forwarded-For，
// 并且取代理追加的最后一跳，而不是客户端可任意伪造的第一跳。
func (f *formAuth) clientKey(r *http.Request) string {
	host := remoteHost(r)
	if !f.proxies.trusted(host) {
		return host
	}
	xff := r.Header.Get("X-Forwarded-For")
	if xff == "" {
		return host
	}
	parts := strings.Split(xff, ",")
	for i := len(parts) - 1; i >= 0; i-- {
		hop := strings.TrimSpace(parts[i])
		if hop == "" {
			continue
		}
		if ip := net.ParseIP(hop); ip != nil {
			return ip.String()
		}
	}
	return host
}

// secureCookie 决定是否给 Cookie 加 Secure。
// 只有直连 TLS 或请求来自受信代理且代理声明 https 时才加，
// 不无条件相信客户端自己写的 X-Forwarded-Proto。
func (f *formAuth) secureCookie(r *http.Request) bool {
	if f.forceSecure || r.TLS != nil {
		return true
	}
	return f.proxies.trusted(remoteHost(r)) &&
		strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

// InitPassword 在首次启动时用环境变量里的密码初始化数据库哈希。
// 已存在密码时不做任何事——之后改密码只走管理端，env 不再生效。
// 初次密码同样执行长度下限：basic 模式在配置校验阶段就会拒绝短密码，
// form 模式不能成为绕过点。
func InitPassword(st *store.Store, plain string) (bool, error) {
	if plain == "" {
		return false, nil
	}
	if len(plain) < minPasswordLen {
		return false, ErrPasswordTooWeak
	}
	if _, ok, err := st.AdminPassword(); err != nil || ok {
		return false, err
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(plain), bcrypt.DefaultCost)
	if err != nil {
		return false, err
	}
	if err := st.SetAdminPassword(string(hash)); err != nil {
		return false, err
	}
	return true, nil
}
