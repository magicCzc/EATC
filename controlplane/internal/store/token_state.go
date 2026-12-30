package store

// 本文件实现令牌吊销校验所需的外部状态查询。
//
// 为什么单独成文件：
//
//	令牌校验是每个管理端请求都会走的热路径，
//	它的语义（能否使用、是否被吊销）与普通用户查询不同，
//	独立成文件便于阅读与测试。

import (
	"context"

	"github.com/magicCzc/EATC/controlplane/internal/auth"
)

// tokenStateProvider 把数据库适配成 auth.StateProvider。
//
// 说明：
//
//	用具体类型而非指针接收者，是为了满足接口的方法集要求：
//	TokenStateOf 定义在 *DB 上。
type tokenStateProvider struct {
	db *DB
}

// TokenStateOf 返回指定用户的令牌状态。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - userID: [int64] 用户 ID
//
// 返回说明：
//   - [auth.TokenState] 令牌状态
//   - [error] 查询失败时的错误
//
// 异常情况：
//   - 用户不存在：返回 ErrNotFound。
//     调用方据此拒绝请求——
//     用户被删除后其令牌必须立即失效。
func (p tokenStateProvider) TokenStateOf(
	ctx context.Context,
	userID int64,
) (auth.TokenState, error) {
	st, err := p.db.GetUserTokenState(ctx, userID)
	if err != nil {
		return auth.TokenState{}, err
	}
	return auth.TokenState{
		// 只有 active 才算可用。
		// disabled 与 locked 都不可登录，
		// 其既有令牌必须立即失效。
		Active:       st.Status == "active",
		TokenVersion: st.TokenVersion,
	}, nil
}

// NewTokenStateProvider 创建令牌状态提供者。
//
// 参数说明：
//   - db: [*DB] 数据库句柄
//
// 返回说明：
//   - [auth.StateProvider] 令牌状态提供者
//
// 说明：
//
//	返回接口类型而非具体类型，
//	让调用方（API 层）只依赖 auth 包的抽象。
func NewTokenStateProvider(db *DB) auth.StateProvider {
	return tokenStateProvider{db: db}
}

// 编译期断言：tokenStateProvider 必须实现 auth.StateProvider。
//
// 说明：
//
//	若接口方法签名变更，这里会在编译期报错，
//	而不是等到运行期才发现。
var _ auth.StateProvider = tokenStateProvider{}
