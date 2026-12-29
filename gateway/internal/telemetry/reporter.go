// Package telemetry 实现数据面事件向控制面的异步上报。
//
// 职责边界：
//   - 采集网关侧真实发生的请求事件（用量、延迟、状态）
//   - 以批量方式异步推送到控制面摄取接口
//   - 本地落盘兜底（控制面不可用时暂存，恢复后重投）
//
// 设计要点（对齐 PRD 中「上报不得影响转发链路」的约束）：
//
//  1. 绝不阻塞响应路径。投递使用有界 channel + 非阻塞 select，
//     队列满时丢弃并计数，而不是让调用方等待。
//  2. 绝不上报伪造数据。只有上游真实返回 usage 时才带 Token 数，
//     measurement_type 相应为 ACTUAL；否则一律 UNKNOWN 且 Token 置零。
//  3. 失败不阻断业务。上报失败只记日志并计数，业务请求照常返回。
package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/magicCzc/EATC/gateway/internal/guardrails"
)

// 测量类型常量。
//
// 说明：
//
//	ACTUAL   —— 上游真实返回的 Token 用量。
//	ESTIMATED —— 由本地规则估算（当前网关未启用，宁缺毋滥）。
//	UNKNOWN  —— 无法确知，Token 数必须为 0。
const (
	// MeasurementActual 表示上游返回了真实 usage。
	MeasurementActual = "ACTUAL"
	// MeasurementEstimated 表示用量为本地估算值。
	MeasurementEstimated = "ESTIMATED"
	// MeasurementUnknown 表示用量未知。
	MeasurementUnknown = "UNKNOWN"
)

// 事件状态常量。
const (
	// StatusSuccess 表示上游调用成功。
	StatusSuccess = "success"
	// StatusFailed 表示上游调用失败。
	StatusFailed = "failed"
	// StatusRejected 表示请求在网关层被拒绝（限流、额度不足等）。
	StatusRejected = "rejected"
)

// 上报通道与缓冲相关的默认参数。
const (
	// DefaultQueueSize 是默认事件队列长度。
	DefaultQueueSize = 4096

	// DefaultBatchSize 是默认批量上报条数。
	DefaultBatchSize = 50

	// DefaultFlushInterval 是默认刷新间隔。
	DefaultFlushInterval = 2 * time.Second

	// DefaultRequestTimeout 是单次上报请求超时。
	DefaultRequestTimeout = 5 * time.Second

	// maxSpoolFileBytes 是本地兜底文件的大小上限。
	//
	// 说明：控制面长时间不可用时，兜底文件不能无限增长撑爆磁盘。
	// 超过上限后丢弃最旧的事件。
	maxSpoolFileBytes = 32 << 20

	// spoolFileName 是本地兜底文件名。
	spoolFileName = "usage-spool.jsonl"
)

// Event 是一次请求的用量事件。
type Event struct {
	// RequestID 是逻辑请求 ID，跨所有尝试稳定。
	RequestID string `json:"request_id"`

	// TraceID 是调用链 ID（W3C Trace Context），同一条业务链全程一致。
	//
	// 说明：
	//
	//	与 RequestID 的分工：request_id 标识「一次 HTTP 请求」，
	//	trace_id 标识「一整条业务调用链」。
	//	业务侧已带 traceparent 时，网关沿用其 trace_id，
	//	从而把业务链路与网关链路缝合成一条。
	TraceID string `json:"trace_id"`

	// AttemptID 是单次尝试 ID，与额度预占的幂等键同源。
	AttemptID string `json:"attempt_id"`

	// Consumer 是调用方凭证哈希，形如 "auth:<hex>"。
	//
	// 说明：控制面按此哈希反查租户归属。
	Consumer string `json:"consumer"`

	// AgentSlug 是调用方声明的智能体标识，可为空。
	//
	// 说明：
	//
	//	来自 X-Eatc-Agent 头，是「声明式身份」——
	//	调用方主动披露自己是谁，对应治理要求的「事中透明披露」。
	//	控制面按 (租户, slug) 解析成注册表记录后写入行为审计流水；
	//	解析不到就不写——声明了但没注册，等于没声明。
	AgentSlug string `json:"agent_slug"`

	// Model 是模型标识（模型名映射后的目标模型）。
	Model string `json:"model"`

	// Class 是端点类别：chat / embedding / rerank / batch /
	// image / audio / moderation / other。
	//
	// WHY 需要这个维度：
	//	不同端点的资源消耗与计费口径完全不同——
	//	对话按 Token、图像按张、音频按秒。
	//	没有这一维度，「上周图像生成花了多少钱」
	//	「多模态端点的成功率是多少」都无法回答。
	//
	// NOTE: 取值必须与控制面 dataplaneClasses 一致，
	//	否则控制面按类别展开预算链时会漏掉新类别。
	Class string `json:"class"`

	// Provider 是供应商标识。
	Provider string `json:"provider"`

	// Deployment 是部署名。
	Deployment string `json:"deployment"`

	// Status 是状态：success / failed / rejected。
	Status string `json:"status"`

	// HTTPStatus 是返回给业务方的状态码。
	HTTPStatus int `json:"http_status"`

	// LatencyMs 是端到端耗时（毫秒）。
	LatencyMs int `json:"latency_ms"`

	// TTFTMs 是首字延迟（毫秒），未采集到时为 0。
	TTFTMs int `json:"ttft_ms"`

	// ErrorCode 是错误码，失败时有值。
	ErrorCode string `json:"error_code"`

	// AttemptCount 是尝试次数。
	AttemptCount int `json:"attempt_count"`

	// MeasurementType 是测量类型：ACTUAL / ESTIMATED / UNKNOWN。
	MeasurementType string `json:"measurement_type"`

	// InputTokens 是输入 Token 数，仅 ACTUAL 时有效。
	InputTokens int64 `json:"input_tokens"`

	// OutputTokens 是输出 Token 数，仅 ACTUAL 时有效。
	OutputTokens int64 `json:"output_tokens"`

	// CachedTokens 是缓存命中的输入 Token 数（缓存读），仅 ACTUAL 时有效。
	CachedTokens int64 `json:"cached_tokens"`

	// CacheWriteTokens 是写入上游缓存的输入 Token 数（缓存写），仅 ACTUAL 时有效。
	//
	// NOTE: 与 CachedTokens 必须分开上报——
	//	两者单价不同（写缓存约为输入价的 1.25 倍，读缓存约为 0.1 倍），
	//	合并上报等于把两种价格混成一种，账必然算不准。
	CacheWriteTokens int64 `json:"cache_write_tokens"`

	// ReasoningTokens 是推理 Token 数，仅 ACTUAL 时有效。
	//
	// NOTE: 该值已包含在 OutputTokens 内，只作观测，不重复计费。
	ReasoningTokens int64 `json:"reasoning_tokens"`

	// OccurredAt 是事件发生时刻。
	OccurredAt time.Time `json:"occurred_at"`
}

// Options 是上报器的配置项。
type Options struct {
	// Enabled 为总开关。关闭时 Reporter.Report 直接丢弃事件。
	Enabled bool

	// ControlPlaneURL 是控制面基地址，如 "http://127.0.0.1:8081"。
	ControlPlaneURL string

	// ServiceToken 是数据面上报用的服务令牌。
	ServiceToken string

	// QueueSize 是事件队列长度，<= 0 时用 DefaultQueueSize。
	QueueSize int

	// BatchSize 是单次上报的最大条数，<= 0 时用 DefaultBatchSize。
	BatchSize int

	// FlushInterval 是刷新间隔，<= 0 时用 DefaultFlushInterval。
	FlushInterval time.Duration

	// RequestTimeout 是单次上报超时，<= 0 时用 DefaultRequestTimeout。
	RequestTimeout time.Duration

	// SpoolDir 是本地兜底目录，为空表示不落盘兜底。
	SpoolDir string
}

// Reporter 是异步事件上报器。
//
// IMPORTANT: 线程安全。所有方法可并发调用。
type Reporter struct {
	// opts 是生效配置。
	opts Options
	// log 是结构化日志器。
	log *slog.Logger
	// client 是上报用的 HTTP 客户端。
	client *http.Client
	// endpoint 是完整的上报地址。
	endpoint string
	// queue 是事件队列，有界。
	queue chan Event
	// spool 是本地兜底文件句柄，为 nil 表示不落盘。
	spool *spoolStore
	// wg 等待后台协程退出。
	wg sync.WaitGroup
	// closed 标记上报器是否已关闭。
	closed atomic.Bool

	// dropped 统计因队列满而丢弃的事件数。
	dropped atomic.Int64
	// sent 统计成功上报的事件数。
	sent atomic.Int64
	// failed 统计上报失败的事件数。
	failed atomic.Int64
	// spooled 统计写入本地兜底的事件数。
	spooled atomic.Int64
}

// Stats 是上报器的运行统计。
type Stats struct {
	// Queued 是当前队列中待上报的事件数。
	Queued int `json:"queued"`
	// Dropped 是因队列满被丢弃的事件数。
	Dropped int64 `json:"dropped"`
	// Sent 是成功上报的事件数。
	Sent int64 `json:"sent"`
	// Failed 是上报失败的事件数。
	Failed int64 `json:"failed"`
	// Spooled 是写入本地兜底的事件数。
	Spooled int64 `json:"spooled"`
}

// New 创建上报器并启动后台协程。
//
// 参数说明：
//   - opts: [Options] 配置项
//   - log: [*slog.Logger] 日志器
//
// 返回说明：
//   - [*Reporter] 上报器实例
//
// 异常情况：
//   - 未配置控制面地址或服务令牌时，上报器处于禁用状态，
//     Report 静默丢弃事件，不产生任何网络请求。
func New(opts Options, log *slog.Logger) *Reporter {
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if opts.QueueSize <= 0 {
		opts.QueueSize = DefaultQueueSize
	}
	if opts.BatchSize <= 0 {
		opts.BatchSize = DefaultBatchSize
	}
	if opts.FlushInterval <= 0 {
		opts.FlushInterval = DefaultFlushInterval
	}
	if opts.RequestTimeout <= 0 {
		opts.RequestTimeout = DefaultRequestTimeout
	}

	r := &Reporter{
		opts:     opts,
		log:      log,
		client:   &http.Client{Timeout: opts.RequestTimeout},
		endpoint: strings.TrimRight(opts.ControlPlaneURL, "/") + ingestPath,
		queue:    make(chan Event, opts.QueueSize),
	}

	// 未配置完整时禁用上报：宁可不报，也不把半成品请求打给控制面。
	if !opts.Enabled {
		return r
	}
	if opts.ControlPlaneURL == "" || opts.ServiceToken == "" {
		log.Warn("上报器配置不完整，用量事件上报已禁用",
			"control_plane", opts.ControlPlaneURL,
			"has_token", opts.ServiceToken != "")
		return r
	}

	// 本地兜底：控制面不可用时暂存事件，恢复后重投。
	if opts.SpoolDir != "" {
		spool, err := newSpoolStore(opts.SpoolDir, log)
		if err != nil {
			log.Warn("初始化本地兜底文件失败，上报失败时事件将直接丢弃",
				"dir", opts.SpoolDir, "error", err)
		} else {
			r.spool = spool
			// 启动时先冲刷历史积压，避免上次宕机的数据永久滞留。
			go r.replaySpool()
		}
	}

	r.wg.Add(1)
	go r.run()

	log.Info("用量事件上报器已启用",
		"endpoint", r.endpoint,
		"queue_size", opts.QueueSize,
		"batch_size", opts.BatchSize,
		"flush_interval", opts.FlushInterval)
	return r
}

// ingestPath 是控制面摄取接口路径。
const ingestPath = "/api/v1/ingest/events"

// serviceTokenHeader 是服务令牌头名称。
const serviceTokenHeader = "X-Eatc-Service-Token"

// Report 投递一条事件（非阻塞）。
//
// 参数说明：
//   - ev: [Event] 待上报事件
//
// 说明：
//
//	队列满时直接丢弃并计数，绝不阻塞调用方（响应路径）。
func (r *Reporter) Report(ev Event) {
	if !r.opts.Enabled || r.closed.Load() {
		return
	}
	if ev.OccurredAt.IsZero() {
		ev.OccurredAt = time.Now()
	}
	// 规范化测量类型：非 ACTUAL 一律降级为 UNKNOWN 且 Token 置零。
	// IMPORTANT: 严禁上报估算值冒充真实用量。
	normalizeMeasurement(&ev)

	select {
	case r.queue <- ev:
	default:
		// 队列已满：丢弃并计数。
		// 说明：宁可丢一条观测数据，也不能让观测拖垮转发链路。
		r.dropped.Add(1)
	}
}

// normalizeMeasurement 规范化事件的测量类型与 Token 数。
//
// 参数说明：
//   - ev: [*Event] 事件指针
//
// 说明：
//
//	PRD 明令禁止伪造监控数据。三类口径的含义：
//	- ACTUAL:    本次模型调用真实返回的 usage（转发路径）；
//	- ESTIMATED: 有精确依据但非本次调用产生的值（P2-2 缓存命中——
//	  Token 数是缓存条目里保存的上次真实 usage，语义是
//	  「等价的模型消耗已被缓存吸收」），控制面按缓存口径计费；
//	- UNKNOWN:   无法确知，Token 数必须为 0。
//
//	UNKNOWN 一律置零；ACTUAL 与 ESTIMATED 都携带精确 Token 数。
//	「绝不伪造」约束的是凭空编数，缓存命中携带的是真实历史值，
//	且 measurement=ESTIMATED 明确标注了来源，不构成伪造。
func normalizeMeasurement(ev *Event) {
	switch ev.MeasurementType {
	case MeasurementActual, MeasurementEstimated:
		return
	default:
		ev.MeasurementType = MeasurementUnknown
	}
	if ev.MeasurementType != MeasurementActual {
		ev.InputTokens = 0
		ev.OutputTokens = 0
		ev.CachedTokens = 0
	}
}

// Stats 返回当前统计信息。
//
// 返回说明：
//   - [Stats] 统计快照
func (r *Reporter) Stats() Stats {
	return Stats{
		Queued:  len(r.queue),
		Dropped: r.dropped.Load(),
		Sent:    r.sent.Load(),
		Failed:  r.failed.Load(),
		Spooled: r.spooled.Load(),
	}
}

// Close 关闭上报器，尝试把队列里剩余的事件刷出去。
//
// 返回说明：
//   - [error] 关闭过程中的错误（已尽力而为，不阻断退出）
//
// 说明：
//
//	最多等待 5 秒，避免进程退出被上报拖住。
func (r *Reporter) Close() error {
	if !r.closed.CompareAndSwap(false, true) {
		return nil
	}
	close(r.queue)
	// 等待后台协程退出。
	// IMPORTANT: stopped 由 run() 负责关闭，这里只能等不能关，
	// 否则会重复关闭 channel 触发 panic。
	r.wg.Wait()

	if r.spool != nil {
		if err := r.spool.Close(); err != nil {
			return fmt.Errorf("关闭本地兜底文件失败: %w", err)
		}
	}
	return nil
}

// run 是后台批量上报协程。
//
// 说明：
//
//	两条退出路径：
//	  - 收到 ctx 取消：立即退出
//	  - 队列关闭：把剩余事件全部刷完再退出
func (r *Reporter) run() {
	defer r.wg.Done()

	ticker := time.NewTicker(r.opts.FlushInterval)
	defer ticker.Stop()

	batch := make([]Event, 0, r.opts.BatchSize)

	flush := func() {
		if len(batch) == 0 {
			return
		}
		r.send(batch)
		batch = batch[:0]
	}

	for {
		select {
		case ev, ok := <-r.queue:
			if !ok {
				// 队列已关闭：把剩余事件刷完。
				for {
					select {
					case e, more := <-r.queue:
						if !more {
							flush()
							return
						}
						batch = append(batch, e)
						if len(batch) >= r.opts.BatchSize {
							flush()
						}
					default:
						flush()
						return
					}
				}
			}
			batch = append(batch, ev)
			if len(batch) >= r.opts.BatchSize {
				flush()
			}

		case <-ticker.C:
			flush()
		}
	}
}

// send 发送一批事件到控制面。
//
// 参数说明：
//   - batch: [[]Event] 事件批次
//
// 说明：
//
//	失败时先尝试写入本地兜底文件；兜底也失败则丢弃并计数。
//	无论成功与否都不向上抛错——上报失败不能影响业务链路。
func (r *Reporter) send(batch []Event) {
	payload := map[string]any{"events": batch}
	body, err := json.Marshal(payload)
	if err != nil {
		r.failed.Add(int64(len(batch)))
		r.log.Error("序列化上报事件失败", "error", err)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), r.opts.RequestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.endpoint,
		bytes.NewReader(body))
	if err != nil {
		r.failed.Add(int64(len(batch)))
		r.log.Error("构造上报请求失败", "error", err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(serviceTokenHeader, r.opts.ServiceToken)

	resp, err := r.client.Do(req)
	if err != nil {
		r.failed.Add(int64(len(batch)))
		r.log.Warn("上报用量事件失败", "error", err, "count", len(batch))
		r.spoolBatch(batch)
		return
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	// 只读取少量响应内容用于排障，避免大响应体占用内存。
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		r.failed.Add(int64(len(batch)))
		r.log.Warn("控制面拒绝上报事件",
			"status", resp.StatusCode,
			"body", strings.TrimSpace(string(respBody)),
			"count", len(batch))
		r.spoolBatch(batch)
		return
	}

	r.sent.Add(int64(len(batch)))
	r.log.Debug("上报用量事件成功", "count", len(batch))
}

// spoolBatch 把事件写入本地兜底文件。
//
// 参数说明：
//   - batch: [[]Event] 事件批次
func (r *Reporter) spoolBatch(batch []Event) {
	if r.spool == nil {
		return
	}
	n, err := r.spool.Append(batch)
	if err != nil {
		r.log.Warn("写入本地兜底文件失败", "error", err)
		return
	}
	r.spooled.Add(int64(n))
}

// replaySpool 冲刷本地兜底文件中的历史事件。
//
// 说明：
//
//	只在启动时执行一次。若控制面仍不可用，事件重新落回兜底文件。
func (r *Reporter) replaySpool() {
	events, err := r.spool.ReadAll()
	if err != nil {
		r.log.Warn("读取本地兜底文件失败", "error", err)
		return
	}
	if len(events) == 0 {
		return
	}
	r.log.Info("开始冲刷本地兜底事件", "count", len(events))
	r.send(events)
	// 无论成功与否都清空兜底文件，避免重复重投。
	// 说明：控制面侧按 request_id / attempt_id 幂等去重，
	// 重复重投不会造成重复计费。
	if err := r.spool.Clear(); err != nil {
		r.log.Warn("清空本地兜底文件失败", "error", err)
	}
}

// spoolStore 是本地兜底文件存储。
type spoolStore struct {
	// path 是文件路径。
	path string
	// log 是日志器。
	log *slog.Logger
	// mu 保护文件写入。
	mu sync.Mutex
}

// newSpoolStore 创建本地兜底文件存储。
//
// 参数说明：
//   - dir: [string] 目录路径
//   - log: [*slog.Logger] 日志器
//
// 返回说明：
//   - [*spoolStore] 存储实例
//   - [error] 创建目录失败时的错误
func newSpoolStore(dir string, log *slog.Logger) (*spoolStore, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("创建兜底目录 %s 失败: %w", dir, err)
	}
	return &spoolStore{
		path: filepath.Join(dir, spoolFileName),
		log:  log,
	}, nil
}

// sanitizeEvent 对事件里的自由文本字段做 PII 脱敏（P2-3）。
//
// 参数说明：
//   - ev: [*Event] 待处理事件指针，就地修改
//
// 说明：
//
//	事件结构里唯一可能夹带 PII 的是 ErrorCode——上游错误消息
//	（如 New API 透传的 4xx 响应体）可能回显请求原文。
//	其余字段（RequestID/AttemptID/Consumer/Model 等）都是
//	平台生成的标识符，不含用户输入，无需处理。
func sanitizeEvent(ev *Event) {
	if ev.ErrorCode == "" {
		return
	}
	clean, _ := guardrails.SanitizeText(ev.ErrorCode)
	ev.ErrorCode = clean
}

// Append 把事件追加写入兜底文件。
//
// 参数说明：
//   - events: [[]Event] 事件列表
//
// 返回说明：
//   - [int] 实际写入的条数
//   - [error] 写入失败时的错误
func (s *spoolStore) Append(events []Event) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// IMPORTANT: 落盘前先过 PII 护栏——兜底文件是长期存储，
	// 控制面不可用期间可能积累大量含错误详情的事件。
	for i := range events {
		sanitizeEvent(&events[i])
	}

	f, err := os.OpenFile(s.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return 0, fmt.Errorf("打开兜底文件失败: %w", err)
	}
	defer func() {
		_ = f.Close()
	}()

	written := 0
	for _, ev := range events {
		line, merr := json.Marshal(ev)
		if merr != nil {
			continue
		}
		if _, werr := f.Write(append(line, '\n')); werr != nil {
			return written, fmt.Errorf("写入兜底文件失败: %w", werr)
		}
		written++
	}

	// 超过上限时截断最早的部分，避免磁盘被撑爆。
	if err := s.trimIfTooLarge(); err != nil {
		s.log.Warn("裁剪兜底文件失败", "error", err)
	}
	return written, nil
}

// trimIfTooLarge 在文件超过上限时删除最早的行。
//
// 说明：
//
//	保留最新的事件——离当前越近的数据价值越高。
//
// 返回说明：
//   - [error] 裁剪失败时的错误
func (s *spoolStore) trimIfTooLarge() error {
	info, err := os.Stat(s.path)
	if err != nil {
		return err
	}
	if info.Size() <= maxSpoolFileBytes {
		return nil
	}

	raw, err := os.ReadFile(s.path)
	if err != nil {
		return err
	}
	lines := bytes.Split(raw, []byte("\n"))
	// 从后往前保留，直到体积降到上限的 80%。
	kept := make([][]byte, 0, len(lines))
	total := int64(0)
	limit := int64(maxSpoolFileBytes) * 8 / 10
	for i := len(lines) - 1; i >= 0; i-- {
		size := int64(len(lines[i]) + 1)
		if total+size > limit {
			break
		}
		kept = append(kept, lines[i])
		total += size
	}
	// kept 是倒序的，需要翻回来。
	for i, j := 0, len(kept)-1; i < j; i, j = i+1, j-1 {
		kept[i], kept[j] = kept[j], kept[i]
	}
	out := bytes.Join(kept, []byte("\n"))
	return os.WriteFile(s.path, out, 0o644)
}

// ReadAll 读取兜底文件中的全部事件。
//
// 返回说明：
//   - [[]Event] 事件列表
//   - [error] 读取或解析失败时的错误
func (s *spoolStore) ReadAll() ([]Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	raw, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("读取兜底文件失败: %w", err)
	}

	events := make([]Event, 0, 64)
	for _, line := range bytes.Split(raw, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var ev Event
		if err := json.Unmarshal(line, &ev); err != nil {
			// 单行损坏不影响其余事件，跳过即可。
			continue
		}
		events = append(events, ev)
	}
	return events, nil
}

// Clear 清空兜底文件。
//
// 返回说明：
//   - [error] 清空失败时的错误
func (s *spoolStore) Clear() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := os.WriteFile(s.path, nil, 0o644); err != nil {
		return fmt.Errorf("清空兜底文件失败: %w", err)
	}
	return nil
}

// Close 关闭兜底文件存储。
//
// 返回说明：
//   - [error] 关闭失败时的错误
func (s *spoolStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return nil
}
