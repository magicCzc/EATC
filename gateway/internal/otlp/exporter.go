// Package otlp 实现 OTLP/HTTP JSON 协议的链路追踪 span 导出器。
//
// 背景（PRD 缺口：trace_id 已贯通但缺少标准化的链路导出）：
//
//	trace 包已经让网关接入了 W3C Trace Context（trace_id 贯通
//	业务侧与网关侧），但「网关这一跳」的 span 数据没有出口——
//	排障时只能翻日志，无法在 Jaeger / Tempo 这类链路后端里
//	按 trace_id 直接看到网关的耗时、状态与归因维度。
//
//	本包把 span 按 OTLP/HTTP JSON 协议（OpenTelemetry 官方规范）
//	POST 到 {endpoint}/v1/traces，任何支持 OTLP 的后端都能接。
//
// WHY 手工 JSON 编码而不引入 opentelemetry-go：
//
//	项目约束是不新增任何第三方依赖。OTLP/HTTP JSON 的编码结构
//	固定且简单（嵌套的 resourceSpans → scopeSpans → spans），
//	手工编码几十行即可覆盖网关需要的全部字段
//	（hex ID、纳秒时间戳、字符串属性、状态码），
//	不必为此拖进一整套 OTel SDK 依赖树。
//
// 设计要点（对齐 telemetry.Reporter 的同一条红线）：
//
//  1. 绝不阻塞请求路径。Record 使用有界 channel + 非阻塞 select，
//     队列满时丢弃并记 Warn，而不是让调用方等待。
//  2. 观测失败绝不影响业务。导出失败只记日志不重试——
//     重试是业务请求才配得起的待遇，观测数据没有这个资格。
//  3. 采样是网关自己的决策。上游 traceparent 里的 Sampled 标志
//     不参与判定，避免「业务侧的采样策略」绑架网关的观测成本。
package otlp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"math"
	"math/rand"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// span 种类常量（OTLP SpanKind 枚举值）。
const (
	// SpanKindServer 表示本服务是这次操作的「服务端」：
	// 网关接收请求、处理并返回响应，正是这个角色。
	SpanKindServer = 2
)

// span 状态码常量（OTLP Status 枚举值）。
const (
	// StatusCodeUnset 表示状态未指定。
	//
	// 说明：OTel 语义约定里，4xx 这类「调用方问题」不算
	// 服务端这一跳的失败，保持 Unset 而不是记 Error。
	StatusCodeUnset = 0
	// StatusCodeOk 表示操作确认成功。
	StatusCodeOk = 1
	// StatusCodeError 表示操作发生了错误。
	StatusCodeError = 2
)

// 导出通道与缓冲相关的默认参数。
const (
	// DefaultServiceName 是未配置时的默认 service.name。
	DefaultServiceName = "eatc-gateway"

	// DefaultBatchSize 是默认单批导出的 span 数。
	DefaultBatchSize = 100

	// DefaultFlushInterval 是默认刷新间隔。
	DefaultFlushInterval = 5 * time.Second

	// DefaultQueueSize 是默认内存队列长度。
	DefaultQueueSize = 1024

	// DefaultTimeout 是默认单次导出超时。
	DefaultTimeout = 5 * time.Second
)

// tracesPath 是 OTLP/HTTP JSON 协议规定的 span 接收路径。
const tracesPath = "/v1/traces"

// scopeName 是 instrumentation scope 名称，
// 标识「这批 span 由哪个插桩组件产生」，便于后端区分数据来源。
const scopeName = "eatc-gateway/otlp"

// Config 是导出器的配置项。
type Config struct {
	// Endpoint 是 OTLP/HTTP 后端基地址，
	// 如 "http://127.0.0.1:4318"（OpenTelemetry Collector 默认端口）。
	Endpoint string

	// ServiceName 是 resource 属性 service.name 的取值，
	// 链路后端按它区分数据来源（相当于快递单上的「寄件网点」）。
	ServiceName string

	// SampleRatio 是采样率，取值 [0,1]。
	//
	// 说明：1.0 全量采集；0.1 表示每 10 条留 1 条。
	// 越界值在构造时收敛到合法区间。
	SampleRatio float64

	// BatchSize 是单次导出的最大 span 数，<= 0 时用默认值。
	BatchSize int

	// FlushInterval 是刷新间隔，凑不满一批也按这个间隔发走。
	// <= 0 时用默认值。
	FlushInterval time.Duration

	// QueueSize 是内存队列长度，满时丢弃 span 并记 Warn，
	// 绝不阻塞请求路径。<= 0 时用默认值。
	QueueSize int

	// Timeout 是单次导出超时，<= 0 时用默认值。
	Timeout time.Duration
}

// Attribute 是一个 span 属性（key + 字符串值）。
//
// 说明：
//
//	网关的归因维度（http.method、model、upstream 等）全是字符串，
//	属性值只支持 stringValue 已经够用，不必实现 OTLP 的
//	intValue/doubleValue/boolValue 全家桶。
type Attribute struct {
	// Key 是属性名，建议使用 OTel 语义约定的命名（http.method 等）。
	Key string

	// StringValue 是属性值。
	StringValue string
}

// StringAttribute 构造一个字符串属性。
//
// 参数说明：
//   - key: [string] 属性名
//   - value: [string] 属性值
//
// 返回说明：
//   - [Attribute] 字符串属性
//
// 使用示例：
// >>> a := otlp.StringAttribute("http.method", "POST")
// >>> fmt.Println(a.Key)
func StringAttribute(key, value string) Attribute {
	return Attribute{Key: key, StringValue: value}
}

// Span 是一次操作的追踪单元。
//
// 说明：
//
//	TraceID/SpanID/ParentSpanID 都是 W3C Trace Context 的
//	hex 字符串（trace_id 32 位、span_id 16 位），与 trace 包
//	产出的格式一致，无需转换即可对接。
type Span struct {
	// TraceID 是调用链 ID（32 位 hex），同一条业务链全程一致。
	TraceID string

	// SpanID 是本操作的 ID（16 位 hex）。
	SpanID string

	// ParentSpanID 是父 span ID（16 位 hex），空表示根 span。
	ParentSpanID string

	// Name 是 span 名称，通常是「操作语义 + 路径」。
	Name string

	// Kind 是 span 种类（如 SpanKindServer）。
	Kind int

	// Start 是操作开始时刻。
	Start time.Time

	// End 是操作结束时刻。
	End time.Time

	// Attributes 是归因维度属性列表。
	Attributes []Attribute

	// StatusCode 是 span 状态（StatusCodeUnset/Ok/Error）。
	StatusCode int
}

// Exporter 是 OTLP/HTTP JSON 链路追踪导出器（异步批量模式）。
//
// IMPORTANT: 线程安全。所有方法可并发调用。
type Exporter struct {
	// cfg 是生效配置（构造时已收敛默认值）。
	cfg Config
	// log 是结构化日志器。
	log *slog.Logger
	// client 是导出用的 HTTP 客户端。
	client *http.Client
	// endpoint 是完整的导出地址（含 /v1/traces）。
	endpoint string
	// queue 是 span 队列，有界。
	queue chan Span
	// wg 等待后台协程退出。
	wg sync.WaitGroup
	// closed 标记导出器是否已关闭。
	closed atomic.Bool
	// started 标记后台导出协程是否已启动。
	// 未启动（如未配置 Endpoint）时 Close 不允许关闭 channel。
	started bool

	// sampleRatio 是归一化后的采样率。
	sampleRatio float64

	// dropped 统计因队列满而丢弃的 span 数。
	dropped atomic.Int64
	// failed 统计导出失败的 span 数。
	failed atomic.Int64
	// sent 统计成功导出的 span 数。
	sent atomic.Int64
}

// NewExporter 创建导出器并启动后台导出协程。
//
// 参数说明：
//   - cfg: [Config] 配置项（默认值在此收敛）
//   - log: [*slog.Logger] 日志器，nil 时丢弃输出
//
// 返回说明：
//   - [*Exporter] 导出器实例
//
// 异常情况：
//   - Endpoint 为空时导出器处于禁用状态，
//     Record 静默丢弃 span，不产生任何网络请求。
//
// 使用示例：
// >>> exp := otlp.NewExporter(otlp.Config{Endpoint: "http://127.0.0.1:4318"}, logger)
// >>> defer exp.Close()
// >>> exp.Record(otlp.Span{Name: "demo"})
func NewExporter(cfg Config, log *slog.Logger) *Exporter {
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	// 各项配置非法时收敛为默认值：配置写错不该让观测能力消失，
	// 更不该让网关起不来（与 telemetry.New 同一收敛口径）。
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = DefaultBatchSize
	}
	if cfg.FlushInterval <= 0 {
		cfg.FlushInterval = DefaultFlushInterval
	}
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = DefaultQueueSize
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultTimeout
	}
	if cfg.ServiceName == "" {
		cfg.ServiceName = DefaultServiceName
	}

	e := &Exporter{
		cfg:      cfg,
		log:      log,
		client:   &http.Client{Timeout: cfg.Timeout},
		endpoint: strings.TrimRight(cfg.Endpoint, "/") + tracesPath,
		queue:    make(chan Span, cfg.QueueSize),
	}
	// 采样率归一化：越界收敛、NaN 按「全丢弃」处理——
	// 采样率算不出来时宁可少报，不能多报拖垮链路后端。
	e.sampleRatio = cfg.SampleRatio
	if math.IsNaN(e.sampleRatio) || e.sampleRatio < 0 {
		e.sampleRatio = 0
	}
	if e.sampleRatio > 1 {
		e.sampleRatio = 1
	}

	// 未配置端点时禁用：宁可不报，也不把请求打到空地址上。
	if cfg.Endpoint == "" {
		log.Warn("OTLP 导出器未配置 endpoint，链路追踪导出已禁用")
		return e
	}

	e.started = true
	e.wg.Add(1)
	go e.run()

	log.Info("OTLP 链路追踪导出器已启用",
		"endpoint", e.endpoint,
		"service_name", cfg.ServiceName,
		"sample_ratio", e.sampleRatio,
		"queue_size", cfg.QueueSize,
		"batch_size", cfg.BatchSize,
		"flush_interval", cfg.FlushInterval)
	return e
}

// Record 投递一条 span（非阻塞）。
//
// 参数说明：
//   - span: [Span] 待导出的 span
//
// 说明：
//
//	采样判定在这里完成（网关自己的采样决策）；
//	队列满时直接丢弃并记 Warn，绝不阻塞调用方（请求路径）。
func (e *Exporter) Record(span Span) {
	if e.closed.Load() || e.cfg.Endpoint == "" {
		return
	}

	// 采样决策：按比例丢弃。
	//
	// 说明：rand.Float64() 返回 [0,1)，
	//   ratio=0 时恒满足「随机数 >= 0」→ 全丢弃；
	//   ratio>=1 时本分支不会进入 → 全采集。
	if e.sampleRatio < 1 && rand.Float64() >= e.sampleRatio {
		return
	}

	select {
	case e.queue <- span:
	default:
		// 队列已满：丢弃并记 Warn。
		// 说明：宁可丢一条观测数据，也不能让观测拖垮转发链路。
		e.dropped.Add(1)
		e.log.Warn("span 队列已满，丢弃一条追踪数据",
			"dropped_total", e.dropped.Load(),
			"span", span.Name)
	}
}

// Close 关闭导出器，把队列里剩余的 span 全部导出后再退出。
//
// 返回说明：
//   - [error] 关闭过程中的错误（已尽力而为，不阻断退出）
//
// 说明：
//
//	后台协程会先清空队列再退出，保证进程退出前不丢残数据；
//	重复调用是安全的（幂等）。
func (e *Exporter) Close() error {
	if !e.closed.CompareAndSwap(false, true) {
		return nil
	}
	// IMPORTANT: 后台协程未启动时不能 close channel——
	// 对没有接收方的 channel 执行 close 虽不 panic，
	// 但这是未启动协程时的纪律性防线，避免将来改动时踩坑。
	if e.started {
		close(e.queue)
		e.wg.Wait()
	}
	return nil
}

// run 是后台批量导出协程。
//
// 说明：
//
//	队列关闭后先把剩余 span 全部刷完再退出（Close 残余 flush）。
func (e *Exporter) run() {
	defer e.wg.Done()

	ticker := time.NewTicker(e.cfg.FlushInterval)
	defer ticker.Stop()

	batch := make([]Span, 0, e.cfg.BatchSize)

	flush := func() {
		if len(batch) == 0 {
			return
		}
		e.export(batch)
		batch = batch[:0]
	}

	for {
		select {
		case span, ok := <-e.queue:
			if !ok {
				// 队列已关闭：把剩余事件刷完。
				for {
					select {
					case s, more := <-e.queue:
						if !more {
							flush()
							return
						}
						batch = append(batch, s)
						if len(batch) >= e.cfg.BatchSize {
							flush()
						}
					default:
						flush()
						return
					}
				}
			}
			batch = append(batch, span)
			if len(batch) >= e.cfg.BatchSize {
				flush()
			}

		case <-ticker.C:
			flush()
		}
	}
}

// export 导出一批 span 到 OTLP 后端。
//
// 参数说明：
//   - batch: [[]Span] span 批次
//
// 说明：
//
//	失败只记日志不重试——观测行为绝不影响业务，
//	重试只会把「观测的失败」放大成「请求路径的负担」。
func (e *Exporter) export(batch []Span) {
	body, err := encodeSpans(e.cfg.ServiceName, scopeName, batch)
	if err != nil {
		e.failed.Add(int64(len(batch)))
		e.log.Error("编码 OTLP 请求体失败", "error", err, "count", len(batch))
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), e.cfg.Timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.endpoint,
		bytes.NewReader(body))
	if err != nil {
		e.failed.Add(int64(len(batch)))
		e.log.Error("构造导出请求失败", "error", err, "count", len(batch))
		return
	}
	// OTLP/HTTP JSON 协议要求 Content-Type: application/json。
	req.Header.Set("Content-Type", "application/json")

	resp, err := e.client.Do(req)
	if err != nil {
		e.failed.Add(int64(len(batch)))
		e.log.Warn("OTLP 导出失败",
			"error", err, "count", len(batch),
			"failed_total", e.failed.Load())
		return
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	// 只读取少量响应内容用于排障，避免大响应体占用内存。
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		e.failed.Add(int64(len(batch)))
		e.log.Warn("OTLP 导出被后端拒绝",
			"status", resp.StatusCode,
			"count", len(batch),
			"failed_total", e.failed.Load())
		return
	}

	e.sent.Add(int64(len(batch)))
	e.log.Debug("OTLP 导出成功",
		"count", len(batch), "sent_total", e.sent.Load())
}

// wireAttrValue 是 OTLP JSON 的属性值包装。
//
// 说明：
//
//	OTLP 的 anyValue 是 oneof 结构，JSON 编码时只出现
//	所选取类型的字段（这里只用 stringValue）。
type wireAttrValue struct {
	StringValue string `json:"stringValue"`
}

// wireAttribute 是 OTLP JSON 的属性线格式。
type wireAttribute struct {
	Key   string        `json:"key"`
	Value wireAttrValue `json:"value"`
}

// wireStatus 是 span 状态的线格式。
type wireStatus struct {
	Code int `json:"code"`
}

// wireSpan 是 OTLP JSON 的 span 线格式。
//
// IMPORTANT: traceId/spanId/parentSpanId 是 hex 字符串；
// startTimeUnixNano/endTimeUnixNano 是「字符串形式的纳秒数」——
// OTLP JSON 规范要求 64 位整数编码为字符串，
// 避免 JavaScript 侧解析时丢失精度（Number 只有 53 位安全整数）。
type wireSpan struct {
	TraceID           string          `json:"traceId"`
	SpanID            string          `json:"spanId"`
	ParentSpanID      string          `json:"parentSpanId,omitempty"`
	Name              string          `json:"name"`
	Kind              int             `json:"kind"`
	StartTimeUnixNano string          `json:"startTimeUnixNano"`
	EndTimeUnixNano   string          `json:"endTimeUnixNano"`
	Attributes        []wireAttribute `json:"attributes,omitempty"`
	Status            wireStatus      `json:"status"`
}

// wireScope 是 instrumentation scope 的线格式。
type wireScope struct {
	Name string `json:"name"`
}

// wireScopeSpans 是同一插桩 scope 下 span 集合的线格式。
type wireScopeSpans struct {
	Scope wireScope  `json:"scope"`
	Spans []wireSpan `json:"spans"`
}

// wireResource 是 resource 的线格式（这里只带 service.name）。
type wireResource struct {
	Attributes []wireAttribute `json:"attributes"`
}

// wireResourceSpans 是单个 resource 的 span 集合。
type wireResourceSpans struct {
	Resource   wireResource     `json:"resource"`
	ScopeSpans []wireScopeSpans `json:"scopeSpans"`
}

// wireTracesRequest 是 OTLP 导出请求的顶层结构。
type wireTracesRequest struct {
	ResourceSpans []wireResourceSpans `json:"resourceSpans"`
}

// encodeSpans 把 span 批次编码成 OTLP/HTTP JSON 请求体。
//
// 参数说明：
//   - serviceName: [string] resource 属性 service.name 的取值
//   - scope: [string] instrumentation scope 名称
//   - spans: [[]Span] span 批次
//
// 返回说明：
//   - [[]byte] JSON 请求体
//   - [error] 编码失败时的错误（理论上是零概率：字段全是
//     字符串与整数，不存在无法编码的类型；保留错误路径
//     是为了不让「编码异常」静默变成一条损坏的请求）
//
// 使用示例：
// >>> body, err := encodeSpans("eatc-gateway", "eatc-gateway/otlp",
// >>>     []otlp.Span{{Name: "demo", Start: time.Now(), End: time.Now()}})
// >>> fmt.Println(len(body) > 0, err == nil)
//
// 异常情况：
//   - Start/End 为零值时会编码出「公元 1 年」的纳秒数——
//     调用方必须自行保证时间已赋值（proxy 侧在 defer 结算时赋值）。
func encodeSpans(serviceName, scope string, spans []Span) ([]byte, error) {
	wire := make([]wireSpan, 0, len(spans))
	for i := range spans {
		s := &spans[i]
		attrs := make([]wireAttribute, 0, len(s.Attributes))
		for _, a := range s.Attributes {
			attrs = append(attrs, wireAttribute{
				Key:   a.Key,
				Value: wireAttrValue{StringValue: a.StringValue},
			})
		}
		// 纳秒时间戳以字符串形式编码（OTLP JSON 规范要求）。
		wire = append(wire, wireSpan{
			TraceID:           s.TraceID,
			SpanID:            s.SpanID,
			ParentSpanID:      s.ParentSpanID,
			Name:              s.Name,
			Kind:              s.Kind,
			StartTimeUnixNano: strconv.FormatInt(s.Start.UnixNano(), 10),
			EndTimeUnixNano:   strconv.FormatInt(s.End.UnixNano(), 10),
			Attributes:        attrs,
			Status:            wireStatus{Code: s.StatusCode},
		})
	}

	req := wireTracesRequest{
		ResourceSpans: []wireResourceSpans{{
			Resource: wireResource{
				Attributes: []wireAttribute{{
					Key:   "service.name",
					Value: wireAttrValue{StringValue: serviceName},
				}},
			},
			ScopeSpans: []wireScopeSpans{{
				Scope: wireScope{Name: scope},
				Spans: wire,
			}},
		}},
	}
	return json.Marshal(req)
}
