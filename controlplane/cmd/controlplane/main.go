// Package main 是控制面服务的可执行入口。
//
// 用法：
//
//	controlplane serve              启动 HTTP 服务
//	controlplane migrate            执行数据库迁移
//	controlplane migrate-status     查看迁移执行状态
//	controlplane bootstrap-admin    创建初始平台管理员
//
// 说明：
//
//	控制面与数据面（gateway）是两个独立进程：
//	数据面不依赖控制面存活（PRD 8.2 要求），
//	控制面停机只影响管理能力，不影响模型调用。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/magicCzc/EATC/controlplane/internal/alerter"
	"github.com/magicCzc/EATC/controlplane/internal/api"
	"github.com/magicCzc/EATC/controlplane/internal/auth"
	"github.com/magicCzc/EATC/controlplane/internal/config"
	"github.com/magicCzc/EATC/controlplane/internal/reconciler"
	"github.com/magicCzc/EATC/controlplane/internal/secretbox"
	"github.com/magicCzc/EATC/controlplane/internal/sso"
	"github.com/magicCzc/EATC/controlplane/internal/store"
	"github.com/magicCzc/EATC/controlplane/migrations"
	"github.com/magicCzc/EATC/controlplane/web"
)

// version 是控制面版本号。
//
// 说明：
//
//	PRD 原则 14 要求固定版本，不使用 latest。
const version = "0.1.0"

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "控制面启动失败: %v\n", err)
		os.Exit(1)
	}
}

// run 是真正的入口逻辑，便于测试时直接调用。
//
// 返回说明：
//   - [error] 失败时的错误
func run() error {
	var (
		configPath  = flag.String("config", "", "配置文件路径")
		showVersion = flag.Bool("version", false, "打印版本号后退出")
	)
	flag.Parse()

	if *showVersion {
		fmt.Printf("eatc-controlplane %s\n", version)
		return nil
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	log := newLogger(cfg.Log)

	cmd := "serve"
	if flag.NArg() > 0 {
		cmd = flag.Arg(0)
	}

	switch cmd {
	case "serve":
		return runServe(cfg, log)
	case "migrate":
		return runMigrate(cfg, log)
	case "migrate-status":
		return runMigrateStatus(cfg, log)
	case "bootstrap-admin":
		return runBootstrapAdmin(cfg, log)
	default:
		return fmt.Errorf(
			"未知子命令 %q, 可用: serve | migrate | migrate-status | bootstrap-admin",
			cmd)
	}
}

// subcommandArgs 提取指定子命令之后的参数。
//
// 参数说明：
//   - name: [string] 子命令名
//
// 返回说明：
//   - [[]string] 子命令之后的参数列表
//
// 说明：
//
//	全局参数（-config 等）位于子命令之前，子命令参数位于其后。
//	flag 包在遇到第一个非 flag 参数时就停止解析，
//	若直接解析 os.Args[2:]，-config 的路径值会被当成位置参数，
//	导致后面的 -username 之类的子命令参数被静默忽略。
func subcommandArgs(name string) []string {
	for i, arg := range os.Args {
		if arg == name {
			return os.Args[i+1:]
		}
	}
	return nil
}

// newLogger 按配置创建结构化日志器。
//
// 参数说明：
//   - lc: [config.LogConfig] 日志配置
//
// 返回说明：
//   - [*slog.Logger] 日志器
func newLogger(lc config.LogConfig) *slog.Logger {
	level := slog.LevelInfo
	switch strings.ToLower(lc.Level) {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}

	opts := &slog.HandlerOptions{Level: level}
	if strings.EqualFold(lc.Format, "json") {
		return slog.New(slog.NewJSONHandler(os.Stdout, opts))
	}
	return slog.New(slog.NewTextHandler(os.Stdout, opts))
}

// openDB 建立数据库连接。
//
// 参数说明：
//   - cfg: [*config.Config] 生效配置
//   - log: [*slog.Logger] 日志器
//
// 返回说明：
//   - [*store.DB] 数据库句柄
//   - [error] 连接失败时的错误
func openDB(cfg *config.Config, log *slog.Logger) (*store.DB, error) {
	ctx, cancel := context.WithTimeout(
		context.Background(), cfg.Database.ConnectTimeout+5*time.Second)
	defer cancel()

	db, err := store.Open(ctx, cfg.Database.DSN,
		cfg.Database.MaxConns, cfg.Database.MinConns, cfg.Database.ConnectTimeout)
	if err != nil {
		return nil, err
	}
	log.Info("数据库连接就绪", "dsn", redactDSN(cfg.Database.DSN))

	// 配置中心信封加密：主密钥从环境变量注入（与网关侧共用 EATC_MASTER_KEY）。
	//
	// 说明：
	//
	//	未设置 EATC_MASTER_KEY 时配置内容按明文落库（存量行为，
	//	不影响启动）；设置了但格式非法时终止启动（fail-closed）——
	//	宁可起不来，也不能带着一把解析不了的钥匙去写库。
	keys, err := secretbox.ParseKeyring(os.Getenv("EATC_MASTER_KEY"))
	if err != nil {
		return nil, fmt.Errorf("解析配置中心主密钥 EATC_MASTER_KEY 失败: %w", err)
	}
	if keys != nil {
		db.WithSecretKeyring(keys)
		log.Info("配置中心信封加密已启用")
	}
	return db, nil
}

// redactDSN 去掉连接串里的密码，用于日志输出。
//
// 参数说明：
//   - dsn: [string] 原始连接串
//
// 返回说明：
//   - [string] 脱敏后的连接串
//
// 说明：
//
//	PRD 原则 8 要求密钥不进日志，连接串里通常带密码。
func redactDSN(dsn string) string {
	at := strings.LastIndex(dsn, "@")
	if at <= 0 {
		return dsn
	}
	prefix := dsn[:strings.LastIndex(dsn[:at], ":")+1]
	return prefix + "***@" + dsn[at+1:]
}

// runServe 启动 HTTP 服务。
//
// 参数说明：
//   - cfg: [*config.Config] 生效配置
//   - log: [*slog.Logger] 日志器
//
// 返回说明：
//   - [error] 启动或运行失败时的错误
func runServe(cfg *config.Config, log *slog.Logger) error {
	db, err := openDB(cfg, log)
	if err != nil {
		return err
	}
	defer db.Close()

	// 启动即迁移：保证服务起来时表结构就绪，避免接口 500。
	migrator, err := store.NewMigrator(db, migrations.FS)
	if err != nil {
		return fmt.Errorf("加载迁移脚本失败: %w", err)
	}
	migCtx, migCancel := context.WithTimeout(context.Background(), 2*time.Minute)
	executed, err := migrator.Up(migCtx)
	migCancel()
	if err != nil {
		return fmt.Errorf("执行数据库迁移失败: %w", err)
	}
	if executed > 0 {
		log.Info("数据库迁移已完成", "applied", executed)
	}

	metrics := api.NewMetrics()
	metrics.SetDBUp(true)

	// 初始化令牌管理器：管理端所有接口都依赖它做认证。
	tm, err := auth.NewTokenManager(cfg.Auth.SecretKey,
		cfg.Auth.TokenTTL, cfg.Auth.RefreshTTL, "eatc-controlplane")
	if err != nil {
		return fmt.Errorf("初始化令牌管理器失败: %w", err)
	}

	srv := api.NewServer(db, log, metrics, tm)

	// 告警外部通知器（可选）。
	//
	// 说明：
	//   - 告警始终落 alerts 表，外发只是额外渠道；
	//   - 开关打开但地址为空时不创建通知器（缺省安全）；
	//   - 外发失败只记日志，不影响评估流程。
	var alertNotifier alerter.Notifier
	if cfg.Alert.WebhookEnabled && cfg.Alert.WebhookURL != "" {
		alertNotifier = alerter.NewWebhookNotifier(
			cfg.Alert.WebhookURL, cfg.Alert.WebhookSecret, cfg.Alert.WebhookTimeout)
		log.Info("告警外发已启用", "webhook_url", cfg.Alert.WebhookURL)
	} else if cfg.Alert.WebhookEnabled {
		log.Warn("告警外发已开启但未配置 webhook_url，本次不外发")
	}

	// 启动预算阈值评估后台任务：周期比对用量与告警规则，超阈值写告警事件。
	stopAlertEvaluator := alerter.StartAlertEvaluator(db, log, alertNotifier)
	defer stopAlertEvaluator()

	// 启动对账定时调度后台任务（P4-6）：
	// 到期自动拉取外部账单并触发对账；取不到账单时只标记待对账，
	// 绝不代造账单（自对账没有意义）。
	if cfg.Reconcile.Enabled {
		scheduler := reconciler.NewScheduler(db, log, cfg.Reconcile.ScanInterval)
		stopScheduler := scheduler.Start()
		defer stopScheduler()
		log.Info("对账定时调度已启用",
			"scan_interval", cfg.Reconcile.ScanInterval.String())
	}

	// 配置数据面摄取入口的服务令牌。
	//
	// 说明：
	//   - 未配置令牌时摄取接口拒绝所有请求，不会误放行。
	//   - 网关用同一个令牌上报真实调用事件。
	if cfg.Ingest.ServiceToken != "" {
		srv.WithServiceToken(cfg.Ingest.ServiceToken)
		log.Info("数据面摄取入口已启用")
	} else {
		log.Warn("未配置 ingest.service_token，数据面摄取入口已禁用")
	}

	// 装配 SSO OIDC 客户端（P2-4）：
	// 未启用时端点自动降级为「未启用」响应，前端据此隐藏按钮。
	if cfg.SSO.Enabled {
		ssoClient := sso.New(sso.Config{
			Enabled:           cfg.SSO.Enabled,
			Issuer:            cfg.SSO.Issuer,
			ClientID:          cfg.SSO.ClientID,
			ClientSecret:      cfg.SSO.ClientSecret,
			RedirectURL:       cfg.SSO.RedirectURL,
			Scopes:            cfg.SSO.Scopes,
			DefaultTenantSlug: cfg.SSO.DefaultTenantSlug,
			DefaultRoleSlug:   cfg.SSO.DefaultRoleSlug,
		})
		srv.WithSSOClient(ssoClient)
		log.Info("SSO 单点登录已启用", "issuer", cfg.SSO.Issuer,
			"default_tenant", cfg.SSO.DefaultTenantSlug,
			"default_role", cfg.SSO.DefaultRoleSlug)
	}

	// 挂载前端控制台。
	//
	// 说明：
	//   - web.DistFS 是内嵌的前端构建产物（需先执行 npm run build）。
	//   - 前端与 API 同源，不需要额外配置 CORS。
	//   - 若前端未构建，fs.Sub 会返回错误，此时仅提供 API，不影响后端可用。
	distFS, err := fs.Sub(web.DistFS, "dist")
	if err != nil {
		log.Warn("前端资源不可用，仅提供 API 服务", "error", err)
	} else {
		srv.WithStaticFS(distFS)
		log.Info("前端控制台已挂载", "path", "/")
	}

	httpSrv := &http.Server{
		Addr:         cfg.Server.Listen,
		Handler:      srv.Handler(),
		ReadTimeout:  cfg.Server.ReadTimeout,
		WriteTimeout: cfg.Server.WriteTimeout,
		IdleTimeout:  cfg.Server.IdleTimeout,
	}

	// 监听错误通道：端口占用等启动期错误要能被感知。
	errCh := make(chan error, 1)
	go func() {
		log.Info("控制面服务已启动",
			"listen", cfg.Server.Listen, "version", version)
		if err := httpSrv.ListenAndServe(); err != nil &&
			!errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	// 等待退出信号或服务错误。
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)

	select {
	case err := <-errCh:
		return fmt.Errorf("HTTP 服务异常退出: %w", err)
	case sig := <-sigCh:
		log.Info("收到退出信号，开始优雅关闭", "signal", sig.String())
	}

	shutdownCtx, cancel := context.WithTimeout(
		context.Background(), cfg.Server.ShutdownTimeout)
	defer cancel()
	if err := httpSrv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("优雅关闭失败: %w", err)
	}
	log.Info("控制面服务已停止")
	return nil
}

// runMigrate 执行数据库迁移。
//
// 参数说明：
//   - cfg: [*config.Config] 生效配置
//   - log: [*slog.Logger] 日志器
//
// 返回说明：
//   - [error] 迁移失败时的错误
func runMigrate(cfg *config.Config, log *slog.Logger) error {
	db, err := openDB(cfg, log)
	if err != nil {
		return err
	}
	defer db.Close()

	migrator, err := store.NewMigrator(db, migrations.FS)
	if err != nil {
		return fmt.Errorf("加载迁移脚本失败: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	executed, err := migrator.Up(ctx)
	if err != nil {
		return fmt.Errorf("执行数据库迁移失败: %w", err)
	}
	log.Info("数据库迁移完成", "applied", executed)
	return nil
}

// runMigrateStatus 查看迁移状态。
//
// 参数说明：
//   - cfg: [*config.Config] 生效配置
//   - log: [*slog.Logger] 日志器
//
// 返回说明：
//   - [error] 查询失败时的错误
func runMigrateStatus(cfg *config.Config, log *slog.Logger) error {
	db, err := openDB(cfg, log)
	if err != nil {
		return err
	}
	defer db.Close()

	migrator, err := store.NewMigrator(db, migrations.FS)
	if err != nil {
		return fmt.Errorf("加载迁移脚本失败: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	statuses, err := migrator.Status(ctx)
	if err != nil {
		return fmt.Errorf("查询迁移状态失败: %w", err)
	}
	for _, st := range statuses {
		mark := "未执行"
		if st.Applied {
			mark = "已执行"
		}
		fmt.Printf("%04d  %-28s  %s\n", st.Version, st.Name, mark)
	}
	return nil
}

// runBootstrapAdmin 创建初始平台管理员。
//
// 参数说明：
//   - cfg: [*config.Config] 生效配置
//   - log: [*slog.Logger] 日志器
//
// 返回说明：
//   - [error] 创建失败时的错误
//
// 说明：
//
//	这是「先有鸡还是先有蛋」问题的解法——
//	全新数据库里没有任何用户，无法通过 API 注册（注册本身需要认证）。
//	因此提供这个离线子命令，直接写库创建第一个 platform_admin。
//
//	安全考虑：
//	- 密码从命令行参数或环境变量读取，不从参数走（会留在 shell 历史里）；
//	  默认优先读环境变量 EATC_BOOTSTRAP_PASSWORD。
//	- 用户名已存在时报错退出，不覆盖已有密码（避免误操作改掉线上密码）。
//	- 不会往日志里打印密码。
func runBootstrapAdmin(cfg *config.Config, log *slog.Logger) error {
	fs := flag.NewFlagSet("bootstrap-admin", flag.ContinueOnError)
	username := fs.String("username", "admin", "管理员登录名")
	password := fs.String("password", "", "管理员密码（建议改用环境变量 EATC_BOOTSTRAP_PASSWORD）")
	tenantSlug := fs.String("tenant", "", "同时创建的租户短名（可选）")
	roleSlug := fs.String("role", "platform_admin", "要绑定的角色标识（内置角色之一）")
	resetPassword := fs.Bool("reset-password", false,
		"用户已存在时重置密码（默认不覆盖已有密码）")

	// 说明：全局参数（-config 等）在子命令之前，子命令参数在子命令之后。
	// flag 包遇到第一个非 flag 参数就停止解析，
	// 所以必须从子命令名之后开始解析，否则 -username 会被前面的路径值吃掉。
	if err := fs.Parse(subcommandArgs("bootstrap-admin")); err != nil {
		return fmt.Errorf("解析参数失败: %w", err)
	}

	// 密码优先级：命令行参数 > 环境变量。
	// 说明：环境变量更安全，命令行参数会留在 shell 历史记录中。
	pwd := *password
	if pwd == "" {
		pwd = os.Getenv("EATC_BOOTSTRAP_PASSWORD")
	}
	if pwd == "" {
		return errors.New(
			"必须提供密码：-password 参数或环境变量 EATC_BOOTSTRAP_PASSWORD")
	}
	if len(pwd) < 8 {
		return errors.New("密码长度至少 8 位")
	}

	db, err := openDB(cfg, log)
	if err != nil {
		return err
	}
	defer db.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	// 确保表结构与种子数据就绪（内置角色 platform_admin 来自 0006 迁移）。
	migrator, err := store.NewMigrator(db, migrations.FS)
	if err != nil {
		return fmt.Errorf("加载迁移脚本失败: %w", err)
	}
	if _, err := migrator.Up(ctx); err != nil {
		return fmt.Errorf("执行数据库迁移失败: %w", err)
	}

	hash, err := auth.HashPassword(pwd)
	if err != nil {
		return fmt.Errorf("计算密码哈希失败: %w", err)
	}

	// 用户已存在时的处理策略。
	// 默认：不覆盖已有密码（避免误操作改掉线上密码）；
	// 显式传 -reset-password：重置密码（便于自动化脚本重复执行）。
	userID := int64(0)
	existing, _, lookupErr := db.GetUserByUsername(ctx, *username)
	switch {
	case lookupErr == nil:
		if !*resetPassword {
			return fmt.Errorf(
				"用户 %q 已存在，未做任何修改；如需重置密码请加 -reset-password",
				*username)
		}
		if err := db.UpdateUserPassword(ctx, existing.ID, hash); err != nil {
			return fmt.Errorf("重置密码失败: %w", err)
		}
		userID = existing.ID
		log.Info("已重置平台管理员密码", "user_id", userID)
		fmt.Printf("已重置密码: username=%s user_id=%d\n", *username, userID)
	case !errors.Is(lookupErr, store.ErrNotFound):
		return fmt.Errorf("查询用户失败: %w", lookupErr)
	default:
		created, err := db.CreateUser(
			ctx, *username, hash, "", "初始平台管理员")
		if err != nil {
			return fmt.Errorf("创建用户失败: %w", err)
		}
		userID = created.ID
		log.Info("平台管理员已创建",
			"user_id", userID, "username", created.Username)
		fmt.Printf("平台管理员已创建: username=%s user_id=%d\n",
			created.Username, userID)
	}

	// 绑定角色。
	role, err := db.GetRoleBySlug(ctx, *roleSlug)
	if err != nil {
		return fmt.Errorf("查询角色 %q 失败: %w", *roleSlug, err)
	}

	// 绑定方式按角色性质区分：
	//   - platform_admin 是跨租户平台身份，绑到平台级（tenant_id = NULL）；
	//     这是它登录时不被限制在某个租户内的前提。
	//   - tenant_admin / tenant_viewer 是租户内身份，必须绑到具体租户；
	//     绑到平台级会让它变成跨租户身份，这是错误的。
	tenantID := int64(0)
	if role.Slug == "platform_admin" {
		if _, err := db.AddMembership(ctx, userID, 0, role.ID); err != nil {
			if !errors.Is(err, store.ErrConflict) {
				return fmt.Errorf("绑定平台级成员关系失败: %w", err)
			}
		}
	} else {
		if *tenantSlug == "" {
			return fmt.Errorf(
				"角色 %q 是租户内身份，必须用 -tenant 指定目标企业短名", role.Slug)
		}
		tenant, err := db.GetTenantBySlug(ctx, *tenantSlug)
		if err != nil {
			return fmt.Errorf("查询租户 %q 失败: %w", *tenantSlug, err)
		}
		tenantID = tenant.ID
		if _, err := db.AddMembership(ctx, userID, tenantID, role.ID); err != nil {
			if !errors.Is(err, store.ErrConflict) {
				return fmt.Errorf("绑定租户成员关系失败: %w", err)
			}
		}
	}

	fmt.Printf("角色: %s, 租户: %d\n", role.Slug, tenantID)
	fmt.Println("请用该账号调用 POST /api/v1/auth/login 登录")
	return nil
}
