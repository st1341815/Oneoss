package admin

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/md5"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"oneoss/internal/config"
	"oneoss/internal/s3"
	"oneoss/internal/store"
	"oneoss/internal/trimapi"
	"oneoss/internal/version"
	"oneoss/internal/webui"
)

type Activity struct {
	mu      sync.Mutex
	entries []s3.AccessLog
	max     int
}

func NewActivity(max int) *Activity { return &Activity{max: max} }

func (a *Activity) Add(e s3.AccessLog) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.entries = append(a.entries, e)
	if len(a.entries) > a.max {
		a.entries = a.entries[len(a.entries)-a.max:]
	}
}

func (a *Activity) List(limit int) []s3.AccessLog {
	a.mu.Lock()
	defer a.mu.Unlock()
	if limit <= 0 || limit > len(a.entries) {
		limit = len(a.entries)
	}
	out := make([]s3.AccessLog, 0, limit)
	for i := len(a.entries) - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, a.entries[i])
	}
	return out
}

func (a *Activity) CountLast(d time.Duration) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	cutoff := time.Now().Add(-d)
	n := 0
	for i := len(a.entries) - 1; i >= 0; i-- {
		if a.entries[i].Time.Before(cutoff) {
			break
		}
		n++
	}
	return n
}

type Admin struct {
	Store    *store.Store
	Cfg      config.Config
	Started  time.Time
	Activity *Activity
	Auth     Authenticator
	Form     *formAuth // form 模式时非 nil，登录/登出/改密码用
	Logger   *slog.Logger
	assets   fs.FS

	// LevelVar 让后台改日志级别免重启生效。为 nil 时（部分测试直接构造
	// Admin）只落库不应用，不影响正确性。
	LevelVar *slog.LevelVar
	// SetRegion 把新 region 推给 S3 层（签名与 GetBucketLocation 都读它）。
	// 为 nil 时同样只落库。
	SetRegion func(string)
}

func New(st *store.Store, cfg config.Config, started time.Time, act *Activity,
	auth Authenticator, logger *slog.Logger) *Admin {
	sub, err := fs.Sub(webui.Assets, "assets")
	if err != nil {
		panic(err)
	}
	if auth == nil {
		// 调用方必须显式提供认证实现；静默降级成"无认证"是最危险的默认值。
		panic("admin.New: Authenticator 不能为 nil")
	}
	form, _ := auth.(*formAuth)
	return &Admin{
		Store: st, Cfg: cfg, Started: started, Activity: act,
		Auth: auth, Form: form, Logger: logger, assets: sub,
	}
}

func (a *Admin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := a.adminPath(r.URL.Path)

	a.setSecurityHeaders(w)
	if a.rejectCrossSite(w, r, p) {
		return
	}

	// ── 白名单区：必须物理位于认证之前 ──────────────────────
	// Docker healthcheck 用 wget，不带凭据。这两个分支一旦挪到认证
	// 之后，容器会被自己判成 unhealthy 并反复重启。
	if p == "/healthz" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
		return
	}
	if p == "/api/session" {
		a.handleSession(w, r)
		return
	}
	// 登录与登出必须在认证之前：前者是拿会话的入口，后者要能幂等调用。
	if p == "/api/login" && r.Method == http.MethodPost {
		a.handleLogin(w, r)
		return
	}
	if p == "/api/logout" && r.Method == http.MethodPost {
		a.handleLogout(w, r)
		return
	}
	// ────────────────────────────────────────────────────────

	// 表单模式下，静态资源（index.html / app.js / app.css）必须允许未认证
	// 访问——否则浏览器拿到的是 401 JSON，前端根本没机会渲染登录页。
	// 敏感数据都在 /api/ 下，静态资源本身不含任何凭据。
	if a.Form != nil && !strings.HasPrefix(p, "/api/") {
		if p == "/" || p == "" {
			a.serveFile(w, r, "index.html")
			return
		}
		a.serveFile(w, r, strings.TrimPrefix(p, "/"))
		return
	}

	// ── 认证区 ──────────────────────────────────────────────
	ident, ok := a.Auth.Identify(r)
	if !ok {
		a.Auth.Challenge(w)
		writeJSON(w, http.StatusUnauthorized, map[string]any{
			"error": "需要认证：请输入管理端账号密码",
			"code":  "unauthorized",
		})
		return
	}
	if !ident.Admin {
		writeJSON(w, http.StatusForbidden, map[string]any{
			"error": "需要管理员权限",
			"code":  "admin_required",
		})
		return
	}
	r = r.WithContext(withIdentity(r.Context(), ident))
	// ────────────────────────────────────────────────────────

	if strings.HasPrefix(p, "/api/") {
		a.serveAPI(w, r, p)
		return
	}
	if p == "/" || p == "" {
		a.serveFile(w, r, "index.html")
		return
	}
	a.serveFile(w, r, strings.TrimPrefix(p, "/"))
}

// setSecurityHeaders 统一补齐安全响应头。
// CSP 的 frame-ancestors 默认只允许同源 iframe（fnOS 桌面同源嵌入），
// 跨源嵌入需要通过 OSS_CSP_FRAME_ANCESTORS 显式放开。
func (a *Admin) setSecurityHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	frameAncestors := strings.TrimSpace(a.Cfg.CSPFrameAncestors)
	if frameAncestors == "" {
		frameAncestors = "'self'"
	}
	h.Set("Content-Security-Policy",
		"default-src 'self'; img-src 'self' data:; style-src 'self' 'unsafe-inline'; "+
			"script-src 'self'; connect-src 'self'; frame-ancestors "+frameAncestors+
			"; base-uri 'self'; form-action 'self'")
}

// rejectCrossSite 为状态变更请求加一道 CSRF 纵深：
// Origin 必须与当前 Host 一致；JSON 接口必须声明 application/json。
// SameSite=Lax 仍是主防线，这里防的是浏览器实现差异与旧客户端。
func (a *Admin) rejectCrossSite(w http.ResponseWriter, r *http.Request, p string) bool {
	switch r.Method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
	default:
		return false
	}
	if !strings.HasPrefix(p, "/api/") {
		return false
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		// 浏览器无法伪造 X-Forwarded-Host；网关/反代改写 Host 时靠它兜底，
		// 不会削弱 CSRF 防护（攻击页面只能用自己域的 Origin）。
		xHost := r.Header.Get("X-Forwarded-Host")
		if err != nil || u.Host == "" ||
			(!strings.EqualFold(u.Host, r.Host) && !strings.EqualFold(u.Host, xHost)) {
			writeJSON(w, http.StatusForbidden, map[string]any{
				"error": "跨站请求被拒绝。", "code": "bad_origin",
			})
			return true
		}
	}
	// multipart 上传不能要求 JSON；其余带 body 的写接口必须是 JSON。
	if r.ContentLength != 0 && !strings.Contains(p, "/upload") {
		ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
		if ct != "" && !strings.HasPrefix(ct, "application/json") {
			writeJSON(w, http.StatusUnsupportedMediaType, map[string]any{
				"error": "请求必须使用 application/json。", "code": "bad_content_type",
			})
			return true
		}
	}
	return false
}

// requireRecentAuth 让敏感操作要求较新的登录。basic/token/gateway 模式
// 每次请求都带凭据，不存在会话老化问题，直接放行。
func (a *Admin) requireRecentAuth(w http.ResponseWriter, r *http.Request) bool {
	if a.Cfg.ReauthMinutes <= 0 {
		return true
	}
	id := identityFrom(r.Context())
	if id.Via != "session" || id.LoginAt.IsZero() {
		return true
	}
	if time.Since(id.LoginAt) <= time.Duration(a.Cfg.ReauthMinutes)*time.Minute {
		return true
	}
	writeJSON(w, http.StatusForbidden, map[string]any{
		"error": fmt.Sprintf("登录已超过 %d 分钟，请重新登录后再执行此操作。", a.Cfg.ReauthMinutes),
		"code":  "reauth",
	})
	return false
}

// handleSession 永远返回 200，让前端能区分"没认证"和"认证了但没权限"。
func (a *Admin) handleSession(w http.ResponseWriter, r *http.Request) {
	ident, ok := a.Auth.Identify(r)
	writeJSON(w, http.StatusOK, map[string]any{
		"user": map[string]any{
			"name": ident.Name,
			"uid":  ident.UID,
		},
		"isAdmin":     ident.Admin,
		"authed":      ok,
		"via":         ident.Via,
		"version":     version.Version,
		"deployment":  a.Cfg.Deployment(),
		"authMode":    a.Cfg.AdminAuthMode,
		"hasPassword": a.hasAdminPassword(),
	})
}

func (a *Admin) adminPath(p string) string {
	prefix := a.Cfg.GatewayPrefix
	if prefix != "" && prefix != "/" {
		if p == prefix {
			return "/"
		}
		if strings.HasPrefix(p, prefix+"/") {
			p = strings.TrimPrefix(p, prefix)
		}
	}
	if p == "" {
		return "/"
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return p
}

func (a *Admin) serveFile(w http.ResponseWriter, r *http.Request, name string) {
	name = path.Clean("/" + name)
	if name == "/" {
		name = "/index.html"
	}
	f, err := a.assets.Open(assetName(name))
	if err != nil {
		// 带扩展名的资源缺失就老实报 404：SPA fallback 只服务于无扩展名的
		// 深链接。否则 CSS/JS 404 会返回 200 + HTML，排错时极具误导性。
		if filepath.Ext(name) != "" {
			http.NotFound(w, r)
			return
		}
		f, err = a.assets.Open("index.html")
		if err != nil {
			http.NotFound(w, r)
			return
		}
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 8<<20))
	if err != nil {
		http.Error(w, "read error", http.StatusInternalServerError)
		return
	}
	if strings.HasSuffix(name, ".html") {
		// 静态资源的缓存版本号（?v=38）上游靠手改，改前端忘改就一直是旧 JS。
		// 这里按真实版本号自动注入：每次发版浏览器必然重新拉取。
		data = assetVerRe.ReplaceAll(data, []byte("?v="+version.Version))
		// 仅在非根前缀时注入 base href（fpk 版挂在 /app/oneoss/）。
		// Docker 版 prefix 是 "/"，这里直接跳过，零运行时替换。
		if a.Cfg.GatewayPrefix != "/" {
			data = a.injectBaseHref(data)
		}
	}
	switch filepath.Ext(name) {
	case ".css":
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
	case ".js":
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	case ".html":
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
	case ".svg":
		w.Header().Set("Content-Type", "image/svg+xml")
	case ".png":
		w.Header().Set("Content-Type", "image/png")
	case ".md":
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	default:
		if ct := mime.TypeByExtension(filepath.Ext(name)); ct != "" {
			w.Header().Set("Content-Type", ct)
		}
	}
	if strings.HasSuffix(name, ".html") || strings.HasSuffix(name, ".md") {
		w.Header().Set("Cache-Control", "no-cache")
	} else {
		w.Header().Set("Cache-Control", "public, max-age=3600")
	}
	_, _ = w.Write(data)
}

// baseHrefRe 匹配 <base> 标签，容忍属性顺序、空格与引号差异。
// 上游把 href 硬编码在 index.html 里，直接用 bytes.Replace 会在
// 上游改写法时静默失效（表现为"页面全 404"，最难排查）。
var baseHrefRe = regexp.MustCompile(`(?i)<base\s+[^>]*href\s*=\s*["'][^"']*["'][^>]*>`)

// assetVerRe 匹配静态资源的缓存版本号参数，如 app.js?v=38。
var assetVerRe = regexp.MustCompile(`\?v=[0-9]+`)

// injectBaseHref 把 index.html 的 base href 改写成当前网关前缀。
// 匹配不到时不静默：留一条 WARN，方便排查"资源全 404"。
func (a *Admin) injectBaseHref(data []byte) []byte {
	prefix := a.Cfg.GatewayPrefix
	if !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	replaced := baseHrefRe.ReplaceAll(data, []byte(`<base href="`+prefix+`">`))
	if bytes.Equal(replaced, data) {
		if a.Logger != nil {
			a.Logger.Warn("index.html 中未找到 <base> 标签，前端资源可能 404",
				"prefix", prefix)
		}
		return data
	}
	return replaced
}

// hasAdminPassword 判断是否已设置过密码（前端据此决定显示登录页还是初始化页）。
func (a *Admin) hasAdminPassword() bool {
	if a.Store == nil {
		return false
	}
	_, ok, _ := a.Store.AdminPassword()
	return ok
}

// handleLogin 表单登录：校验用户名与密码，签发会话 Cookie。
func (a *Admin) handleLogin(w http.ResponseWriter, r *http.Request) {
	if a.Form == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error": "当前认证模式不支持表单登录", "code": "not_supported",
		})
		return
	}
	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
		Remember bool   `json:"remember"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	// 用户名不匹配也计入失败次数，避免被用来枚举账号
	if body.Username != a.Cfg.AdminUser {
		a.Form.limiter.fail(a.Form.clientKey(r))
		writeJSON(w, http.StatusUnauthorized, map[string]any{
			"error": ErrBadCredentials.Error(), "code": "bad_credentials",
		})
		return
	}
	if err := a.Form.Login(w, r, body.Username, body.Password, body.Remember); err != nil {
		status := http.StatusUnauthorized
		code := "bad_credentials"
		switch {
		case errors.Is(err, ErrLoginLocked):
			status, code = http.StatusTooManyRequests, "locked"
		case errors.Is(err, ErrNoPassword):
			status, code = http.StatusConflict, "no_password"
		}
		writeJSON(w, status, map[string]any{"error": err.Error(), "code": code})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleLogout 丢弃会话。幂等：没有会话时也返回成功。
func (a *Admin) handleLogout(w http.ResponseWriter, r *http.Request) {
	if a.Form != nil {
		a.Form.Logout(w, r)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handlePassword 修改密码：校验旧密码，写入新哈希，清空所有会话。
func (a *Admin) handlePassword(w http.ResponseWriter, r *http.Request) {
	if a.Form == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error": "当前认证模式不支持修改密码", "code": "not_supported",
		})
		return
	}
	var body struct {
		OldPassword string `json:"oldPassword"`
		NewPassword string `json:"newPassword"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if err := a.Form.ChangePassword(r, body.OldPassword, body.NewPassword); err != nil {
		status := http.StatusBadRequest
		code := "invalid"
		switch {
		case errors.Is(err, ErrBadCredentials):
			status, code = http.StatusUnauthorized, "bad_credentials"
		case errors.Is(err, ErrLoginLocked):
			status, code = http.StatusTooManyRequests, "locked"
		case errors.Is(err, ErrPasswordTooWeak):
			code = "too_weak"
		case errors.Is(err, ErrPasswordSame):
			code = "same"
		}
		writeJSON(w, status, map[string]any{"error": err.Error(), "code": code})
		return
	}
	// 改完密码让当前会话也失效，强制重新登录
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookieName, Value: "", Path: "/", MaxAge: -1, HttpOnly: true,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "relogin": true})
}

// serveAPI 只处理已认证的请求——认证与白名单在 ServeHTTP 里完成，
// 所以这里不再重复校验。
func (a *Admin) serveAPI(w http.ResponseWriter, r *http.Request, p string) {
	switch {
	case p == "/api/overview" && r.Method == http.MethodGet:
		a.handleOverview(w, r)
	case p == "/api/activity" && r.Method == http.MethodGet:
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		writeJSON(w, http.StatusOK, map[string]any{"items": a.Activity.List(limit)})
	case p == "/api/roots" && r.Method == http.MethodGet:
		a.handleRoots(w, r)
	case p == "/api/password" && r.Method == http.MethodPost:
		a.handlePassword(w, r)
	case p == "/api/buckets":
		switch r.Method {
		case http.MethodGet:
			a.handleListBuckets(w, r)
		case http.MethodPost:
			a.handleCreateBucket(w, r)
		default:
			methodNotAllowed(w)
		}
	case p == "/api/keys":
		switch r.Method {
		case http.MethodGet:
			a.handleListKeys(w, r)
		case http.MethodPost:
			a.handleCreateKey(w, r)
		default:
			methodNotAllowed(w)
		}
	case p == "/api/backup" && r.Method == http.MethodGet:
		a.handleBackup(w, r)
	case p == "/api/shared-folders" && r.Method == http.MethodGet:
		a.handleSharedFolders(w, r)
	case p == "/api/settings":
		switch r.Method {
		case http.MethodGet:
			a.handleGetSettings(w, r)
		case http.MethodPatch, http.MethodPut:
			a.handlePatchSettings(w, r)
		default:
			methodNotAllowed(w)
		}
	case p == "/api/presign" && r.Method == http.MethodPost:
		a.handlePresign(w, r)
	default:
		parts := splitAPI(p)
		// /api/keys/{access}
		if len(parts) == 2 && parts[0] == "keys" {
			switch r.Method {
			case http.MethodDelete:
				a.handleDeleteKey(w, r, parts[1])
			case http.MethodPatch:
				a.handlePatchKey(w, r, parts[1])
			default:
				methodNotAllowed(w)
			}
			return
		}
		// /api/buckets/{name}/...
		if len(parts) >= 3 && parts[0] == "buckets" {
			name := parts[1]
			switch {
			case len(parts) == 3 && parts[2] == "objects" && r.Method == http.MethodGet:
				a.handleListObjects(w, r, name)
			case len(parts) == 3 && parts[2] == "object":
				switch r.Method {
				case http.MethodGet:
					a.handleGetObject(w, r, name)
				case http.MethodDelete:
					a.handleDeleteObject(w, r, name)
				default:
					methodNotAllowed(w)
				}
			case len(parts) == 3 && parts[2] == "archive" && r.Method == http.MethodGet:
				a.handleArchiveBucket(w, r, name)
			case len(parts) == 3 && parts[2] == "upload" && r.Method == http.MethodPost:
				a.handleUpload(w, r, name)
			case len(parts) == 3 && parts[2] == "policy" && r.Method == http.MethodPatch:
				a.handlePatchPolicy(w, r, name)
			case len(parts) == 3 && parts[2] == "presign" && r.Method == http.MethodPost:
				a.handleObjectPresign(w, r, name)
			default:
				http.NotFound(w, r)
			}
			return
		}
		if len(parts) == 2 && parts[0] == "buckets" {
			switch r.Method {
			case http.MethodDelete:
				a.handleDeleteBucket(w, r, parts[1])
				return
			case http.MethodPatch:
				a.handlePatchBucket(w, r, parts[1])
				return
			}
		}
		http.NotFound(w, r)
	}
}

func splitAPI(p string) []string {
	p = strings.TrimPrefix(p, "/api/")
	p = strings.Trim(p, "/")
	if p == "" {
		return nil
	}
	return strings.Split(p, "/")
}

func (a *Admin) handleOverview(w http.ResponseWriter, r *http.Request) {
	stats, err := a.Store.Stats()
	if err != nil {
		writeErr(w, err)
		return
	}
	buckets, _ := a.Store.ListBuckets()
	keys, _ := a.Store.ListKeys()
	enabled := 0
	for _, k := range keys {
		if k.Enabled {
			enabled++
		}
	}
	ident := identityFrom(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"version":        version.Version,
		"startedAt":      a.Started,
		"uptimeSeconds":  int64(time.Since(a.Started).Seconds()),
		"region":         a.effectiveRegion(),
		"port":           a.Cfg.Port,
		"dataDir":        a.Cfg.DataDir,
		"gatewayPrefix":  a.Cfg.GatewayPrefix,
		"deployment":     a.Cfg.Deployment(),
		"endpoint":       a.endpoint(r),
		"publicEndpoint": a.publicEndpoint(),
		"lanAddresses":   a.lanAddresses(),
		"stats": map[string]any{
			"buckets":      stats.Buckets,
			"objects":      stats.Objects,
			"size":         stats.Size,
			"uploads":      stats.Uploads,
			"storageFree":  stats.StorageFree,
			"storageTotal": stats.StorageTotal,
		},
		"keys":             map[string]any{"total": len(keys), "enabled": enabled},
		"bucketsPreview":   previewBuckets(buckets),
		"requestsLastHour": a.Activity.CountLast(time.Hour),
		"user":             map[string]any{"name": ident.Name, "uid": ident.UID},
	})
}

func previewBuckets(bs []store.Bucket) []map[string]any {
	out := make([]map[string]any, 0, len(bs))
	for i, b := range bs {
		if i >= 5 {
			break
		}
		out = append(out, map[string]any{"name": b.Name, "created": b.Created, "policy": b.Policy})
	}
	return out
}

func (a *Admin) handleListBuckets(w http.ResponseWriter, r *http.Request) {
	buckets, err := a.Store.ListBuckets()
	if err != nil {
		writeErr(w, err)
		return
	}
	items := make([]map[string]any, 0, len(buckets))
	for _, b := range buckets {
		count, size := a.Store.BucketUsage(b.Name)
		items = append(items, map[string]any{
			"name": b.Name, "created": b.Created, "policy": b.Policy,
			"size": size, "objects": count, "rootPath": b.RootPath,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (a *Admin) handleCreateBucket(w http.ResponseWriter, r *http.Request) {
	if !a.requireRecentAuth(w, r) {
		return
	}
	var body struct {
		Name     string `json:"name"`
		RootPath string `json:"rootPath"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	b, err := a.Store.CreateBucketAt(strings.TrimSpace(body.Name), body.RootPath)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrInvalidBucketName):
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "桶名称需为 3-63 位小写字母、数字、点或连字符，且以字母或数字开头结尾。"})
		case errors.Is(err, store.ErrRootPathInUse):
			writeJSON(w, http.StatusConflict, map[string]any{"error": "该目录已绑定到其他存储桶，请选择另一个目录。"})
		case errors.Is(err, store.ErrInvalidRootPath):
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "目录不可用：" + err.Error() + "。请确认目录存在且已授权给应用。"})
		case strings.Contains(err.Error(), "exists"):
			writeJSON(w, http.StatusConflict, map[string]any{"error": "同名存储桶已存在。"})
		default:
			writeErr(w, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"bucket": b})
}

// handleRoots 列出 OSS_ROOTS 下的一级目录，供前端渲染成可选挂载点。
// 与 handleSharedFolders（飞牛开放 API）的区别：这里读的是容器内挂载，
// 不依赖任何宿主 API，Docker 版靠它。
func (a *Admin) handleRoots(w http.ResponseWriter, r *http.Request) {
	base := a.Cfg.RootsDir
	if base == "" {
		writeJSON(w, http.StatusOK, map[string]any{
			"available": false, "base": "", "paths": []any{},
			"error": "未配置 OSS_ROOTS",
		})
		return
	}
	entries, err := os.ReadDir(base)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"available": false, "base": base, "paths": []any{},
			"error": "无法读取 " + base + "：" + err.Error(),
		})
		return
	}
	used := map[string]string{}
	if buckets, err := a.Store.ListBuckets(); err == nil {
		for _, b := range buckets {
			if b.RootPath != "" {
				used[filepath.Clean(b.RootPath)] = b.Name
			}
		}
	}
	out := make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		p := filepath.Join(base, e.Name())
		out = append(out, map[string]any{
			"path":    p,
			"name":    e.Name(),
			"boundTo": used[filepath.Clean(p)],
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"available": true, "base": base, "paths": out,
	})
}

// handleSharedFolders reports which folders the host has authorised for the app.
// It is diagnostic only: a missing token or socket must not break the console,
// so failures are returned as data with available=false.
func (a *Admin) handleSharedFolders(w http.ResponseWriter, r *http.Request) {
	paths, err := trimapi.SharedFolders(r.Context(), "oneoss")
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"available": false,
			"paths":     []string{},
			"error":     err.Error(),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"available": true,
		"paths":     paths,
	})
}

// handleBackup streams a downloadable backup. scope=meta is the consistent
// bbolt snapshot alone (a few hundred KB, enough to recover buckets and keys);
// scope=full adds every stored object and pending upload.
//
// Buckets bound to a user folder are not included: their files live outside the
// data volume and already belong to the user, so they are backed up as folders.
func (a *Admin) handleBackup(w http.ResponseWriter, r *http.Request) {
	scope := r.URL.Query().Get("scope")
	if scope == "" {
		scope = "full"
	}
	stamp := time.Now().Format("20060102-150405")

	switch scope {
	case "meta":
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": "oneoss-meta-" + stamp + ".db"}))
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		_ = a.Store.WriteSnapshot(w)
		return
	case "full":
	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "scope 只能是 meta 或 full。"})
		return
	}

	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": "oneoss-backup-" + stamp + ".tar.gz"}))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	gz := gzip.NewWriter(w)
	defer gz.Close()
	tw := tar.NewWriter(gz)

	// The snapshot has no known length up front, so buffer it once. meta.db is
	// small; object blobs are streamed straight from disk.
	snap, err := os.CreateTemp("", "oneoss-meta-*.db")
	if err != nil {
		return
	}
	defer os.Remove(snap.Name())
	if err := a.Store.WriteSnapshot(snap); err != nil {
		snap.Close()
		return
	}
	info, err := snap.Stat()
	if err != nil {
		snap.Close()
		return
	}
	if _, err := snap.Seek(0, io.SeekStart); err != nil {
		snap.Close()
		return
	}
	err = addTarFile(tw, "meta.db", info.Size(), info.ModTime(), snap)
	snap.Close()
	if err != nil {
		return
	}

	root := a.Store.DataDir()
	for _, dir := range []string{"objects", "uploads"} {
		_ = filepath.WalkDir(filepath.Join(root, dir), func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return nil
			}
			rel, rerr := filepath.Rel(root, p)
			if rerr != nil {
				return nil
			}
			name := filepath.ToSlash(rel)
			if d.IsDir() {
				_ = tw.WriteHeader(&tar.Header{Name: name + "/", Typeflag: tar.TypeDir, Mode: 0o755, ModTime: time.Now()})
				return nil
			}
			// Objects are installed by rename, so a file that disappears here
			// was deleted mid-backup; skipping it keeps the archive readable.
			f, oerr := os.Open(p)
			if oerr != nil {
				return nil
			}
			st, serr := f.Stat()
			if serr != nil {
				f.Close()
				return nil
			}
			_ = addTarFile(tw, name, st.Size(), st.ModTime(), f)
			f.Close()
			return nil
		})
	}

	if err := tw.Close(); err != nil {
		return
	}
	_ = gz.Close()
}

func addTarFile(tw *tar.Writer, name string, size int64, mod time.Time, body io.Reader) error {
	h := &tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: size, ModTime: mod}
	if err := tw.WriteHeader(h); err != nil {
		return err
	}
	_, err := io.Copy(tw, body)
	return err
}

// handlePatchBucket re-points a bucket at another folder. Files never move:
// after restoring a data volume on a new NAS the folder usually has a different
// path, and this is how the bucket is reconnected to it.
func (a *Admin) handlePatchBucket(w http.ResponseWriter, r *http.Request, name string) {
	if !a.requireRecentAuth(w, r) {
		return
	}
	var body struct {
		RootPath *string `json:"rootPath"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if body.RootPath == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "缺少 rootPath；传入空字符串表示改回应用数据卷。"})
		return
	}
	b, err := a.Store.SetBucketRoot(name, *body.RootPath)
	switch {
	case err == nil:
	case errors.Is(err, store.ErrBucketNotFound):
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "存储桶不存在。"})
		return
	case errors.Is(err, store.ErrRootPathInUse):
		writeJSON(w, http.StatusConflict, map[string]any{"error": "该目录已绑定到其他存储桶，请选择另一个目录。"})
		return
	case errors.Is(err, store.ErrInvalidRootPath):
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "目录不可用：" + err.Error() + "。请确认目录存在且已授权给应用。"})
		return
	default:
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"bucket": b})
}

func (a *Admin) handleDeleteBucket(w http.ResponseWriter, r *http.Request, name string) {
	if !a.requireRecentAuth(w, r) {
		return
	}
	err := a.Store.DeleteBucket(name)
	switch err {
	case nil:
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	case store.ErrBucketNotFound:
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "存储桶不存在。"})
	case store.ErrBucketNotEmpty:
		writeJSON(w, http.StatusConflict, map[string]any{"error": "存储桶非空，请先删除其中的对象。"})
	default:
		writeErr(w, err)
	}
}

func (a *Admin) handlePatchPolicy(w http.ResponseWriter, r *http.Request, name string) {
	var body struct {
		Policy string `json:"policy"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if body.Policy != "private" && body.Policy != "public-read" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "策略只能是 private 或 public-read。"})
		return
	}
	if err := a.Store.SetBucketPolicy(name, body.Policy); err != nil {
		if err == store.ErrBucketNotFound {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "存储桶不存在。"})
			return
		}
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "policy": body.Policy})
}

func (a *Admin) handleListObjects(w http.ResponseWriter, r *http.Request, bucket string) {
	q := r.URL.Query()
	prefix := q.Get("prefix")
	delimiter := q.Get("delimiter")
	after := q.Get("after")
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 || limit > 1000 {
		limit = 500
	}
	res, err := a.Store.ListObjects(bucket, prefix, delimiter, after, limit)
	if err != nil {
		if err == store.ErrBucketNotFound {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "存储桶不存在。"})
			return
		}
		writeErr(w, err)
		return
	}
	next := ""
	if res.IsTruncated && len(res.Objects) > 0 {
		next = res.Objects[len(res.Objects)-1].Key
	}
	items := make([]map[string]any, 0, len(res.Objects))
	for _, o := range res.Objects {
		items = append(items, map[string]any{
			"key": o.Key, "size": o.Size, "etag": o.ETag,
			"modified": o.ModTime, "contentType": o.ContentType,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items": items, "prefixes": res.CommonPrefixes,
		"prefix": prefix, "truncated": res.IsTruncated, "next": next,
	})
}

func (a *Admin) handleGetObject(w http.ResponseWriter, r *http.Request, bucket string) {
	key := r.URL.Query().Get("key")
	f, o, err := a.Store.OpenObject(bucket, key)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "对象不存在。"})
		return
	}
	defer f.Close()
	if r.URL.Query().Get("meta") == "1" {
		writeJSON(w, http.StatusOK, map[string]any{"object": o})
		return
	}
	w.Header().Set("Content-Type", o.ContentType)
	w.Header().Set("ETag", `"`+o.ETag+`"`)
	if r.URL.Query().Get("download") == "1" {
		// FormatMediaType escapes non-ASCII names as filename*=utf-8''…, which
		// keeps Chinese object names from turning into mojibake.
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": path.Base(o.Key)}))
	}
	http.ServeContent(w, r, o.Key, o.ModTime, f)
}

// handleArchiveBucket streams a bucket (or one prefix inside it) as a zip.
// The console only loads 500 rows at a time, so this is the only way to hand a
// user a complete copy without asking them to install an S3 client.
func (a *Admin) handleArchiveBucket(w http.ResponseWriter, r *http.Request, bucket string) {
	if _, err := a.Store.GetBucket(bucket); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "存储桶不存在。"})
		return
	}
	prefix := r.URL.Query().Get("prefix")
	fileName := bucket + ".zip"
	if trimmed := strings.Trim(prefix, "/"); trimmed != "" {
		fileName = path.Base(trimmed) + ".zip"
	}
	// A zip is streamed, so its length is unknown up front and the browser
	// cannot show a progress bar. Keep it out of caches either way.
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": fileName}))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	zw := zip.NewWriter(w)
	defer zw.Close()

	after := ""
	for {
		res, err := a.Store.ListObjects(bucket, prefix, "", after, 500)
		if err != nil {
			// Headers are already sent, so the only honest signal left is to
			// stop writing: the archive ends truncated instead of looking big.
			return
		}
		for _, o := range res.Objects {
			if err := writeZipEntry(zw, a.Store, bucket, o); err != nil {
				// An object can vanish between the listing and the read. Skip
				// it rather than failing the whole download.
				continue
			}
		}
		if !res.IsTruncated || len(res.Objects) == 0 {
			return
		}
		after = res.Objects[len(res.Objects)-1].Key
	}
}

func writeZipEntry(zw *zip.Writer, st *store.Store, bucket string, o store.Object) error {
	f, meta, err := st.OpenObject(bucket, o.Key)
	if err != nil {
		return err
	}
	defer f.Close()
	h := &zip.FileHeader{Name: o.Key, Method: zip.Deflate, Modified: meta.ModTime}
	h.SetMode(0o644)
	dst, err := zw.CreateHeader(h)
	if err != nil {
		return err
	}
	_, err = io.Copy(dst, f)
	return err
}

func (a *Admin) handleDeleteObject(w http.ResponseWriter, r *http.Request, bucket string) {
	key := r.URL.Query().Get("key")
	if _, err := a.Store.DeleteObject(bucket, key); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (a *Admin) handleUpload(w http.ResponseWriter, r *http.Request, bucket string) {
	if _, err := a.Store.GetBucket(bucket); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "存储桶不存在。"})
		return
	}
	// Allow generous admin uploads but never buffer the whole object in memory.
	r.Body = http.MaxBytesReader(w, r.Body, 64<<30)
	reader, err := r.MultipartReader()
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "请使用 multipart/form-data 上传。"})
		return
	}
	prefix := r.URL.Query().Get("prefix")
	key := ""
	var filePart io.Reader
	contentType := "application/octet-stream"
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "读取上传内容失败。"})
			return
		}
		name := part.FormName()
		if name == "key" {
			raw, _ := io.ReadAll(io.LimitReader(part, 4096))
			key = string(raw)
			continue
		}
		if name == "file" {
			filePart = part
			if part.FileName() != "" {
				key = part.FileName()
			}
			if ct := part.Header.Get("Content-Type"); ct != "" {
				contentType = ct
			}
			break
		}
	}
	if filePart == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "缺少 file 字段。"})
		return
	}
	key = strings.TrimPrefix(path.Clean("/"+key), "/")
	if key == "" || key == "." || strings.HasSuffix(key, "/") {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "对象名称无效。"})
		return
	}
	key = prefix + key
	if !store.ValidObjectKey(key) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "对象名称无效。"})
		return
	}
	tmp, err := a.Store.TempFile()
	if err != nil {
		writeErr(w, err)
		return
	}
	tmpName := tmp.Name()
	defer func() {
		tmp.Close()
		_ = removeFile(tmpName)
	}()
	h := md5.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), filePart)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "上传中断：" + err.Error()})
		return
	}
	if err := tmp.Close(); err != nil {
		writeErr(w, err)
		return
	}
	meta := store.Object{
		Key: key, Size: n, ETag: fmt.Sprintf("%x", h.Sum(nil)),
		ModTime: time.Now().UTC(), ContentType: contentType, StorageClass: "STANDARD",
	}
	if err := a.Store.SaveObjectFile(bucket, meta, tmpName); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": meta})
}

func (a *Admin) handleListKeys(w http.ResponseWriter, r *http.Request) {
	keys, err := a.Store.ListKeys()
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": keys})
}

func (a *Admin) handleCreateKey(w http.ResponseWriter, r *http.Request) {
	if !a.requireRecentAuth(w, r) {
		return
	}
	var body struct {
		Label    string   `json:"label"`
		Buckets  []string `json:"buckets"`
		ReadOnly bool     `json:"readOnly"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body)
	buckets, err := a.validateKeyBuckets(body.Buckets)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	k, err := a.Store.CreateKeyScoped(strings.TrimSpace(body.Label), buckets, body.ReadOnly)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"key": k})
}

// validateKeyBuckets drops duplicates and rejects names that no longer exist, so
// a key can never be scoped to a bucket that is not there.
func (a *Admin) validateKeyBuckets(in []string) ([]string, error) {
	out := make([]string, 0, 1)
	seen := make(map[string]bool, len(in))
	for _, b := range in {
		b = strings.TrimSpace(b)
		if b == "" || seen[b] {
			continue
		}
		if _, err := a.Store.GetBucket(b); err != nil {
			return nil, fmt.Errorf("存储桶不存在：%s", b)
		}
		seen[b] = true
		out = append(out, b)
	}
	if len(out) > 1 {
		return nil, fmt.Errorf("一个访问密钥只能绑定一个存储桶；需要访问全部桶时请不要选择。")
	}
	return out, nil
}

func (a *Admin) handlePatchKey(w http.ResponseWriter, r *http.Request, access string) {
	if !a.requireRecentAuth(w, r) {
		return
	}
	var body struct {
		Enabled  *bool     `json:"enabled"`
		Buckets  *[]string `json:"buckets"`
		ReadOnly *bool     `json:"readOnly"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if body.Enabled != nil {
		if err := a.Store.SetKeyEnabled(access, *body.Enabled); err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "访问密钥不存在。"})
			return
		}
	}
	if body.Buckets != nil || body.ReadOnly != nil {
		k, err := a.Store.GetKey(access)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "访问密钥不存在。"})
			return
		}
		buckets := k.Buckets
		readOnly := k.ReadOnly
		if body.Buckets != nil {
			buckets, err = a.validateKeyBuckets(*body.Buckets)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
				return
			}
		}
		if body.ReadOnly != nil {
			readOnly = *body.ReadOnly
		}
		if err := a.Store.SetKeyScope(access, buckets, readOnly); err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "访问密钥不存在。"})
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (a *Admin) handleDeleteKey(w http.ResponseWriter, r *http.Request, access string) {
	if !a.requireRecentAuth(w, r) {
		return
	}
	if err := a.Store.DeleteKey(access); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (a *Admin) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	settings, err := a.Store.Settings()
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"settings": settings,
		"network": map[string]any{
			"port": a.Cfg.Port, "region": pick(settings.Region, a.Cfg.Region),
			"gatewayPrefix": a.Cfg.GatewayPrefix, "endpoint": a.endpoint(r),
			"lanAddresses": lanIPv4s(), "dataDir": a.Cfg.DataDir,
		},
		"runtime": a.runtimeInfo(settings),
		"startup": a.startupInfo(),
	})
}

func (a *Admin) handlePatchSettings(w http.ResponseWriter, r *http.Request) {
	if !a.requireRecentAuth(w, r) {
		return
	}
	var body struct {
		CORSOrigins    *[]string `json:"corsOrigins"`
		MaxUploadSize  *int64    `json:"maxUploadSize"`
		PublicEndpoint *string   `json:"publicEndpoint"`
		Region         *string   `json:"region"`
		LogLevel       *string   `json:"logLevel"`
		DeleteMode     *string   `json:"deleteMode"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	settings, err := a.Store.Settings()
	if err != nil {
		writeErr(w, err)
		return
	}
	if body.CORSOrigins != nil {
		var cleaned []string
		for _, o := range *body.CORSOrigins {
			o = strings.TrimSpace(o)
			if o != "" {
				cleaned = append(cleaned, o)
			}
		}
		if len(cleaned) == 0 {
			cleaned = []string{}
		}
		settings.CORSOrigins = cleaned
	}
	if body.MaxUploadSize != nil {
		settings.MaxUploadSize = *body.MaxUploadSize
	}
	if body.PublicEndpoint != nil {
		settings.PublicEndpoint = strings.TrimRight(strings.TrimSpace(*body.PublicEndpoint), "/")
	}
	if body.Region != nil {
		v, err := normalizeRegion(*body.Region)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error": err.Error(), "code": "invalid_region",
			})
			return
		}
		settings.Region = v
	}
	if body.LogLevel != nil {
		v := strings.ToLower(strings.TrimSpace(*body.LogLevel))
		switch v {
		case "", "debug", "info", "warn", "error":
			settings.LogLevel = v
		default:
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error": "日志级别只能是 debug / info / warn / error", "code": "invalid_log_level",
			})
			return
		}
	}
	if body.DeleteMode != nil {
		v := strings.ToLower(strings.TrimSpace(*body.DeleteMode))
		switch v {
		case "", "delete", "trash":
			settings.DeleteMode = v
		default:
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error": "删除模式只能是 delete（直接删）或 trash（移入 .trash）",
				"code":  "invalid_delete_mode",
			})
			return
		}
	}
	if err := a.Store.SaveSettings(settings); err != nil {
		writeErr(w, err)
		return
	}
	a.applyRuntimeSettings(settings)
	writeJSON(w, http.StatusOK, map[string]any{
		"settings": settings,
		"runtime":  a.runtimeInfo(settings),
		"startup":  a.startupInfo(),
	})
}

// ---------------------------------------------------------------- 运行时参数

// pick 返回后台设置值（非空即覆盖），否则回落到环境变量 / 配置文件。
func pick(override, fallback string) string {
	if override != "" {
		return override
	}
	return fallback
}

func sourceOf(override string) string {
	if override != "" {
		return "settings"
	}
	return "env"
}

// normalizeRegion 校验 region。空串表示"清除覆盖"，回落到 env。
func normalizeRegion(v string) (string, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return "", nil
	}
	if len(v) > 64 {
		return "", errors.New("Region 最多 64 个字符")
	}
	for _, r := range v {
		ok := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-'
		if !ok {
			return "", errors.New("Region 只能包含小写字母、数字和连字符")
		}
	}
	return v, nil
}

// effectiveRegion 返回当前生效的 region：后台设置优先，其次 env / 配置文件。
// 签名、预签名与页面展示都必须读这一个来源，否则改了后台值会出现
// "页面显示新 region、签名仍用旧 region" 的错位。
func (a *Admin) effectiveRegion() string {
	s, err := a.Store.Settings()
	if err != nil {
		return a.Cfg.Region
	}
	return pick(s.Region, a.Cfg.Region)
}

// runtimeInfo 描述可热改参数的生效值与来源，供设置页渲染。
// 每个键都是 {value, source} 同一种形状，前端不必为不同字段写不同解析。
func (a *Admin) runtimeInfo(s store.Settings) map[string]any {
	return map[string]any{
		"region":     map[string]any{"value": pick(s.Region, a.Cfg.Region), "source": sourceOf(s.Region)},
		"logLevel":   map[string]any{"value": pick(s.LogLevel, a.Cfg.LogLevel), "source": sourceOf(s.LogLevel)},
		"deleteMode": map[string]any{"value": pick(s.DeleteMode, a.Cfg.DeleteMode), "source": sourceOf(s.DeleteMode)},
	}
}

// startupInfo 是进程启动时绑定的参数，只读。
//
// 端口不放进 runtime：容器内进程无法改宿主机端口映射，后台填了也只会
// 让管理端失联，所以只展示、不提供编辑入口。
func (a *Admin) startupInfo() map[string]any {
	return map[string]any{
		"port":          a.Cfg.Port,
		"adminAddr":     a.Cfg.AdminAddr,
		"adminAuthMode": a.Cfg.AdminAuthMode,
		"dataDir":       a.Cfg.DataDir,
		"rootsDir":      a.Cfg.RootsDir,
	}
}

// applyRuntimeSettings 把落库后的参数推给各组件，做到免重启生效。
func (a *Admin) applyRuntimeSettings(s store.Settings) {
	if a.SetRegion != nil {
		a.SetRegion(pick(s.Region, a.Cfg.Region))
	}
	if a.LevelVar != nil {
		a.LevelVar.Set(config.SlogLevel(pick(s.LogLevel, a.Cfg.LogLevel)))
	}
	a.Store.SetDeleteMode(pick(s.DeleteMode, a.Cfg.DeleteMode))
}

func (a *Admin) handlePresign(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Bucket   string `json:"bucket"`
		Key      string `json:"key"`
		Method   string `json:"method"`
		Expires  int    `json:"expires"`
		Endpoint string `json:"endpoint"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	a.presign(w, r, body.Bucket, body.Key, body.Method, body.Expires, body.Endpoint)
}

func (a *Admin) handleObjectPresign(w http.ResponseWriter, r *http.Request, bucket string) {
	var body struct {
		Key      string `json:"key"`
		Method   string `json:"method"`
		Expires  int    `json:"expires"`
		Endpoint string `json:"endpoint"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	a.presign(w, r, bucket, body.Key, body.Method, body.Expires, body.Endpoint)
}

func (a *Admin) presign(w http.ResponseWriter, r *http.Request, bucket, key, method string, expires int, endpoint string) {
	if _, err := a.Store.GetBucket(bucket); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "存储桶不存在。"})
		return
	}
	if !store.ValidObjectKey(key) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "对象名称无效。"})
		return
	}
	if method == "" {
		method = http.MethodGet
	}
	if method != http.MethodGet && method != http.MethodPut {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "只支持 GET 或 PUT 分享链接。"})
		return
	}
	if expires <= 0 || expires > 604800 {
		expires = 3600
	}
	keys, _ := a.Store.ListKeys()
	var chosen *store.APIKey
	for i := range keys {
		k := &keys[i]
		if !k.Enabled || !k.AllowsBucket(bucket) {
			continue
		}
		if k.ReadOnly && method != http.MethodGet {
			continue
		}
		chosen = k
		break
	}
	if chosen == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "没有同时满足该存储桶与请求方法的启用密钥，请调整密钥范围。"})
		return
	}
	base := endpoint
	if base == "" {
		base = a.publicEndpoint()
	}
	if base == "" {
		base = a.endpoint(r)
	}
	link, err := s3.Presign(method, base, bucket, key, a.effectiveRegion(), chosen.AccessKey, chosen.SecretKey, time.Duration(expires)*time.Second)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "生成分享链接失败：" + err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"url": link, "method": method, "expires": expires})
}

// endpoint returns the address clients should use for the S3 API. A configured
// public endpoint wins; otherwise the console shows the NAS LAN address on the
// S3 port, because the browser host is the gateway domain which does not serve
// the S3 listener. The S3 API is plain HTTP unless a reverse proxy fronts it.
// publicEndpoint 返回生效的对外地址（env 优先于运行时设置）。
func (a *Admin) publicEndpoint() string {
	if a.Cfg.PublicEndpoint != "" {
		return a.Cfg.PublicEndpoint
	}
	settings, _ := a.Store.Settings()
	return settings.PublicEndpoint
}

// lanAddresses 返回可供展示的局域网地址。
//
// 容器里的网卡地址（172.17-31.x）只有宿主机和同网络容器能访问，
// 展示出来只会误导，因此 Docker 版直接返回空。
func (a *Admin) lanAddresses() []string {
	if a.Cfg.Deployment() == "docker" {
		return nil
	}
	return lanIPv4s()
}

// hostOnly 去掉端口与 IPv6 方括号。
func hostOnly(h string) string {
	if host, _, err := net.SplitHostPort(h); err == nil {
		return strings.Trim(host, "[]")
	}
	return strings.Trim(h, "[]")
}

// isLoopbackHost 判断主机名是否是本机回环（含 localhost）。
func isLoopbackHost(h string) bool {
	if h == "" {
		return true
	}
	if strings.EqualFold(h, "localhost") {
		return true
	}
	if ip := net.ParseIP(h); ip != nil && ip.IsLoopback() {
		return true
	}
	return false
}

// endpoint 返回客户端应该使用的 S3 地址。
//
// 优先级：显式配置的公网地址 > 浏览器实际访问的主机名（仅 Docker）> 本机网卡地址。
//
// 容器里的 lanIPv4() 探测到的是容器自己的 veth（172.17-31.x），
// 局域网其他设备访问不了；此时用浏览器请求里的 Host 才正确。
func (a *Admin) endpoint(r *http.Request) string {
	// 环境变量是部署时显式声明的对外地址，优先级高于管理端里改的运行时设置。
	if a.Cfg.PublicEndpoint != "" {
		return a.Cfg.PublicEndpoint
	}
	settings, _ := a.Store.Settings()
	if settings.PublicEndpoint != "" {
		return settings.PublicEndpoint
	}
	if a.Cfg.Deployment() == "docker" {
		if host := hostOnly(r.Host); !isLoopbackHost(host) {
			return fmt.Sprintf("http://%s:%d", host, a.Cfg.Port)
		}
	}
	if ip := lanIPv4(); ip != "" {
		return fmt.Sprintf("http://%s:%d", ip, a.Cfg.Port)
	}
	host := hostOnly(r.Host)
	if host == "" {
		host = "127.0.0.1"
	}
	return fmt.Sprintf("http://%s:%d", host, a.Cfg.Port)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, err error) {
	writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
}

func writeMethodNotAllowed(w http.ResponseWriter) {
	writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "请求方法不支持。"})
}

var methodNotAllowed = writeMethodNotAllowed

func decodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(v); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "请求内容不是有效的 JSON。"})
		return false
	}
	return true
}

func removeFile(name string) error {
	return os.Remove(name)
}

// assetName maps a request path such as /assets/app.js to a name inside the
// embedded assets directory.
func assetName(cleanPath string) string {
	name := strings.TrimPrefix(cleanPath, "/")
	name = strings.TrimPrefix(name, "assets/")
	return name
}
