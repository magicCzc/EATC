/**
 * 审计日志页。
 *
 * 说明：
 *   - 展示 audit_logs 表中的真实操作流水。
 *   - detail 字段是 JSON 文本，默认原样展示。
 *   - 分页与竞态处理由 usePagedList 统一承担。
 *   - NOTE: 后端审计接口暂无 action 参数，动作筛选在当前页结果
 *     上做客户端过滤；数据量超过一页时应后移到服务端。
 */

import { useState } from 'react'
import { fetchAuditLogs } from '../api/manage'
import type { AuditLog } from '../api/types'
import { formatTime } from '../components/Charts'
import Pager from '../components/Pager'
import { usePagedList } from '../hooks/useData'

// PAGE_SIZE 每页条数，探测逻辑在 usePagedList 内部处理。
const PAGE_SIZE = 50

/**
 * AuditPage 是审计日志页组件。
 */
export default function AuditPage() {
  // 动作筛选：输入动作关键词（如 policy.publish），空串表示全部。
  const [actionFilter, setActionFilter] = useState('')
  const [appliedAction, setAppliedAction] = useState('')

  const list = usePagedList<AuditLog>(
    (limit, offset) =>
      // NOTE: 不传 tenant_id——后端按登录令牌强制锁定租户（P0 安全约定）。
      fetchAuditLogs({ limit, offset }),
    PAGE_SIZE,
    [appliedAction],
  )

  /**
   * applyFilter 应用动作筛选并回到第一页。
   */
  function applyFilter() {
    setAppliedAction(actionFilter.trim())
    list.setPage(1)
  }

  // 客户端动作过滤：仅作用于当前页展示层。
  const visibleLogs = appliedAction
    ? list.items.filter((l) => l.action.includes(appliedAction))
    : list.items

  return (
    <div>
      <h1 className="page-title">操作审计</h1>
      <p className="page-desc">
        谁在什么时候改了什么，出问题时的追责依据。
      </p>

      {list.error && <div className="alert error">{list.error}</div>}

      <div className="card">
        <div className="card-title">
          操作流水
          {list.loading
            ? '（加载中…）'
            : `（本页 ${visibleLogs.length} 条）`}
        </div>

        {/* 动作关键词筛选：回车或按钮生效 */}
        <div className="toolbar">
          <input
            placeholder="按动作筛选，如 policy.publish"
            value={actionFilter}
            onChange={(e) => setActionFilter(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === 'Enter') {
                applyFilter()
              }
            }}
            style={{ width: 280 }}
          />
          <button
            className="btn sm"
            disabled={list.loading}
            onClick={applyFilter}
          >
            查询
          </button>
        </div>

        {list.loading ? (
          <div className="empty">加载中…</div>
        ) : visibleLogs.length === 0 ? (
          <div className="empty">
            还没有操作记录。发布策略、改预算这类写操作做完后，
            这里会记下谁在什么时候改了什么。
          </div>
        ) : (
          <>
            <div className="table-wrap">
              <table>
                <thead>
                  <tr>
                    <th>ID</th>
                    <th>时间</th>
                    <th>操作者</th>
                    <th>动作</th>
                    <th>资源类型</th>
                    <th>资源 ID</th>
                    <th>详情</th>
                  </tr>
                </thead>
                <tbody>
                  {visibleLogs.map((l) => (
                    <tr key={l.id}>
                      <td>{l.id}</td>
                      <td>{formatTime(l.created_at)}</td>
                      <td>{l.actor_name || '-'}</td>
                      <td>
                        <span className="tag info">{l.action}</span>
                      </td>
                      <td>{l.resource_type}</td>
                      <td className="mono">{l.resource_id || '-'}</td>
                      <td
                        className="mono"
                        style={{ maxWidth: 360, wordBreak: 'break-all' }}
                      >
                        {l.detail}
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
            <Pager
              page={list.page}
              pageSize={PAGE_SIZE}
              hasMore={list.hasMore}
              loading={list.loading}
              onChange={list.setPage}
            />
          </>
        )}
      </div>
    </div>
  )
}
