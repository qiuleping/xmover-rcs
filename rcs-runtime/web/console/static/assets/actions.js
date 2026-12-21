// 控制台处置交互（Q9 回传重投、Q11 证据导出、Q12 派发门禁复核）。
//
// V1.1 运营只读版：界面已把全部处置入口置灰，本文件的每个入口再做一次兜底拦截，
// 保证即使按钮被误启用、或外部直接调用，也不会发出任何写请求、不写审计。
// 后续批次开放处置时，只需去掉 blockedWrite 的只读判定，提交代码保持现状。

import { role } from './state.js';
import { can } from './roles.js';
import { CONSOLE_READ_ONLY, SAMPLE_WRITE_BLOCKED, isSampleTaskId } from './fixtures.js';
import { consoleApi, downloadExport } from './api.js';
import {
  openModal, closeModal, confirmDialog, notice, jsonBlock, esc, toast, table, badge, kv,
  errorState, loadingState,
} from './ui.js';

// opID 生成幂等键（1..128，[A-Za-z0-9._:-]）。
function opID(prefix) {
  const rand = Math.random().toString(16).slice(2, 10);
  return `${prefix}-${Date.now().toString(36)}-${rand}`;
}

// requirePerm 校验动作码；真正的判定在服务端 console_grants。
export function requirePerm(perm, action) {
  if (can(role(), perm)) return true;
  toast('权限不足', `${action} 需要动作码 <span class="mono">${esc(perm)}</span>；服务端将返回 403 ACTION_ACCESS_DENIED`, 'danger');
  return false;
}

// blockedWrite 是 V1.1 只读版的写入口兜底（UI 已置灰，这里防误绑定/外部直调）。
// 样本 taskId 单独给出「样本数据不可提交」，避免被当成真实任务处置。
function blockedWrite(action, taskId = '') {
  const sample = isSampleTaskId(taskId);
  if (!sample && !CONSOLE_READ_ONLY) return false;
  const title = sample ? SAMPLE_WRITE_BLOCKED : 'V1.1 只读版不提供处置';
  const body = sample
    ? notice('warn', SAMPLE_WRITE_BLOCKED,
      `${esc(action)}未提交：该 taskId 来自原型样本，不是真实接口数据；V1.1 只读版不发出任何请求，也不写审计。`)
    : notice('warn', `${esc(action)}未提交`,
      'V1.1 运营只读版只做读取，控制台不发送写请求；处置能力待后续批次接入。');
  openModal({ title, body, footer: '<button class="btn primary" data-close>知道了</button>' });
  return true;
}

// openFormModal 通用表单弹窗；onSubmit 抛错则原地提示，返回弹窗元素。
function openFormModal({ title, intro = '', summary = '', fields, submitLabel = '提交', onSubmit, wide = true }) {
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
    body: `${intro ? notice('', '接口口径', intro) : ''}
      ${summary ? `<div class="mt14">${summary}</div>` : ''}
      <div class="mt14">${fields.map(renderField).join('')}</div>
      <div class="form-error" data-form-error></div>`,
    footer: `<button class="btn ghost" data-close>取消</button><button class="btn primary" data-submit>${esc(submitLabel)}</button>`,
    onMount: (el) => {
      const errBox = el.querySelector('[data-form-error]');
      const submit = el.querySelector('[data-submit]');
      submit.addEventListener('click', async () => {
        const values = {};
        fields.forEach((f) => {
          const node = el.querySelector(`#f-${f.id}`);
          values[f.id] = f.type === 'checkbox' ? node.checked : node.value.trim();
        });
        errBox.textContent = '';
        submit.disabled = true;
        try {
          await onSubmit(values, el);
        } catch (err) {
          errBox.textContent = `${err.message}${err.requestId ? `（requestId: ${err.requestId}）` : ''}`;
        } finally {
          submit.disabled = false;
        }
      });
    },
  });
}

// showFailure 在弹窗内展示服务端错误（含 requestId），避免 alert 丢上下文。
export function showFailure(title, err) {
  openModal({
    title,
    body: errorState(err),
    footer: '<button class="btn primary" data-close>关闭</button>',
  });
}

// pollView 轮询单对象直到终态；每次回调渲染容器。
function pollView({ container, fetchOne, isTerminal, render, interval = 2000, max = 15 }) {
  let tries = 0;
  const tick = async () => {
    tries += 1;
    try {
      const view = await fetchOne();
      container.innerHTML = render(view, tries);
      if (isTerminal(view) || tries >= max) return;
    } catch (err) {
      container.innerHTML = errorState(err, '轮询失败');
      return;
    }
    setTimeout(tick, interval);
  };
  tick();
}

// ---------- Q9：回传单条重投 ----------
export function openCallbackResend(event, onChanged = null) {
  if (blockedWrite('回传重投', event && event.taskId)) return;
  if (!requirePerm('callback.resend', '回传重投')) return;
  openModal({
    title: `回传重投预览 · ${event.eventId}`,
    wide: true,
    body: loadingState('正在调用 resend-preview…'),
    footer: '<button class="btn ghost" data-close>取消</button>',
  });
  (async () => {
    // 409 表示预览期间顺序/租约变化：自动重拉一次预览，仍失败才展示错误。
    let preview = null;
    let lastErr = null;
    for (let attempt = 0; attempt < 2 && !preview; attempt += 1) {
      try {
        preview = await consoleApi.previewResend(event.eventId, { destinationId: event.destinationId });
      } catch (err) {
        lastErr = err;
        if (err.status !== 409) break;
      }
    }
    if (!preview) {
      const body = document.querySelector('.modal-body');
      if (body) body.innerHTML = errorState(lastErr, '预览失败（resend-preview）');
      return;
    }
    if (lastErr) toast('预览已刷新', '顺序或租约已变化，已自动重新拉取一次预览', 'warn');
    closeModal();
    if (!preview.resendable) {
      openModal({
        title: `不可重投 · ${event.eventId}`,
        body: `${notice('warn', '服务端判定不可重投', `${esc(preview.blockReason || '未给出原因')}${preview.blockingEventId ? `（阻塞事件 ${esc(preview.blockingEventId)}）` : ''}`)}
          ${jsonBlock(preview, { label: 'resend-preview 响应' })}`,
        footer: '<button class="btn primary" data-close>知道了</button>',
      });
      return;
    }
    openResendForm(preview, onChanged);
  })();
}

// previewSummary 预览摘要：进入表单即展示，不必等填完原因。
function previewSummary(preview) {
  return `<div class="card"><div class="card-body">
    ${kv([
      ['eventId / destinationId', `<span class="mono">${esc(preview.eventId)}</span> / ${esc(preview.destinationId)}`],
      ['taskId / externalTaskId', `<span class="mono">${esc(preview.taskId)}</span> / ${esc(preview.externalTaskId)}`],
      ['eventType / status', `${esc(preview.eventType)} · ${badge(preview.status, preview.status === 'NEEDS_REVIEW' ? 'danger' : 'info')}`],
      ['reqId / reqTime', `<span class="mono">${esc(preview.reqId)}</span> · <span class="mono">${esc(preview.reqTime)}</span>`],
      ['payloadDigest', `<span class="mono">${esc(preview.payloadDigest)}</span>`],
      ['deliveryAttempt / manualResendCount', `${esc(preview.deliveryAttempt)} / ${esc(preview.manualResendCount)}`],
      ['lastHttpStatus / lastErrorCode', `${esc(preview.lastHttpStatus ?? '—')} / ${esc(preview.lastErrorCode || '—')}`],
      ['confirmationExpiresAt', `<span class="mono tiny">${esc(preview.confirmationExpiresAt || '—')}</span>`],
    ])}
  </div></div>`;
}

// openResendForm 用预览结果构造确认表单与提交；409 时自动重新预览并提示重试。
function openResendForm(preview, onChanged, staleNotice = '', initialReason = '') {
  openFormModal({
    title: `确认重投 · ${preview.eventId}`,
    intro: '服务端复用 Outbox 原报文快照与 ReqId/ReqTime；请求体禁止 payload/reqId/reqTime/批量字段（否则 400 PAYLOAD_OVERRIDE_FORBIDDEN）。',
    summary: `${staleNotice ? notice('warn', '预览已自动刷新', staleNotice) + '<div class="mt10"></div>' : ''}${previewSummary(preview)}`,
    fields: [
      {
        id: 'reason',
        label: '重投原因（必填，4..512 字符，写入审计）',
        type: 'textarea',
        rows: 3,
        value: initialReason,
        help: '禁止写入令牌、密码或完整报文。',
      },
      { id: 'confirm', label: '我已核对预览摘要与 WMS 对账差异，确认提交', type: 'checkbox' },
    ],
    submitLabel: '提交重投',
    onSubmit: async (values) => {
      if (values.reason.length < 4) throw new Error('请填写不少于 4 个字符的重投原因');
      if (values.reason.length > 512) throw new Error('原因不得超过 512 字符');
      if (!values.confirm) throw new Error('请先勾选确认项');
      closeModal();
      const ok = await confirmDialog({
        title: '二次确认：重投该回传事件',
        message: '提交后事件回到 PENDING，按原顺序投递；deliveryAttempt 不归零。',
        detail: previewSummary(preview),
        confirmText: '确认重投',
        tone: 'danger',
      });
      if (!ok) return;
      const operationId = opID('resend');
      const body = {
        operationId,
        destinationId: preview.destinationId,
        reason: values.reason,
        confirmationToken: preview.confirmationToken,
        expectedDeliveryAttempt: preview.deliveryAttempt,
      };
      let reply;
      try {
        reply = await consoleApi.resend(preview.eventId, body);
      } catch (err) {
        // 409（顺序冲突/租约变化）：静默重新预览一次，带新令牌让用户重试，不把原错误直抛。
        if (err.status === 409) {
          try {
            const fresh = await consoleApi.previewResend(preview.eventId, { destinationId: preview.destinationId });
            if (!fresh.resendable) {
              showFailure('当前不可重投', { ...err, message: fresh.blockReason || '预览判定不可重投' });
              return;
            }
            openResendForm(fresh, onChanged,
              `顺序或租约已变化（${esc(err.reason || err.code || 'CONFLICT')}），已重新拉取预览；请核对摘要后再次提交。`,
              values.reason);
            toast('预览已刷新', '请确认新的尝试号与摘要后重新提交', 'warn');
            return;
          } catch (previewErr) {
            showFailure('重新预览失败', previewErr);
            return;
          }
        }
        showFailure('重投失败', err);
        return;
      }
      openModal({
        title: '重投已受理 · 等待投递结果',
        wide: true,
        body: `${kv([
          ['resendId', `<span class="mono">${esc(reply.resendId)}</span>`],
          ['disposition', badge(reply.disposition || '—', reply.disposition === 'replayed' ? 'warn' : 'ok')],
          ['operationId', `<span class="mono">${esc(reply.operationId)}</span>`],
          ['status / deliveryAttempt', `${badge(reply.status, 'info')} · #${esc(reply.deliveryAttempt)}`],
          ['manualResendCount', esc(reply.manualResendCount)],
          ['nextAttemptAt', `<span class="mono">${esc(reply.nextAttemptAt || '—')}</span>`],
          ['requestId', `<span class="mono">${esc(reply.requestId || '—')}</span>`],
        ])}
        <div class="mt14" data-poll>${loadingState('正在轮询回传事件状态…')}</div>
        <div class="mt10 tiny muted-2">每 2 s 轮询 GET /callback-events/{eventId}，最多 15 次；DELIVERED 或 NEEDS_REVIEW 即停止。</div>`,
        footer: '<button class="btn primary" data-close>关闭</button>',
      });
      const pollBox = document.querySelector('[data-poll]');
      if (pollBox) {
        pollView({
          container: pollBox,
          fetchOne: () => consoleApi.callbackEvent(preview.eventId),
          isTerminal: (v) => ['DELIVERED', 'NEEDS_REVIEW'].includes((v.event || {}).status),
          render: (v, tries) => {
            const ev = v.event || {};
            if (onChanged) onChanged();
            return `<div class="row" style="gap:10px;flex-wrap:wrap">
                ${badge(ev.status || '—', ev.status === 'DELIVERED' ? 'ok' : ev.status === 'NEEDS_REVIEW' ? 'danger' : 'info')}
                <span class="small">投递尝试 #${esc(ev.deliveryAttempt)} · 人工重投 ${esc(ev.manualResendCount)}</span>
                <span class="tiny muted-2">第 ${tries} 次轮询 · reqId ${esc(ev.reqId || '')}</span>
              </div>
              ${ev.lastErrorCode ? `<div class="mt6 tiny" style="color:var(--danger)">${esc(ev.lastErrorCode)} · HTTP ${esc(ev.lastHttpStatus ?? '—')}</div>` : ''}`;
          },
        });
      }
    },
  });
}

// ---------- Q11：证据导出 ----------
export function openEvidenceExport({ kind, filters, taskId }) {
  if (blockedWrite('证据导出', taskId)) return;
  if (!requirePerm('evidence.export', '证据导出')) return;
  openFormModal({
    title: '创建证据导出',
    intro: '服务端异步生成（202 QUEUED），每 2 s 轮询；READY 后可下载，创建/完成/下载均单独写审计。',
    fields: [
      { id: 'format', label: '格式（format）', value: 'JSONL', readonly: true, help: '本期固定 JSONL/CSV，控制台用 JSONL。' },
      { id: 'reason', label: '导出原因（必填，4..512，写入审计）', type: 'textarea', rows: 3 },
      { id: 'confirm', label: '我确认导出数据按脱敏规则处理，不会用于还原完整载具号', type: 'checkbox' },
    ],
    submitLabel: '创建导出',
    onSubmit: async (values) => {
      if (values.reason.length < 4) throw new Error('请填写不少于 4 个字符的导出原因');
      if (!values.confirm) throw new Error('请勾选确认项');
      closeModal();
      let view;
      try {
        view = await consoleApi.createExport({
          operationId: opID('export'),
          kind,
          format: 'JSONL',
          filters: { ...filters, ...(taskId ? { taskId } : {}) },
          reason: values.reason,
        });
      } catch (err) {
        showFailure('创建导出失败', err);
        return;
      }
      openModal({
        title: '证据导出任务',
        wide: true,
        body: `<div data-export-view></div>`,
        footer: '<button class="btn primary" data-close>关闭</button>',
      });
      const box = document.querySelector('[data-export-view]');
      if (!box) return;
      // latest 保存最近一次轮询结果：下载时以最新 sha256 为准（创建响应通常还没有 sha256）。
      let latest = view;
      const render = (v, tries) => {
        latest = v;
        const done = ['READY', 'FAILED', 'EXPIRED'].includes(v.state);
        return `${kv([
          ['exportId', `<span class="mono">${esc(v.exportId)}</span>`],
          ['state', badge(v.state, v.state === 'READY' ? 'ok' : v.state === 'FAILED' ? 'danger' : 'info')],
          ['disposition', esc(v.disposition || '—')],
          ['kind / format', `${esc(v.kind)} / ${esc(v.format)}`],
          ['rowCount / sizeBytes', `${esc(v.rowCount)} / ${esc(v.sizeBytes)}`],
          ['sha256', `<span class="mono tiny">${esc(v.sha256 || '—')}</span>`],
          ['createdAt / completedAt', `${esc(v.createdAt || '—')} / ${esc(v.completedAt || '—')}`],
          ['expiresAt', `<span class="mono tiny">${esc(v.expiresAt || '—')}</span>`],
          ['requestId', `<span class="mono tiny">${esc(v.requestId || '—')}</span>`],
        ])}
        ${v.failureReason ? notice('danger', '导出失败', esc(v.failureReason)) : ''}
        ${v.state === 'READY' ? `<div class="mt10"><button class="btn primary" data-download>下载并校验 sha256</button></div>
          <div class="mt10" data-download-result></div>` : ''}
        <div class="mt10 tiny muted-2">第 ${tries} 次轮询${done ? ' · 已到终态' : ' · 每 2 s 刷新'}</div>`;
      };
      box.innerHTML = render(view, 0);
      if (!['READY', 'FAILED', 'EXPIRED'].includes(view.state)) {
        pollView({
          container: box,
          fetchOne: () => consoleApi.exportView(view.exportId),
          isTerminal: (v) => ['READY', 'FAILED', 'EXPIRED'].includes(v.state),
          render,
        });
      }
      // 下载后比对服务端 sha256 与浏览器本地计算值，结果留在弹窗内（不只 toast）。
      box.addEventListener('click', async (e) => {
        const btn = e.target.closest('[data-download]');
        if (!btn || btn.disabled) return;
        const result = box.querySelector('[data-download-result]');
        const expected = String(latest.sha256 || '').replace(/^sha256:/i, '').toLowerCase();
        btn.disabled = true;
        try {
          const { sizeBytes, sha256 } = await downloadExport(
            latest.exportId, `${String(latest.kind || 'evidence').toLowerCase()}-${latest.exportId}.jsonl`,
          );
          const computed = String(sha256 || '').toLowerCase();
          let tone = 'ok';
          let title = 'sha256 校验通过';
          let text = `服务端 ${expected} · 本地 ${computed} · ${sizeBytes} 字节`;
          if (!expected) {
            tone = 'warn';
            title = '服务端未返回 sha256，无法比对';
            text = `仅展示浏览器本地计算结果 ${computed || '（WebCrypto 不可用）'} · ${sizeBytes} 字节；请服务端补齐导出视图的 sha256 字段。`;
          } else if (!computed) {
            tone = 'warn';
            title = '浏览器不支持 WebCrypto，无法本地校验';
            text = `服务端 sha256 ${expected} · ${sizeBytes} 字节；请下载后自行核对。`;
          } else if (computed !== expected) {
            tone = 'danger';
            title = 'sha256 不一致，请勿使用该文件';
            text = `服务端 ${expected} · 本地 ${computed} · ${sizeBytes} 字节；疑似传输损坏，请重新导出。`;
          }
          if (result) result.innerHTML = notice(tone, title, esc(text));
          toast(title, esc(text), tone);
        } catch (err) {
          if (result) result.innerHTML = errorState(err, '下载失败');
          showFailure('下载失败', err);
        } finally {
          btn.disabled = false;
        }
      });
    },
  });
}

// ---------- Q12：派发门禁复核 ----------
// GATE_BLOCKING_STATES 是允许申请重新评估的门禁阻塞状态（契约 §6.2）。
const GATE_BLOCKING_STATES = ['TASK_RECONCILING', 'TASK_FAILED', 'TASK_WAITING_DEPENDENCY'];

export function openDispatchReevaluation(task) {
  if (blockedWrite('申请重新评估', task && task.taskId)) return;
  if (!requirePerm('dispatch.reevaluate', '申请重新评估')) return;
  // 防御：状态未知或非门禁阻塞一律不提交，避免对任意 taskId 都能发起复核。
  const stateKnown = Boolean(task) && !task.fallback
    && Boolean(task.state) && task.state !== 'TASK_STATE_UNSPECIFIED';
  if (!stateKnown) {
    openModal({
      title: '不能申请重新评估',
      body: notice('warn', '任务状态未知',
        '任务详情聚合接口尚未提供，页面无法确认该 taskId 是否处于门禁阻塞状态；为避免误提交，不发起复核申请。'),
      footer: '<button class="btn primary" data-close>知道了</button>',
    });
    return;
  }
  if (!GATE_BLOCKING_STATES.includes(task.state)) {
    openModal({
      title: '当前状态不适用重新评估',
      body: notice('', `当前状态 ${esc(task.state)} 非门禁阻塞`,
        `仅 ${GATE_BLOCKING_STATES.join(' / ')} 允许申请重新评估；请确认任务状态后再操作。`),
      footer: '<button class="btn primary" data-close>知道了</button>',
    });
    return;
  }
  openFormModal({
    title: `申请重新评估派发门禁 · ${task.taskId}`,
    intro: '只能申请复核，不能强制派发、不能改写证据；evidenceRefs 仅作审计引用，不作为放行依据。',
    fields: [
      { id: 'taskVersion', label: 'expectedTaskVersion（十进制，CAS；任务字段无接口时留空由核心校验）', value: task.taskVersion ? String(task.taskVersion) : '', readonly: true },
      { id: 'reason', label: '申请原因（必填）', type: 'textarea', rows: 3, help: '例如：现场确认 3 号路口无车，工单 INC-20261219-02' },
      { id: 'refs', label: 'evidenceRefs（可选，逗号分隔的审计引用）', placeholder: 'photo://inc-20261219-02/1, workorder://INC-20261219-02' },
      { id: 'confirm', label: '我已阅读门禁检查项与「不可绕过证据校验」约束', type: 'checkbox' },
    ],
    submitLabel: '提交申请',
    onSubmit: async (values) => {
      if (values.reason.length < 4) throw new Error('请填写不少于 4 个字符的申请原因');
      if (!values.confirm) throw new Error('请勾选确认项');
      const refs = values.refs ? values.refs.split(',').map((x) => x.trim()).filter(Boolean) : [];
      closeModal();
      let view;
      try {
        view = await consoleApi.requestReevaluation({
          operationId: opID('reeval'),
          target: { type: 'TASK', taskId: task.taskId },
          ...(task.taskVersion ? { expectedTaskVersion: String(task.taskVersion) } : {}),
          reason: values.reason,
          evidenceRefs: refs,
        });
      } catch (err) {
        showFailure('申请复核失败', err);
        return;
      }
      openModal({
        title: '门禁复核 · 执行结果',
        wide: true,
        body: '<div data-reeval-view></div>',
        footer: '<button class="btn primary" data-close>关闭</button>',
      });
      const box = document.querySelector('[data-reeval-view]');
      if (!box) return;
      renderReevaluation(box, view);
      if (['PENDING', 'RUNNING'].includes(view.state)) {
        pollView({
          container: box,
          fetchOne: () => consoleApi.reevaluation(view.reevaluationId),
          isTerminal: (v) => !['PENDING', 'RUNNING'].includes(v.state),
          render: (v, tries) => reevaluationHtml(v, tries),
          interval: 2000,
          max: 15,
        });
      }
    },
  });
}

// reevaluationHtml 渲染复核视图（状态、门禁原因、逐项检查）。
function reevaluationHtml(v, tries = 0) {
  const checks = table({
    compact: true,
    columns: [
      { label: '检查码', key: 'check', cls: 'mono tiny' },
      { label: '结果', render: (c) => badge(c.result, c.result === 'PASS' ? 'ok' : c.result === 'FAIL' ? 'danger' : 'warn') },
      { label: 'evidenceAt', render: (c) => `<span class="tiny mono">${esc(c.evidenceAt || '—')}</span>` },
      { label: '说明', cls: 'tiny', render: (c) => esc(c.detail || '—') },
    ],
    rows: v.checks || [],
    empty: '尚无检查项',
    emptyDesc: 'PENDING/RUNNING 期间检查结果尚未回填。',
  });
  return `${kv([
    ['reevaluationId', `<span class="mono">${esc(v.reevaluationId)}</span>`],
    ['state', badge(v.state, v.state === 'SATISFIED' ? 'ok' : v.state === 'STILL_BLOCKED' ? 'danger' : 'info')],
    ['disposition', esc(v.disposition || '—')],
    ['target', `<span class="mono">${esc(v.targetType)} · ${esc(v.taskId)}</span> @ v${esc(v.taskVersion)}`],
    ['gate.code', `<span class="mono">${esc((v.gate || {}).code || '—')}</span>`],
    ['gate.detail', esc((v.gate || {}).detail || '—')],
    ['requestedAt / decidedAt', `${esc(v.requestedAt || '—')} / ${esc(v.decidedAt || '—')}`],
    ['nextEligibleAt', `<span class="mono">${esc(v.nextEligibleAt || '—')}</span>`],
    ['requestedBy', `<span class="mono tiny">${esc(v.requestedBy || '—')}</span>`],
  ])}
  <div class="mt14">${checks}</div>
  <div class="mt10 tiny muted-2">第 ${tries} 次轮询 · SATISFIED 仅表示门禁通过，不代表已派发。</div>`;
}

function renderReevaluation(box, view) {
  box.innerHTML = reevaluationHtml(view, 1);
}

// notInContract 提示 22 契约未覆盖的写入口（Q11 只覆盖证据与导出，不含任务控制）。
export function notInContract(action) {
  toast('接口待接入', `${esc(action)} 契约未覆盖（Q11 仅证据与导出），控制台管理路由待后端排期`, 'warn');
}
