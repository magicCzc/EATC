package proxy

// 本文件验证「端点分类」的判定规则。
//
// 覆盖的核心不变量：
//   - 各多模态端点被归入正确的类别（此前它们全部落入 other）；
//   - chat 判定不被更宽泛的路径规则误伤；
//   - 未识别端点落入 other（兜底而非报错）。
//
// 为什么这个测试重要：
//
//	分类规则一旦写错，后果是「静默错账」：
//	图像请求被当成对话计费、审核请求占用对话额度，
//	表面上系统一切正常，只是账算错了。
//	这类问题只能靠明确的规则测试挡住。

import "testing"

// TestDeriveClassMultimodalEndpoints 验证多模态端点的分类结果。
//
// 使用示例：
//
//	go test -run TestDeriveClassMultimodalEndpoints ./internal/proxy/
func TestDeriveClassMultimodalEndpoints(t *testing.T) {
	cases := []struct {
		// path 是待判定的请求路径。
		path string
		// want 是期望的类别。
		want string
		// desc 是用例说明。
		desc string
	}{
		{"/v1/chat/completions", ClassChat, "对话补全"},
		{"/v1/completions", ClassChat, "旧版补全端点"},
		{"/v1/embeddings", ClassEmbedding, "向量嵌入"},
		{"/v1/rerank", ClassRerank, "重排"},
		{"/v1/batches", ClassBatch, "批量任务"},
		{"/v1/images/generations", ClassImage, "图像生成"},
		{"/v1/images/edits", ClassImage, "图像编辑"},
		{"/v1/images/variations", ClassImage, "图像变体"},
		{"/v1/audio/speech", ClassAudio, "语音合成"},
		{"/v1/audio/transcriptions", ClassAudio, "语音识别"},
		{"/v1/audio/translations", ClassAudio, "语音翻译"},
		{"/v1/moderations", ClassModeration, "内容审核"},
		{"/v1/unknown-endpoint", ClassOther, "未识别端点归入兜底类"},
	}

	for _, tc := range cases {
		t.Run(tc.desc, func(t *testing.T) {
			got := deriveClass(tc.path)
			if got != tc.want {
				t.Fatalf("路径 %q 期望类别 %q，实际=%q", tc.path, tc.want, got)
			}
		})
	}
}

// TestDeriveClassIsCaseInsensitive 验证路径匹配忽略大小写。
//
// 说明：
//
//	URL 路径按 RFC 语义区分大小写，
//	但客户端库的写法千差万别（有的会大写 ENDPOINT）。
//	保持宽松匹配能避免「同一端点被分成两类」。
//
// 使用示例：
//
//	go test -run TestDeriveClassIsCaseInsensitive ./internal/proxy/
func TestDeriveClassIsCaseInsensitive(t *testing.T) {
	if got := deriveClass("/V1/Images/Generations"); got != ClassImage {
		t.Fatalf("大写路径期望归入 image，实际=%q", got)
	}
}

// TestDeriveClassWithRoutePrefix 验证带路由前缀时仍能正确分类。
//
// 说明：
//
//	网关支持按前缀路由（如 /tenant-a/v1/chat/completions），
//	分类判定必须与前缀剥离逻辑解耦——
//	用 Contains 匹配正是为了这一点。
//
// 使用示例：
//
//	go test -run TestDeriveClassWithRoutePrefix ./internal/proxy/
func TestDeriveClassWithRoutePrefix(t *testing.T) {
	cases := []struct {
		path string
		want string
	}{
		{"/tenant-a/v1/chat/completions", ClassChat},
		{"/tenant-a/v1/images/generations", ClassImage},
		{"/proxy/v1/audio/speech", ClassAudio},
		{"/proxy/v1/moderations", ClassModeration},
	}
	for _, tc := range cases {
		got := deriveClass(tc.path)
		if got != tc.want {
			t.Fatalf("路径 %q 期望类别 %q，实际=%q", tc.path, tc.want, got)
		}
	}
}

// TestDeriveClassDoesNotMisclassifyChat 验证 chat 判定不被宽泛规则误伤。
//
// 说明：
//
//	/completions 会命中 /chat/completions 之外的路径，
//	而 /images/generations 之类含 "completions" 字样的路径并不存在，
//	但顺序错误仍可能造成误判。
//	这里固化「多模态优先于 chat」的顺序约定。
//
// 使用示例：
//
//	go test -run TestDeriveClassDoesNotMisclassifyChat ./internal/proxy/
func TestDeriveClassDoesNotMisclassifyChat(t *testing.T) {
	// 多模态端点必须优先于 chat 规则命中。
	multimodal := []string{
		"/v1/images/generations",
		"/v1/audio/speech",
		"/v1/moderations",
	}
	for _, path := range multimodal {
		got := deriveClass(path)
		if got == ClassChat {
			t.Fatalf("路径 %q 不应被归入 chat", path)
		}
	}
}
