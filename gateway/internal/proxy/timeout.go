package proxy

// 本文件实现上游请求各阶段的超时保护。
//
// 背景（为什么需要这一层）：
//
//	httputil.ReverseProxy 自带的超时保护只覆盖到「响应头到达」为止。
//	一个完整的上游请求有四个可能挂死的阶段：
//
//	  1. 连接建立（DNS 解析 + TCP 三次握手）
//	     —— Go 的 http.Transport 若未显式设置 DialContext，
//	        建连走的是没有超时的路径，网络层黑洞时尤其明显；
//	  2. TLS 握手（建连后的密钥协商）
//	     —— 默认无超时，对端不回应就永久等待；
//	  3. 等待响应头
//	     —— 由 ResponseHeaderTimeout 覆盖（已实现）；
//	  4. 读取响应体（响应头已到，但上游不再吐数据）
//	     —— **完全无保护**，是最隐蔽也最危险的一段。
//
//	第 4 段的危害：
//	上游返回响应头后「装死」，网关会一直挂着等它的下一批字节。
//	占用的是连接槽 + goroutine，
//	上游的并发上限（MaxConcurrent）也会被这些僵尸请求占满，
//	最终整个上游对网关而言彻底不可用。
//
//	本文件的方案：
//	对第 1、2 阶段用 Transport 级超时（连接级）；
//	对第 4 阶段用「空闲超时」（idle timeout）——
//	两次数据到达之间的最大间隔，而非总时长。
//
//	WHY 第 4 阶段不用总时长超时：
//	SSE 流式响应可以持续很久（几分钟到几十分钟），
//	总时长超时会误杀正常的流式请求。
//	空闲超时只在上游「本该吐数据却没吐」时触发，
//	流式请求只要持续有数据就不会被误杀。

import (
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/magicCzc/EATC/gateway/internal/config"
)

// 上游各阶段超时的内置默认值。
//
// 说明：
//
//	配置项为 0 时使用这里的默认值。
//	留默认值而不是「0 表示无限」的理由：
//	超时的意义是兜底，兜底默认值不该是「不兜底」。
//	用户若确实要放开，可以用负值显式表达「不限制」。
const (
	// DefaultDialTimeout 是连接建立（DNS + TCP）的默认超时。
	DefaultDialTimeout = 10 * time.Second
	// DefaultTLSHandshakeTimeout 是 TLS 握手的默认超时。
	DefaultTLSHandshakeTimeout = 10 * time.Second
	// DefaultResponseIdleTimeout 是响应体空闲间隔的默认超时。
	//
	// 说明：
	//
	//	取值偏宽松（2 分钟）：
	//	正常模型服务的分片间隔远小于此，
	//	而「上游装死」通常会持续到天荒地老，
	//	2 分钟足以识别又不误伤慢速模型。
	DefaultResponseIdleTimeout = 120 * time.Second
)

// ErrUpstreamIdleTimeout 表示上游响应体空闲超时。
//
// 说明：
//
//	与普通网络错误区分开：
//	调用方据此判断「这是超时，不是上游返回了错误」。
var ErrUpstreamIdleTimeout = errors.New("上游响应体空闲超时")

// defaultUpstreamReadBufferSize 是上游响应体的读缓冲大小。
const defaultUpstreamReadBufferSize = 32 * 1024

// buildUpstreamTransport 构造带完整超时保护的上游 Transport。
//
// 参数说明：
//   - up: [config.UpstreamConfig] 上游配置
//
// 返回说明：
//   - [*http.Transport] 配置好的 Transport
//
// 说明：
//
//	与 http.DefaultTransport 的差异：
//	  - DefaultTransport 的 DialContext 固定 30 秒，
//	    这里要为每个上游独立配置（不同上游建连特性差异很大）；
//	  - DefaultTransport 的 MaxIdleConnsPerHost 是 2，
//	    对高并发网关而言远远不够（本项目沿用 64）。
func buildUpstreamTransport(up config.UpstreamConfig) *http.Transport {
	// 连接建立超时：0 时用默认值。
	dialTimeout := up.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = DefaultDialTimeout
	}
	// TLS 握手超时：0 时用默认值。
	tlsTimeout := up.TLSHandshakeTimeout
	if tlsTimeout <= 0 {
		tlsTimeout = DefaultTLSHandshakeTimeout
	}

	return &http.Transport{
		// 连接建立超时。
		//
		// IMPORTANT: 必须显式设置。
		// Transport 的 DialContext 为 nil 时，
		// 建连走的是没有超时的路径——
		// 对端不回 SYN/ACK 的话连接会一直挂着。
		DialContext: (&net.Dialer{
			Timeout:   dialTimeout,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		// TLS 握手超时。
		//
		// IMPORTANT: 默认值为 0（不超时），
		// 对端不回应握手就永久等待。
		TLSHandshakeTimeout: tlsTimeout,
		// 等待响应头的超时。
		//
		// NOTE: 这是唯一原本就有的超时保护。
		ResponseHeaderTimeout: up.Timeout,
		// 等待「100 Continue」确认的超时。
		//
		// 说明：客户端发送 Expect: 100-continue 时，
		// 若上游不回应就永久等待。
		ExpectContinueTimeout: 1 * time.Second,
		// 空闲连接池配置。
		MaxIdleConnsPerHost: 64,
		IdleConnTimeout:     90 * time.Second,
	}
}

// resolveResponseIdleTimeout 解析上游的响应体空闲超时。
//
// 参数说明：
//   - configured: [time.Duration] 配置值
//
// 返回说明：
//   - [time.Duration] 生效的空闲超时
//
// 说明：
//
//	取值语义：
//	  - 0：未配置 → 使用 DefaultResponseIdleTimeout；
//	  - 负数：显式要求不限制 → 返回 0；
//	  - 正数：按配置执行。
func resolveResponseIdleTimeout(configured time.Duration) time.Duration {
	switch {
	case configured == 0:
		return DefaultResponseIdleTimeout
	case configured < 0:
		// 负值表示显式关闭空闲超时保护。
		return 0
	default:
		return configured
	}
}

// idleChunk 是泵送侧传出的一段数据。
type idleChunk struct {
	// data 是数据内容。
	data []byte
	// err 是读取结束时的错误，nil 表示正常结束（EOF）。
	err error
}

// idleTimeoutReader 是带空闲超时的响应体读取器。
//
// 说明：
//
//	实现方式是「后台泵送 + 通道传递」：
//	一个 goroutine 持续从上游连接读数据并推入通道，
//	读方从通道取数据，并用自己的定时器检测空闲。
//
//	WHY 不用 io.Pipe / net.Pipe：
//	管道是同步的——写端必须等读端消费才返回。
//	上游持续吐数据时，管道会让读与写严格串行，
//	多一层无谓的同步开销。
//	通道方案里泵送侧与读方互不阻塞。
//
//	WHY 不用「定时器 + 标志位」直接读上游 body：
//	那样无法中断一个已经阻塞在底层 Read 上的调用——
//	而「上游装死」恰恰就是阻塞在 Read 上。
//	把读取搬进独立 goroutine 后，
//	读方就能靠 select 自主超时返回。
//
//	WHY 泵送侧不无限缓冲：
//	通道有界（容量 1），泵送侧在通道满时阻塞。
//	这形成背压：读方慢，上游的 TCP 窗口就收窄，
//	不会在网关内存里堆积上游数据。
type idleTimeoutReader struct {
	// chunks 是数据通道。
	chunks chan idleChunk
	// closer 是上游原始响应体，用于关闭时释放连接。
	closer io.Closer
	// timeout 是空闲阈值。
	timeout time.Duration
	// onTimeout 是空闲超时时的回调（用于日志与指标）。
	onTimeout func()
	// done 在关闭时被关闭，用于唤醒并终止泵送 goroutine。
	done chan struct{}
	// closeOnce 保证只关闭一次。
	closeOnce sync.Once
}

// newIdleTimeoutReader 创建带空闲超时的响应体读取器。
//
// 参数说明：
//   - body: [io.ReadCloser] 上游原始响应体
//   - timeout: [time.Duration] 空闲阈值，<= 0 时直接返回原 body
//   - onTimeout: [func()] 空闲超时回调，可为 nil
//
// 返回说明：
//   - [io.ReadCloser] 包装后的读取器
//
// 说明：
//
//	异常情况：
//	  - 上游连接异常中断：泵送 goroutine 把原始错误推入通道，
//	    读方收到的就是原始网络错误（区别于超时）。
func newIdleTimeoutReader(
	body io.ReadCloser,
	timeout time.Duration,
	onTimeout func(),
) io.ReadCloser {
	if timeout <= 0 {
		return body
	}

	r := &idleTimeoutReader{
		chunks:    make(chan idleChunk, 1),
		closer:    body,
		timeout:   timeout,
		onTimeout: onTimeout,
		done:      make(chan struct{}),
	}

	// 泵送 goroutine：持续从上游读数据并推入通道。
	go func() {
		defer close(r.chunks)
		buf := make([]byte, defaultUpstreamReadBufferSize)
		for {
			n, err := body.Read(buf)
			if n > 0 {
				// 复制一份：buf 会被下一轮复用。
				data := make([]byte, n)
				copy(data, buf[:n])
				select {
				case r.chunks <- idleChunk{data: data}:
				case <-r.done:
					// 读方已放弃（超时或已关闭）。
					return
				}
			}
			if err != nil {
				// 推入结束标记，让读方区分「上游出错」与「正常结束」。
				select {
				case r.chunks <- idleChunk{err: err}:
				case <-r.done:
				}
				return
			}
		}
	}()

	return r
}

// Read 读取响应体数据，带空闲超时保护。
//
// 参数说明：
//   - p: [[]byte] 读取缓冲区
//
// 返回说明：
//   - [int] 读取字节数
//   - [error] 读取错误；空闲超时时返回 ErrUpstreamIdleTimeout
//
// 异常情况：
//   - 空闲超时：返回 ErrUpstreamIdleTimeout。
//   - 上游中断：返回上游的原始错误。
//   - 上游正常结束：返回 io.EOF。
func (r *idleTimeoutReader) Read(p []byte) (int, error) {
	// 空闲计时器：只要在 timeout 内没有等到数据，就判定上游卡住。
	//
	// IMPORTANT: 每次 Read 都重新计时。
	// 计时基准是「本次等待开始」，
	// 持续有数据时每轮都会重置，不会误判。
	timer := time.NewTimer(r.timeout)
	defer timer.Stop()

	select {
	case chunk, ok := <-r.chunks:
		if !ok {
			// 通道被关闭且没有结束标记：属于异常收尾。
			return 0, io.EOF
		}
		if chunk.err != nil {
			// 结束标记。
			if errors.Is(chunk.err, io.EOF) {
				return 0, io.EOF
			}
			return 0, chunk.err
		}
		// 复制到调用方缓冲区。
		return copy(p, chunk.data), nil
	case <-timer.C:
		// 空闲超时触发。
		if r.onTimeout != nil {
			r.onTimeout()
		}
		return 0, ErrUpstreamIdleTimeout
	}
}

// Close 关闭响应体，释放上游连接。
//
// 参数说明：
//   - 无
//
// 返回说明：
//   - [error] 关闭错误
//
// 说明：
//
//	必须关闭上游原始响应体：
//	那才能真正让阻塞在 body.Read 上的泵送 goroutine 返回，
//	同时释放 TCP 连接。
func (r *idleTimeoutReader) Close() error {
	r.closeOnce.Do(func() {
		close(r.done)
	})
	return r.closer.Close()
}

// wrapIdleTimeoutBody 给响应体套上空闲超时。
//
// 参数说明：
//   - resp: [*http.Response] 上游响应
//   - timeout: [time.Duration] 空闲阈值，<= 0 时不处理
//   - onTimeout: [func()] 空闲超时回调，可为 nil
//
// 返回说明：
//   - 无（直接修改 resp.Body）
//
// 说明：
//
//	在 ModifyResponse 阶段调用：
//	那时响应头已到、正要开始复制响应体，
//	是套上读取超时的正确时机。
func wrapIdleTimeoutBody(
	resp *http.Response,
	timeout time.Duration,
	onTimeout func(),
) {
	if timeout <= 0 || resp == nil || resp.Body == nil {
		return
	}
	resp.Body = newIdleTimeoutReader(resp.Body, timeout, onTimeout)
}
