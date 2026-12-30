/**
 * 企业管理页。
 *
 * 说明：
 *   - 列出当前可见的企业，支持创建新企业。
 *   - 支持从命令面板带参进入：?slug=xxx 时自动过滤并高亮该行。
 */

import { useEffect, useMemo, useState, type FormEvent } from 'react'
import { useSearchParams, Link } from 'react-router-dom'
import { fetchTenants, createTenant } from '../api/manage'
import type { Tenant } from '../api/types'
import { useAuth } from '../auth/AuthContext'
import { PERM } from '../auth/permissions'
import { formatTime } from '../components/Charts'

/**
 * TenantsPage 是企业管理页组件。
 */
export default function TenantsPage() {
  const { hasPermission } = useAuth()
  // canWrite 控制企业创建按钮的可见性。
  const canWrite = hasPermission(PERM.tenantWrite)

  // searchParams 读 URL 查询参数，用于命令面板跳转时的定位。
  //
  // WHY 要做定位而不是「跳到列表页自己找」：
  // 平台上有几百家企业，搜到的结果在列表第 87 行，
  // 让用户自己找等于没搜。定位参数让结果直接可见。
  const [searchParams] = useSearchParams()
  const focusSlug = (searchParams.get('slug') ?? '').trim().toLowerCase()

  const [tenants, setTenants] = useState<Tenant[]>([])
  const [error, setError] = useState('')
  const [message, setMessage] = useState('')
  const [loading, setLoading] = useState(true)

  const [slug, setSlug] = useState('')
  const [name, setName] = useState('')
  const [submitting, setSubmitting] = useState(false)

  useEffect(() => {
    let cancelled = false
    fetchTenants()
      .then((data) => {
        if (!cancelled) {
          setTenants(data)
        }
      })
      .catch((err) => {
        if (!cancelled) {
          setError((err as Error).message)
        }
      })
      .finally(() => {
        if (!cancelled) {
          setLoading(false)
        }
      })
    return () => {
      cancelled = true
    }
  }, [])

  // visibleTenants 是按 URL 定位参数过滤后的企业列表。
  //
  // 无定位参数时返回全部（保持默认行为不变）。
  const visibleTenants = useMemo(() => {
    if (!focusSlug) {
      return tenants
    }
    return tenants.filter(
      (t) =>
        t.slug.toLowerCase() === focusSlug ||
        t.slug.toLowerCase().includes(focusSlug) ||
        t.name.toLowerCase().includes(focusSlug),
    )
  }, [tenants, focusSlug])

  /**
   * 提交创建企业表单。
   *
   * 参数说明：
   *   - e: [FormEvent] 表单事件
   */
  async function handleCreate(e: FormEvent) {
    e.preventDefault()
    setError('')
    setMessage('')
    setSubmitting(true)
    try {
      await createTenant(slug.trim(), name.trim())
      setMessage(`企业「${name.trim()}」创建成功`)
      setSlug('')
      setName('')
      const data = await fetchTenants()
      setTenants(data)
    } catch (err) {
      setError((err as Error).message)
    } finally {
      setSubmitting(false)
    }
  }

  return (
    <div>
      <h1 className="page-title">企业管理</h1>
      <p className="page-desc">
        平台上的企业清单与它们的用量概况。
      </p>

      {error && <div className="alert error">{error}</div>}
      {message && <div className="alert success">{message}</div>}

      <div className="card" style={{ marginBottom: 18 }}>
        <div className="card-title">新建企业</div>
        {canWrite ? (
          <form className="inline-form" onSubmit={handleCreate}>
            <div className="field">
              <label htmlFor="slug">短名（唯一）</label>
              <input
                id="slug"
                value={slug}
                onChange={(e) => setSlug(e.target.value)}
                placeholder="acme"
                required
              />
            </div>
            <div className="field">
              <label htmlFor="name">名称</label>
              <input
                id="name"
                value={name}
                onChange={(e) => setName(e.target.value)}
                placeholder="Acme 科技"
                required
              />
            </div>
            <button className="btn primary" type="submit" disabled={submitting}>
              {submitting ? '创建中…' : '创建企业'}
            </button>
          </form>
        ) : (
          <div className="empty">
            当前账号没有新建企业的权限，只有查看权。可以让平台管理员帮你建，
            或者直接看下面的企业列表。
          </div>
        )}
      </div>

      <div className="card">
        <div className="card-title">
          {focusSlug ? `企业列表（定位到 ${focusSlug}）` : `企业列表（${tenants.length}）`}
        </div>
        {focusSlug && (
          // 定位提示：告诉用户「为什么只看到一行」并给回退出口。
          <div className="card-subtitle">
            从全局搜索跳转到该企业。若不是你要找的，
            <Link to="/tenants">查看全部 {tenants.length} 家</Link>。
          </div>
        )}
        {loading ? (
          <div className="empty">加载中…</div>
        ) : visibleTenants.length === 0 ? (
          <div className="empty">
            {focusSlug
              ? `没有匹配「${focusSlug}」的企业。`
              : '平台上还没有企业。用上方「新建企业」建第一家，之后它下面就能挂部门、成员和预算了。'}
          </div>
        ) : (
          // table-wrap 提供横向滚动：窄屏下表格不撑破页面。
          <div className="table-wrap">
            <table>
              <thead>
                <tr>
                  <th>ID</th>
                  <th>短名</th>
                  <th>名称</th>
                  <th>状态</th>
                  <th>创建时间</th>
                </tr>
              </thead>
              <tbody>
                {visibleTenants.map((t) => (
                  <tr
                    key={t.id}
                    className={
                      focusSlug && t.slug.toLowerCase() === focusSlug
                        ? 'row-active'
                        : undefined
                    }
                  >
                    <td>{t.id}</td>
                    <td className="mono">{t.slug}</td>
                    <td>{t.name}</td>
                    <td>
                      <span className={t.status === 'active' ? 'tag ok' : 'tag'}>
                        {t.status}
                      </span>
                    </td>
                    <td>{formatTime(t.created_at)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </div>
    </div>
  )
}
