package api

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/magicCzc/EATC/controlplane/internal/auth"
	"github.com/magicCzc/EATC/controlplane/internal/sso"
	"github.com/magicCzc/EATC/controlplane/internal/store"
)

// logger 是处理器依赖的结构化日志器接口。
//
// 说明：
//   - 只声明用得到的方法，方便测试时注入假实现。
type logger interface {
	// Info 记录普通信息。
	Info(msg string, args ...any)
	// Error 记录错误。
	Error(msg string, args ...any)
	// Warn 记录告警。
	Warn(msg string, args ...any)
}

// Server 是控制面 HTTP 服务。
type Server struct {
	// db 是数据库句柄。
	db *store.DB
	// log 是结构化日志器。
	log *slog.Logger
	// mux 是路由表。
	mux *http.ServeMux
	// metrics 是 Prometheus 指标集合。
	metrics *Metrics
	// startTime 是进程启动时刻，用于计算 uptime。
	startTime time.Time
	// tm 是令牌管理器，负责签发与校验访问令牌。
	tm *auth.TokenManager
	// tokenState 是令牌状态提供者，用于吊销校验。
	//
	// 说明：
	//
	//	每个受保护请求都会经由它查询用户状态与令牌版本号，
	//	据此判断令牌是否已被吊销、用户是否仍可登录。
	//	为 nil 时跳过吊销校验（仅限本机调试）。
	tokenState auth.StateProvider
	// staticFS 是前端构建产物的文件系统，为 nil 时不提供静态资源。
	staticFS fs.FS
	// serviceToken 是数据面上报用的服务令牌，为空时禁用摄取入口。
	serviceToken string
	// ssoClient 是 OIDC 客户端，nil 表示 SSO 未启用。
	//
	// IMPORTANT: ssoHandler 持有本字段的指针（(*Server).ssoClientPtr），
	// 因为 WithSSOClient 在 routes() 之后才被调用——
	// 传值的话 handler 拿到的永远是构造时的 nil。
	ssoClient *sso.Client
}

// NewServer 创建控制面 HTTP 服务。
//
// 参数说明：
//   - db: [*store.DB] 数据库句柄
//   - log: [*slog.Logger] 日志器
//   - metrics: [*Metrics] 指标集合，为 nil 时内部创建默认实例
//   - tm: [*auth.TokenManager] 令牌管理器，为 nil 时禁用认证（仅限本机调试）
//
// 返回说明：
//   - [*Server] 服务实例
func NewServer(
	db *store.DB,
	log *slog.Logger,
	metrics *Metrics,
	tm *auth.TokenManager,
) *Server {
	if metrics == nil {
		metrics = NewMetrics()
	}
	s := &Server{
		db:        db,
		log:       log,
		mux:       http.NewServeMux(),
		metrics:   metrics,
		startTime: time.Now(),
		tm:        tm,
		// IMPORTANT: db 为 nil 时不能构造 provider——
		// 它的构造需要数据库句柄，nil 会导致后续查询 panic。
		tokenState: providerFor(db),
	}
	s.routes()
	return s
}

// providerFor 按数据库句柄构造令牌状态提供者。
//
// 参数说明：
//   - db: [*store.DB] 数据库句柄，可为 nil
//
// 返回说明：
//   - [auth.StateProvider] 令牌状态提供者；db 为 nil 时返回 nil
//
// 说明：
//
//	数据库不可用时返回 nil，
//	此时认证中间件跳过吊销校验。
//	这是刻意的降级：没有数据库就没有任何用户，
//	整套认证也无法正常工作。
func providerFor(db *store.DB) auth.StateProvider {
	if db == nil {
		return nil
	}
	return store.NewTokenStateProvider(db)
}

// WithStaticFS 挂载前端构建产物。
//
// 参数说明：
//   - distFS: [fs.FS] 前端构建产物文件系统
//
// 返回说明：
//   - [*Server] 服务实例自身，便于链式调用
//
// 说明：
//
//	静态资源必须在 routes() 之后挂载，
//	所以这里重新注册一次 "/" 路由。
//
//	注意注册的是不带方法限制的 "/" 而不是 "GET /"：
//	Go 1.22 的 ServeMux 规定「路径更泛但方法更少」的模式会与既有路由冲突，
//	而 "/api/v1/" 是匹配所有方法的，"/" 与它同为全方法且后者路径更泛，不冲突。
func (s *Server) WithStaticFS(distFS fs.FS) *Server {
	s.staticFS = distFS
	s.mux.Handle("/", StaticHandler(distFS))
	return s
}

// WithServiceToken 配置数据面上报用的服务令牌。
//
// 参数说明：
//   - token: [string] 服务令牌，为空时摄取入口不可用
//
// 返回说明：
//   - [*Server] 服务实例自身，便于链式调用
//
// 说明：
//
//	摄取处理器持有的是服务令牌的指针，
//	因此在 NewServer 之后调用本方法同样能生效。
func (s *Server) WithServiceToken(token string) *Server {
	s.serviceToken = token
	return s
}

// WithSSOClient 配置 OIDC 客户端。
//
// 参数说明：
//   - client: [*sso.Client] OIDC 客户端，nil 表示 SSO 未启用
//
// 返回说明：
//   - [*Server] 服务实例自身，便于链式调用
func (s *Server) WithSSOClient(client *sso.Client) *Server {
	s.ssoClient = client
	return s
}

// routes 注册所有路由。
func (s *Server) routes() {
	// 健康检查：只反映进程存活，不查数据库，避免数据库抖动导致重启风暴。
	s.mux.HandleFunc("GET /healthz", s.handleHealthz)
	// 就绪检查：查数据库，反映是否可对外服务。
	s.mux.HandleFunc("GET /readyz", s.handleReadyz)
	// 指标暴露。
	s.mux.Handle("GET /metrics", promhttp.HandlerFor(
		s.metrics.registry, promhttp.HandlerOpts{}))
	// 认证接口：登录与刷新不需要令牌，其余需要。
	authH := &authHandler{
		db:         s.db,
		tm:         s.tm,
		tokenState: s.tokenState,
		log:        s.log,
	}
	registerAuthRoutes(s.mux, authH, s.tm, s.tokenState)
	// 组织层级管理接口。
	org := &orgHandler{db: s.db, log: s.log}
	registerOrgRoutes(s.mux, org, s.tm, s.tokenState)
	// 管理端查询接口：用量、成本、策略、预算、模型、审计。
	manage := &manageHandler{db: s.db, log: s.log}
	registerManageRoutes(s.mux, manage, s.tm, s.tokenState)
	// 告警中心：告警规则与告警事件的查询、配置与处理。
	registerAlertRoutes(s.mux, manage, s.tm, s.tokenState)
	// 分析洞察：缓存命中率、错误分布、模型健康度等聚合视图。
	registerAnalyticsRoutes(s.mux, manage, s.tm, s.tokenState)
	// 模型目录写接口：供应商、逻辑模型、部署实例的增改删。
	registerCatalogRoutes(s.mux, manage, s.tm, s.tokenState)
	// 组件实例管理：三大开源组件的登记与版本固定。
	registerComponentRoutes(s.mux, manage, s.tm, s.tokenState)
	// 配置中心：配置版本、发布记录与变更日志的读写。
	registerConfigCenterRoutes(s.mux, manage, s.tm, s.tokenState)
	// 智能体治理：智能体注册表、行为审计流水与行为统计。
	registerAgentRoutes(s.mux, manage, s.tm, s.tokenState)
	// 数据面事件摄取接口与凭证、价格管理。
	//
	// IMPORTANT: serviceToken 传指针，摄取处理器在请求时才读取，
	// 这样 WithServiceToken 在路由注册之后设置也能生效。
	ingest := &ingestHandler{
		db:           s.db,
		log:          s.log,
		serviceToken: &s.serviceToken,
	}
	registerIngestRoutes(s.mux, ingest, s.tm, s.tokenState)
	// SSO OIDC 登录（P2-4）：client 为 nil 或未启用时端点返回未启用状态。
	// IMPORTANT: 传 (*Server).ssoClient 的二级指针——
	// WithSSOClient 在路由注册之后才调用，handler 每次请求时解引用，
	// 与 serviceToken 的指针模式一致。
	ssoH := &ssoHandler{db: s.db, tm: s.tm, server: s, log: s.log}
	registerSSORoutes(s.mux, ssoH)
	// 数据面额度规则下发：网关按服务令牌拉取预算规则（与 ingest 同一令牌）。
	dataplane := &dataplaneHandler{
		db:           s.db,
		log:          s.log,
		serviceToken: &s.serviceToken,
	}
	registerDataplaneRoutes(s.mux, dataplane)
	// 对账报表：导入上游账单、对账期间与差异明细查询。
	registerReconciliationRoutes(s.mux, &reconciliationHandler{
		db:  s.db,
		log: s.log,
	}, s.tm, s.tokenState)
	// 管理端 API 前缀兜底：未匹配的路径统一返回 404 统一结构。
	s.mux.HandleFunc("/api/v1/", s.handleAPIPrefix)
}

// Handler 返回可直接交给 http.Server 的处理器。
//
// 返回说明：
//   - [http.Handler] 带指标埋点的处理器
func (s *Server) Handler() http.Handler {
	return s.instrument(s.mux)
}

// instrument 为每个请求记录耗时与状态码。
//
// 参数说明：
//   - next: [http.Handler] 被包装的处理器
//
// 返回说明：
//   - [http.Handler] 埋点后的处理器
func (s *Server) instrument(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		s.metrics.ObserveRequest(r.Method, r.URL.Path, rec.status, time.Since(start))
	})
}

// statusRecorder 记录响应状态码的包装器。
type statusRecorder struct {
	// http.ResponseWriter 是底层写入器。
	http.ResponseWriter
	// status 是最终状态码。
	status int
}

// WriteHeader 记录状态码后转发。
//
// 参数说明：
//   - code: [int] HTTP 状态码
func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

// handleHealthz 处理健康检查。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	writeOK(w, requestID, map[string]any{
		"status":         "ok",
		"uptime_seconds": int(time.Since(s.startTime).Seconds()),
	})
}

// handleReadyz 处理就绪检查。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 说明：
//
//	数据库不可用时返回 503，让上层编排能正确摘流。
func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()

	if err := s.db.Ping(ctx); err != nil {
		s.log.Error("就绪检查失败", "error", err)
		writeError(w, http.StatusServiceUnavailable, CodeUnavailable,
			"数据库不可用", requestID)
		return
	}
	writeOK(w, requestID, map[string]any{"status": "ready"})
}

// handleAPIPrefix 处理管理端 API 的未匹配路径。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
func (s *Server) handleAPIPrefix(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	writeError(w, http.StatusNotFound, CodeNotFound,
		"接口不存在: "+r.URL.Path, requestID)
}

// Metrics 是控制面的 Prometheus 指标集合。
type Metrics struct {
	// registry 是指标注册表。
	registry *prometheus.Registry
	// requestsTotal 统计请求总数，按方法/路径/状态码分组。
	requestsTotal *prometheus.CounterVec
	// requestDuration 统计请求耗时分布。
	requestDuration *prometheus.HistogramVec
	// dbUp 表示数据库连通性，1 可用 0 不可用。
	//
	// 说明：prometheus.Gauge 是接口类型，不能用 *prometheus.Gauge。
	dbUp prometheus.Gauge
}

// NewMetrics 创建并注册控制面指标。
//
// 返回说明：
//   - [*Metrics] 指标集合
//
// 说明：
//
//	使用独立 registry 而非默认全局 registry，
//	避免与数据面网关的指标重复注册导致 panic。
func NewMetrics() *Metrics {
	reg := prometheus.NewRegistry()
	m := &Metrics{
		registry: reg,
		requestsTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "eatc_controlplane_request_total",
				Help: "控制面请求总数",
			},
			[]string{"method", "path", "status"},
		),
		requestDuration: prometheus.NewHistogramVec(
			prometheus.HistogramOpts{
				Name:    "eatc_controlplane_request_duration_seconds",
				Help:    "控制面请求耗时分布",
				Buckets: prometheus.DefBuckets,
			},
			[]string{"method", "path"},
		),
		dbUp: prometheus.NewGauge(
			prometheus.GaugeOpts{
				Name: "eatc_controlplane_db_up",
				Help: "控制面数据库连通性，1 可用 0 不可用",
			},
		),
	}
	reg.MustRegister(m.requestsTotal, m.requestDuration, m.dbUp)
	return m
}

// Registry 暴露指标注册表。
//
// 返回说明：
//   - [*prometheus.Registry] 注册表
func (m *Metrics) Registry() *prometheus.Registry {
	return m.registry
}

// ObserveRequest 记录一次请求的指标。
//
// 参数说明：
//   - method: [string] HTTP 方法
//   - path: [string] 请求路径
//   - status: [int] 状态码
//   - duration: [time.Duration] 耗时
func (m *Metrics) ObserveRequest(
	method, path string,
	status int,
	duration time.Duration,
) {
	m.requestsTotal.WithLabelValues(
		method, path, strconv.Itoa(status)).Inc()
	m.requestDuration.WithLabelValues(method, path).Observe(duration.Seconds())
}

// SetDBUp 设置数据库连通性指标。
//
// 参数说明：
//   - up: [bool] 是否可用
func (m *Metrics) SetDBUp(up bool) {
	if up {
		m.dbUp.Set(1)
		return
	}
	m.dbUp.Set(0)
}

// decodeJSONBody 解析 JSON 请求体。
//
// 参数说明：
//   - r: [*http.Request] 请求
//   - dst: [any] 目标结构体指针
//
// 返回说明：
//   - [error] 解析失败时的错误
//
// 异常情况：
//   - 请求体不是合法 JSON：返回错误，由调用方转 422。
//   - 请求体为空：返回错误，避免把零值当成合法输入。
func decodeJSONBody(r *http.Request, dst any) error {
	if r.Body == nil {
		return errors.New("请求体为空")
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	return nil
}

// TrimPath 规整路径，去掉首尾斜杠用于指标标签。
//
// 参数说明：
//   - p: [string] 原始路径
//
// 返回说明：
//   - [string] 规整后的路径
func TrimPath(p string) string {
	return strings.Trim(p, "/")
}
