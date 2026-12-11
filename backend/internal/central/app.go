// Package central 是 Central 进程的组合根：加载配置、装配公开与受控内网两套 HTTP 应用、后台任务并管理生命周期。
package central

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	goredis "github.com/redis/go-redis/v9"
	grant "github.com/shipfastlabs/grant/src/go"
	laravel "go.laravel.com"
	"go.laravel.com/cache"
	"go.laravel.com/config"
	"go.laravel.com/db"
	laravelRedis "go.laravel.com/redis"
	"go.laravel.com/routing"

	"wattharbor/internal/central/adminapi"
	"wattharbor/internal/central/internalapi"
	"wattharbor/internal/central/userapi"
	"wattharbor/internal/domain/alert"
	"wattharbor/internal/domain/card"
	"wattharbor/internal/domain/charging"
	"wattharbor/internal/domain/export"
	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/domain/identity/token"
	"wattharbor/internal/domain/payment"
	"wattharbor/internal/domain/refund"
	"wattharbor/internal/integration/paychannel"
	"wattharbor/internal/integration/wechat"
	"wattharbor/internal/platform/diagnostics"
	"wattharbor/internal/platform/httpx"
	"wattharbor/internal/platform/metrics"
	"wattharbor/internal/platform/mysql"
	"wattharbor/internal/platform/outbox"
	"wattharbor/internal/platform/redis"
	"wattharbor/internal/platform/scheduler"
	"wattharbor/internal/platform/server"
	"wattharbor/internal/platform/serviceclient"
	"wattharbor/internal/platform/webstatic"
)

// Config 描述 Central 服务启动所需的环境变量、密钥与运行模式配置。
type Config struct {
	// PublicAddr 为公开 HTTP 监听地址（默认 0.0.0.0:8080）。
	PublicAddr string
	// InternalAddr 为受控内网 HTTP 监听地址（默认 127.0.0.1:8081）。
	InternalAddr string
	// DatabaseURL 为 wattharbor 单库连接串。
	DatabaseURL string
	// DBMaxOpenConns 为单个数据库连接池最大连接数。
	DBMaxOpenConns int
	// RedisCacheURL 为会话与缓存 Redis 连接串。
	RedisCacheURL string
	// RedisStreamURL 为可选的 Outbox Stream Redis 连接串。
	RedisStreamURL string
	// JWTSecret 为用户与管理员共享的 HS256 签名密钥。
	JWTSecret string
	// ServiceToken 为与 Gateway 约定的内网服务令牌。
	ServiceToken string
	// GatewayRemoteURL 为可选的受控 Gateway 内部 HTTP 地址。
	GatewayRemoteURL string
	// LoginMode 控制用户登录渠道（wechat 或 development）。
	LoginMode string
	// PaymentMode 控制支付渠道模式（disabled、simulation 或 wechat）。
	PaymentMode string
	// WechatAppID 与 WechatSecret 为微信小程序登录凭据。
	WechatAppID  string
	WechatSecret string
	// WechatPayment 为微信直连支付商户配置。
	WechatPayment paychannel.WechatConfig
	// ExportDir 为后台异步/同步导出产物根目录，空值回退至系统临时目录。
	ExportDir string
	// WebRoot 为内置前端静态资源目录（包含 admin/ 与 h5/ 子目录）。
	WebRoot string
	// AdminTrustedProxies 为逗号分隔的受可信代理 IP 或 CIDR 列表。
	AdminTrustedProxies string
	// AdminBootstrapUser 与 AdminBootstrapPassword 为空库初始化管理员账号。
	AdminBootstrapUser     string
	AdminBootstrapPassword string
	// AutoStopClock 为可选的自动停机扫描测试时钟；为空时使用 time.Now。
	AutoStopClock func() time.Time
	// Version 为当前二进制版本号，写入指标与日志。
	Version string
}

// ConfigFromEnv 从当前进程环境变量加载 Central 配置并应用安全默认值。
func ConfigFromEnv(version string) Config {
	publicAddr := cmp.Or(os.Getenv("APP_HTTP_ADDR"), "0.0.0.0:8080")
	internalAddr := cmp.Or(os.Getenv("CENTRAL_INTERNAL_ADDR"), "127.0.0.1:8081")
	maxConns := 20
	if raw := os.Getenv("DB_MAX_OPEN_CONNS"); raw != "" {
		var parsed int
		if _, err := fmt.Sscanf(raw, "%d", &parsed); err == nil && parsed > 0 {
			maxConns = parsed
		}
	}
	return Config{
		PublicAddr:       publicAddr,
		InternalAddr:     internalAddr,
		DatabaseURL:      os.Getenv("DATABASE_URL"),
		DBMaxOpenConns:   maxConns,
		RedisCacheURL:    os.Getenv("REDIS_CACHE_URL"),
		RedisStreamURL:   os.Getenv("REDIS_STREAM_URL"),
		JWTSecret:        os.Getenv("JWT_SECRET"),
		ServiceToken:     os.Getenv("SERVICE_TOKEN"),
		GatewayRemoteURL: os.Getenv("GATEWAY_REMOTE_URL"),
		LoginMode:        cmp.Or(os.Getenv("LOGIN_MODE"), "wechat"),
		PaymentMode:      cmp.Or(os.Getenv("PAYMENT_MODE"), "disabled"),
		WechatAppID:      os.Getenv("WECHAT_APPID"),
		WechatSecret:     os.Getenv("WECHAT_SECRET"),
		WechatPayment: paychannel.WechatConfig{
			MerchantID:     os.Getenv("WECHAT_MCH_ID"),
			CertSerial:     os.Getenv("WECHAT_CERT_SERIAL"),
			APIv3Key:       os.Getenv("WECHAT_APIV3_KEY"),
			PrivateKeyPath: os.Getenv("WECHAT_PRIVATE_KEY_PATH"),
			NotifyURL:      os.Getenv("WECHAT_NOTIFY_URL"),
		},
		ExportDir:              os.Getenv("EXPORT_DIR"),
		WebRoot:                os.Getenv("WEB_ROOT"),
		AdminTrustedProxies:    os.Getenv("ADMIN_TRUSTED_PROXIES"),
		AdminBootstrapUser:     os.Getenv("ADMIN_BOOTSTRAP_USER"),
		AdminBootstrapPassword: os.Getenv("ADMIN_BOOTSTRAP_PASSWORD"),
		Version:                version,
	}
}

// Deps 定义构建 Central 公开与内网两套独立 Laravel Go 应用所需的运行期依赖。
type Deps struct {
	// PublicAddr 与 InternalAddr 用于核对双端口隔离配置不可重合。
	PublicAddr   string
	InternalAddr string
	// ServiceToken 为内部路由 X-Service-Token 明文，构建期会立即转为 SHA-256 摘要。
	ServiceToken string
	// Metrics 为两套路由器共用的 Prometheus 指标收集器。
	Metrics *metrics.Collector
	// DB 与 RCDB 为可选的 REPEATABLE READ 主库池与 READ COMMITTED 隔离池。
	DB      *sql.DB
	RCDB    *sql.DB
	Dialect db.Dialect
	// Cache 为可选的分布式缓存实现（用于 go.laravel.com/cache 与 rate）。
	Cache cache.Store
	// TrustedProxies 为受可信代理 IP 或 CIDR 字符串列表，供 Laravel m.Proxies 使用。
	TrustedProxies []string
	// QueryListener 为可选的慢查询或 SQL 执行监听器。
	QueryListener db.Listener
	// Management、User 与 Central 为三套互不引用的装配面服务；为空时仅保留 /ping 骨架。
	Management *adminapi.Service
	User       *userapi.Service
	Central    *internalapi.Service
	// WebRoot 为可选的静态 SPA 目录（公开端口提供 `/`, `/admin/*`, `/h5/*`）。
	WebRoot string
	// ReadyCheck 为 /health/ready 的实际探测回调；为 nil 时仅检查 Stopping 与 SyncReady 标志。
	ReadyCheck func(ctx context.Context) error
	// SyncReady 在连接 Gateway 时要求首次设备订单同步成功后才放行 /health/ready。
	SyncReady *atomic.Bool
	// Stopping 在收到停机信号后置为 true，使就绪检查立即返回 503。
	Stopping *atomic.Bool
	// Env 为可选配置环境注入（离线测试传入 config.NewEnv，生产留 nil）。
	Env *config.Env
}

// Apps 持有分别面向公网与受控内网的两套独立 Laravel Go 应用实例。
type Apps struct {
	// Public 为公开端口 HTTP 处理器（不含 /metrics 与 /api/v1/internal/*）。
	Public *laravel.App
	// Internal 为受控内网端口 HTTP 处理器（暴露 /metrics 与服务令牌保护的内部接口）。
	Internal *laravel.App
}

// Close 释放两套 Laravel Go 应用持有的内部资源。
func (a *Apps) Close() error {
	var errPub, errInt error
	if a.Public != nil {
		errPub = a.Public.Close()
	}
	if a.Internal != nil {
		errInt = a.Internal.Close()
	}
	return errors.Join(errPub, errInt)
}

// BuildApps 使用 Laravel Go 分别构造 Central 的公开与受控内网应用。
// 强制校验 PublicAddr != InternalAddr 与非空 ServiceToken，防止指标或内部接口意外暴露至公开端口。
func BuildApps(deps Deps) (*Apps, error) {
	pubAddr, err := server.NormalizeListenAddr(deps.PublicAddr)
	if err != nil {
		return nil, fmt.Errorf("Central 公开端口配置错误: %w", err)
	}
	intAddr, err := server.NormalizeListenAddr(deps.InternalAddr)
	if err != nil {
		return nil, fmt.Errorf("Central 内网端口配置错误: %w", err)
	}
	if pubAddr == intAddr {
		return nil, errors.New("Central 公开和内网 HTTP 需要独立监听地址")
	}
	if deps.ServiceToken == "" {
		return nil, errors.New("必须提供非空 SERVICE_TOKEN")
	}
	if deps.Metrics == nil {
		return nil, errors.New("Metrics 收集器不能为空")
	}

	tokenDigest := httpx.TokenDigest(deps.ServiceToken)
	readyCheck := deps.ReadyCheck
	if deps.SyncReady != nil {
		baseCheck := readyCheck
		syncReady := deps.SyncReady
		readyCheck = func(ctx context.Context) error {
			if !syncReady.Load() {
				return errors.New("sync not ready")
			}
			if baseCheck != nil {
				return baseCheck(ctx)
			}
			return nil
		}
	}
	healthCheck := server.HealthRoutes(deps.Stopping, readyCheck)

	var mgmtSvc []*adminapi.Service
	if deps.Management != nil {
		mgmtSvc = []*adminapi.Service{deps.Management}
	}
	var userSvc []*userapi.Service
	if deps.User != nil {
		userSvc = []*userapi.Service{deps.User}
	}
	var centralSvc []*internalapi.Service
	if deps.Central != nil {
		centralSvc = []*internalapi.Service{deps.Central}
	}

	var packages []laravel.Package
	if deps.DB != nil {
		packages = append(packages, grant.New(grant.Config{Roles: rbac.All()}))
	}

	publicApp, err := server.NewApp(server.AppOptions{
		Env:                deps.Env,
		Collector:          deps.Metrics,
		DB:                 deps.DB,
		RCDB:               deps.RCDB,
		Dialect:            deps.Dialect,
		Packages:           packages,
		Cache:              deps.Cache,
		TrustedProxies:     deps.TrustedProxies,
		QueryListener:      deps.QueryListener,
		EnableErrorHandler: true,
		BareRoutes: func(route *routing.Router, _ *config.Config) {
			healthCheck(route)
			webstatic.RegisterRoutes(route, deps.WebRoot)
		},
		APIRoutes: func(route *routing.Router, _ *config.Config) {
			adminapi.RegisterRoutes(route, mgmtSvc...)
			userapi.RegisterRoutes(route, userSvc...)
		},
	})
	if err != nil {
		return nil, fmt.Errorf("构造 Central 公开应用失败: %w", err)
	}

	internalApp, err := server.NewApp(server.AppOptions{
		Env:                deps.Env,
		Collector:          deps.Metrics,
		DB:                 deps.DB,
		RCDB:               deps.RCDB,
		Dialect:            deps.Dialect,
		Cache:              deps.Cache,
		QueryListener:      deps.QueryListener,
		EnableErrorHandler: true,
		BareRoutes: func(route *routing.Router, _ *config.Config) {
			healthCheck(route)
			route.Handle("/metrics", deps.Metrics.Handler(nil))
		},
		APIRoutes: func(route *routing.Router, _ *config.Config) {
			internalapi.RegisterInternalRoutes(route, tokenDigest, centralSvc...)
		},
	})
	if err != nil {
		_ = publicApp.Close()
		return nil, fmt.Errorf("构造 Central 内网应用失败: %w", err)
	}

	return &Apps{
		Public:   publicApp,
		Internal: internalApp,
	}, nil
}

func parseTrustedProxies(raw string) ([]netip.Prefix, []string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil, nil
	}
	var prefixes []netip.Prefix
	var rawList []string
	for _, entry := range strings.Split(trimmed, ",") {
		item := strings.TrimSpace(entry)
		if item == "" {
			continue
		}
		if p, err := netip.ParsePrefix(item); err == nil {
			prefixes = append(prefixes, p)
			rawList = append(rawList, item)
			continue
		}
		if addr, err := netip.ParseAddr(item); err == nil {
			prefixes = append(prefixes, netip.PrefixFrom(addr, addr.BitLen()))
			rawList = append(rawList, item)
			continue
		}
		return nil, nil, fmt.Errorf("ADMIN_TRUSTED_PROXIES 中的 IP 或网段无效: %s", item)
	}
	return prefixes, rawList, nil
}

// Run 初始化连接池、安全组件、三套业务装配面与后台 Worker，启动公开/内网双 HTTP 服务并有序停机。
func Run(ctx context.Context, cfg Config) error {
	pubAddr, err := server.NormalizeListenAddr(cfg.PublicAddr)
	if err != nil {
		return err
	}
	intAddr, err := server.NormalizeListenAddr(cfg.InternalAddr)
	if err != nil {
		return err
	}
	if pubAddr == intAddr {
		return errors.New("Central 公开和内网 HTTP 需要独立监听地址")
	}
	if cfg.DatabaseURL == "" || cfg.RedisCacheURL == "" || cfg.ServiceToken == "" || cfg.JWTSecret == "" {
		return errors.New("缺少 DATABASE_URL、REDIS_CACHE_URL、JWT_SECRET 或 SERVICE_TOKEN")
	}
	if err := webstatic.ValidateRoot(cfg.WebRoot); err != nil {
		return err
	}

	trustedNets, trustedProxyStrings, err := parseTrustedProxies(cfg.AdminTrustedProxies)
	if err != nil {
		return err
	}
	jwtSvc, err := token.New(cfg.JWTSecret)
	if err != nil {
		return err
	}
	loginMode := wechat.LoginMode(strings.ToLower(strings.TrimSpace(cmp.Or(cfg.LoginMode, string(wechat.LoginModeWechat)))))
	loginChannel, err := wechat.NewLoginChannel(loginMode, cfg.WechatAppID, cfg.WechatSecret)
	if err != nil {
		return err
	}

	var gatewayClient *serviceclient.Client
	var syncReady *atomic.Bool
	if gwURL := strings.TrimSpace(cfg.GatewayRemoteURL); gwURL != "" {
		gatewayClient, err = serviceclient.New(gwURL, cfg.ServiceToken)
		if err != nil {
			return fmt.Errorf("初始化 Gateway 客户端失败: %w", err)
		}
		syncReady = &atomic.Bool{}
	}

	limits := mysql.DefaultPoolLimits()
	if cfg.DBMaxOpenConns > 0 {
		limits.MaxConnections = cfg.DBMaxOpenConns
	}
	rrDB, err := mysql.Connect(ctx, cfg.DatabaseURL, limits, mysql.IsolationRepeatableRead)
	if err != nil {
		return err
	}
	defer func() { _ = rrDB.Close() }()

	rcDB, err := mysql.Connect(ctx, cfg.DatabaseURL, limits, mysql.IsolationReadCommitted)
	if err != nil {
		return err
	}
	defer func() { _ = rcDB.Close() }()

	cacheClient, err := redis.Connect(ctx, cfg.RedisCacheURL)
	if err != nil {
		return err
	}
	defer func() { _ = cacheClient.Close() }()
	cacheStore := laravelRedis.NewCacheStore(cacheClient, cacheClient)

	var stream *goredis.Client
	if cfg.RedisStreamURL != "" {
		stream, err = redis.Connect(ctx, cfg.RedisStreamURL)
		if err != nil {
			return fmt.Errorf("连接业务事件流失败: %w", err)
		}
		defer func() { _ = stream.Close() }()
		if err := outbox.QueueUser.Validate(ctx, rrDB); err != nil {
			return err
		}
		if err := outbox.QueueAdmin.Validate(ctx, rrDB); err != nil {
			return err
		}
	}

	payMode := paychannel.Mode(strings.ToLower(strings.TrimSpace(cmp.Or(cfg.PaymentMode, string(paychannel.ModeDisabled)))))
	paymentProvider, err := paychannel.OpenProvider(ctx, payMode, cfg.WechatAppID, cfg.WechatPayment)
	if err != nil {
		return err
	}

	passwords := identity.NewPasswords()
	if err := identity.BootstrapAdmin(ctx, rrDB, passwords, cfg.AdminBootstrapUser, cfg.AdminBootstrapPassword); err != nil {
		return fmt.Errorf("初始化后台账号失败: %w", err)
	}

	pools := []metrics.SchemaPool{{Schema: "wattharbor", DB: rrDB}}
	collector, err := metrics.New("central", cfg.Version, pools)
	if err != nil {
		return err
	}

	scanners := diagnostics.NewScanners()
	exportDir := export.NewDirectory(cfg.ExportDir)
	refundWorker := refund.NewWorker(rrDB, paymentProvider)
	autoStop := charging.NewAutoStop(rrDB, gatewayClient, cfg.AutoStopClock)
	alertSync := alert.New(rrDB, gatewayClient)
	sched := scheduler.New(rrDB, nil)

	mgmtSvc, err := adminapi.NewService(adminapi.Dependencies{
		DB:           rrDB,
		Cache:        cacheClient,
		JWT:          jwtSvc,
		Passwords:    passwords,
		TrustedNets:  trustedNets,
		Gateway:      gatewayClient,
		Scanners:     scanners,
		ExportDir:    exportDir,
		ServiceToken: cfg.ServiceToken,
	})
	if err != nil {
		return err
	}
	userSvc, err := userapi.NewService(userapi.Dependencies{
		DB:              rrDB,
		Cache:           cacheClient,
		JWT:             jwtSvc,
		LoginChannel:    loginChannel,
		Gateway:         gatewayClient,
		PaymentProvider: paymentProvider,
		AppID:           cfg.WechatAppID,
	})
	if err != nil {
		return err
	}
	centralSvc := internalapi.NewService(internalapi.Dependencies{
		DB:              rrDB,
		Stream:          stream,
		Gateway:         gatewayClient,
		Scanners:        scanners,
		AutoStop:        autoStop,
		AlertSync:       alertSync,
		PaymentProvider: paymentProvider,
		RefundWorker:    refundWorker,
		Scheduler:       sched,
		AppID:           cfg.WechatAppID,
	})

	slowQueryListener := func(qCtx context.Context, q db.ExecutedQuery) {
		if q.Duration > 500*time.Millisecond {
			slog.WarnContext(qCtx, "慢查询告警", "connection", q.Connection, "duration", q.Duration, "sql", q.SQL)
		}
	}

	var stopping atomic.Bool
	apps, err := BuildApps(Deps{
		PublicAddr:     pubAddr,
		InternalAddr:   intAddr,
		ServiceToken:   cfg.ServiceToken,
		Metrics:        collector,
		DB:             rrDB,
		RCDB:           rcDB,
		Dialect:        db.MySQL,
		Cache:          cacheStore,
		TrustedProxies: trustedProxyStrings,
		QueryListener:  slowQueryListener,
		Management:     mgmtSvc,
		User:           userSvc,
		Central:        centralSvc,
		WebRoot:        cfg.WebRoot,
		SyncReady:      syncReady,
		Stopping:       &stopping,
		ReadyCheck: func(checkCtx context.Context) error {
			if err := mysql.Ping(checkCtx, rrDB); err != nil {
				return err
			}
			if err := redis.Ping(checkCtx, cacheClient); err != nil {
				return err
			}
			if stream != nil {
				if err := redis.Ping(checkCtx, stream); err != nil {
					return err
				}
			}
			return nil
		},
	})
	if err != nil {
		return err
	}
	defer func() { _ = apps.Close() }()

	// 为后台 Worker 注入完整 Laravel App 上下文，使 db.From(ctx) / db.Connection(ctx, "rc") / cache 与日志追踪一致生效。
	workerBaseCtx := apps.Public.Context(ctx)
	workerCtx, cancelWorkers := context.WithCancel(workerBaseCtx)
	var workerWG sync.WaitGroup
	launchWorker := func(fn func()) {
		workerWG.Add(1)
		go func() {
			defer workerWG.Done()
			fn()
		}()
	}

	if stream != nil {
		launchWorker(func() { _ = outbox.Run(workerCtx, rcDB, outbox.QueueUser, stream, scanners) })
		launchWorker(func() { _ = outbox.Run(workerCtx, rcDB, outbox.QueueAdmin, stream, scanners) })
	}
	if gatewayClient != nil && syncReady != nil {
		launchWorker(func() { alertSync.Run(workerCtx, scanners) })
		launchWorker(func() { autoStop.Run(workerCtx, scanners) })
		launchWorker(func() { card.RunWorker(workerCtx, rrDB, gatewayClient, scanners) })
		launchWorker(func() { charging.RunSync(workerCtx, rrDB, gatewayClient, syncReady, scanners) })
	}
	launchWorker(func() { charging.RunBilling(workerCtx, rrDB, scanners) })
	launchWorker(func() { export.RunCleanup(workerCtx, rrDB, exportDir, scanners) })
	launchWorker(func() { sched.Run(workerCtx, scanners) })
	launchWorker(func() { payment.RunMaintenance(workerCtx, rcDB, paymentProvider, scanners) })
	if refundWorker.Enabled() {
		launchWorker(func() { refundWorker.Run(workerCtx, scanners) })
	}

	pubSrv := &http.Server{Addr: pubAddr, Handler: apps.Public, ReadHeaderTimeout: 10 * time.Second}
	intSrv := &http.Server{Addr: intAddr, Handler: apps.Internal, ReadHeaderTimeout: 10 * time.Second}

	slog.Info("Central 开始监听", "http", pubAddr, "internal", intAddr)
	runErr := server.Serve(ctx, &stopping, cancelWorkers, pubSrv, intSrv)
	cancelWorkers()
	workerWG.Wait()
	return runErr
}
