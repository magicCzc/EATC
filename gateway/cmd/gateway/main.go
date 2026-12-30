// Package main 是网关可执行程序入口。
//
// 启动示例：
// >>> go run ./cmd/gateway -config ./configs/gateway.yaml
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/magicCzc/EATC/gateway/internal/agentguard"
	"github.com/magicCzc/EATC/gateway/internal/authn"
	"github.com/magicCzc/EATC/gateway/internal/config"
	"github.com/magicCzc/EATC/gateway/internal/obsv"
	"github.com/magicCzc/EATC/gateway/internal/otlp"
	"github.com/magicCzc/EATC/gateway/internal/proxy"
	"github.com/magicCzc/EATC/gateway/internal/quota"
	"github.com/magicCzc/EATC/gateway/internal/redisx"
	"github.com/magicCzc/EATC/gateway/internal/respcache"
	"github.com/magicCzc/EATC/gateway/internal/routing"
	"github.com/magicCzc/EATC/gateway/internal/telemetry"
	"github.com/magicCzc/EATC/gateway/internal/tplimit"
)

// main 启动网关服务，并在收到终止信号后优雅退出。
func main() {
	var configPath string
	flag.StringVar(&configPath, "config", "", "配置文件路径，为空时使用内置默认配置")
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	// rootCtx 是后台协程的根上下文，收到终止信号时取消。
	//
	// 说明：额度回收任务依赖它退出——
	// 否则进程在收到 SIGTERM 后会等它跑完当前轮次，
	// 拖长优雅关闭时间。
	rootCtx, stopRoot := context.WithCancel(context.Background())
	defer stopRoot()

	cfg, err := config.Load(configPath)
	if err != nil {
		logger.Error("加载配置失败", "error", err)
		os.Exit(1)
	}

	metrics := obsv.New()

	// 额度层装配。
	// IMPORTANT: 额度层启用但 Redis 连不上时必须启动失败。
	// 静默降级成「不限额」等于让预算硬上限在最需要它的时候消失。
	var quotaStore quota.Store
	var tenantRegistry *quota.Registry
	if cfg.Quota.Enabled {
		redisClient, err := redisx.NewClient(redisx.Options{
			Addrs:    strings.Split(cfg.Quota.RedisAddr, ","),
			Password: cfg.Quota.RedisPassword,
			DB:       cfg.Quota.RedisDB,
		})
		if err != nil {
			logger.Error("连接 Redis 失败，额度层无法启动", "error", err)
			os.Exit(1)
		}
		defer func() {
			_ = redisClient.Close()
		}()
		quotaStore = quota.NewRedisStore(redisClient, cfg.Quota.KeyPrefix)
		logger.Info("额度层已启用",
			"redis", cfg.Quota.RedisAddr,
			"namespace", cfg.Quota.Namespace,
			"limit", cfg.Quota.Limit,
			"fail_open", cfg.Quota.FailOpen,
		)

		// 多租户注册表装配。
		// rules_source=api：规则从控制面额度规则接口拉取（PRD 缺口 #12 下发链路），
		//   tenants.yaml 退化为兜底（控制面不可用时的静态基线）。
		// rules_source=file（默认）：沿用本地 YAML + mtime 轮询。
		// 两者都不配置：退化为单租户静态模式（网关主配置里的 limit 生效）。
		needRegistry := cfg.Quota.RulesSource == "api" || cfg.Quota.TenantsFile != ""
		if needRegistry {
			// 相对路径以配置文件目录为基准解析，与进程 cwd 无关。
			tenantsPath := cfg.ResolvePath(cfg.Quota.TenantsFile)
			fallback := &quota.TenantRule{
				Namespace:      cfg.Quota.Namespace,
				SubjectID:      cfg.Quota.SubjectID,
				Limit:          cfg.Quota.Limit,
				ReserveCost:    cfg.Quota.ReserveCost,
				ReservationTTL: cfg.Quota.ReservationTTL,
				FailOpen:       &cfg.Quota.FailOpen,
			}
			reg, err := quota.NewRegistry(tenantsPath, fallback, logger)
			if err != nil {
				logger.Error("加载租户规则失败", "file", tenantsPath, "error", err)
				os.Exit(1)
			}
			defer reg.Close()

			if cfg.Quota.RulesSource == "api" {
				endpoint := strings.TrimRight(cfg.Telemetry.ControlPlaneURL, "/") +
					"/api/v1/dataplane/quota-rules"
				src := quota.NewRemoteSource(endpoint, cfg.Telemetry.ServiceToken, reg, logger)
				// 启动即拉取 + 周期轮询；拉取失败沿用旧快照（fail-safe）。
				src.Start(time.Duration(cfg.Quota.RulesPollInterval) * time.Second)
				tenantRegistry = reg
				logger.Info("额度规则来源已启用控制面下发",
					"endpoint", endpoint,
					"poll_interval_seconds", cfg.Quota.RulesPollInterval)
			} else {
				// mtime 轮询热重载：规则文件改动后 2 秒内生效，无需重启网关。
				reg.StartReloader(0)
				tenantRegistry = reg
				logger.Info("多租户额度规则已加载", "file", tenantsPath)
			}
		}

		// 悬挂预占回收任务。
		//
		// 说明：
		//   请求路径只负责「预占 → 结算」，
		//   进程崩溃或上游未返回 usage 时预占会悬空。
		//   没有独立于请求生命周期的回收任务，
		//   额度只增不减，租户的可用预算会被凭空冻结。
		//
		// IMPORTANT: 必须放在注册表装配之后。
		// 多租户模式下命名空间取自注册表当前快照（随规则热更新变化），
		// 单租户静态模式下取网关主配置的命名空间。
		// 提前启动会拿到尚未赋值的 tenantRegistry，扫不到任何租户。
		if cfg.Quota.ReclaimEnabled {
			namespacesFn := func() []string {
				if tenantRegistry != nil {
					return tenantRegistry.Namespaces()
				}
				return []string{cfg.Quota.Namespace}
			}
			reclaimer := quota.NewReclaimer(quota.ReclaimerOptions{
				Store:      quotaStore,
				Log:        logger,
				Namespaces: namespacesFn,
				Interval:   time.Duration(cfg.Quota.ReclaimIntervalSec) * time.Second,
				BatchSize:  int64(cfg.Quota.ReclaimBatchSize),
				TTL:        cfg.Quota.ReservationTTL,
			})
			go reclaimer.Run(rootCtx)
			logger.Info("悬挂预占回收任务已启动",
				"interval_seconds", cfg.Quota.ReclaimIntervalSec,
				"batch_size", cfg.Quota.ReclaimBatchSize)
		}
	}

	// TPM/RPM 策略限流器装配（PRD 缺口 #9）。
	//
	// 说明：
	//   - 限流窗口与额度桶共用 Redis 实例但键前缀分开（eatc:tl）；
	//   - 规则从控制面 /api/v1/dataplane/policy-rules 周期拉取，
	//     失败沿用旧快照（fail-safe）；
	//   - fail_open 默认 true：限流是可用性保护而非预算硬约束，
	//     Redis 故障时放行；要严格限流可在配置里显式关掉。
	var tpmLimiter *tplimit.Limiter
	if cfg.PolicyRules.Enabled {
		tlmRedis, err := redisx.NewClient(redisx.Options{
			Addrs:    strings.Split(cfg.PolicyRules.RedisAddr, ","),
			Password: cfg.PolicyRules.RedisPassword,
			DB:       cfg.PolicyRules.RedisDB,
		})
		if err != nil {
			logger.Error("连接 Redis 失败，TPM 限流层无法启动", "error", err)
			os.Exit(1)
		}
		defer func() {
			_ = tlmRedis.Close()
		}()
		failOpen := true
		if cfg.PolicyRules.FailOpen != nil {
			failOpen = *cfg.PolicyRules.FailOpen
		}
		tpmLimiter = tplimit.New(tplimit.Options{
			Client:    tlmRedis,
			KeyPrefix: cfg.PolicyRules.KeyPrefix,
			WindowSec: cfg.PolicyRules.WindowSec,
			FailOpen:  failOpen,
			Log:       logger,
		})
		endpoint := strings.TrimRight(cfg.Telemetry.ControlPlaneURL, "/") +
			"/api/v1/dataplane/policy-rules"
		src := tplimit.NewPolicySource(endpoint, cfg.Telemetry.ServiceToken, tpmLimiter, logger)
		src.Start(time.Duration(cfg.PolicyRules.RulesPollInterval) * time.Second)
		logger.Info("TPM 限流层已启用（策略规则走控制面下发）",
			"redis", cfg.PolicyRules.RedisAddr,
			"endpoint", endpoint,
			"window_sec", cfg.PolicyRules.WindowSec,
			"fail_open", failOpen)
	}

	// 多部署路由规则装配（Fallback 与权重）。
	//
	// 说明：
	//   路由规则由控制面按「逻辑模型 → 候选部署链」下发，
	//   网关按「优先级分组 + 组内加权随机 + 失败降级」执行。
	//   规则源不可用时沿用旧快照（fail-safe），
	//   首次拉取就失败则退化为静态路由，业务不受影响。
	var routeTable *routing.Table
	if cfg.RouteRules.Enabled {
		routeTable = routing.NewTable()
		endpoint := strings.TrimRight(cfg.Telemetry.ControlPlaneURL, "/") +
			"/api/v1/dataplane/route-rules"
		src := routing.NewSource(endpoint, cfg.Telemetry.ServiceToken, routeTable, logger)
		src.Start(time.Duration(cfg.RouteRules.RulesPollInterval) * time.Second)
		logger.Info("多部署路由层已启用",
			"endpoint", endpoint,
			"poll_interval_sec", cfg.RouteRules.RulesPollInterval,
			"fallback_enabled", cfg.RouteRules.FallbackEnabled)
	}

	// 入口凭证强制校验装配（P4-2）。
	//
	// 说明：
	//   凭证目录（生效凭证的哈希清单）由控制面下发，
	//   网关据此判定调用方凭证是否真实有效。
	//   目录拉取失败沿用旧快照；从未拉取过时按 fail-close 处理。
	var credentialVerifier *authn.Verifier
	if cfg.CredentialAuth.Enabled {
		catalogTable := authn.NewTable()
		endpoint := strings.TrimRight(cfg.Telemetry.ControlPlaneURL, "/") +
			"/api/v1/dataplane/credential-catalog"
		src := authn.NewSource(endpoint, cfg.Telemetry.ServiceToken, catalogTable, logger)
		src.Start(time.Duration(cfg.CredentialAuth.CatalogPollInterval) * time.Second)
		credentialVerifier = authn.NewVerifier(catalogTable, cfg.CredentialAuth.FailOpen)
		logger.Info("入口凭证强制校验已启用",
			"endpoint", endpoint,
			"poll_interval_sec", cfg.CredentialAuth.CatalogPollInterval,
			"fail_open", cfg.CredentialAuth.FailOpen)
	}

	// 智能体治理装配（P4-7）。
	//
	// 说明：
	//   禁用智能体名单由控制面下发，网关据此熔断被禁用的智能体调用。
	//   名单拉取失败沿用旧快照；从未拉取过时按 fail-close 处理。
	//
	//   注意：即使本层关闭（Enabled=false），X-Eatc-Agent 头声明的身份
	//   仍会随用量事件上报到控制面落审计流水——
	//   身份披露与熔断是两个独立开关。
	var agentGuard *agentguard.Verifier
	if cfg.AgentGovernance.Enabled {
		blocklistTable := agentguard.NewTable()
		endpoint := strings.TrimRight(cfg.Telemetry.ControlPlaneURL, "/") +
			"/api/v1/dataplane/agent-blocklist"
		src := agentguard.NewSource(endpoint, cfg.Telemetry.ServiceToken, blocklistTable, logger)
		src.Start(time.Duration(cfg.AgentGovernance.BlocklistPollInterval) * time.Second)
		agentGuard = agentguard.NewVerifier(blocklistTable, cfg.AgentGovernance.FailOpen)
		logger.Info("智能体治理熔断层已启用",
			"endpoint", endpoint,
			"poll_interval_sec", cfg.AgentGovernance.BlocklistPollInterval,
			"fail_open", cfg.AgentGovernance.FailOpen)
	}

	// 用量事件上报器装配。
	//
	// 说明：
	//   上报通道是「网关 → 控制面摄取接口」的 HTTP 推送，
	//   网关不直连数据库。控制面不可用时事件会落本地兜底文件，
	//   不影响转发链路。
	reporter := telemetry.New(telemetry.Options{
		Enabled:         cfg.Telemetry.Enabled,
		ControlPlaneURL: cfg.Telemetry.ControlPlaneURL,
		ServiceToken:    cfg.Telemetry.ServiceToken,
		QueueSize:       cfg.Telemetry.QueueSize,
		BatchSize:       cfg.Telemetry.BatchSize,
		FlushInterval:   time.Duration(cfg.Telemetry.FlushInterval) * time.Second,
		RequestTimeout:  time.Duration(cfg.Telemetry.RequestTimeout) * time.Second,
		SpoolDir:        cfg.ResolvePath(cfg.Telemetry.SpoolDir),
	}, logger)
	defer func() {
		if err := reporter.Close(); err != nil {
			logger.Error("关闭上报器失败", "error", err)
		}
	}()

	// OTLP 链路追踪导出器装配。
	//
	// 说明：
	//   - 协议是 OTLP/HTTP JSON（POST {endpoint}/v1/traces），
	//     端点指向 OpenTelemetry Collector 的 4318 端口；
	//   - 链路追踪像快递单号：一个请求经过的每一站都挂同一个
	//     trace_id，网关这一跳的 span 由 handler 在退出时结算；
	//   - 与用量上报同一条红线：导出失败只记日志，
	//     绝不影响转发链路。
	var spanExporter *otlp.Exporter
	if cfg.OTLP.Enabled {
		spanExporter = otlp.NewExporter(otlp.Config{
			Endpoint:      cfg.OTLP.Endpoint,
			ServiceName:   cfg.OTLP.ServiceName,
			SampleRatio:   cfg.OTLP.SampleRatio,
			BatchSize:     cfg.OTLP.BatchSize,
			FlushInterval: time.Duration(cfg.OTLP.FlushInterval) * time.Second,
			QueueSize:     cfg.OTLP.QueueSize,
			Timeout:       time.Duration(cfg.OTLP.Timeout) * time.Second,
		}, logger)
		defer func() {
			if err := spanExporter.Close(); err != nil {
				logger.Error("关闭链路追踪导出器失败", "error", err)
			}
		}()
		logger.Info("OTLP 链路追踪导出器已启用",
			"endpoint", cfg.OTLP.Endpoint,
			"service_name", cfg.OTLP.ServiceName,
			"sample_ratio", cfg.OTLP.SampleRatio)
	}

	// 响应缓存装配（P2-2：精确键响应缓存）。
	//
	// 说明：
	//   - 缓存是成本优化层：Redis 连不上时直接不启用（记错误日志），
	//     网关以全量回源模式运行，业务不受影响——这与额度层
	//     「连不上就启动失败」形成对比：额度失效等于预算失效（硬约束），
	//     缓存失效只是多花推理钱（软优化）；
	//   - 键前缀 eatc:rc 与额度（eatc:q）、限流（eatc:tl）分开。
	var respCache *respcache.Cache
	if cfg.ResponseCache.Enabled {
		rcRedis, err := redisx.NewClient(redisx.Options{
			Addrs:    strings.Split(cfg.ResponseCache.RedisAddr, ","),
			Password: cfg.ResponseCache.RedisPassword,
			DB:       cfg.ResponseCache.RedisDB,
		})
		if err != nil {
			logger.Warn("连接 Redis 失败，响应缓存未启用（全量回源模式）",
				"redis", cfg.ResponseCache.RedisAddr, "error", err)
		} else {
			defer func() {
				_ = rcRedis.Close()
			}()
			respCache = respcache.New(rcRedis, respcache.Options{
				TTL:          time.Duration(cfg.ResponseCache.TTLSeconds) * time.Second,
				MaxBodyBytes: cfg.ResponseCache.MaxBodyBytes,
			})
			logger.Info("响应缓存已启用",
				"redis", cfg.ResponseCache.RedisAddr,
				"ttl_seconds", respCache.TTLSeconds(),
				"max_body_bytes", cfg.ResponseCache.MaxBodyBytes)
		}
	}

	// 跨副本共享熔断器装配。
	//
	// 说明：
	//   本地熔断器的状态在进程内存里，多副本部署时每个副本各数各的失败，
	//   实际阈值被放大成「副本数 × 配置阈值」。
	//   启用 shared 后，状态存进 Redis（Lua 脚本原子执行），
	//   所有副本数同一本账。
	//   运行期 Redis 不可用时按 fail-open 放行（保护失效但业务不受影响）；
	//   启动期连不上则退回本地熔断模式——有一点保护总比没有好。
	var sharedBreakerClient *redisx.Client
	if cfg.CircuitBreaker.Enabled && cfg.CircuitBreaker.Shared {
		cbRedis, err := redisx.NewClient(redisx.Options{
			Addrs:    strings.Split(cfg.CircuitBreaker.RedisAddr, ","),
			Password: cfg.CircuitBreaker.RedisPassword,
			DB:       cfg.CircuitBreaker.RedisDB,
		})
		if err != nil {
			logger.Warn("连接 Redis 失败，熔断器退回本地模式",
				"redis", cfg.CircuitBreaker.RedisAddr, "error", err)
		} else {
			defer func() {
				_ = cbRedis.Close()
			}()
			sharedBreakerClient = cbRedis
			logger.Info("跨副本共享熔断器已启用",
				"redis", cfg.CircuitBreaker.RedisAddr,
				"key_prefix", cfg.CircuitBreaker.KeyPrefix)
		}
	}

	handler := proxy.NewHandler(cfg, logger, metrics, quotaStore, tenantRegistry, reporter, tpmLimiter, respCache)
	// 注入路由规则表：非 nil 时网关执行控制面下发的多部署路由与 Fallback。
	handler.WithRoutes(routeTable)
	// 注入凭证校验器：非 nil 时声明 auth_required 的路由会强制校验凭证。
	handler.WithVerifier(credentialVerifier)
	// 注入智能体熔断判定器：非 nil 时命中禁用名单的智能体调用会被拒绝。
	handler.WithAgentGuard(agentGuard)
	// 注入 OTLP 链路追踪导出器：非 nil 时每个请求退出时结算一条 span。
	handler.WithSpanExporter(spanExporter)
	// 注入共享熔断器：非 nil 时熔断状态跨副本共享（Redis 存储）。
	if sharedBreakerClient != nil {
		handler.WithSharedBreaker(sharedBreakerClient)
	}

	mux := http.NewServeMux()
	mux.Handle("/", handler)
	if cfg.Metrics.Enabled {
		// 指标端点独立挂载，避免与业务路由冲突。
		mux.Handle(cfg.Metrics.Path, metrics.Handler())
	}

	// 健康检查端点。
	//
	// 说明：
	//   - /healthz 只回答「进程还活着」，不检查任何外部依赖，
	//     否则 Redis 一抖就会把进程标记成不健康并触发重启，
	//     而额度层本来就是 fail-close，重启也救不回来。
	//   - /readyz 检查额度层可用性：额度层启用但 Redis 不可用时
	//     返回 503，让上游负载均衡知道这个实例暂时不能接流量。
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if quotaStore != nil {
			if err := quotaStore.Ping(r.Context()); err != nil {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"status":"unavailable","reason":"quota_store"}`))
				return
			}
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ready"}`))
	})

	srv := &http.Server{
		Addr:         cfg.Server.Listen,
		Handler:      mux,
		ReadTimeout:  cfg.Server.ReadTimeout,
		WriteTimeout: cfg.Server.WriteTimeout,
		IdleTimeout:  cfg.Server.IdleTimeout,
	}

	// 启动后台服务协程。
	go func() {
		logger.Info("网关启动",
			"listen", cfg.Server.Listen,
			"upstreams", len(cfg.Upstreams),
			"routes", len(cfg.Routes),
			"metrics", cfg.Metrics.Path,
		)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("网关异常退出", "error", err)
			os.Exit(1)
		}
	}()

	// 等待终止信号。
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	logger.Info("收到退出信号，开始优雅关闭")
	// 取消后台协程（额度回收任务），避免它们拖长关闭时间。
	stopRoot()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		logger.Error("优雅关闭失败", "error", err)
		os.Exit(1)
	}
	logger.Info("网关已退出")
}
