package proxy

// 本文件验证上游超时保护机制。
//
// 覆盖四组语义：
//  1. 空闲超时：上游「装死」时能及时中断，不无限期挂起；
//  2. 不误杀：持续吐数据的流式响应不会被空闲超时打断；
//  3. 错误可辨：上游的真实错误能与超时区分开；
//  4. Transport 配置：各阶段超时确实落到 Transport 上。
//
// 说明：
//
//	全部是纯单测，不依赖网络与数据库。

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/magicCzc/EATC/gateway/internal/config"
)

// slowBody 是「会停顿」的响应体替身。
//
// 说明：
//
//	用于模拟上游「返回了响应头就不再吐数据」的场景。
//	区分三种行为，避免测试语义含混：
//	  - 分片之间有间隔（gap）：模拟流式输出的节奏；
//	  - 吐完后卡死（stall）：模拟上游装死；
//	  - 吐完后报错（err）：模拟上游主动失败。
type slowBody struct {
	// chunks 是依次吐出的数据。
	chunks []string
	// gap 是两个分片之间的间隔。
	//
	// 说明：
	//
	//	间隔发生在「上一次已吐出」之后，
	//	也就是第二次及以后的 Read 开头——
	//	第一次 Read 必须立即返回，
	//	否则测的就不是「中途卡住」而是「首字节延迟」了。
	gap time.Duration
	// stall 为 true 时，所有分片吐完后永久阻塞（模拟上游装死）。
	stall bool
	// err 在所有分片吐完后返回的错误，nil 表示正常 EOF。
	err error
	// idx 是当前已吐出的分片数。
	idx int
	// hasRead 标记是否已读过至少一次。
	hasRead bool
	// closed 标记是否已被关闭。
	closed bool
	// release 是解除 stall 阻塞的信号。
	release chan struct{}
}

// newSlowBody 创建一个响应体替身。
//
// 参数说明：
//   - chunks: [[]string] 依次吐出的分片
//   - gap: [time.Duration] 分片间隔
//   - stall: [bool] 吐完后是否永久阻塞
//   - err: [error] 吐完后返回的错误
//
// 返回说明：
//   - [*slowBody] 响应体替身
func newSlowBody(chunks []string, gap time.Duration, stall bool, err error) *slowBody {
	return &slowBody{
		chunks:  chunks,
		gap:     gap,
		stall:   stall,
		err:     err,
		release: make(chan struct{}),
	}
}

// Read 吐出下一个分片。
//
// 参数说明：
//   - p: [[]byte] 读取缓冲区
//
// 返回说明：
//   - [int] 读取字节数
//   - [error] 读取错误
func (s *slowBody) Read(p []byte) (int, error) {
	if s.closed {
		return 0, errors.New("body 已关闭")
	}
	// 分片间隔：只在上一次已吐过数据之后才等待，
	// 保证第一次 Read 立即返回。
	if s.hasRead && s.gap > 0 {
		time.Sleep(s.gap)
	}
	if s.idx >= len(s.chunks) {
		// 分片吐完：按配置决定卡死、报错还是正常结束。
		if s.stall {
			<-s.release
			return 0, errors.New("body 已被关闭")
		}
		if s.err != nil {
			return 0, s.err
		}
		return 0, io.EOF
	}
	chunk := s.chunks[s.idx]
	s.idx++
	s.hasRead = true
	n := copy(p, chunk)
	return n, nil
}

// Close 关闭响应体并解除 stall 阻塞。
//
// 返回说明：
//   - [error] 关闭错误
func (s *slowBody) Close() error {
	s.closed = true
	select {
	case <-s.release:
	default:
		close(s.release)
	}
	return nil
}

// TestIdleTimeoutReader_上游装死时中断 验证空闲超时能抓住卡住的上游。
//
// 说明：
//
//	这是本能力最核心的场景：
//	上游返回了响应头，然后就不动了。
//	没有空闲超时的话，这个请求会永远挂着，
//	占着连接槽与 goroutine。
func TestIdleTimeoutReader_上游装死时中断(t *testing.T) {
	// 上游吐了第一段数据后永久装死。
	body := newSlowBody([]string{"data: 第一帧\n\n"}, 0, true, nil)
	timedOut := false
	r := newIdleTimeoutReader(body, 100*time.Millisecond, func() {
		timedOut = true
	})
	defer func() { _ = r.Close() }()

	// 第一段数据应正常读到。
	buf := make([]byte, 64)
	n, err := r.Read(buf)
	if err != nil {
		t.Fatalf("首段数据应读到: %v", err)
	}
	if !strings.Contains(string(buf[:n]), "第一帧") {
		t.Fatalf("首段数据内容 = %q", string(buf[:n]))
	}

	// 第二段永远不来，应在空闲超时后报错。
	start := time.Now()
	_, err = r.Read(buf)
	if err == nil {
		t.Fatal("上游装死时应返回错误")
	}
	if !errors.Is(err, ErrUpstreamIdleTimeout) {
		t.Fatalf("应返回 ErrUpstreamIdleTimeout，实际 %v", err)
	}
	// 确认是超时而不是别的错误。
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("超时耗时过长 = %v，应在 100ms 量级", elapsed)
	}
	// 回调应被触发（供日志与指标使用）。
	if !timedOut {
		t.Fatal("空闲超时回调应被触发")
	}
}

// TestIdleTimeoutReader_持续吐数据不误杀 验证流式响应不会被误杀。
//
// 说明：
//
//	这是必须守住的红线：
//	SSE 流式响应每个分片间隔可能不固定，
//	只要**持续在吐数据**，就不该被判为空闲超时。
//
//	生活化比喻：客人一直在点菜，餐厅不该说「你超时了」。
func TestIdleTimeoutReader_持续吐数据不误杀(t *testing.T) {
	// 每个分片间隔 20ms，远小于 200ms 的空闲阈值。
	body := newSlowBody([]string{
		"data: 帧1\n\n",
		"data: 帧2\n\n",
		"data: 帧3\n\n",
		"data: 帧4\n\n",
	}, 20*time.Millisecond, false, nil)
	r := newIdleTimeoutReader(body, 200*time.Millisecond, nil)
	defer func() { _ = r.Close() }()

	buf := make([]byte, 64)
	for i := 1; i <= 4; i++ {
		n, err := r.Read(buf)
		if err != nil {
			t.Fatalf("第 %d 帧不应超时: %v", i, err)
		}
		if !strings.Contains(string(buf[:n]), "帧") {
			t.Fatalf("第 %d 帧内容异常: %q", i, string(buf[:n]))
		}
	}
}

// TestIdleTimeoutReader_上游错误可辨 验证真实错误与超时能区分。
//
// 说明：
//
//	运维排查时必须能分清：
//	  - 「上游装死」→ 该加超时或换上游；
//	  - 「上游主动报错」→ 该看上游日志。
//	两者混为一谈会让排障方向跑偏。
func TestIdleTimeoutReader_上游错误可辨(t *testing.T) {
	upstreamErr := errors.New("上游连接被重置")
	body := newSlowBody(nil, 0, false, upstreamErr)
	r := newIdleTimeoutReader(body, time.Second, nil)
	defer func() { _ = r.Close() }()

	buf := make([]byte, 64)
	_, err := r.Read(buf)
	if err == nil {
		t.Fatal("上游出错时应返回错误")
	}
	if errors.Is(err, ErrUpstreamIdleTimeout) {
		t.Fatalf("不应误判为超时: %v", err)
	}
	if !errors.Is(err, upstreamErr) {
		t.Fatalf("应返回上游原始错误 %v，实际 %v", upstreamErr, err)
	}
}

// TestIdleTimeoutReader_正常结束返回EOF 验证上游正常收尾的路径。
func TestIdleTimeoutReader_正常结束返回EOF(t *testing.T) {
	body := newSlowBody([]string{"data: 完\n\n"}, 0, false, nil)
	r := newIdleTimeoutReader(body, time.Second, nil)
	defer func() { _ = r.Close() }()

	buf := make([]byte, 64)
	if _, err := r.Read(buf); err != nil {
		t.Fatalf("首读应成功: %v", err)
	}
	if _, err := r.Read(buf); !errors.Is(err, io.EOF) {
		t.Fatalf("上游结束后应返回 EOF，实际 %v", err)
	}
}

// TestIdleTimeoutReader_超时为 0 时不包装 验证关闭保护的路径。
//
// 说明：
//
//	负数配置（显式关闭保护）时不应有任何额外开销。
func TestIdleTimeoutReader_超时为零时不包装(t *testing.T) {
	body := newSlowBody([]string{"x"}, 0, false, nil)
	r := newIdleTimeoutReader(body, 0, nil)
	if _, ok := r.(*idleTimeoutReader); ok {
		t.Fatal("超时为 0 时不应包装")
	}
	_ = r.Close()
}

// TestResolveResponseIdleTimeout_取值语义 验证配置解析规则。
//
// 说明：
//
//	三种取值必须严格区分：
//	  - 0 → 用默认值（兜底保护不能默认关闭）；
//	  - 负数 → 显式关闭；
//	  - 正数 → 按配置执行。
func TestResolveResponseIdleTimeout_取值语义(t *testing.T) {
	// 0 → 默认值。
	if got := resolveResponseIdleTimeout(0); got != DefaultResponseIdleTimeout {
		t.Fatalf("0 应解析为默认值 %v，实际 %v", DefaultResponseIdleTimeout, got)
	}
	// 负数 → 关闭保护。
	if got := resolveResponseIdleTimeout(-1); got != 0 {
		t.Fatalf("负数应解析为 0（关闭），实际 %v", got)
	}
	// 正数 → 按配置。
	if got := resolveResponseIdleTimeout(45 * time.Second); got != 45*time.Second {
		t.Fatalf("正数应原样返回，实际 %v", got)
	}
}

// TestBuildUpstreamTransport_各阶段超时已设置 验证 Transport 配置完整。
//
// 说明：
//
//	这三个阶段原本全是裸奔的（Go 默认值）：
//	  - DialContext 为 nil → 建连无超时；
//	  - TLSHandshakeTimeout 为 0 → 握手无超时；
//	  - ExpectContinueTimeout 为 0 → 等 100-continue 无超时。
//	断言它们都被显式设置，防止后续重构时被改回去。
func TestBuildUpstreamTransport_各阶段超时已设置(t *testing.T) {
	tr := buildUpstreamTransport(config.UpstreamConfig{
		Name:   "test",
		Target: "http://127.0.0.1:1",
	})

	if tr.DialContext == nil {
		t.Fatal("DialContext 必须显式设置，否则建连无超时")
	}
	if tr.TLSHandshakeTimeout != DefaultTLSHandshakeTimeout {
		t.Fatalf("TLSHandshakeTimeout = %v，期望 %v",
			tr.TLSHandshakeTimeout, DefaultTLSHandshakeTimeout)
	}
	if tr.ExpectContinueTimeout <= 0 {
		t.Fatalf("ExpectContinueTimeout = %v，必须大于 0", tr.ExpectContinueTimeout)
	}
	if tr.MaxIdleConnsPerHost != 64 {
		t.Fatalf("MaxIdleConnsPerHost = %d，期望 64", tr.MaxIdleConnsPerHost)
	}
}

// TestBuildUpstreamTransport_自定义超时生效 验证配置值能覆盖默认值。
func TestBuildUpstreamTransport_自定义超时生效(t *testing.T) {
	tr := buildUpstreamTransport(config.UpstreamConfig{
		Name:                "test",
		Target:              "http://127.0.0.1:1",
		Timeout:             42 * time.Second,
		DialTimeout:         3 * time.Second,
		TLSHandshakeTimeout: 5 * time.Second,
	})
	if tr.TLSHandshakeTimeout != 5*time.Second {
		t.Fatalf("TLSHandshakeTimeout = %v，期望 5s", tr.TLSHandshakeTimeout)
	}
	if tr.ResponseHeaderTimeout != 42*time.Second {
		t.Fatalf("ResponseHeaderTimeout = %v，期望 42s", tr.ResponseHeaderTimeout)
	}
}

// TestWrapIdleTimeoutBody_响应体被包装 验证包装函数的行为。
func TestWrapIdleTimeoutBody_响应体被包装(t *testing.T) {
	// 超时为 0 时不包装。
	resp := &http.Response{Body: newSlowBody(nil, 0, false, nil)}
	wrapIdleTimeoutBody(resp, 0, nil)
	if _, ok := resp.Body.(*idleTimeoutReader); ok {
		t.Fatal("超时为 0 时不应包装")
	}

	// 超时为正时包装。
	resp = &http.Response{Body: newSlowBody(nil, 0, false, nil)}
	wrapIdleTimeoutBody(resp, time.Second, nil)
	if _, ok := resp.Body.(*idleTimeoutReader); !ok {
		t.Fatal("应包装为 idleTimeoutReader")
	}
	_ = resp.Body.Close()
}
