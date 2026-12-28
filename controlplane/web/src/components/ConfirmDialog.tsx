/**
 * 通用确认对话框。
 *
 * 说明：
 *   - 配合 useConfirm hook 使用：页面调用 confirm() 打开，
 *     用户点「确认」执行动作，点「取消」或遮罩关闭。
 *   - 替代 window.confirm：原生弹窗无法定制样式、
 *     会阻塞主线程、且与深色主题视觉割裂。
 */

import type { ConfirmState } from '../hooks/useData'

/**
 * ConfirmDialogProps 是确认对话框属性。
 */
interface ConfirmDialogProps {
  /** state 是 useConfirm 返回的状态对象。 */
  state: ConfirmState
}

/**
 * ConfirmDialog 渲染确认对话框（state.open 为 false 时不渲染）。
 *
 * 参数说明：
 *   - state: [ConfirmState] useConfirm 的返回值
 */
export default function ConfirmDialog({ state }: ConfirmDialogProps) {
  if (!state.open) {
    return null
  }

  return (
    <div className="modal-overlay" onClick={state.close}>
      {/* 点弹窗本体不冒泡关闭。 */}
      <div
        className="modal"
        role="alertdialog"
        aria-modal="true"
        aria-label={state.title}
        onClick={(e) => e.stopPropagation()}
      >
        <div className="modal-title">{state.title}</div>
        <div className="modal-message">{state.message}</div>
        <div className="modal-actions">
          <button
            className="btn"
            onClick={state.close}
            disabled={state.submitting}
          >
            取消
          </button>
          <button
            className={`btn ${state.danger ? 'danger' : 'primary'}`}
            onClick={state.accept}
            disabled={state.submitting}
          >
            {state.submitting ? '执行中…' : '确认'}
          </button>
        </div>
      </div>
    </div>
  )
}
