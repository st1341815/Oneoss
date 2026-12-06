package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"oneoss/internal/admin"
	"oneoss/internal/config"
	"oneoss/internal/s3"
	"oneoss/internal/store"
	"oneoss/internal/version"
)

func main() {
	var (
		configPath = flag.String("config", config.ConfigPath(), "path to oss.json")
		showVer    = flag.Bool("version", false, "print version and exit")
	)
	flag.Parse()
	if *showVer {
		fmt.Println(version.Version)
		return
	}
	cfg, err := config.Load(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "load config: %v\n", err)
		os.Exit(1)
	}
	if err := cfg.Validate(); err != nil {
		fmt.Fprintf(os.Stderr, "invalid config: %v\n", err)
		os.Exit(1)
	}
	// 级别用 LevelVar 而不是固定值：后台改日志级别要免重启生效，
	// 而 slog 的 LevelVar 本来就是并发安全的。
	levelVar := new(slog.LevelVar)
	levelVar.Set(config.SlogLevel(cfg.LogLevel))
	logger := newLogger(levelVar)
	slog.SetDefault(logger)

	// OSS_DEV 会跳过所有认证（loopback 视为管理员）。容器里没有任何
	// "loopback"概念可言——bridge 网络的 RemoteAddr 是网关 IP——所以
	// 这个开关在容器内直接禁用，避免有人照抄开发文档把管理端裸奔出去。
	if cfg.DevMode {
		if _, err := os.Stat("/.dockerenv"); err == nil {
			logger.Error("OSS_DEV=1 在容器内被禁用：它会跳过所有认证，" +
				"请改用 OSS_ADMIN_AUTH=basic 并设置 OSS_ADMIN_PASSWORD")
			os.Exit(1)
		}
	}

	// 数据目录必须是本地文件系统：bbolt 的 flock 在 NFS/SMB 上不可靠，
	// 并发写会静默损坏 meta.db。这一步在 Open 之前，避免先建库再报错。
	if err := store.CheckDataDir(cfg.DataDir, cfg.AllowNetworkFS); err != nil {
		logger.Error("数据目录不可用", "error", err)
		os.Exit(1)
	}

	st, err := store.Open(cfg.DataDir)
	if err != nil {
		if errors.Is(err, store.ErrDataDirBusy) {
			logger.Error("数据目录已被另一个 oneoss 实例占用",
				"dataDir", cfg.DataDir,
				"hint", "bbolt 是单写者：同一数据卷不能起两个容器或进程")
		} else {
			logger.Error("打开数据存储失败", "error", err, "dataDir", cfg.DataDir)
		}
		os.Exit(1)
	}
	defer st.Close()

	// 目录桶挂网络盘是合理用法，只提示不阻断。
	if cfg.RootsDir != "" {
		store.WarnRoots(cfg.RootsDir, logger)
	}

	// 目录白名单必须在任何建桶请求之前生效。
	st.SetRootAllow(cfg.EffectiveRootAllow())

	// 运行时参数：后台设置优先，env 兜底（DB > env > 默认）。
	// 读失败不阻断启动——设置损坏时用 env 值照常服务，比拒绝启动好。
	runtimeSettings, err := st.Settings()
	if err != nil {
		logger.Warn("读取后台设置失败，本次全部使用环境变量", "error", err)
		runtimeSettings = store.DefaultSettings()
	}
	deleteMode := runtimeSettings.DeleteMode
	if deleteMode == "" {
		deleteMode = cfg.DeleteMode
	}
	st.SetDeleteMode(deleteMode)
	if runtimeSettings.LogLevel != "" {
		levelVar.Set(config.SlogLevel(runtimeSettings.LogLevel))
	}
	region := runtimeSettings.Region
	if region == "" {
		region = cfg.Region
	}

	if err := bootstrapKey(st, cfg, logger); err != nil {
		logger.Error("引导访问密钥失败", "error", err)
		os.Exit(1)
	}

	started := time.Now()
	activity := admin.NewActivity(500)
	// region 支持后台改：签名、GetBucketLocation 与预签名都读同一个
	// atomic 值，改完立即生效，不需要重启进程。
	regionVal := new(atomic.Value)
	regionVal.Store(region)
	s3Server := &s3.Server{
		Store: st, Region: region, Logger: logger,
		RegionFn: func() string {
			v, _ := regionVal.Load().(string)
			return v
		},
		OnRequest: activity.Add,
	}
	// 认证在启动阶段构造：配置非法（空密码、短 token、未知模式）
	// 会让进程直接退出，而不是等到第一个请求才发现。
	//
	// 未监听 TCP 管理端时（fpk 版走 Unix Socket），身份由飞牛网关注入，
	// 此时强制使用 gateway 认证——否则会误判成"basic 但没配密码"。
	authMode := cfg.AdminAuthMode
	if cfg.AdminAddr == "" {
		authMode = "gateway"
	}
	// form 模式下密码存在数据库里，env 只在首次启动时用来初始化。
	if authMode == "form" {
		if created, err := admin.InitPassword(st, cfg.AdminPassword); err != nil {
			logger.Error("初始化管理端密码失败", "error", err)
			os.Exit(1)
		} else if created {
			logger.Info("管理端密码已从环境变量初始化，之后请用界面修改")
		}
		if _, ok, _ := st.AdminPassword(); !ok {
			logger.Error("尚未设置管理端密码：请在 .env 设置 OSS_ADMIN_PASSWORD 完成首次初始化")
			os.Exit(1)
		}
	}

	auth, err := admin.NewAuthenticator(admin.AuthConfig{
		Mode:              authMode,
		User:              cfg.AdminUser,
		Password:          cfg.AdminPassword,
		Token:             cfg.AdminToken,
		DevMode:           cfg.DevMode,
		SessionTTL:        time.Duration(cfg.SessionTTLHours) * time.Hour,
		SessionIdle:       time.Duration(cfg.SessionIdleMinutes) * time.Minute,
		RememberTTL:       time.Duration(cfg.RememberMeDays) * 24 * time.Hour,
		TrustedProxies:    cfg.TrustedProxies,
		ForceSecureCookie: cfg.ForceSecureCookie,
	}, st)
	if err != nil {
		logger.Error("管理端认证配置无效", "error", err)
		os.Exit(1)
	}
	if authMode == "form" {
		logger.Info("管理端会话策略",
			"ttl", fmt.Sprintf("%dh", cfg.SessionTTLHours),
			"idle", fmt.Sprintf("%dm", cfg.SessionIdleMinutes),
			"rememberMe", fmt.Sprintf("%dd", cfg.RememberMeDays),
			"trustedProxies", len(cfg.TrustedProxies))
	}
	adminServer := admin.New(st, cfg, started, activity, auth, logger)
	// 后台改这两个参数时立刻推给对应组件，无需重启。
	adminServer.LevelVar = levelVar
	adminServer.SetRegion = func(v string) { regionVal.Store(v) }

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	errs := make(chan error, 4)
	servers := []*http.Server{}

	tcpAddr := net.JoinHostPort(cfg.ListenHost, fmt.Sprintf("%d", cfg.Port))
	ln, err := net.Listen("tcp", tcpAddr)
	if err != nil {
		logger.Error("listen for S3 traffic", "addr", tcpAddr, "error", err)
		os.Exit(1)
	}
	s3HTTP := &http.Server{
		Handler:           s3Server,
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	servers = append(servers, s3HTTP)
	go func() {
		logger.Info("S3 endpoint listening", "addr", tcpAddr)
		if err := s3HTTP.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errs <- err
		}
	}()

	if cfg.SocketPath != "" {
		if runtime.GOOS == "windows" {
			logger.Warn("unix sockets are not supported on windows; skipping gateway socket", "path", cfg.SocketPath)
		} else {
			_ = os.Remove(cfg.SocketPath)
			if err := os.MkdirAll(dirOf(cfg.SocketPath), 0o755); err != nil {
				logger.Error("create socket directory", "error", err)
				os.Exit(1)
			}
			uln, err := net.Listen("unix", cfg.SocketPath)
			if err != nil {
				logger.Error("listen on gateway socket", "path", cfg.SocketPath, "error", err)
				os.Exit(1)
			}
			_ = os.Chmod(cfg.SocketPath, 0o666)
			adminHTTP := &http.Server{Handler: adminServer, ReadHeaderTimeout: 30 * time.Second}
			servers = append(servers, adminHTTP)
			go func() {
				logger.Info("admin console listening on gateway socket", "path", cfg.SocketPath, "prefix", cfg.GatewayPrefix)
				if err := adminHTTP.Serve(uln); err != nil && !errors.Is(err, http.ErrServerClosed) {
					errs <- err
				}
			}()
		}
	}

	if cfg.AdminAddr != "" {
		aln, err := net.Listen("tcp", cfg.AdminAddr)
		if err != nil {
			logger.Error("listen for admin console", "addr", cfg.AdminAddr, "error", err)
			os.Exit(1)
		}
		adminHTTP := &http.Server{Handler: adminServer, ReadHeaderTimeout: 30 * time.Second}
		servers = append(servers, adminHTTP)
		go func() {
			logger.Info("管理端监听", "addr", cfg.AdminAddr, "auth", cfg.AdminAuthMode)
			if err := adminHTTP.Serve(aln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errs <- err
			}
		}()
	}

	logger.Info("oneoss started", "version", version.Version, "data", cfg.DataDir)
	select {
	case <-ctx.Done():
		logger.Info("shutting down")
	case err := <-errs:
		logger.Error("server stopped", "error", err)
	}
	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelShutdown()
	for _, srv := range servers {
		_ = srv.Shutdown(shutdownCtx)
	}
	if cfg.SocketPath != "" {
		_ = os.Remove(cfg.SocketPath)
	}
}

// newLogger 接受 LevelVar 而不是级别字符串：级别需要在运行期可改。
func newLogger(lv *slog.LevelVar) *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: lv}))
}

func dirOf(p string) string {
	if i := strings.LastIndexAny(p, `/\`); i > 0 {
		return p[:i]
	}
	return "."
}

// bootstrapKey 处理首次启动的访问密钥。
//
// 密钥绝不写进日志：容器场景下 stdout 会被日志驱动落盘到
// /var/lib/docker/containers/*/*.log，max-file 只是轮转不是擦除。
// 因此未预置时改为写一个 0600 的一次性文件，用户读取后自行删除。
func bootstrapKey(st *store.Store, cfg config.Config, logger *slog.Logger) error {
	key, created, err := st.EnsureDefaultKeyWith(cfg.BootstrapAccessKey, cfg.BootstrapSecretKey)
	if err != nil {
		return err
	}
	if !created {
		return nil
	}
	if cfg.BootstrapSecretKey != "" {
		logger.Info("访问密钥已从环境变量引导", "accessKey", key.AccessKey)
		return nil
	}
	path := filepath.Join(cfg.DataDir, ".bootstrap_secret")
	body := fmt.Sprintf(
		"# oneoss 首次启动生成的访问密钥\n"+
			"# 读取后请删除本文件：rm %s\n"+
			"access_key=%s\nsecret_key=%s\n",
		path, key.AccessKey, key.SecretKey)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		return fmt.Errorf("写引导密钥文件失败: %w", err)
	}
	// ZFS / NFSv4 ACL 的 NAS（飞牛、TrueNAS 等）会忽略创建时的 0600，
	// 让新文件继承父目录的 ACL。这里显式再 chmod 一次并校验结果。
	if err := os.Chmod(path, 0o600); err != nil {
		logger.Warn("无法收紧引导密钥文件权限，请读取后立即删除",
			"path", path, "error", err)
	} else if fi, statErr := os.Stat(path); statErr == nil && fi.Mode().Perm() != 0o600 {
		logger.Warn("引导密钥文件权限被文件系统 ACL 覆盖，请读取后立即删除",
			"path", path, "mode", fi.Mode().Perm().String())
	}
	logger.Warn("首次启动：访问密钥已写入文件，读取后请删除",
		"path", path, "accessKey", key.AccessKey)
	return nil
}
