package admin

import (
	"context"
	"crypto/subtle"
	"errors"
	"net"
	"net/http"
	"strings"
	"time"

	"oneoss/internal/store"
)

// Identity 是认证后的调用方身份。个人自用只有一个人，但保留结构，
// 以后接 OIDC 时不用改调用点。
type Identity struct {
	Name  string
	UID   string
	Admin bool
	Via   string // basic | token | gateway | session
	// LoginAt 仅 session 模式有值：敏感操作据此判断登录是否过久。
	LoginAt time.Time
}

// ctxKey 用于把已认证身份传给下游 handler，避免重复认证。
type ctxKey struct{}

func withIdentity(ctx context.Context, id Identity) context.Context {
	return context.WithValue(ctx, ctxKey{}, id)
}

// identityFrom 取出 ServeHTTP 已认证的身份；未认证时返回零值。
func identityFrom(ctx context.Context) Identity {
	id, _ := ctx.Value(ctxKey{}).(Identity)
	return id
}

// Authenticator 只做一件事：判断这个请求是谁。
// 返回 ok=false 表示"没认证"，调用方决定回 401 还是 403。
type Authenticator interface {
	Identify(r *http.Request) (Identity, bool)
	// Challenge 在认证失败时补充响应头（Basic 需要 WWW-Authenticate）。
	Challenge(w http.ResponseWriter)
}

// AuthConfig 是 NewAuthenticator 的入参，从 config.Config 映射过来，
// 避免 admin 包反向依赖 config 的具体字段名。
type AuthConfig struct {
	Mode     string // basic | token | gateway | form
	User     string
	Password string
	Token    string
	// DevMode 仅 gateway 模式使用：loopback 请求视为开发管理员。
	// Docker 版在 main 里会拒绝 DevMode，见 main.go 的容器检测。
	DevMode bool

	// ---- 表单会话策略（仅 form 模式）
	SessionTTL        time.Duration // 绝对过期，默认 12h
	SessionIdle       time.Duration // 无操作超时，0 表示关闭
	RememberTTL       time.Duration // 「记住我」持久期限，默认 7d
	TrustedProxies    []string      // 允许提供 X-Forwarded-* 的代理 IP / CIDR
	ForceSecureCookie bool          // 反代已终结 TLS 时强制 Secure
}

// ---- basic：Docker 版默认

type basicAuth struct {
	user, pass string
}

func (b basicAuth) Identify(r *http.Request) (Identity, bool) {
	u, p, ok := r.BasicAuth()
	if !ok {
		return Identity{}, false
	}
	// 两段都比较，避免短路泄露"用户名对了密码错了"
	userOK := subtle.ConstantTimeCompare([]byte(u), []byte(b.user)) == 1
	passOK := subtle.ConstantTimeCompare([]byte(p), []byte(b.pass)) == 1
	if !userOK || !passOK {
		// 不 sleep：个人自用的威胁模型下，sleep 带来的自我 DoS 风险
		// 高于它提供的爆破防护收益。密码强度 > 延迟。
		return Identity{}, false
	}
	return Identity{Name: b.user, UID: "0", Admin: true, Via: "basic"}, true
}

func (basicAuth) Challenge(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Basic realm="oneoss", charset="UTF-8"`)
}

// ---- token：给脚本 / curl 用

type tokenAuth struct{ token string }

func (t tokenAuth) Identify(r *http.Request) (Identity, bool) {
	h := r.Header.Get("Authorization")
	if !strings.HasPrefix(h, "Bearer ") {
		return Identity{}, false
	}
	if subtle.ConstantTimeCompare([]byte(h[len("Bearer "):]), []byte(t.token)) != 1 {
		return Identity{}, false
	}
	return Identity{Name: "token", UID: "0", Admin: true, Via: "bearer"}, true
}

func (tokenAuth) Challenge(w http.ResponseWriter) {}

// ---- gateway：fpk 版保留，读飞牛网关注入的头

type gatewayAuth struct{ devMode bool }

func (g gatewayAuth) Identify(r *http.Request) (Identity, bool) {
	name := r.Header.Get("X-Trim-Username")
	uid := r.Header.Get("X-Trim-Userid")
	if name != "" || uid != "" {
		return Identity{
			Name:  name,
			UID:   uid,
			Admin: strings.EqualFold(r.Header.Get("X-Trim-Isadmin"), "true"),
			Via:   "gateway",
		}, true
	}
	// 开发模式：loopback 视为管理员。
	// 注意：Docker bridge 网络下 RemoteAddr 是网关 IP，这里恒为 false，
	// 所以 Docker 版不能用这个兜底，必须配 basic/token。
	if g.devMode {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err == nil {
			if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
				return Identity{Name: "dev", UID: "0", Admin: true, Via: "gateway"}, true
			}
		}
	}
	return Identity{}, false
}

func (gatewayAuth) Challenge(w http.ResponseWriter) {}

// NewAuthenticator 根据配置挑一个实现。配置非法返回 error，
// 让 main 直接退出，而不是静默降级成"无认证"。
func NewAuthenticator(cfg AuthConfig, st *store.Store) (Authenticator, error) {
	switch cfg.Mode {
	case "", "form":
		if st == nil {
			return nil, errors.New("form 认证需要数据存储")
		}
		return newFormAuth(st, cfg)
	case "basic":
		if cfg.User == "" {
			return nil, errors.New("管理端用户名不能为空")
		}
		if len(cfg.Password) < minPasswordLen {
			return nil, errors.New("管理端密码至少 8 位")
		}
		return basicAuth{user: cfg.User, pass: cfg.Password}, nil
	case "token":
		if len(cfg.Token) < 32 {
			return nil, errors.New("管理端 Token 至少 32 位")
		}
		return tokenAuth{token: cfg.Token}, nil
	case "gateway":
		return gatewayAuth{devMode: cfg.DevMode}, nil
	default:
		return nil, errors.New("未知的管理端认证模式: " + cfg.Mode + "（可选 basic / token / gateway）")
	}
}
