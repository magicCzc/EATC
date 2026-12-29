package proxy

// 本文件实现「请求体快照与重放」，是 Fallback 降级能力真正可用的前提。
//
// 问题（能力空转的典型样本）：
//
//	降级重试把同一个 *http.Request 依次交给多个候选上游，
//	而 ReverseProxy 转发时会把请求体读完并关闭。
//	第一次尝试之后请求体已被读空，
//	第二次尝试发出去的是「Content-Length 声称有内容、实际 body 为空」的畸形请求，
//	上游必然返回 400/502——降级链名义存在，实际必然失败。
//
// 解决思路：
//
//	转发前把请求体完整读出并缓存（带上限保护），
//	每次尝试之前用缓存重建请求体，保证每个候选上游都收到完整内容。
//
// 三条不可动摇的约束：
//
//  1. 快照必须在所有请求体改写（输出 Token 上限裁剪）之后采集，
//     否则重放出去的是「裁剪前」的请求，与真正下发的内容不一致。
//  2. 请求体超过上限时不做快照，转而禁用降级（只试第一个候选）——
//     宁可少一次机会，也不能发出残缺请求体让上游误判参数错误。
//  3. 读请求体时必须把已读部分接回原流，
//     否则转发给上游的请求体会被静默截断（内容对不上、长度对不上）。
//
// 使用示例：
//
//	snap := snapshotRequestBody(r)
//	if !snap.replayable {
//	    // 请求体过大：降级重试不可用，只试第一个候选。
//	}
//	for _, cand := range candidates {
//	    snap.restore(r) // 每次尝试前重建请求体
//	    h.attemptForward(r, w, cand, ids, scope, idx)
//	}

import (
	"bytes"
	"io"
	"net/http"
	"strconv"

	"github.com/magicCzc/EATC/gateway/internal/config"
)

// maxReplayBodyBytes 是允许缓存并重放的请求体上限（字节）。
//
// 说明：
//
//	10MB 足以覆盖绝大多数推理请求（含图片 base64 编码的多模态请求），
//	同时给单进程内存留出余量。超过上限的请求不参与降级重放。
//
// IMPORTANT: 它同时是「入口硬上限」的下界（见 config.MinReplayBodyBytes）——
//
//	入口上限低于此值时，通过入口的请求反而拿不到快照，
//	降级能力被静默削弱。两个数值必须保持同一来源，不能各写一份。
const maxReplayBodyBytes = config.MinReplayBodyBytes

// bodySnapshot 是一次请求的请求体快照。
//
// 说明：
//
//	快照存在的唯一目的是「让降级重试能重放完整请求体」。
//	它不参与任何业务判定，读到的字节与上游实际收到的字节必须一致。
type bodySnapshot struct {
	// raw 是请求体的完整字节。
	raw []byte
	// replayable 表示快照可用于重放。
	//
	// 说明：
	//
	//	false 表示请求体缺失、读取失败或超过上限，
	//	此时降级重试不可用（不能发出残缺请求体）。
	replayable bool
}

// snapshotRequestBody 采集请求体快照，并把请求体恢复为可重复读取的状态。
//
// 参数说明：
//   - r: [*http.Request] 待转发的请求
//
// 返回说明：
//   - [bodySnapshot] 请求体快照；replayable 为 false 时不可用于重放
//
// 异常情况：
//   - 请求体读取失败：返回不可重放的快照，请求体按已读部分尽力还原
//   - 请求体超过上限：返回不可重放的快照，请求体保持完整（未读部分仍在流里）
func snapshotRequestBody(r *http.Request) bodySnapshot {
	if r == nil || r.Body == nil {
		// 没有请求体的请求（如 GET）天然可重放：重建时无需做任何事。
		return bodySnapshot{replayable: true}
	}
	raw, ok := readBodyUpTo(r, maxReplayBodyBytes)
	if !ok {
		return bodySnapshot{}
	}
	return bodySnapshot{raw: raw, replayable: true}
}

// restore 用快照重建请求体。
//
// 参数说明：
//   - r: [*http.Request] 待转发的请求
//
// 说明：
//
//	每次上游尝试之前都要调用一次——
//	前一次尝试已经把请求体读空，不重建就会发出空 body。
//
//	快照不可重放时不做任何改动：
//	调用方据此禁用降级，而不是发出残缺请求体。
func (s bodySnapshot) restore(r *http.Request) {
	if r == nil || !s.replayable || s.raw == nil {
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(s.raw))
	r.ContentLength = int64(len(s.raw))
	r.Header.Set("Content-Length", strconv.Itoa(len(s.raw)))
}

// readBodyUpTo 读取请求体前 limit 字节，并保证请求体 afterwards 仍完整可读。
//
// 参数说明：
//   - r: [*http.Request] 待读取的请求
//   - limit: [int64] 读取上限（字节）
//
// 返回说明：
//   - [[]byte] 已读到的字节（超出上限时长度恰为 limit+1）
//   - [bool] 是否在上限之内读完；false 表示请求体超限或读取失败
//
// 说明：
//
//	IMPORTANT: 读取后必须把已读部分接回原流。
//	  否则转发给上游的请求体会被静默截断——
//	  上游收到的是「声称有 N 字节、实际只有 M 字节」的请求，
//	  要么报参数错误，要么拿到半截提示词，排查起来极其困难。
//
//	这个函数是 safeRequestBody 的底层实现，
//	它同时解决了「chunked 编码绕过 ContentLength 检查」的问题：
//	长度未知时按实际读到的字节数判断，而不是相信请求头。
func readBodyUpTo(r *http.Request, limit int64) ([]byte, bool) {
	if r == nil || r.Body == nil {
		return nil, true
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		// 读取失败：把已读部分接回去，请求体尽量保持完整。
		r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(raw), r.Body))
		return nil, false
	}
	// 关键：把已读部分接回原流，未读部分仍在 r.Body 里。
	r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(raw), r.Body))
	return raw, int64(len(raw)) <= limit
}
