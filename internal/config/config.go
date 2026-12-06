package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// minAdminPasswordLen 与 admin.minPasswordLen 保持一致（8 位）。
// 两处都保留字面量，避免 config 反向依赖 admin 包。
const minAdminPasswordLen = 8

// SlogLevel 把日志级别字符串转成 slog.Level。未知值一律回落到 info：
// 后台改错级别不该让服务静默变成"什么都看不到"或"刷屏"。
func SlogLevel(v string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

func bytesTrimBOM(b []byte) []byte {
	// 上游写成 b[0] == 0xEF && b[0] == 0xBB && b[0] == 0xBF，恒为 false，
	// BOM 从来没被剥离过（go vet 的 suspect and 检查会报）。此处修正为 b[0..2]。
	if len(b) >= 3 && b[0] == 0xEF && b[1] == 0xBB && b[2] == 0xBF {
		return b[3:]
	}
	return b
}

type Config struct {
	ListenHost     string `json:"listen_host"`
	Port           int    `json:"port"`
	SocketPath     string `json:"socket_path"`
	GatewayPrefix  string `json:"gateway_prefix"`
	DataDir        string `json:"data_dir"`
	Region         string `json:"region"`
	PublicEndpoint string `json:"public_endpoint"`
	LogLevel       string `json:"log_level"`
	MaxUploadSize  int64  `json:"max_upload_size"`
	DevMode        bool   `json:"dev_mode"`

	// ---- 管理端（Docker 版）
	//
	// AdminAddr 为空表示不监听管理端 TCP 端口，fpk 版走 Unix Socket。
	AdminAddr     string `json:"admin_addr"`
	AdminAuthMode string `json:"admin_auth_mode"` // basic | token | gateway | form
	AdminUser     string `json:"admin_user"`
	AdminPassword string `json:"admin_password"`
	AdminToken    string `json:"admin_token"`

	// ---- 表单会话与访问控制
	//
	// 表单模式下：12 小时绝对过期，30 分钟无操作失效；
	// 勾选「记住我」才换成 RememberMeDays 天持久 Cookie。
	SessionTTLHours    int      `json:"session_ttl_hours"`
	SessionIdleMinutes int      `json:"session_idle_minutes"` // 0 表示不启用空闲超时
	RememberMeDays     int      `json:"remember_me_days"`
	ReauthMinutes      int      `json:"reauth_minutes"` // 敏感操作要求重新登录的窗口，0 关闭
	TrustedProxies     []string `json:"trusted_proxies"`
	ForceSecureCookie  bool     `json:"force_secure_cookie"`
	CSPFrameAncestors  string   `json:"csp_frame_ancestors"`

	// ---- 目录桶
	//
	// RootsDir 是挂载点根，用于扫描可选目录；RootAllow 是白名单，
	// 为空时回落到 RootsDir（见 EffectiveRootAllow）。
	RootsDir  string   `json:"roots_dir"`
	RootAllow []string `json:"root_allow"`

	// ---- 首次启动预置密钥
	BootstrapAccessKey string `json:"bootstrap_access_key"`
	BootstrapSecretKey string `json:"bootstrap_secret_key"`

	// ---- 安全开关
	AllowNetworkFS bool `json:"allow_network_fs"`

	// ---- 目录桶删除行为：delete（默认，直接删）| trash（移入 .trash）
	DeleteMode string `json:"delete_mode"`
}

// Default 返回 Docker 场景的默认值。
//
// GatewayPrefix 默认根路径：Docker 版管理端挂在 /。fpk 版由
// pack/cmd/main 生成的 oss.json 显式写入 /app/oneoss 覆盖。
func Default() Config {
	return Config{
		ListenHost:    "0.0.0.0",
		Port:          9100,
		GatewayPrefix: "/",
		DataDir:       "./data",
		Region:        "us-east-1",
		LogLevel:      "info",

		AdminAuthMode: "form",
		AdminUser:     "admin",
		RootsDir:      "/buckets",
		DeleteMode:    "delete",

		SessionTTLHours:    12,
		SessionIdleMinutes: 30,
		RememberMeDays:     7,
		ReauthMinutes:      15,
		CSPFrameAncestors:  "'self'",
	}
}

func Load(path string) (Config, error) {
	cfg := Default()
	if path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				return cfg, err
			}
		} else if err := json.Unmarshal(bytesTrimBOM(raw), &cfg); err != nil {
			return cfg, err
		}
	}
	applyEnv(&cfg)
	if cfg.DataDir == "" {
		cfg.DataDir = "./data"
	}
	if cfg.Port <= 0 || cfg.Port > 65535 {
		cfg.Port = 9100
	}
	if cfg.GatewayPrefix == "" {
		cfg.GatewayPrefix = "/"
	}
	cfg.GatewayPrefix = "/" + strings.Trim(cfg.GatewayPrefix, "/")
	if cfg.DeleteMode != "trash" {
		cfg.DeleteMode = "delete"
	}
	// 会话参数兜底：非法值不阻断启动，回落到默认值。
	if cfg.SessionTTLHours <= 0 {
		cfg.SessionTTLHours = 12
	}
	if cfg.SessionIdleMinutes < 0 {
		cfg.SessionIdleMinutes = 0
	}
	if cfg.RememberMeDays <= 0 {
		cfg.RememberMeDays = 7
	}
	if cfg.ReauthMinutes < 0 {
		cfg.ReauthMinutes = 0
	}
	if strings.TrimSpace(cfg.CSPFrameAncestors) == "" {
		cfg.CSPFrameAncestors = "'self'"
	}
	return cfg, nil
}

func applyEnv(cfg *Config) {
	if v := os.Getenv("OSS_PORT"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.Port = n
		}
	}
	if v := os.Getenv("OSS_SOCKET"); v != "" {
		cfg.SocketPath = v
	}
	if v := os.Getenv("OSS_DATA_DIR"); v != "" {
		cfg.DataDir = v
	}
	if v := os.Getenv("OSS_GATEWAY_PREFIX"); v != "" {
		cfg.GatewayPrefix = v
	}
	if v := os.Getenv("OSS_REGION"); v != "" {
		cfg.Region = v
	}
	if v := os.Getenv("OSS_LOG_LEVEL"); v != "" {
		cfg.LogLevel = v
	}
	if v := os.Getenv("OSS_DEV"); v == "1" || strings.EqualFold(v, "true") {
		cfg.DevMode = true
	}

	// ---- 管理端
	if v := os.Getenv("OSS_ADMIN_ADDR"); v != "" {
		cfg.AdminAddr = v
	}
	if v := os.Getenv("OSS_ADMIN_AUTH"); v != "" {
		cfg.AdminAuthMode = v
	}
	if v := os.Getenv("OSS_ADMIN_USER"); v != "" {
		cfg.AdminUser = v
	}
	if v := os.Getenv("OSS_ADMIN_PASSWORD"); v != "" {
		cfg.AdminPassword = v
	}
	if v := os.Getenv("OSS_ADMIN_TOKEN"); v != "" {
		cfg.AdminToken = v
	}

	// ---- 表单会话与访问控制
	if v := os.Getenv("OSS_SESSION_TTL_HOURS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.SessionTTLHours = n
		}
	}
	if v := os.Getenv("OSS_SESSION_IDLE_MINUTES"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.SessionIdleMinutes = n
		}
	}
	if v := os.Getenv("OSS_REMEMBER_ME_DAYS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.RememberMeDays = n
		}
	}
	if v := os.Getenv("OSS_REAUTH_MINUTES"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.ReauthMinutes = n
		}
	}
	if v := os.Getenv("OSS_TRUSTED_PROXIES"); v != "" {
		cfg.TrustedProxies = splitList(v)
	}
	if v := os.Getenv("OSS_ADMIN_FORCE_SECURE"); v == "1" || strings.EqualFold(v, "true") {
		cfg.ForceSecureCookie = true
	}
	if v := os.Getenv("OSS_CSP_FRAME_ANCESTORS"); v != "" {
		cfg.CSPFrameAncestors = v
	}

	// ---- 目录桶
	if v := os.Getenv("OSS_ROOTS"); v != "" {
		cfg.RootsDir = v
	}
	if v := os.Getenv("OSS_ROOT_ALLOW"); v != "" {
		cfg.RootAllow = splitList(v)
	}

	// ---- 引导密钥
	if v := os.Getenv("OSS_BOOTSTRAP_ACCESS_KEY"); v != "" {
		cfg.BootstrapAccessKey = v
	}
	if v := os.Getenv("OSS_BOOTSTRAP_SECRET_KEY"); v != "" {
		cfg.BootstrapSecretKey = v
	}

	// ---- 上游遗漏项：这两个字段此前只能靠 oss.json 或管理端设置
	if v := os.Getenv("OSS_MAX_UPLOAD_SIZE"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n >= 0 {
			cfg.MaxUploadSize = n
		}
	}
	if v := os.Getenv("OSS_PUBLIC_ENDPOINT"); v != "" {
		cfg.PublicEndpoint = v
	}

	// ---- 安全开关
	if v := os.Getenv("OSS_ALLOW_NETWORK_FS"); v == "1" || strings.EqualFold(v, "true") {
		cfg.AllowNetworkFS = true
	}
	if v := os.Getenv("OSS_DELETE_MODE"); v != "" {
		cfg.DeleteMode = v
	}
}

// Validate 在启动早期调用，把配置错误暴露在启动阶段而不是运行时。
// 只做校验，不修改接收者（值语义）。
func (c Config) Validate() error {
	if c.Port <= 0 || c.Port > 65535 {
		return fmt.Errorf("OSS_PORT 必须在 1–65535 之间，当前为 %d", c.Port)
	}
	if c.MaxUploadSize < 0 {
		return errors.New("OSS_MAX_UPLOAD_SIZE 不能为负数（0 表示不限）")
	}
	if c.AdminAddr == "" {
		// 不监听 TCP 管理端：fpk 版走网关，无需校验凭据
		return nil
	}
	switch c.AdminAuthMode {
	case "form":
		// 密码存在数据库里，由 admin.InitPassword 首次初始化；
		// 这里不强制要求 env 里有密码，否则改完密码删掉 env 就起不来了。
	case "", "basic":
		if c.AdminUser == "" {
			return errors.New("OSS_ADMIN_USER 不能为空")
		}
		if c.AdminPassword == "" {
			return errors.New("OSS_ADMIN_PASSWORD 未设置：拒绝以无认证方式启动管理端")
		}
		if len(c.AdminPassword) < minAdminPasswordLen {
			return errors.New("OSS_ADMIN_PASSWORD 至少 8 位")
		}
	case "token":
		if len(c.AdminToken) < 32 {
			return errors.New("OSS_ADMIN_TOKEN 至少 32 位")
		}
	case "gateway":
		// 网关注入头只在飞牛 Unix Socket 后面可信；一旦同时监听 TCP，
		// 任何能访问端口的人加一个 X-Trim-Isadmin: true 就是管理员。
		if c.AdminAddr != "" {
			return errors.New("OSS_ADMIN_AUTH=gateway 只能配合 Unix Socket 使用：请勿同时设置 OSS_ADMIN_ADDR")
		}
	default:
		return fmt.Errorf("未知的 OSS_ADMIN_AUTH: %s（可选 basic / token / gateway）", c.AdminAuthMode)
	}
	return nil
}

// Deployment 返回部署形态，供管理端切换文案。
//
// 判定依据：监听 Unix Socket 说明跑在飞牛宿主里（fpk 版），
// 否则是独立的 Docker/裸机部署。
func (c Config) Deployment() string {
	if c.SocketPath != "" {
		return "fnos"
	}
	return "docker"
}

// EffectiveRootAllow 返回生效的目录白名单：未显式配置时回落到 RootsDir。
func (c Config) EffectiveRootAllow() []string {
	if len(c.RootAllow) > 0 {
		return c.RootAllow
	}
	if c.RootsDir != "" {
		return []string{c.RootsDir}
	}
	return nil
}

// splitList 把 "a,b,c" 切成切片，去空去重。
func splitList(v string) []string {
	fields := strings.FieldsFunc(v, func(r rune) bool {
		return r == ',' || r == ';'
	})
	out := make([]string, 0, len(fields))
	seen := map[string]bool{}
	for _, f := range fields {
		f = strings.TrimSpace(f)
		if f == "" || seen[f] {
			continue
		}
		seen[f] = true
		out = append(out, f)
	}
	return out
}

// ConfigPath returns the config file location used by the fnOS package scripts.
func ConfigPath() string {
	if v := os.Getenv("TRIM_PKGETC"); v != "" {
		return filepath.Join(v, "oss.json")
	}
	return "oss.json"
}
