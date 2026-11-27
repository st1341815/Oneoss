package admin

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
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
	sessionTTL        = 7 * 24 * time.Hour

	// 防爆破：同一来源连续失败 5 次，锁定 15 分钟。
	loginMaxFails = 5
	loginLockFor  = 15 * time.Minute

	// 改密码的强度下限。真正的强度靠用户，这里只挡住明显的弱口令。
	minPasswordLen = 12
)

var (
	ErrBadCredentials  = errors.New("用户名或密码不正确")
	ErrLoginLocked     = errors.New("尝试次数过多，请稍后再试")
	ErrPasswordTooWeak = errors.New("新密码至少 12 位")
	ErrPasswordSame    = errors.New("新密码不能与当前密码相同")
	ErrNoPassword      = errors.New("尚未设置管理端密码")
)

// ---------------------------------------------------------------- 会话

type sessionEntry struct {
	user    string
	expires time.Time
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

func (s *sessionStore) create(user string, ttl time.Duration) (string, time.Time) {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	token := base64.RawURLEncoding.EncodeToString(b)
	exp := time.Now().Add(ttl)
	s.mu.Lock()
	// 顺手清理过期项，避免长时间运行后无限增长
	for k, v := range s.data {
		if time.Now().After(v.expires) {
			delete(s.data, k)
		}
	}
	s.data[token] = sessionEntry{user: user, expires: exp}
	s.mu.Unlock()
	return token, exp
}

func (s *sessionStore) get(token string) (sessionEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.data[token]
	if !ok {
		return sessionEntry{}, false
	}
	if time.Now().After(e.expires) {
		delete(s.data, token)
		return sessionEntry{}, false
	}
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

// ---------------------------------------------------------------- 防爆破

type failState struct {
	count int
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
	// until 为零值表示"还没触发锁定"，不能当成"锁定期已过"，
	// 否则每次登录前都会把计数清空，防爆破形同虚设。
	if !st.until.IsZero() && time.Now().After(st.until) {
		delete(l.fails, key)
		return false
	}
	return st.count >= loginMaxFails
}

// fail 记一次失败，达到阈值后开始锁定。
func (l *loginLimiter) fail(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	st, ok := l.fails[key]
	if !ok {
		st = &failState{}
		l.fails[key] = st
	} else if !st.until.IsZero() && time.Now().After(st.until) {
		// 上一轮锁定期已过：清零重新计数
		st.count = 0
		st.until = time.Time{}
	}
	st.count++
	if st.count >= loginMaxFails {
		st.until = time.Now().Add(loginLockFor)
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
	sessions *sessionStore
	limiter  *loginLimiter
	store    *store.Store
	ttl      time.Duration
}

func newFormAuth(st *store.Store) *formAuth {
	return &formAuth{
		sessions: newSessionStore(),
		limiter:  newLoginLimiter(),
		store:    st,
		ttl:      sessionTTL,
	}
}

func (f *formAuth) Identify(r *http.Request) (Identity, bool) {
	c, err := r.Cookie(sessionCookieName)
	if err != nil || c.Value == "" {
		return Identity{}, false
	}
	e, ok := f.sessions.get(c.Value)
	if !ok {
		return Identity{}, false
	}
	return Identity{Name: e.user, UID: "0", Admin: true, Via: "session"}, true
}

// Challenge 刻意留空：设置 WWW-Authenticate 会让浏览器弹原生对话框，
// 而表单模式要的是前端跳转到自己的登录页。
func (f *formAuth) Challenge(w http.ResponseWriter) {}

// Login 校验凭据并签发会话 Cookie。
func (f *formAuth) Login(w http.ResponseWriter, r *http.Request, user, pass string) error {
	key := clientKey(r)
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
	token, exp := f.sessions.create(user, f.ttl)
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    token,
		Path:     "/",
		Expires:  exp,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https",
	})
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
	key := clientKey(r)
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

// clientKey 用于失败计数：优先 X-Forwarded-For 的第一跳，否则用 RemoteAddr。
func clientKey(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		if i := strings.IndexByte(xff, ','); i > 0 {
			return strings.TrimSpace(xff[:i])
		}
		return strings.TrimSpace(xff)
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// InitPassword 在首次启动时用环境变量里的密码初始化数据库哈希。
// 已存在密码时不做任何事——之后改密码只走管理端，env 不再生效。
func InitPassword(st *store.Store, plain string) (bool, error) {
	if plain == "" {
		return false, nil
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
