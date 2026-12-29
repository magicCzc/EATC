package store

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

// 本文件实现「控制面 → 数据面」额度规则下发链路的装配层。
//
// 链路职责：
//  1. 查询全部生效的应用凭证（status=active 且未过期）；
//  2. 对每个凭证取其应用的组织主体链（tenant → department… → project → application）；
//  3. 结合 budgets 表按请求类别计算链路上每一层的预算桶；
//  4. 产出与数据面网关额度注册表同构的规则集（JSON 下发）。
//
// 语义约定（对应 PRD 缺口 #10 四层聚合预算 与 #11 min(parent, child) 继承，
// 不做任何能力伪装）：
//   - 「四层聚合预算」= 一次请求同时冻结组织链上所有命中预算的桶，
//     由数据面 reserve_chain.lua 在同一 Redis hash tag（租户命名空间）下原子执行；
//   - 「min(parent, child) 继承」无需在控制面显式计算 min：
//     链路上每一层的桶各自强制自己的上限，叶子的生效上限
//     天然等于链路 min——任何一个桶耗尽即整体拒绝；
//   - inherit_parents=false 的预算是「预算根」：它自身仍约束其子树，
//     但其祖先的预算不再约束该子树（继承截断）。
//
// IMPORTANT: 下发的 consumer 键是 "auth:" + api_credentials.key_hash。
// key_hash 在签发时对 "Bearer <明文>" 求 FNV-1a64（见 credential.go），
// 与数据面 resolveConsumer 完全同源——这是两侧能对上的唯一依据，
// 任何一侧改动哈希算法或输入形态都会让规则静默失配。

// dataplaneClasses 是下发的请求类别全集，与数据面 deriveClass 对齐。
//
// IMPORTANT: 该枚举必须与数据面 gateway/internal/proxy/endpoint_class.go
// 的类别常量严格一致。
// 任一侧新增类别而另一侧漏改，新类别会拿不到预算链，
// 静默回退到「无限制」——配置看起来正常，实际已经失控。
//
// 该类别全集同时是端点分类能力的「契约锚点」：
// 数据面按请求路径判定类别，控制面按该枚举展开预算链，
// 两侧由此对齐。
var dataplaneClasses = []string{
	"chat", "embedding", "rerank", "batch",
	"image", "audio", "moderation", "other",
}

// DataplaneBucket 是规则链上的单个预算桶。
type DataplaneBucket struct {
	// SubjectID 是桶的主体维度，形如 "application:7" / "department:3"。
	// 数据面会把它展开成完整桶维度（主体|模型|类别）。
	SubjectID string `json:"subject_id"`
	// Limit 是该桶的加权 Token 上限，> 0。
	Limit int64 `json:"limit"`
}

// DataplaneQuotaRule 是下发给数据面的一条额度规则（凭证级）。
type DataplaneQuotaRule struct {
	// Consumer 是消费方脱敏标识，"auth:" + key_hash。
	// IMPORTANT: 只含哈希不含明文，符合 PRD「密钥不得明文持久化」。
	Consumer string `json:"consumer"`
	// Namespace 是租户命名空间（Redis hash tag），取租户 ID 十进制字符串。
	Namespace string `json:"namespace"`
	// SubjectID 是兜底单桶主体（叶子应用），仅作观测与兼容用途。
	SubjectID string `json:"subject_id"`
	// ChainLimits 是按请求类别的预算桶链，键为类别。
	// 某类别无条目 = 该类别无预算约束（网关按无限制处理）。
	ChainLimits map[string][]DataplaneBucket `json:"chain_limits,omitempty"`
	// Weights 是计费权重覆盖（input/output/cached），缺省由网关默认值补齐。
	Weights map[string]float64 `json:"weights,omitempty"`
}

// DataplaneRuleset 是规则集响应。
type DataplaneRuleset struct {
	// GeneratedAt 是规则集生成时刻。
	GeneratedAt time.Time `json:"generated_at"`
	// Revision 是规则版本标识（当前取 budgets 的最大 updated_at），
	// 供两侧日志对账使用，不参与逻辑判断。
	Revision string `json:"revision"`
	// Rules 是凭证级规则列表。
	Rules []DataplaneQuotaRule `json:"rules"`
}

// ListActiveCredentialsForRules 查询全部生效凭证的规则装配所需字段。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//
// 返回说明：
//   - [[][]credentialRuleRow] 生效凭证列表
//   - [error] 查询失败时的错误
//
// 说明：
//
//	只取 status='active' 且未过期的凭证。吊销/过期凭证不下发规则，
//	网关侧对应 consumer 将回落到兜底规则。
type credentialRuleRow struct {
	ID            int64
	TenantID      int64
	ApplicationID int64
	KeyHash       string
}

func (d *DB) listActiveCredentialsForRules(ctx context.Context) ([]credentialRuleRow, error) {
	const q = `
SELECT id, tenant_id, application_id, key_hash
FROM api_credentials
WHERE status = 'active'
  AND (expires_at IS NULL OR expires_at > now())`
	rows, err := d.pool.Query(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("查询生效凭证失败: %w", err)
	}
	defer rows.Close()

	out := make([]credentialRuleRow, 0, 16)
	for rows.Next() {
		var r credentialRuleRow
		if err := rows.Scan(&r.ID, &r.TenantID, &r.ApplicationID, &r.KeyHash); err != nil {
			return nil, fmt.Errorf("扫描凭证记录失败: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历凭证记录失败: %w", err)
	}
	return out, nil
}

// budgetIndex 是按主体聚合的预算索引：type:id → class → Budget。
type budgetIndex map[string]map[string]*Budget

// buildBudgetIndex 把预算列表按主体与类别建立索引。
//
// 参数说明：
//   - budgets: [[]Budget] 预算列表
//
// 返回说明：
//   - [budgetIndex] 索引
func buildBudgetIndex(budgets []Budget) budgetIndex {
	idx := make(budgetIndex, len(budgets))
	for i := range budgets {
		b := &budgets[i]
		key := b.SubjectType + ":" + strconv.FormatInt(b.SubjectID, 10)
		byClass, ok := idx[key]
		if !ok {
			byClass = make(map[string]*Budget, 4)
			idx[key] = byClass
		}
		byClass[b.Class] = b
	}
	return idx
}

// dataplaneWeights 把预算表的权重 JSONB 转为下发形态。
//
// 参数说明：
//   - raw: [map[string]any] JSONB 解码出的权重
//
// 返回说明：
//   - [map[string]float64] input/output/cached 权重，缺失的键不出现
//
// 说明：
//
//	pgx 把 JSONB 数字解码为 float64；容忍字符串数字，
//	但绝不编造缺省值——缺什么键就下发什么，由网关默认值补齐。
func dataplaneWeights(raw map[string]any) map[string]float64 {
	if len(raw) == 0 {
		return nil
	}
	out := make(map[string]float64, 3)
	for _, k := range []string{"input", "output", "cached"} {
		v, ok := raw[k]
		if !ok {
			continue
		}
		switch n := v.(type) {
		case float64:
			out[k] = n
		case int64:
			out[k] = float64(n)
		case string:
			f, err := strconv.ParseFloat(n, 64)
			if err == nil {
				out[k] = f
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// BuildQuotaRules 装配完整的额度规则集。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//
// 返回说明：
//   - [*DataplaneRuleset] 规则集
//   - [error] 装配失败时的错误
//
// 异常情况：
//   - 凭证的应用已被删除（SubjectChain 返回 ErrNotFound）：
//     跳过该凭证——脏数据不该阻断整个下发；
//   - 其它数据库错误：直接返回错误，网关侧沿用旧快照。
//
// 使用示例：
//
//	ruleset, err := db.BuildQuotaRules(ctx)
//	// ruleset.Rules[i].Consumer 形如 "auth:3f9a..."
func (d *DB) BuildQuotaRules(ctx context.Context) (*DataplaneRuleset, error) {
	// 1. 全量预算建立索引（一次性拉取，避免逐凭证查库）。
	budgets, err := d.ListBudgets(ctx, 0)
	if err != nil {
		return nil, err
	}
	idx := buildBudgetIndex(budgets)

	// 2. 规则版本：取预算的最大更新时间，无预算时为 "0"。
	var revision string
	{
		var maxUpd time.Time
		for i := range budgets {
			if budgets[i].UpdatedAt.After(maxUpd) {
				maxUpd = budgets[i].UpdatedAt
			}
		}
		if maxUpd.IsZero() {
			revision = "0"
		} else {
			// 纳秒精度：秒级精度下同一秒内的两次预算修改会撞车。
			revision = maxUpd.Format("2006-01-02T15:04:05.999999999Z07:00")
		}
	}

	// 3. 生效凭证。
	creds, err := d.listActiveCredentialsForRules(ctx)
	if err != nil {
		return nil, err
	}

	rules := make([]DataplaneQuotaRule, 0, len(creds))
	for _, cred := range creds {
		// 凭证必须挂应用：无应用的凭证没有组织链，无法参与层级预算。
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

		rule := DataplaneQuotaRule{
			// consumer 键与数据面 resolveConsumer 同源（见文件头说明）。
			Consumer:  "auth:" + cred.KeyHash,
			Namespace: strconv.FormatInt(cred.TenantID, 10),
			SubjectID: "application:" + strconv.FormatInt(cred.ApplicationID, 10),
		}

		// 5. 按类别沿链装配预算桶：从叶子向根回溯。
		chainLimits := make(map[string][]DataplaneBucket, len(dataplaneClasses))
		for _, class := range dataplaneClasses {
			// NOTE: 回溯方向是叶→根，下发约定是根→叶（企业在前），
			// 收集后统一反转，网关侧不依赖顺序，但展示与对账按此约定。
			var buckets []DataplaneBucket
			// 从链尾（application）向前（tenant）遍历。
			for i := len(chain) - 1; i >= 0; i-- {
				ref := chain[i]
				key := ref.Type + ":" + strconv.FormatInt(ref.ID, 10)
				b := idx[key][class]
				if b == nil {
					// 该层未设预算：继续向上找父级约束。
					continue
				}
				if b.LimitAmount > 0 {
					buckets = append(buckets, DataplaneBucket{
						SubjectID: key,
						Limit:     b.LimitAmount,
					})
				}
				// inherit_parents=false：继承截断，本层是预算根，
				// 祖先预算不再约束该子树。
				if !b.InheritParents {
					break
				}
			}
			if len(buckets) > 0 {
				// 反转为根→叶（tenant → … → application）。
				for l, r := 0, len(buckets)-1; l < r; l, r = l+1, r-1 {
					buckets[l], buckets[r] = buckets[r], buckets[l]
				}
				chainLimits[class] = buckets
			}
		}
		if len(chainLimits) > 0 {
			rule.ChainLimits = chainLimits
		}

		// 6. 权重：从叶子向根取第一个带权重的预算（最具体的配置优先）。
		for i := len(chain) - 1; i >= 0; i-- {
			ref := chain[i]
			key := ref.Type + ":" + strconv.FormatInt(ref.ID, 10)
			for _, class := range dataplaneClasses {
				if b := idx[key][class]; b != nil {
					if w := dataplaneWeights(b.Weights); w != nil {
						rule.Weights = w
					}
					break
				}
			}
			if rule.Weights != nil {
				break
			}
		}

		rules = append(rules, rule)
	}

	return &DataplaneRuleset{
		GeneratedAt: time.Now(),
		Revision:    revision,
		Rules:       rules,
	}, nil
}
