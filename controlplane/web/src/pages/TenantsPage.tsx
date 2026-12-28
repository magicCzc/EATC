/**
 * 企业管理页。
 *
 * 说明：
 *   - 列出当前可见的企业，支持创建新企业。
 */

import { useEffect, useState, type FormEvent } from 'react'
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
        企业（租户）是资源隔离的基本单位，预算、策略、成员关系都挂在企业之下。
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
          <div className="empty">当前账号没有企业写权限，无法新建企业。</div>
        )}
      </div>

      <div className="card">
        <div className="card-title">企业列表（{tenants.length}）</div>
        {loading ? (
          <div className="empty">加载中…</div>
        ) : tenants.length === 0 ? (
          <div className="empty">暂无企业</div>
        ) : (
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
              {tenants.map((t) => (
                <tr key={t.id}>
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
        )}
      </div>
    </div>
  )
}
