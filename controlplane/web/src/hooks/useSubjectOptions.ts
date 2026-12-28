/**
 * 组织主体选项 hook。
 *
 * 说明：
 *   - 策略规则与预算都以「主体类型 + 主体 ID」绑定到组织层级的任一级。
 *   - 早期版本只有一个裸 ID 输入框，用户无从得知该填什么数字。
 *   - 本 hook 把当前企业的部门 / 项目 / 应用拉成真实可选项，
 *     并按主体类型给出候选列表。
 */

import { useEffect, useMemo, useState } from 'react'
import {
  fetchApplications,
  fetchDepartments,
  fetchProjects,
} from '../api/manage'
import type { Application, Department, Project } from '../api/types'

/**
 * SubjectType 是主体类型。
 */
export type SubjectType = 'tenant' | 'department' | 'project' | 'application'

/**
 * SubjectOption 是一个可选主体。
 */
export interface SubjectOption {
  /** id 是主体 ID。 */
  id: number
  /** label 是显示名，形如「平台研发部（platform-team）」。 */
  label: string
  /** path 是层级路径，用于说明归属。 */
  path: string
}

/**
 * SubjectOptions 是按主体类型组织的候选集合。
 */
export interface SubjectOptions {
  /** byType 是各主体类型的候选列表。 */
  byType: Record<SubjectType, SubjectOption[]>
  /** loading 是加载中标记。 */
  loading: boolean
  /** error 是加载失败信息。 */
  error: string
}

/**
 * useSubjectOptions 加载当前企业的组织主体候选。
 *
 * 参数说明：
 *   - tenantId: [number] 企业 ID，0 表示不加载
 *
 * 返回说明：
 *   - [SubjectOptions] 各主体类型的候选列表
 */
export function useSubjectOptions(tenantId: number): SubjectOptions {
  const [departments, setDepartments] = useState<Department[]>([])
  const [projects, setProjects] = useState<Project[]>([])
  const [applications, setApplications] = useState<Application[]>([])
  const [loading, setLoading] = useState(false)
  const [error, setError] = useState('')

  useEffect(() => {
    if (!tenantId) {
      setDepartments([])
      setProjects([])
      setApplications([])
      return
    }
    let cancelled = false
    setLoading(true)
    setError('')
    Promise.all([
      fetchDepartments(tenantId),
      fetchProjects(tenantId),
      fetchApplications(tenantId),
    ])
      .then(([deps, projs, apps]) => {
        if (cancelled) {
          return
        }
        setDepartments(deps)
        setProjects(projs)
        setApplications(apps)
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
  }, [tenantId])

  const byType = useMemo<Record<SubjectType, SubjectOption[]>>(() => {
    // 部门按 path 排序，保证父部门排在子部门前面，路径描述才连贯。
    const sortedDeps = [...departments].sort((a, b) =>
      a.path.localeCompare(b.path),
    )
    const depOptions: SubjectOption[] = sortedDeps.map((d) => ({
      id: d.id,
      label: `${d.name}（${d.slug}）`,
      path: d.path,
    }))
    const projOptions: SubjectOption[] = projects.map((p) => ({
      id: p.id,
      label: `${p.name}（${p.slug}）`,
      path: p.department_id > 0 ? `部门 #${p.department_id}` : '企业直属',
    }))
    const appOptions: SubjectOption[] = applications.map((a) => ({
      id: a.id,
      label: `${a.name}（${a.slug}）`,
      path: `项目 #${a.project_id}`,
    }))
    return {
      tenant: [],
      department: depOptions,
      project: projOptions,
      application: appOptions,
    }
  }, [departments, projects, applications])

  return { byType, loading, error }
}
