// 控制台处置交互（Q9 回传重投、Q12 派发门禁复核）：严格按 22 契约的请求/响应字段，
// 接口未上线前用契约桩数据 + 「接口待接入」标注，不自造字段、不发请求。
//
// 契约要点：
//   - Q9 先预览（POST .../callback-events/{eventId}/resend-preview）拿 confirmationToken，
//     再提交（POST .../resend）；请求体只允许 operationId/destinationId/reason/
//     confirmationToken/expectedDeliveryAttempt，禁止 payload、reqId、reqTime、批量字段；
//   - Q12 只申请重新评估（POST .../dispatch-reevaluations），请求体 operationId、
//     target{type,taskId}、expectedTaskVersion、reason、evidenceRefs[]；不能强制派发。
//   - 审计主体由令牌派生（console:<hash>），请求体不出现 principalId/operator/scope。

import { role } from './state.js';
import { can } from './roles.js';
import {
  openModal, closeModal, confirmDialog, stubWrite, notice, jsonBlock, esc, toast, table, badge,
} from './ui.js';
import { CALLBACK_EVENT_DETAILS } from './fixtures.js';

// opID 生成本地幂等键（operationId 规则：1..128，[A-Za-z0-9._:-]）。
function opID(prefix) {
  const rand = Math.random().toString(16).slice(2, 10);
  return `${prefix}-${Date.now().toString(36)}-${rand}`;
}

// requirePerm 校验动作码，无权限时提示（服务端将返回 403 ACTION_ACCESS_DENIED）。
export function requirePerm(perm, action) {
  if (can(role(), perm)) return true;
  toast('权限不足', `${action} 需要动作码 <span class="mono">${esc(perm)}</span>；服务端将返回 403 ACTION_ACCESS_DENIED`, 'danger');
  return false;
}

// openFormModal 通用表单弹窗：字段配置见调用方；onSubmit 抛错则原地提示。
function openFormModal({ title, intro = '', fields, submitLabel = '提交', onSubmit, wide = true }) {
  const renderField = (f) => {
    if (f.type === 'textarea') {
      return `<div class="field"><label for="f-${esc(f.id)}">${esc(f.label)}</label>
        <textarea class="textarea" id="f-${esc(f.id)}" rows="${f.rows || 4}" placeholder="${esc(f.placeholder || '')}">${esc(f.value || '')}</textarea>
        ${f.help ? `<div class="help">${f.help}</div>` : ''}</div>`;
    }
    if (f.type === 'checkbox') {
      return `<label class="checkline"><input type="checkbox" id="f-${esc(f.id)}">
        <span>${f.label}${f.help ? `<div class="help">${f.help}</div>` : ''}</span></label>`;
    }
    return `<div class="field"><label for="f-${esc(f.id)}">${esc(f.label)}</label>
      <input class="input" id="f-${esc(f.id)}" value="${esc(f.value || '')}" placeholder="${esc(f.placeholder || '')}" ${f.readonly ? 'readonly' : ''}>
      ${f.help ? `<div class="help">${f.help}</div>` : ''}</div>`;
  };

  return openModal({
    title,
    wide,
    body: `${intro ? notice('', '契约口径', intro) : ''}
      <div class="mt14">${fields.map(renderField).join('')}</div>
      <div class="form-error" data-form-error></div>`,
    footer: `<button class="btn ghost" data-close>取消</button><button class="btn primary" data-submit>${esc(submitLabel)}</button>`,
    onMount: (el) => {
      const errBox = el.querySelector('[data-form-error]');
      el.querySelector('[data-submit]').addEventListener('click', async () => {
        const values = {};
        fields.forEach((f) => {
          const node = el.querySelector(`#f-${f.id}`);
          values[f.id] = f.type === 'checkbox' ? node.checked : node.value.trim();
        });
        errBox.textContent = '';
        try {
          await onSubmit(values);
        } catch (err) {
          errBox.textContent = err.message;
        }
      });
    },
  });
}

// previewOf 由契约桩事件构造 resend-preview 响应（字段与 §4.3 完全一致）。
function previewOf(event) {
  const resendable = event.status !== 'DELIVERED';
  return {
    eventId: event.eventId,
    destinationId: event.destinationId,
    taskId: event.taskId,
    externalTaskId: event.externalTaskId,
    eventType: event.eventType,
    reqId: event.reqId,
    reqTime: event.reqTime,
    payloadDigest: event.payloadDigest,
    currentStatus: event.status,
    deliveryAttempt: event.deliveryAttempt,
    manualResendCount: event.manualResendCount,
    lastHttpStatus: event.lastHttpStatus,
    lastErrorCode: event.lastErrorCode,
    resendable,
    blockReason: resendable ? '' : 'CALLBACK_ALREADY_DELIVERED: WMS 已确认，不重复入账',
    blockingEventId: '',
    // 令牌由服务端签发的契约桩占位，界面不展示可复制的伪造令牌。
    confirmationToken: resendable ? '（预览返回的服务端签名令牌）' : '',
    confirmationExpiresAt: resendable ? new Date(Date.now() + 5 * 60 * 1000).toISOString() : null,
  };
}

// ---------- Q9：回传单条重投（预览 → 原因 → 二次确认 → 提交） ----------
export function openCallbackResend(event) {
  if (!requirePerm('callback.resend', '回传重投')) return;
  const preview = previewOf(event);

  if (!preview.resendable) {
    openModal({
      title: `不可重投 · ${event.eventId}`,
      body: `${notice('warn', '预览判定不可重投', `${esc(preview.blockReason)}（契约桩响应 resendable=false）`)}
        ${jsonBlock(preview, { method: 'POST', label: `POST /api/v1/sites/{siteId}/callback-events/${preview.eventId}/resend-preview` })}`,
      footer: '<button class="btn primary" data-close>知道了</button>',
    });
    return;
  }

  openFormModal({
    title: `回传重投预览 · ${event.eventId}`,
    intro: 'Q9：先预览取得 confirmationToken（5 min、一次性），再提交重投；服务端始终读取 Outbox 原报文，'
      + 'ReqId / ReqTime / ClientId 与首次投递完全一致，界面<strong>不提供报文编辑</strong>。',
    fields: [
      {
        id: 'reason',
        label: '重投原因（必填，4..512 字符，写入审计）',
        type: 'textarea',
        rows: 3,
        help: '禁止写入令牌、密码或完整报文；审计 detail.reason 记录原文。',
      },
      { id: 'confirm', label: '我已核对预览摘要与 WMS 对账差异，确认使用服务端签发的确认令牌提交', type: 'checkbox' },
    ],
    submitLabel: '下一步：二次确认',
    onSubmit: async (values) => {
      if (values.reason.length < 4) throw new Error('请填写不少于 4 个字符的重投原因');
      if (values.reason.length > 512) throw new Error('原因不得超过 512 字符');
      if (!values.confirm) throw new Error('请先勾选确认项');
      closeModal();

      // 预览响应用表格呈现，避免把完整报文暴露在确认框里。
      const previewTable = table({
        compact: true,
        columns: [
          { label: '项', render: (r) => r[0] },
          { label: '值', render: (r) => r[1] },
        ],
        rows: [
          ['eventId', `<span class="mono">${esc(preview.eventId)}</span>`],
          ['destinationId', `<span class="mono">${esc(preview.destinationId)}</span>`],
          ['taskId / externalTaskId', `<span class="mono">${esc(preview.taskId)}</span> / ${esc(preview.externalTaskId)}`],
          ['eventType', `<span class="mono">${esc(preview.eventType)}</span>`],
          ['reqId / reqTime', `<span class="mono">${esc(preview.reqId)}</span> · ${esc(preview.reqTime)}`],
          ['payloadDigest', `<span class="mono">${esc(preview.payloadDigest)}</span>`],
          ['currentStatus', badge(preview.currentStatus, preview.currentStatus === 'NEEDS_REVIEW' ? 'danger' : 'info')],
          ['deliveryAttempt / manualResendCount', `${esc(preview.deliveryAttempt)} / ${esc(preview.manualResendCount)}`],
          ['lastHttpStatus / lastErrorCode', `${esc(preview.lastHttpStatus)} / ${esc(preview.lastErrorCode || '—')}`],
          ['confirmationExpiresAt', `<span class="mono tiny">${esc(preview.confirmationExpiresAt)}</span>`],
        ],
      });

      const ok = await confirmDialog({
        title: '二次确认：重投该回传事件',
        message: '提交后事件回到 PENDING，由回传工作者按原顺序投递；deliveryAttempt 不归零。',
        detail: `${previewTable}
          <div class="mt10">${jsonBlock({
            operationId: '（提交时生成）', destinationId: event.destinationId, reason: values.reason,
            confirmationToken: '（预览返回的 confirmationToken）', expectedDeliveryAttempt: event.deliveryAttempt,
          }, { method: 'POST', label: `POST /api/v1/sites/{siteId}/callback-events/${event.eventId}/resend` })}</div>`,
        confirmText: '确认重投',
        tone: 'danger',
      });
      if (!ok) return;

      stubWrite({
        title: '接口待接入 · 回传重投',
        contract: `POST /api/v1/sites/{siteId}/callback-events/${event.eventId}/resend`,
        payload: {
          operationId: opID('console'),
          destinationId: event.destinationId,
          reason: values.reason,
          confirmationToken: '（预览返回的 confirmationToken，前端不伪造）',
          expectedDeliveryAttempt: event.deliveryAttempt,
        },
        note: 'Q9 契约已定（22 §4.2/§4.4）：预览 → 确认令牌 → 提交返回 202 + resendId；接口未上线前不发送请求，'
          + '上线后按 eventId 轮询 GET .../callback-events/{eventId} 直到 DELIVERED 或再次 NEEDS_REVIEW。',
        confirmed: true,
      });
    },
  });
}

// ---------- Q11：证据导出（POST .../evidence-exports，异步 202） ----------
export function openEvidenceExport({ kind, filters, taskId }) {
  if (!requirePerm('evidence.export', '证据导出')) return;
  openFormModal({
    title: '创建证据导出',
    intro: 'Q11 §5.5：导出为异步任务，创建返回 202 + exportId（QUEUED），每 2 s 轮询状态，READY 后才可下载；'
      + '导出与在线查询使用同一脱敏规则，并单独写创建/完成/下载审计。',
    fields: [
      { id: 'format', label: '格式（format）', value: 'JSONL', readonly: true, help: '本期支持 JSONL / CSV；骨架固定 JSONL。' },
      { id: 'reason', label: '导出原因（必填，写入审计）', type: 'textarea', rows: 3 },
      { id: 'confirm', label: '我确认导出数据已按脱敏规则处理，且不会用于还原完整载具号', type: 'checkbox' },
    ],
    submitLabel: '创建导出',
    onSubmit: async (values) => {
      if (values.reason.length < 4) throw new Error('请填写不少于 4 个字符的导出原因');
      if (!values.confirm) throw new Error('请勾选确认项');
      closeModal();
      stubWrite({
        title: '接口待接入 · 证据导出',
        contract: 'POST /api/v1/sites/{siteId}/evidence-exports',
        payload: {
          operationId: opID('export'),
          kind,
          format: 'JSONL',
          filters: { ...filters, ...(taskId ? { taskId } : {}) },
          reason: values.reason,
        },
        note: '契约 §5.5 已定义创建/状态/下载三段与导出状态机（QUEUED→RUNNING→READY/FAILED→EXPIRED）；'
          + '后端未上线前不创建导出、不生成文件，也不发起下载。',
        confirmed: true,
      });
    },
  });
}

// ---------- Q12：派发门禁人工申请复核 ----------
export function openDispatchReevaluation(task) {
  if (!requirePerm('dispatch.reevaluate', '申请重新评估')) return;
  openFormModal({
    title: `申请重新评估派发门禁 · ${task.taskId}`,
    intro: 'Q12 §6.2/§6.7：只能申请重新评估，不能强制派发、不能改写证据；'
      + '复核由核心只读执行 6 项检查，<strong>evidenceRefs 仅作审计引用，不因引用存在而放行</strong>。',
    fields: [
      { id: 'taskVersion', label: 'expectedTaskVersion（当前任务版本，十进制字符串）', value: String(task.taskVersion), readonly: true },
      { id: 'reason', label: '申请原因（必填）', type: 'textarea', rows: 3, help: '例如：现场确认 3 号路口无车，工单 INC-20261219-02' },
      { id: 'refs', label: 'evidenceRefs（可选，逗号分隔的审计引用）', placeholder: 'photo://inc-20261219-02/1, workorder://INC-20261219-02' },
      { id: 'confirm', label: '我已阅读 6 项门禁检查与「不可绕过证据校验」约束', type: 'checkbox' },
    ],
    submitLabel: '下一步：二次确认',
    onSubmit: async (values) => {
      if (values.reason.length < 4) throw new Error('请填写不少于 4 个字符的申请原因');
      if (!values.confirm) throw new Error('请勾选确认项');
      const refs = values.refs ? values.refs.split(',').map((x) => x.trim()).filter(Boolean) : [];
      closeModal();
      const ok = await confirmDialog({
        title: '二次确认：申请重新评估',
        message: '受理后返回 202 PENDING，核心异步复核；PENDING/RUNNING 期间不可重复申请。',
        detail: jsonBlock({
          operationId: '（提交时生成）',
          target: { type: 'TASK', taskId: task.taskId },
          expectedTaskVersion: String(task.taskVersion),
          reason: values.reason,
          evidenceRefs: refs,
        }, { method: 'POST', label: 'POST /api/v1/sites/{siteId}/dispatch-reevaluations' }),
        confirmText: '提交申请',
      });
      if (!ok) return;
      stubWrite({
        title: '接口待接入 · 派发门禁复核',
        contract: 'POST /api/v1/sites/{siteId}/dispatch-reevaluations',
        payload: {
          operationId: opID('reeval'),
          target: { type: 'TASK', taskId: task.taskId },
          expectedTaskVersion: String(task.taskVersion),
          reason: values.reason,
          evidenceRefs: refs,
        },
        note: 'Q12 契约已定（22 §6）：受理返回 202 + reevaluationId(PENDING)，随后按 1 s/2 s 轮询 '
          + 'GET .../dispatch-reevaluations/{reevaluationId} 读取 SATISFIED/STILL_BLOCKED/REJECTED 与 checks；'
          + 'SATISFIED 只表示门禁通过，不代表已派发。',
        confirmed: true,
      });
    },
  });
}

// 供页面展示 Q9 预览摘要（事件详情抽屉复用同一契约桩构造）。
export function callbackPreviewOf(event) {
  return previewOf(event);
}

// 事件详情（§5.2 CallbackEventDetail）取契约桩；缺样本时返回空。
export function callbackDetailOf(eventId) {
  return CALLBACK_EVENT_DETAILS[eventId] || null;
}

// 供页面展示未实现提示（任务控制等不在本契约范围的写入口）。
export function notInContract(action) {
  toast('接口待接入', `${esc(action)} 不在 22 契约范围，控制台管理路由待后端排期，本版不发送请求`, 'warn');
}
