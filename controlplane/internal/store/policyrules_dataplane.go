package store

// 本文件实现「控制面 → 数据面」策略规则（TPM/RPM 限流）下发链路的装配层。
//
// 与额度规则下发（dataplane.go 的 BuildQuotaRules）同构，但语义不同：
//   - 额度规则是「预算」：预占—结算，窗口只增不减，硬上限；
//   - 策略规则是「速率限制」：滑动窗口内真实用量累计，窗口滚动补充。
//
// 语义约定（对应 PRD 缺口 #9 TPM 限流，不做任何能力伪装）：
//   - 只有 status='published' 的策略参与下发，draft/disabled 不生效；
//   - 链上每一层（tenant → … → application）的规则都约束该凭证的请求，
//     与额度层的「每层各自强制」一致——任何一层超限即整体拒绝；
//   - deny 规则直接拒绝对应模型的请求，优先级高于一切限额；
//   - 多条 allow 规则命中同一 (主体, 模型) 时，各维度取最小非零值
//     （最严格生效），在控制面合并完成，网关不做二次决策；
//   - model_slug 为空 = 作用于全部模型；精确匹配优先于通配由网关处理。
//
// IMPORTANT: 限流的统计数据面必须基于真实 usage 结算（PRD 禁止伪造），
// 控制面只下发「限制事实」，不参与任何用量估算。

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

// DataplanePolicyLimit 是单个主体维度上的一条生效限制。
type DataplanePolicyLimit struct {
	// Subject 是主体维度标识，形如 "application:7" / "tenant:1"，
	// 与额度规则 DataplaneBucket.SubjectID 的拼接方式一致。
	Subject string `json:"subject"`
	// ModelSlug 是作用模型，空表示全部模型。
	ModelSlug string `json:"model_slug"`
	// EndpointClass 是作用端点类别，空表示全部类别。
	//
	// 说明：
	//
	//	与 ModelSlug 同为「空 = 通配」语义。
	//	网关据此把该规则只作用于指定类别的端点，
	//	并用独立桶计数——
	//	图片生成的额度不会被对话业务吃掉。
	EndpointClass string `json:"endpoint_class"`
	// RPMLimit 是每分钟请求次数上限，0 表示不限。
	RPMLimit int `json:"rpm_limit"`
	// TPMLimit 是每分钟 Token 消耗上限，0 表示不限。
	// IMPORTANT: 数据面统计必须以真实 usage 累计，不得估算填充。
	TPMLimit int `json:"tpm_limit"`
	// MaxTokens 是单次请求最大输出 Token，0 表示不限。
	MaxTokens int `json:"max_tokens"`
	// Deny 为 true 时直接拒绝该模型请求，限额字段无意义。
	Deny bool `json:"deny"`
	// Shadow 是影子模式标记（P6-3）。
	//
	// 说明：
	//
	//	true = 该条限制只评估计数、不拦截：网关命中时只记
	//	日志与指标（tplimit_shadow_hits），照常放行请求。
	//	用途：新限流阈值先影子试运行，观察真实命中率后再切强制，
	//	避免误配直接拦截生产流量。
	Shadow bool `json:"shadow"`
}

// DataplanePolicyRule 是下发给数据面的一条凭证级策略规则。
type DataplanePolicyRule struct {
	// Consumer 是消费方脱敏标识，"auth:" + key_hash，
	// 与额度规则同源（见 dataplane.go 文件头说明）。
	Consumer string `json:"consumer"`
	// Namespace 是租户命名空间（Redis hash tag），取租户 ID 十进制字符串。
	Namespace string `json:"namespace"`
	// Limits 是该凭证组织链上所有生效的限制，根→叶排列。
	Limits []DataplanePolicyLimit `json:"limits,omitempty"`
}

// DataplanePolicyRuleset 是策略规则集响应。
type DataplanePolicyRuleset struct {
	// GeneratedAt 是规则集生成时刻。
	GeneratedAt time.Time `json:"generated_at"`
	// Revision 是规则版本标识（published 策略的最大 updated_at），
	// 供两侧日志对账使用，不参与逻辑判断。
	Revision string `json:"revision"`
	// Rules 是凭证级规则列表。
	Rules []DataplanePolicyRule `json:"rules"`
}

// listPublishedPolicyRules 查询全部 published 策略下的规则。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//
// 返回说明：
//   - [[]PolicyRule] 规则列表（保留 PolicyID 便于追溯）
//   - [error] 查询失败时的错误
//
// 说明：
//
//	draft / disabled 策略的规则一律不下发——
//	「发布」是策略生效的唯一闸门，绕过它会让学生改个草稿
//	就把全公司的 TPM 限额清零。
func (d *DB) listPublishedPolicyRules(ctx context.Context) ([]PolicyRule, error) {
	const q = `
SELECT r.id, r.policy_id, r.subject_type, r.subject_id, r.effect, r.model_slug,
       r.endpoint_class, r.rpm_limit, r.tpm_limit, r.max_tokens, r.shadow,
       r.description
FROM policy_rules r
JOIN policies p ON p.id = r.policy_id
WHERE p.status = 'published'
ORDER BY r.id`
	rows, err := d.pool.Query(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("查询已发布策略规则失败: %w", err)
	}
	defer rows.Close()

	out := make([]PolicyRule, 0, 16)
	for rows.Next() {
		var r PolicyRule
		if err := rows.Scan(&r.ID, &r.PolicyID, &r.SubjectType, &r.SubjectID,
			&r.Effect, &r.ModelSlug, &r.EndpointClass, &r.RPMLimit,
			&r.TPMLimit, &r.MaxTokens, &r.Shadow, &r.Description); err != nil {
			return nil, fmt.Errorf("扫描策略规则失败: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历策略规则失败: %w", err)
	}
	return out, nil
}

// publishedPolicyRevision 计算 published 策略的版本标识。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//
// 返回说明：
//   - [string] 纳秒精度时间戳；无 published 策略时为 "0"
//   - [error] 查询失败时的错误
func (d *DB) publishedPolicyRevision(ctx context.Context) (string, error) {
	// max 聚合永远返回一行，无匹配时为 NULL，用指针接住。
	var maxUpd *time.Time
	const q = `SELECT max(updated_at) FROM policies WHERE status = 'published'`
	if err := d.pool.QueryRow(ctx, q).Scan(&maxUpd); err != nil {
		return "", fmt.Errorf("查询策略版本失败: %w", err)
	}
	if maxUpd == nil {
		return "0", nil
	}
	// 纳秒精度：秒级精度下同一秒内的两次发布会导致版本号撞车。
	return maxUpd.Format("2006-01-02T15:04:05.999999999Z07:00"), nil
}

// policyLimitIndex 是按主体聚合的生效限制索引：subjectKey → 限制列表。
type policyLimitIndex map[string][]DataplanePolicyLimit

// buildPolicyLimitIndex 把原始规则按主体合并成生效限制索引。
//
// 参数说明：
//   - rules: [[]PolicyRule] published 策略的全部规则
//
// 返回说明：
//   - [policyLimitIndex] 主体 → 合并后的限制列表
//
// 说明：
//
//	合并规则（同主体内按 model_slug + endpoint_class 分组）：
//	  1. 组内任一 deny → 整组 Deny=true（deny 是终态，限额无意义）；
//	  2. 全 allow → 各维度取最小非零值；三个维度全 0 的组是
//	     「无实际约束的空声明」，跳过不下发。
//
//	为什么分组键要带 endpoint_class：
//	  同主体同模型但类别不同的规则，是两条彼此独立的约束——
//	  「对话 60 RPM」与「图像 10 RPM」必须分开计数、分开取小。
//	  若只按主体+模型分组，两条规则会被合并成一条，
//	  取小后变成「对话和图像共用 10 RPM」，
//	  图像的额度反过来把对话业务卡死——
//	  这与「按类别限流」的初衷完全相反。
func buildPolicyLimitIndex(rules []PolicyRule) policyLimitIndex {
	// 第一步：subjectKey → (model_slug, endpoint_class) → 规则组
	//（保组序便于输出稳定）。
	type modelGroup struct {
		model string
		class string
		rules []PolicyRule
	}
	bySubject := make(map[string][]modelGroup, 16)
	// 分组键：主体 + 模型 + 类别，三段用竖线隔开。
	//
	// WHY 用竖线而不是冒号：
	//   竖线是本文件既有的内存分组键约定，
	//   而模型名本身可能含冒号（如 "vendor:model"），
	//   用竖线可避免歧义。
	pos := make(map[string]int, 16) // 分组键 → 在 bySubject 组内的下标
	for _, r := range rules {
		key := r.SubjectType + ":" + strconv.FormatInt(r.SubjectID, 10)
		gk := key + "|" + r.ModelSlug + "|" + r.EndpointClass
		if idx, ok := pos[gk]; ok {
			bySubject[key][idx].rules = append(bySubject[key][idx].rules, r)
			continue
		}
		pos[gk] = len(bySubject[key])
		bySubject[key] = append(bySubject[key], modelGroup{
			model: r.ModelSlug,
			class: r.EndpointClass,
			rules: []PolicyRule{r},
		})
	}

	// 第二步：逐组合并为生效限制。
	//
	// 影子模式合并语义（P6-3）：组内任一 shadow=true → 整组 shadow=true。
	// 原因：合并是「取最小非零」，若影子规则与强制规则同组合并后
	// 只下一条，影子标记丢失会导致影子规则变强制（比预期更严格）；
	// 反之强制规则被影子吞掉则比预期更宽松。保守起见：有影子成员
	// 就整组影子——先观察，切强制时把影子标记去掉重新发布即可。
	idx := make(policyLimitIndex, len(bySubject))
	for key, groups := range bySubject {
		limits := make([]DataplanePolicyLimit, 0, len(groups))
		for _, g := range groups {
			isDeny := false
			isShadow := false
			for _, r := range g.rules {
				if r.Effect == "deny" {
					isDeny = true
				}
				if r.Shadow {
					isShadow = true
				}
			}
			if isDeny {
				// deny 是终态：直接下发，不做限额合并。
				limits = append(limits, DataplanePolicyLimit{
					Subject:       key,
					ModelSlug:     g.model,
					EndpointClass: g.class,
					Deny:          true,
					Shadow:        isShadow,
				})
				continue
			}
			// allow：各维度取最小非零值（0 = 该维度未设置，不参与取小）。
			rpm, tpm, mt := 0, 0, 0
			for _, r := range g.rules {
				if r.RPMLimit > 0 && (rpm == 0 || r.RPMLimit < rpm) {
					rpm = r.RPMLimit
				}
				if r.TPMLimit > 0 && (tpm == 0 || r.TPMLimit < tpm) {
					tpm = r.TPMLimit
				}
				if r.MaxTokens > 0 && (mt == 0 || r.MaxTokens < mt) {
					mt = r.MaxTokens
				}
			}
			// 三个维度全 0：无实际约束的空声明，不下发。
			if rpm == 0 && tpm == 0 && mt == 0 {
				continue
			}
			limits = append(limits, DataplanePolicyLimit{
				Subject:       key,
				ModelSlug:     g.model,
				EndpointClass: g.class,
				RPMLimit:      rpm,
				TPMLimit:      tpm,
				MaxTokens:     mt,
				Shadow:        isShadow,
			})
		}
		if len(limits) > 0 {
			idx[key] = limits
		}
	}
	return idx
}

// BuildPolicyRules 装配完整的策略规则集（TPM/RPM 限流下发）。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//
// 返回说明：
//   - [*DataplanePolicyRuleset] 规则集
//   - [error] 装配失败时的错误
//
// 异常情况：
//   - 凭证的应用已被删除（SubjectChain 返回 ErrNotFound）：
//     跳过该凭证——脏数据不该阻断整个下发；
//   - 其它数据库错误：直接返回错误，网关侧沿用旧快照。
//
// 使用示例：
//
//	ruleset, err := db.BuildPolicyRules(ctx)
//	// ruleset.Rules[i].Consumer 形如 "auth:3f9a..."
func (d *DB) BuildPolicyRules(ctx context.Context) (*DataplanePolicyRuleset, error) {
	// 1. 规则版本（published 策略的最大更新时间）。
	revision, err := d.publishedPolicyRevision(ctx)
	if err != nil {
		return nil, err
	}

	// 2. published 规则合并成生效限制索引（与凭证无关，预计算一次）。
	rules, err := d.listPublishedPolicyRules(ctx)
	if err != nil {
		return nil, err
	}
	idx := buildPolicyLimitIndex(rules)
	if len(idx) == 0 {
		// 没有任何生效限制：返回空规则集，网关侧清空本地限流策略。
		return &DataplanePolicyRuleset{
			GeneratedAt: time.Now(),
			Revision:    revision,
			Rules:       []DataplanePolicyRule{},
		}, nil
	}

	// 3. 生效凭证。
	creds, err := d.listActiveCredentialsForRules(ctx)
	if err != nil {
		return nil, err
	}

	out := make([]DataplanePolicyRule, 0, len(creds))
	for _, cred := range creds {
		// 凭证必须挂应用：无应用的凭证没有组织链，无法参与层级策略。
		if cred.ApplicationID <= 0 {
			continue
		}

		// 4. 主体链：tenant → department… → project → application（根在前）。
		chain, err := d.SubjectChain(ctx, "application", cred.ApplicationID)
		if err != nil {
			// 应用已被删除：跳过该凭证，不让脏数据阻断下发。
			if errors.Is(err, ErrNotFound) || errors.Is(err, pgx.ErrNoRows) {
				continue
			}
			return nil, fmt.Errorf("取凭证 %d 的主体链失败: %w", cred.ID, err)
		}

		// 5. 沿链收集限制：链上每层的规则都约束该凭证（根→叶排列）。
		var limits []DataplanePolicyLimit
		for _, ref := range chain {
			key := ref.Type + ":" + strconv.FormatInt(ref.ID, 10)
			limits = append(limits, idx[key]...)
		}
		if len(limits) == 0 {
			// 链上无任何限制：不下发空条目，节省带宽。
			continue
		}

		out = append(out, DataplanePolicyRule{
			Consumer:  "auth:" + cred.KeyHash,
			Namespace: strconv.FormatInt(cred.TenantID, 10),
			Limits:    limits,
		})
	}

	return &DataplanePolicyRuleset{
		GeneratedAt: time.Now(),
		Revision:    revision,
		Rules:       out,
	}, nil
}
