package proxy

// 本文件用**真实 HTTP 服务器**验证「响应体传输中断」的完整行为。
//
// 为什么需要单独的测试文件：
//
//	httputil.ReverseProxy 在复制响应体失败时会 panic(http.ErrAbortHandler)，
//	而 panic 只在「运行于真实 HTTP 服务器之下」时才触发
//	（判断依据是请求 context 里的 http.ServerContextKey）。
//	用 httptest.NewRequest + httptest.NewRecorder 测时，
//	ServerContextKey 不存在，panic 被抑制，
//	代码会「假装正常返回」——
//	这掩盖了真实服务器上会发生的执行流中断。
//
//	本文件用 httptest.NewServer 起真实服务器，
//	让请求走完整的 net/http 服务器路径，
//	验证两件事：
//	  1. 客户端感知到「连接被中断」（unexpected EOF 而非干净 EOF）；
//	  2. 中断路径下熔断器仍然记到了失败（记账不被 panic 跳过）。

import (
	"bufio"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/magicCzc/EATC/gateway/internal/config"
)

// setupAbortingUpstream 构造「吐首帧后装死」的伪上游并返回释放通道。
//
// 返回说明：
//   - [*httptest.Server] 伪上游实例
//   - [chan struct{}] 释放通道，测试结束时关闭以解除上游阻塞
//
// 说明：
//
//	NOTE: defer 的注册顺序有讲究（LIFO）：
//	「close(release)」必须在「upstream.Close()」**之后**注册，
//	才能保证先解除 handler 阻塞、再关服务器——
//	顺序反了会导致 httptest.Server.Close() 永久挂起
//	（handler 还阻塞在 <-release 上，Close 等它退出）。
func setupAbortingUpstream() (*httptest.Server, chan struct{}) {
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("data: 第一帧\n\n"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			// 阻塞直到测试结束，模拟上游装死。
			<-release
		}))
	return upstream, release
}

// abortRequest 向网关发起一次裸 TCP 请求，并读完响应体直到出错。
//
// 参数说明：
//   - t: [*testing.T] 测试对象
//   - gwAddr: [string] 网关地址（host:port）
//   - body: [string] 请求体 JSON
//
// 返回说明：
//   - [error] 响应体读取最终报出的错误
//
// 说明：
//
//	用裸 TCP 而非 http.Client：
//	绕开客户端的自动重试与错误吞没，完整观察连接是怎么断的。
func abortRequest(t *testing.T, gwAddr, body string) error {
	t.Helper()

	conn, err := net.Dial("tcp", gwAddr)
	if err != nil {
		t.Fatalf("连接网关失败：%v", err)
	}
	defer func() { _ = conn.Close() }()

	_, _ = conn.Write([]byte(
		"POST /v1/chat/completions HTTP/1.1\r\n" +
			"Host: gw\r\n" +
			"Content-Type: application/json\r\n" +
			"Content-Length: " + itoa(int64(len(body))) + "\r\n" +
			"\r\n" + body))

	// 读响应头。
	//
	// NOTE: 设置读取截止时间，避免测试因异常路径永久挂起。
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	reader := bufio.NewReader(conn)
	resp, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatalf("读取响应失败：%v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("状态码应为 200，实际 %d", resp.StatusCode)
	}

	// 读响应体直到出错（连接被中断或正常结束）。
	buf := make([]byte, 64)
	_, err = resp.Body.Read(buf)
	for err == nil {
		_, err = resp.Body.Read(buf)
	}
	return err
}

// TestRealServer_上游装死时连接被中断 验证客户端能感知响应不完整。
//
// 说明：
//
//	上游返回响应头与首帧后装死：
//	  - 网关应在空闲超时后中断这次响应；
//	  - 客户端应感知到「响应不完整」而不是拿到一个看起来正常的空响应。
//
//	WHY 必须是 unexpected EOF 而不是干净 EOF：
//	干净 EOF（chunked 结束块正常写出）会让客户端以为
//	「响应正常结束」，从而把截断的内容当成完整内容。
func TestRealServer_上游装死时连接被中断(t *testing.T) {
	upstream, release := setupAbortingUpstream()
	defer upstream.Close()
	// 先解除上游阻塞、再关服务器（注册顺序决定执行顺序）。
	defer close(release)

	// 网关：空闲超时 200 毫秒。
	gw := httptest.NewServer(newIdleTimeoutHandler([]config.UpstreamConfig{
		{
			Name:                "up-a",
			Target:              upstream.URL,
			ProviderSlug:        "p-single",
			ResponseIdleTimeout: 200 * time.Millisecond,
		},
	}, config.CircuitBreakerConfig{}))
	defer gw.Close()

	err := abortRequest(t, gw.Listener.Addr().String(),
		`{"model":"logical-model","stream":true}`)

	// 关键断言：错误不应是干净的 EOF。
	if err == nil {
		t.Fatal("响应体读取应最终报错（连接被中断）")
	}
	if err.Error() == "EOF" {
		t.Error("不应是干净的 EOF（那会让客户端误以为响应完整）")
	}
	t.Logf("客户端观测到的错误：%v", err)
}

// TestRealServer_中断路径下熔断仍生效 验证 panic 不再跳过记账。
//
// 说明：
//
//	这是本次修复的核心回归点：
//	修复前，ReverseProxy 的 panic(http.ErrAbortHandler) 会直接冒泡，
//	跳过熔断记账——上游明明在持续截断响应，
//	熔断器却永远收不到失败信号，永远不会打开。
//	修复后，panic 在 attemptForward 内被捕获、记账完成后再恢复中断，
//	所以客户端读到 EOF 时，熔断器应该已经打开。
func TestRealServer_中断路径下熔断仍生效(t *testing.T) {
	upstream, release := setupAbortingUpstream()
	defer upstream.Close()
	defer close(release)

	// 熔断阈值设为 1：只要有一次失败就该熔断，便于断言。
	h := newIdleTimeoutHandler([]config.UpstreamConfig{
		{
			Name:                "up-a",
			Target:              upstream.URL,
			ProviderSlug:        "p-single",
			ResponseIdleTimeout: 150 * time.Millisecond,
		},
	}, config.CircuitBreakerConfig{
		Enabled:           true,
		FailureThreshold:  1,
		Cooldown:          30 * time.Second,
		HalfOpenMaxProbes: 1,
	})
	gw := httptest.NewServer(h)
	defer gw.Close()

	err := abortRequest(t, gw.Listener.Addr().String(),
		`{"model":"logical-model","stream":true}`)

	// 客户端应已观测到连接中断（记账发生在恢复中断之前）。
	if err == nil || err.Error() == "EOF" {
		t.Fatalf("客户端应感知到连接中断，实际错误：%v", err)
	}

	// 关键断言：熔断器已打开。
	//
	// NOTE: 用短轮询而不是直接断言——
	//	记账与连接关闭之间隔着 panic 展开与 goroutine 调度，
	//	给一点时间余量避免偶发失败。
	brk := h.breakers.get("up-a", h.cfg.CircuitBreaker)
	deadline := time.Now().Add(2 * time.Second)
	for !brk.isOpen(testCtx) {
		if time.Now().After(deadline) {
			t.Fatal("响应体中断后熔断器未打开（记账被 panic 跳过）")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
