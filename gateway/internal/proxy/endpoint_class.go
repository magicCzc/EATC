package proxy

// 本文件实现「端点分类」，把每个请求归入一个语义类别。
//
// 问题（能力空转的典型样本）：
//
//	此前端点分类只有一个函数 deriveClass，
//	它的结果只喂给额度模块做预算分桶。
//	其余所有环节——限流、计费、遥测、路由——都不知道
//	「这是一个图片生成请求」还是「这是一个对话请求」。
//
//	这带来的直接后果：
//	  - 图片生成与对话共用同一个 TPM 桶，
//	    一次批量出图就能把对话业务的额度吃光；
//	  - 控制面数据库里没有任何「按端点维度」的列，
//	    运维问「上周图像生成花了多少钱」无法回答；
//	  - 遥测上报不含端点维度，
//	    多模态端点的成功率与延迟无法单独观测。
//
// 解决思路（用「快递分拣」比喻理解）：
//
//	快递中心把「生鲜」「日用」「大件」分开处理，
//	因为它们的体积、时效、赔付标准完全不同。
//	若全部混在一个「包裹」桶里，
//	大件占满仓位会连带生鲜也发不出去。
//
//	端点分类就是这套分拣：
//	每类端点有独立的额度、限流、计费与观测口径。
//
// 三条不可动摇的约束：
//
//  1. 分类必须由请求路径决定，不能由请求体猜。
//     embedding 请求体里没有 chat 字段可依，
//     路径是唯一可靠且零成本的依据。
//  2. 类别全集必须与控制面严格一致。
//     两边枚举不同步时，新类别拿不到预算链，
//     会静默回退到「无限制」——看起来正常，实际失控。
//     （该约束由 controlplane/internal/store/dataplane.go 注释锚定）
//  3. 分类结果必须贯穿全链路，不能只喂给一个模块。
//     只做额度分桶等于「装了分拣带却只有一个仓位用得上」。
//
// 使用示例：
//
//	class := deriveClass(r.URL.Path)
//	// class 为 "image" 时，图片生成有独立的额度与限流桶。

import "strings"

// 请求类别的全集。
//
// 说明：
//
//	这些取值是网关与控制面之间的契约，
//	任何一侧改动都必须同步另一侧（见文件头约束 2）。
const (
	// ClassChat 是对话补全类（/chat/completions、/completions、/responses）。
	ClassChat = "chat"
	// ClassEmbedding 是向量嵌入类（/embeddings）。
	ClassEmbedding = "embedding"
	// ClassRerank 是重排类（/rerank）。
	ClassRerank = "rerank"
	// ClassBatch 是批量任务类（/batches）。
	ClassBatch = "batch"
	// ClassImage 是图像生成与编辑类（/images/generations、/images/edits）。
	//
	// WHY 独立成类：
	//	图像生成的计费单位是「张」而不是「Token」，
	//	资源占用与对话完全不可比，
	//	混在一个桶里会互相饿死。
	ClassImage = "image"
	// ClassAudio 是语音合成与识别类（/audio/speech、/audio/transcriptions）。
	//
	// WHY 独立成类：
	//	音频的计费单位是「秒」或「字符」，
	//	与按 Token 计价的对话不可比。
	ClassAudio = "audio"
	// ClassModeration 是内容审核类（/moderations）。
	//
	// WHY 独立成类：
	//	审核是平台的合规义务，不是业务消费，
	//	它有独立的可用性要求与配额口径，
	//	不能因为业务流量高峰就被挤掉。
	ClassModeration = "moderation"
	// ClassOther 是未识别的端点。
	//
	// NOTE: 它是兜底类，不是「随便归的类」。
	//	新增端点时应同步补充分类，否则会静默落进这里。
	ClassOther = "other"
)

// deriveClass 从请求路径推断请求类别。
//
// 参数说明：
//   - path: [string] 请求 URL 路径
//
// 返回说明：
//   - [string] 类别：见本文件顶部的类别常量
//
// 说明：
//
//	OpenAI 兼容接口的类别由路径决定，
//	这比从请求体猜更可靠（embedding 请求体没有 chat 字段可依）。
//
//	匹配顺序按「特异性从强到弱」排列：
//	先匹配更具体的路径（/images/generations），
//	再匹配宽泛的（/completions 命中 /chat/completions 与 /completions）。
//
//	WHY 顺序重要：
//	/images/generations 与 /audio/transcriptions 都是唯一的，
//	但 /completions 会误伤 /chat/completions 之外的路径，
//	所以 chat 必须放在后面判。
func deriveClass(path string) string {
	p := strings.ToLower(path)
	switch {
	case strings.Contains(p, "/embeddings"):
		return ClassEmbedding
	case strings.Contains(p, "/rerank"):
		return ClassRerank
	case strings.Contains(p, "/batches"):
		return ClassBatch
	// 图像类：生成与编辑。
	case strings.Contains(p, "/images/generations"), strings.Contains(p, "/images/edits"),
		strings.Contains(p, "/images/variations"):
		return ClassImage
	// 音频类：语音合成、识别、翻译。
	case strings.Contains(p, "/audio/speech"), strings.Contains(p, "/audio/transcriptions"),
		strings.Contains(p, "/audio/translations"):
		return ClassAudio
	// 内容审核类。
	case strings.Contains(p, "/moderations"):
		return ClassModeration
	// 对话类：/chat/completions 与 /completions 都命中。
	case strings.Contains(p, "/chat/completions"), strings.Contains(p, "/completions"):
		return ClassChat
	default:
		return ClassOther
	}
}
