package store

// 本文件验证「端点类别」的归一化规则。
//
// 覆盖的核心不变量：
//   - 已知类别原样保留；
//   - 未知类别与空值归入 other（绝不丢事件——丢事件等于丢账）；
//   - 类别大小写与空白不影响归一化结果。
//
// 为什么这个测试重要：
//
//	数据面可能来自不同版本的网关，
//	有的不上报类别（老版本），有的上报拼写不一致的类别。
//	控制面必须把它们收敛到同一个集合里，
//	否则同一类请求会散落在多个桶中，统计口径悄悄裂开。
//
//	归一化放在存储层，是因为入库才是最后一道闸门——
//	数据库上有 CHECK 约束，空类别会直接撞约束导致整条事件被拒。

import "testing"

// TestNormalizeEndpointClass 验证类别归一化规则。
//
// 使用示例：
//
//	go test -run TestNormalizeEndpointClass ./internal/store/
func TestNormalizeEndpointClass(t *testing.T) {
	cases := []struct {
		// raw 是数据面上报的原始值。
		raw string
		// want 是期望的归一化结果。
		want string
		// desc 是用例说明。
		desc string
	}{
		{"chat", "chat", "对话类原样保留"},
		{"embedding", "embedding", "嵌入类原样保留"},
		{"rerank", "rerank", "重排类原样保留"},
		{"batch", "batch", "批量类原样保留"},
		{"image", "image", "图像类原样保留"},
		{"audio", "audio", "音频类原样保留"},
		{"moderation", "moderation", "审核类原样保留"},
		{"other", "other", "兜底类原样保留"},
		{"", "other", "空值归入兜底类（兼容老版本数据面）"},
		{"  ", "other", "纯空白归入兜底类"},
		{"CHAT", "chat", "大写归一化为小写"},
		{"  image  ", "image", "首尾空白被裁剪"},
		{"unknown-class", "other", "未知类别归入兜底类"},
		{"视频", "other", "中文未知值归入兜底类"},
	}

	for _, tc := range cases {
		t.Run(tc.desc, func(t *testing.T) {
			got := NormalizeEndpointClass(tc.raw)
			if got != tc.want {
				t.Fatalf("输入 %q 期望归一化为 %q，实际=%q", tc.raw, tc.want, got)
			}
		})
	}
}

// TestNormalizeEndpointClassNeverDropsData 验证归一化不会把数据变成空值。
//
// 说明：
//
//	归一化的目标是「收敛到已知集合」，
//	而不是「把不认识的丢掉」——
//	空字符串会让该条记录在按类别统计时被完全遗漏，
//	账目凭空少一块比归到 other 严重得多，
//	更严重的是会直接撞上数据库的 CHECK 约束导致整条事件被拒。
//
// 使用示例：
//
//	go test -run TestNormalizeEndpointClassNeverDropsData ./internal/store/
func TestNormalizeEndpointClassNeverDropsData(t *testing.T) {
	inputs := []string{"", " ", "xxx", "CHAT", "图片", "123"}
	for _, in := range inputs {
		got := NormalizeEndpointClass(in)
		if got == "" {
			t.Fatalf("输入 %q 归一化结果不得为空字符串", in)
		}
	}
}
