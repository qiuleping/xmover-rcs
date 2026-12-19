// 写操作交互（本版全部「接口留桩」）：Q9 回传重投、Q11 任务控制、Q12 派发门禁重新评估。
//
// 统一原则：
//   1. 交互完整（必填原因、二次确认、scope 字段、原报文回显）；
//   2. 绝不发请求——提交后只展示「接口待接入」弹窗与契约草案；
//   3. 每次 stub 都显式写明「服务端未实现 / Q 编号」，避免被误当成已接通。

import { role, state } from './state.js';
import { can } from './roles.js';
import { openModal, closeModal, confirmDialog, stubWrite, notice, jsonBlock, esc, toast } from './ui.js';
import { maskObject } from './masking.js';

// opID 生成本地操作流水号（接口接入后作为 operationId 幂等键）。
function opID(prefix) {
  const rand = Math.random().toString(16).slice(2, 10);
  return `${prefix}-${Date.now().toString(36)}-${rand}`;
}

// scopeOf 返回 Q10 口径的 scope：站点级 + 动作级，角色带区域时透传 scopeId（本版仅预留）。
function scopeOf() {
  const r = role();
  const siteId = state.siteId;
  if (r.scopeType === 'site') return { scopeType: 'site', scopeId: siteId, siteLevel: true };
  return { scopeType: r.scopeType, scopeId: r.scopeId || siteId, siteLevel: true };
}

// openFormModal 打开带字段校验的表单弹窗；onSubmit 抛错则原地提示。
export function openFormModal({ title, intro = '', fields, submitLabel = '提交', onSubmit, wide = false }) {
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
    if (f.type === 'select') {
      return `<div class="field"><label for="f-${esc(f.id)}">${esc(f.label)}</label>
        <select class="select" id="f-${esc(f.id)}">${(f.options || []).map((o) =>
          `<option value="${esc(o.value)}" ${o.value === f.value ? 'selected' : ''}>${esc(o.label)}</option>`).join('')}</select>
        ${f.help ? `<div class="help">${f.help}</div>` : ''}</div>`;
    }
    return `<div class="field"><label for="f-${esc(f.id)}">${esc(f.label)}</label>
      <input class="input" id="f-${esc(f.id)}" value="${esc(f.value || '')}" placeholder="${esc(f.placeholder || '')}">
      ${f.help ? `<div class="help">${f.help}</div>` : ''}</div>`;
  };

  const wrap = openModal({
    title,
    wide,
    body: `${intro ? notice('', '操作说明', intro) : ''}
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
          await onSubmit(values, el);
        } catch (err) {
          errBox.textContent = err.message;
        }
      });
    },
  });
  return wrap;
}

// requirePerm 校验权限码，无权限时提示并返回 false（服务端尚未强制，仅前端收敛）。
export function requirePerm(perm, action) {
  if (can(role(), perm)) return true;
  toast('权限不足', `${action} 需要权限码 <span class="mono">${esc(perm)}</span>（前端演示，服务端未强制）`, 'danger');
  return false;
}

// ---------- Q9：回传待修复单条重投 ----------
// 幂等口径：复用原 ReqId / 原 ReqTime / 原报文，不生成新请求号。
export function openOutboxRetry(event) {
  if (!requirePerm('outbox.retry', '回传重投')) return;
  if (event.state === 'DELIVERED') {
    toast('无需重投', '该事件已 DELIVERED', 'warn');
    return;
  }
  const maskedPayload = maskObject(event.payload);
  openFormModal({
    title: `回传重投 · ${event.eventId}`,
    wide: true,
    intro: 'Q9 已定稿：允许运维/管理员对单条待修复事件人工重投；必填原因、二次确认、写审计，'
      + '并复用原 <span class="mono">ReqId</span> / <span class="mono">ReqTime</span> / 原报文（不生成新请求号，避免 WMS 侧重复受理）。',
    fields: [
      {
        id: 'reason',
        label: '重投原因（必填，写入审计）',
        type: 'textarea',
        rows: 3,
        placeholder: '例如：WMS 网关已恢复，核对对账差异后重投该条 unload 状态回传',
      },
      {
        id: 'confirm',
        label: '我已核对原始报文与 WMS 侧对账差异，确认复用原 ReqId 重投',
        type: 'checkbox',
        help: '重投不会修改报文内容，也不会跳过 WMS 侧幂等判定。',
      },
    ],
    submitLabel: '下一步：二次确认',
    onSubmit: async (values) => {
      if (values.reason.length < 4) throw new Error('请填写不少于 4 个字符的重投原因');
      if (!values.confirm) throw new Error('请先勾选「已核对原始报文」确认项');
      closeModal();
      const scope = scopeOf();
      const ok = await confirmDialog({
        title: '二次确认：重投该回传事件',
        message: `将复用原 ReqId 重投 ${event.eventId}（目的端 ${event.destinationId}），并写入审计。`,
        detail: `${jsonBlock({ eventId: event.eventId, ReqId: event.reqId, ReqTime: event.reqTime, reusePayload: true, reason: values.reason, ...scope },
          { method: 'POST', label: `POST /api/v1/sites/{siteId}/outbox/${event.eventId}/retry` })}
          ${jsonBlock(maskedPayload, { label: '原始报文（展示层已脱敏 Token/载具号）' })}`,
        confirmText: '确认重投',
        tone: 'danger',
      });
      if (!ok) return;
      stubWrite({
        title: '接口待接入 · 回传重投',
        contract: `POST /api/v1/sites/{siteId}/outbox/{eventId}/retry（Q9 契约）`,
        payload: {
          operationId: opID('retry'),
          eventId: event.eventId,
          reason: values.reason,
          reuse: { reqId: event.reqId, reqTime: event.reqTime, payload: event.payload },
          ...scope,
        },
        note: 'Q9 已定稿（单条重投、原因必填、二次确认、写审计、复用原 ReqId/ReqTime/报文），但 rcs-api 尚无该路由；'
          + '后端落地后此处直接提交，服务端按原 ReqId 幂等受理。',
        confirmed: true,
      });
    },
  });
}

// ---------- Q11：任务控制（管理路由契约已定，后端未实现） ----------
export function openTaskControl(task, action) {
  if (!requirePerm('task.control', '任务控制')) return;
  const labels = {
    PAUSE: '暂停任务', RESUME: '恢复任务', CANCEL: '取消任务',
    CHANGE_PRIORITY: '调整优先级', ARCHIVE: '归档任务',
  };
  openFormModal({
    title: `${labels[action] || '任务控制'} · ${task.taskId}`,
    intro: 'Q11 已定稿：控制台使用独立管理路由 <span class="mono">POST /tasks/{taskId}/control</span>，'
      + '不复用 V2.13 五条 WMS 入口（其 PrincipalId=ClientId、条件固定为 WAIT_ONLY/ARCHIVE，审计主体属于 WMS）。',
    fields: [
      { id: 'reason', label: '操作原因（必填，写入审计）', type: 'textarea', rows: 3, placeholder: '例如：现场需要优先处理异常任务' },
      ...(action === 'CHANGE_PRIORITY'
        ? [{ id: 'priority', label: '目标优先级', type: 'select', value: 'TASK_PRIORITY_HIGH', options: [
          { value: 'TASK_PRIORITY_HIGH', label: 'HIGH' },
          { value: 'TASK_PRIORITY_NORMAL', label: 'NORMAL' },
          { value: 'TASK_PRIORITY_LOW', label: 'LOW' },
        ] }]
        : []),
    ],
    submitLabel: '下一步：二次确认',
    onSubmit: async (values) => {
      if (values.reason.length < 4) throw new Error('请填写不少于 4 个字符的操作原因');
      closeModal();
      const scope = scopeOf();
      const ok = await confirmDialog({
        title: '二次确认：任务控制',
        message: `${labels[action] || action} · ${task.taskId}（当前版本 v${task.taskVersion}，状态 ${task.state}）`,
        detail: jsonBlock({
          action, expectedTaskVersion: task.taskVersion, reason: values.reason,
          ...(values.priority ? { newPriorityClass: values.priority } : {}), ...scope,
        }, { method: 'POST', label: `POST /api/v1/sites/{siteId}/tasks/${task.taskId}/control` }),
        confirmText: '确认提交',
      });
      if (!ok) return;
      stubWrite({
        title: '接口待接入 · 任务控制',
        contract: `POST /api/v1/sites/{siteId}/tasks/${task.taskId}/control（Q11 契约）`,
        payload: {
          operationId: opID('ctrl'),
          action, expectedTaskVersion: task.taskVersion,
          reason: values.reason,
          ...(values.priority ? { newPriorityClass: values.priority } : {}),
          ...scope,
        },
        note: 'Q11 已定稿：本期先出契约，后端尚未实现；接入后返回 OperationView 供本页回读，'
          + '并落审计（principalId 为人员主体，非 WMS ClientId）。',
        confirmed: true,
      });
    },
  });
}

// ---------- Q12：派发门禁「申请重新评估」 ----------
export function openDispatchReeval({ gateState = 'CLOSED' } = {}) {
  if (!requirePerm('task.control', '申请重新评估')) return;
  openFormModal({
    title: '派发门禁 · 申请重新评估',
    intro: 'Q12 已定稿：门禁不提供直接放行开关；调度员/管理员只能提交「申请重新评估」，'
      + '由 rcs-core 复核证据（隔离证据、对账进度、降级授权有效期）后决定是否放行，前端不可绕过证据校验。',
    fields: [
      {
        id: 'evidence',
        label: '证据引用（必填）',
        placeholder: '例如：INCIDENT-20261219-02 / 隔离方式与确认人记录 ID',
        help: '核心按该引用回查证据，缺失或过期将拒绝放行。',
      },
      { id: 'reason', label: '申请原因（必填，写入审计）', type: 'textarea', rows: 3, placeholder: '例如：现场已确认车辆停稳、通道清空，申请恢复派发' },
      { id: 'confirm', label: '我确认已阅读门禁当前状态与证据要求', type: 'checkbox' },
    ],
    submitLabel: '提交申请',
    onSubmit: async (values) => {
      if (values.evidence.length < 3) throw new Error('请填写证据引用');
      if (values.reason.length < 4) throw new Error('请填写不少于 4 个字符的申请原因');
      if (!values.confirm) throw new Error('请勾选确认项');
      closeModal();
      const scope = scopeOf();
      stubWrite({
        title: '接口待接入 · 派发门禁重新评估',
        contract: 'POST /api/v1/sites/{siteId}/production-gates/dispatch/reevaluate（Q12 生产控制面）',
        payload: {
          operationId: opID('reeval'),
          gate: 'dispatch',
          currentGateState: gateState,
          evidenceRef: values.evidence,
          reason: values.reason,
          ...scope,
        },
        note: 'Q12 已定稿（rcs-api 代理核心与 PG 状态、核心复核后放行），但生产控制面读写接口尚未落地；'
          + '当前不展示门禁开关状态，避免把模拟值当成真实门禁。',
        confirmed: true,
      });
    },
  });
}
