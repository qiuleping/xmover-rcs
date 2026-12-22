// 控制台处置交互（Q9 回传重投、Q11 证据导出、Q12 派发门禁复核、D23/D24 任务处置）。
//
// 两套口径并存，不要混：
//   1) Q9/Q11/Q12：V1.1 只读版入口，界面置灰 + blockedWrite 兜底拦截，不发写请求；
//   2) D23/D24 任务处置（PR #70 七条 POST）：真实写入口，取消/暂停/恢复/改派/接管，
//      双人确认只限三类（载货取消、已载货腿改派、强制接管），其余单人实名 + 审计。
//      本组入口只拦原型样本 taskId，不再受 CONSOLE_READ_ONLY 影响。

import { role, state } from './state.js';
import { can } from './roles.js';
import { CONSOLE_READ_ONLY, CONSOLE_ACTION_WRITE, SAMPLE_WRITE_BLOCKED, isSampleTaskId } from './fixtures.js';
import { consoleApi, consoleActionApi, downloadExport, REASON_HINTS, codeOf } from './api.js';
import {
  openModal, closeModal, confirmDialog, notice, jsonBlock, esc, toast, table, badge, kv,
  errorState, loadingState, fmtAt,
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

// ---------- D23/D24：任务处置（四动作 + 接管两段 + 双人确认） ----------
//
// 契约（PR #70 · internal/api/console_write.go）：
//   POST /console/tasks/{taskId}/{cancel|pause|resume|reassign}
//        body {operationId, expectedTaskVersion?, reason?, confirmationToken?}
//   POST /console/takeovers                       body {operationId, taskId, reason?, forced?, confirmationToken?}
//   POST /console/takeovers/{takeoverId}/confirm  body {operationId, confirmNote?}
//   POST /console/task-action-tokens               body {operationId, action, targetKind, targetId}
//
// 双人确认的真实语义（core.requireDualConfirmTx）：令牌绑定「动作 + 目标」、一次性、10 分钟，
// 且**签发人 principal 不得等于提交人 principal**。所以界面是两段：
//   A 段（发起人）：填原因 → 提交；若服务端判定需双人，返回 409 DUAL_CONFIRMATION_REQUIRED（零物理写）；
//   B 段（第二人）：用**自己的**控制台令牌签发一次性令牌（这一步就是第二人的实名动作）；
//   A 段续：发起人带 confirmationToken 重新提交，服务端校验签发人 ≠ 提交人后才执行。
// 令牌原文只在签发响应里出现一次，本文件只放在内存，不写 sessionStorage、不进 URL。

const TASK_ACTION = {
  'task.cancel': {
    label: '取消任务',
    path: 'cancel',
    opPrefix: 'cancel',
    reasonRequired: true,
    reasonLabel: '取消原因（必填，4..512 字符，写入服务端审计）',
    scope: '取消范围 CURRENT_SEGMENT_END：只截断未来，不撤销已授权段与已 OCCUPIED 预约',
    dual: '载货取消（hold_state=CARGO_HELD 或货物已在车）需要双人确认，服务端按现场事实判定',
  },
  'task.pause': {
    label: '暂停任务',
    path: 'pause',
    opPrefix: 'pause',
    reasonRequired: false,
    reasonLabel: '暂停原因（选填，≤512）',
    scope: '整单暂停（本版不支持按腿暂停）：执行中先记 PAUSE_REQUESTED，到段边界才落「已暂停」',
  },
  'task.resume': {
    label: '恢复任务',
    path: 'resume',
    opPrefix: 'resume',
    reasonRequired: false,
    reasonLabel: '恢复原因（选填，≤512）',
    scope: '恢复需通过六项校验；不提供强制恢复，越过校验只能走强制接管（双人确认）',
  },
  'task.reassign': {
    label: '改派任务',
    path: 'reassign',
    opPrefix: 'reassign',
    reasonRequired: true,
    reasonLabel: '改派原因（必填）',
    scope: '释放当前车 → 任务回待调度 → 调度重选（不是「换车」或「绑定到某车」）',
    dual: '已载货腿改派需要双人确认（站点「落货后改派」开启时）',
  },
  'takeover.create': {
    label: '发起接管',
    path: '',
    opPrefix: 'takeover',
    reasonRequired: true,
    reasonLabel: '接管原因（必填，写入服务端审计）',
    scope: '工单只登记不动作：不改任务状态、不写预约、不发物理动作',
    dual: '强制接管需要双人确认；常规协助接管单人实名',
  },
};

// actionGuard 是任务处置入口的兜底：只拦原型样本 taskId。
// CONSOLE_READ_ONLY 限制的是 Q9/Q11/Q12，不再覆盖 D23/D24 处置（PR #70 已落地写路由）。
function actionGuard(action, taskId) {
  if (CONSOLE_ACTION_WRITE && !isSampleTaskId(taskId)) return false;
  if (!CONSOLE_ACTION_WRITE) {
    openModal({
      title: `${action}未提交`,
      body: notice('warn', '处置写入口已关闭', 'CONSOLE_ACTION_WRITE=false：控制台不发送任务处置写请求。'),
      footer: '<button class="btn primary" data-close>知道了</button>',
    });
    return true;
  }
  openModal({
    title: SAMPLE_WRITE_BLOCKED,
    body: notice('warn', SAMPLE_WRITE_BLOCKED,
      `${esc(action)}未提交：该 taskId 来自原型样本，不是真实接口数据；不发出任何请求，也不写审计。`),
    footer: '<button class="btn primary" data-close>知道了</button>',
  });
  return true;
}

// taskVersionOf 读取 summary.taskVersion（protojson 的 uint64 是字符串），转成十进制数。
// 只有恢复会用它做 CAS（六项校验第 1 项）；取消/暂停/改派服务端不校验该字段。
function taskVersionOf(task) {
  const raw = task && task.taskVersion;
  const n = Number(raw);
  return Number.isSafeInteger(n) && n > 0 ? n : 0;
}

// reasonDigest 计算原因摘要（sha256 前 12 位），用于双人确认页展示「第二人批的是什么理由」。
// 服务端另有自己的绑定校验；此处摘要只是给人看的对齐物，不参与判定。
async function reasonDigest(text) {
  const src = String(text || '');
  if (!globalThis.crypto || !crypto.subtle) return '';
  try {
    const buf = await crypto.subtle.digest('SHA-256', new TextEncoder().encode(src));
    return [...new Uint8Array(buf)].map((b) => b.toString(16).padStart(2, '0')).join('').slice(0, 12);
  } catch {
    return '';
  }
}

// rejectionHtml 展示服务端稳定拒绝码：码在最前，不翻译成模糊文案；人话只作为补充。
function rejectionHtml(err) {
  const code = err.reason || codeOf(err.msg) || '';
  const hint = code ? REASON_HINTS[code] : null;
  let zeroWrite = '<div class="desc tiny">非拒绝路径（HTTP 5xx/网络）：结果不确定，请按 requestId 追查后再决定是否重试。</div>';
  if (err.status === 409) {
    zeroWrite = `<div class="desc tiny">本次为业务拒绝：服务端未执行物理动作，并按 A25-2 落一条 <span class="mono">denied:${esc(code || 'UNKNOWN')}</span> 审计。</div>`;
  } else if (err.status === 403) {
    zeroWrite = '<div class="desc tiny">本次未执行任何物理动作：越权在接入层被拒，审计结果码为 <span class="mono">denied</span>（按主体/路径检索 /ops/audit）。</div>';
  } else if (err.status >= 400 && err.status < 500) {
    zeroWrite = '<div class="desc tiny">本次未执行任何物理动作（请求在进入状态机前被拒）。</div>';
  }
  return `<div class="state error">
    <div class="title">拒绝码 ${esc(code || '（服务端未给稳定码）')}</div>
    <div class="desc">${esc(hint ? hint[0] : (err.msg || '服务端未给出说明'))}</div>
    ${hint ? `<div class="desc">下一步：${esc(hint[1])}</div>` : ''}
    <div class="desc tiny mono">HTTP ${esc(err.status)} · code ${esc(err.code || '—')} · requestId ${esc(err.requestId || '—')}</div>
    ${zeroWrite}
  </div>`;
}

// receiptNextStep 给出「提交后还会发生什么、下一步做什么」，避免把 APPLYING 读成已完成。
function receiptNextStep(action, reply) {
  const op = reply.operation || {};
  const taskState = (op.task || {}).state || '';
  const tv = reply.takeover;
  if (tv) {
    return tv.state === 'PENDING'
      ? '工单只登记不动作：请现场核对后做「现场确认」（takeover.confirm，单人实名 + 审计）；第三段恢复运行仍走任务恢复（六项校验照旧）。'
      : '现场确认完成（ACKNOWLEDGED）：任务状态未变，恢复运行走任务恢复（task.resume）。';
  }
  switch (action) {
    case 'task.cancel':
      if (taskState === 'TASK_CANCELED') return '等待态任务已同步取消完成：核对 WMS 投影与资源释放证据。';
      if (taskState === 'TASK_CANCELING') return '已进入取消处理中：当前段保持到停稳证据，后续段不再创建；刷新详情看 reasonCode（CANCEL_AWAITING_STOP_EVIDENCE / CANCEL_CARGO_PENDING_DROP）。';
      return '按回执里的 operation.state 与 task.state 判断下一步；状态未变表示只登记了意图。';
    case 'task.pause':
      if (taskState === 'TASK_PAUSED') return '暂停已生效（段边界无在途动作）：占用保持，容量继续计。';
      return '暂停排队中（pending_control=PAUSE_REQUESTED）：任务仍为执行中，到段末才落「已暂停」。本版没有「撤销暂停意图」接口，也没有边界超时告警码，只能等到段末或转人工接管。';
    case 'task.resume':
      if (taskState === 'TASK_READY') return '未通过原地恢复条件（授权/资源）：服务端按 REDISPATCH 回待调度，车辆绑定已释放。';
      return '六项校验通过：原地恢复为执行中，不重发已完成动作。';
    case 'task.reassign':
      return '改派完成：任务回待调度、车辆绑定清空，由调度重选车；对外 WMS 状态不变（不产生回调）。';
    default:
      return '';
  }
}

// opStateBadge 渲染 OperationView.state（ACCEPTED/APPLYING/SUCCEEDED/FAILED）。
function opStateBadge(s) {
  const tone = s === 'SUCCEEDED' ? 'ok' : s === 'FAILED' ? 'danger' : s === 'APPLYING' ? 'warn' : 'info';
  return badge(s || '—', tone);
}

// receiptBody 渲染统一回执：operationId（幂等键）与 requestId（链路追查）必须同时给出。
function receiptBody(action, reply, meta) {
  const op = reply.operation || {};
  const tv = reply.takeover || null;
  const task = op.task || {};
  const rows = [
    ['动作码', `<span class="mono">${esc(reply.action || action)}</span>`],
    ['taskId', `<span class="mono">${esc(reply.taskId || task.taskId || '—')}</span>`],
  ];
  if (!tv) {
    rows.push(['operationId（幂等键）', `<span class="mono">${esc(op.operationId || '—')}</span>`]);
    rows.push(['operation.state', opStateBadge(op.state)]);
    rows.push(['task.state / taskVersion', `${badge(task.state || '—', task.state === 'TASK_CANCELING' || task.state === 'TASK_PAUSED' ? 'warn' : 'info')} · <span class="mono">v${esc(task.taskVersion ?? '—')}</span>`]);
  } else {
    rows.push(['takeoverId', `<span class="mono">${esc(tv.takeoverId || '—')}</span>`]);
    rows.push(['kind / state', `${badge(tv.kind || '—', tv.forced ? 'danger' : 'info')} · ${badge(tv.state || '—', tv.state === 'PENDING' ? 'warn' : 'ok')}`]);
    rows.push(['forced', tv.forced ? badge('强制接管', 'danger') : '<span class="muted-2">否（常规协助）</span>']);
    rows.push(['createdBy / confirmedBy', `<span class="mono tiny">${esc(tv.createdBy || '—')}</span> / <span class="mono tiny">${esc(tv.confirmedBy || '未确认')}</span>`]);
    if (tv.cargoId || tv.positionNode) {
      rows.push(['货物 / 位置快照', `<span class="mono">${esc(tv.cargoId || '—')}</span> @ <span class="mono">${esc(tv.positionNode || '—')}</span>`]);
    }
    rows.push(['createdAt', `<span class="mono tiny">${esc(fmtAt(tv.createdAt, true))}</span>`]);
  }
  rows.push(['原因（服务端回执）', esc((op.reason || {}).message || (op.reason || {}).code || tv && tv.reason || '—')]);
  rows.push(['requestId', `<span class="mono tiny">${esc(meta.requestId || '—')}</span>`]);
  rows.push(['收到时间', `<span class="mono tiny">${esc(meta.receivedAt || '—')}</span>`]);
  return `${kv(rows)}
    ${notice('', '下一步', esc(receiptNextStep(action, reply)))}`;
}

// showReceipt 打开回执弹窗；onChanged 用于刷新任务详情（状态/原因码随之变化）。
function showReceipt({ action, reply, meta, onChanged }) {
  const tv = reply.takeover || null;
  openModal({
    title: tv ? `接管工单已受理 · ${tv.takeoverId || ''}` : `已受理 · ${action}`,
    wide: true,
    body: receiptBody(action, reply, meta),
    footer: `<button class="btn ghost" data-close>关闭</button>${onChanged ? '<button class="btn primary" data-refresh>刷新任务详情</button>' : ''}`,
    onMount: (wrap) => {
      const btn = wrap.querySelector('[data-refresh]');
      if (btn) {
        btn.addEventListener('click', () => {
          closeModal();
          onChanged();
        });
      }
    },
  });
}

// dualSummaryHtml 是双人确认页的绑定摘要：第二人据此判断自己批的是什么。
function dualSummaryHtml({ action, taskId, task, reason, digest, forced, stageHtml }) {
  const rows = [
    ['动作码', `<span class="mono strong">${esc(action)}</span>`],
    ['目标', `<span class="mono">TASK · ${esc(taskId)}</span>`],
    ['外部单号', `<span class="mono">${esc((task && task.externalTaskId) || '—')}</span>`],
    ['当前状态 / 版本', `${badge((task && task.state) || '—', 'warn')} · <span class="mono">v${esc((task && task.taskVersion) || '—')}</span>`],
    ['范围', esc(TASK_ACTION[action].scope)],
  ];
  if (action === 'takeover.create') rows.push(['接管形态', forced ? badge('强制接管（跳过恢复六项校验，由现场承担结果）', 'danger') : badge('常规协助接管', 'info')]);
  rows.push(['原因', esc(reason || '—')]);
  rows.push(['原因摘要（sha256 前 12）', digest ? `<span class="mono">${esc(digest)}</span>` : '<span class="muted-2">浏览器不支持 WebCrypto，无法计算</span>']);
  rows.push(['提交人', '<span class="mono tiny">当前会话控制台令牌（base 派生 principal 由服务端审计记录）</span>']);
  return `${stageHtml || ''}${kv(rows)}`;
}

// openDualConfirm 是双人确认的 B 段：第二操作者以自己的控制台令牌签发一次性令牌，
// 随后由发起人（当前会话令牌）带令牌提交。
function openDualConfirm({ action, taskId, task, reason, forced, body, stageHtml, onChanged }) {
  const summary = dualSummaryHtml({ action, taskId, task, reason, digest: '', forced, stageHtml });
  openModal({
    title: `待第二人确认 · ${TASK_ACTION[action].label}`,
    wide: true,
    body: `${notice('warn', '本次未产生任何物理动作',
    '服务端已拒绝第一次提交（409 DUAL_CONFIRMATION_REQUIRED），并按 A25-2 落了一条 <span class="mono">denied:DUAL_CONFIRMATION_REQUIRED</span> 审计。'
    + '第二操作者签发令牌后，才由发起人带令牌重新提交。')}
      <div class="mt14">${summary}</div>
      <div class="mt14">${notice('', '第二操作者确认（令牌签发）',
    '令牌绑定「动作 + 目标」，一次性、10 分钟有效；签发人 principal 必须与提交人不同，否则服务端返回 <span class="mono">DUAL_CONFIRMATION_INVALID</span>。'
    + '令牌只在本页内存中使用，不写入会话存储、不出现在 URL。')}
        <div class="field mt10"><label for="dualToken">第二操作者的控制台令牌（RCS_API_CONSOLE_TOKENS）</label>
          <input class="input" id="dualToken" type="password" autocomplete="off" placeholder="必须是另一名操作者的令牌">
          <div class="help">与当前会话令牌相同会被服务端拒绝：双人确认要求两名不同操作者。</div>
        </div>
        <div class="form-error" data-dual-error></div>
      </div>`,
    footer: '<button class="btn ghost" data-close>取消（不提交）</button><button class="btn primary" data-issue>由第二人签发令牌并提交</button>',
    onMount: (wrap) => {
      const input = wrap.querySelector('#dualToken');
      const errBox = wrap.querySelector('[data-dual-error]');
      const btn = wrap.querySelector('[data-issue]');
      btn.addEventListener('click', async () => {
        const issuerToken = (input.value || '').trim();
        errBox.textContent = '';
        if (!issuerToken) {
          errBox.textContent = '请填写第二操作者的控制台令牌';
          return;
        }
        if (issuerToken === state.token) {
          errBox.textContent = 'DUAL_CONFIRMATION_INVALID：与当前会话令牌相同，双人确认要求另一名操作者。';
          return;
        }
        btn.disabled = true;
        try {
          const tokenView = await consoleActionApi.issueActionToken({
            operationId: opID('tok'), action, targetKind: 'TASK', targetId: taskId,
          }, issuerToken);
          body.confirmationToken = tokenView.confirmationToken;
          const { reply, meta } = await submitTaskAction({ action, taskId, body, forced });
          closeModal();
          showReceipt({
            action,
            reply,
            meta: {
              ...meta,
              requestId: `${meta.requestId || '—'}｜令牌签发人 ${tokenView.issuerPrincipalId || '—'} · 有效至 ${fmtAt(tokenView.expiresAt, true)}`,
            },
            onChanged,
          });
        } catch (err) {
          btn.disabled = false;
          // 令牌签发失败与提交失败都在本页展示稳定码，不把人踢回表单。
          const code = err.reason || codeOf(err.msg) || '';
          const msg = code === 'DUAL_CONFIRMATION_INVALID'
            ? '令牌不可用（同人 / 过期 / 复用 / 错目标）：已丢弃该令牌，请重新签发'
            : (err.msg || '请求失败');
          errBox.innerHTML = `<div class="mono tiny">${esc(code || '请求失败')}</div><div>${esc(msg)}</div><div class="tiny mono">requestId ${esc(err.requestId || '—')}</div>`;
          // 任一失败都不得回流令牌：删掉重新签发，避免“第二次物理动作”。
          delete body.confirmationToken;
        }
      });
    },
  });
  // 异步补上原因摘要（sha256 需要 WebCrypto）：算完就地替换摘要行。
  reasonDigest(reason).then((digest) => {
    const dd = document.querySelector('.overlay .kv');
    if (!dd || !digest) return;
    const dt = [...dd.querySelectorAll('dt')].find((n) => n.textContent.includes('原因摘要'));
    if (dt && dt.nextElementSibling) dt.nextElementSibling.innerHTML = `<span class="mono">${esc(digest)}</span>`;
  });
}

// submitTaskAction 调七个 POST 之一，返回 { reply, meta }。
function submitTaskAction({ action, taskId, body, forced }) {
  const meta = {};
  if (action === 'takeover.create') {
    return consoleActionApi.createTakeover({ ...body, taskId, forced: Boolean(forced) }, meta)
      .then((reply) => ({ reply, meta }));
  }
  if (action === 'takeover.confirm') {
    return consoleActionApi.confirmTakeover(body.takeoverId, {
      operationId: body.operationId, confirmNote: body.confirmNote,
    }, meta).then((reply) => ({ reply, meta }));
  }
  return consoleActionApi.taskAction(taskId, TASK_ACTION[action].path, body, meta)
    .then((reply) => ({ reply, meta }));
}

// openTaskAction 是四个任务动作与接管创建的统一样式入口。
// task 为详情 summary（只读），stageHtml 由详情页按阶段判定渲染（单一来源）。
export function openTaskAction({ action, taskId, task, stageHtml = '', dualSuspected = false, forced = false, onChanged = null }) {
  const def = TASK_ACTION[action];
  if (!def) {
    toast('未知动作', `未登记的动作码 ${esc(action)}`, 'danger');
    return;
  }
  if (actionGuard(def.label, taskId)) return;

  // 本地角色只做提示：最终判定在服务端 console_grants（A25-1 要能取到 403 证据）。
  const missingPerm = !can(role(), action);
  const permWarn = missingPerm
    ? notice('warn', `当前角色预设缺少动作码 ${esc(action)}`,
      `按 A25-1，服务端会返回 <span class="mono">403 ACTION_ACCESS_DENIED</span> 并落 <span class="mono">denied:ACTION_ACCESS_DENIED</span> 审计；本页仍允许提交，便于取证（判定以 console_grants 为准）。`)
    : '';

  openModal({
    title: `${def.label} · ${taskId}`,
    wide: true,
    body: `${stageHtml}
      ${permWarn ? `<div class="mt10">${permWarn}</div>` : ''}
      <div class="mt14">${kv([
    ['动作码', `<span class="mono strong">${esc(action)}</span>`],
    ['任务状态 / 版本', `${badge((task && task.state) || '—', 'warn')} · <span class="mono">v${esc((task && task.taskVersion) || '—')}</span>`],
    ['车辆 / 当前步骤', `<span class="mono tiny">${esc((task && task.vehicleId) || '—')} · ${esc((task && task.currentStepId) || '—')}</span>`],
    ['口径', esc(def.scope)],
    ...(def.dual ? [['双人确认', esc(def.dual)]] : [['级别', 'L1 单人实名 + 逐条审计']]),
    ...(action === 'task.resume' ? [['expectedTaskVersion', `<span class="mono">v${esc(taskVersionOf(task) || '—')}</span>（恢复第 1 项校验；版本已变返回 TASK_VERSION_CONFLICT）`]] : []),
  ])}</div>
      <div class="mt14">
        ${action === 'takeover.create' ? `<label class="checkline"><input type="checkbox" id="actForced" ${forced ? 'checked' : ''}>
          <span>强制接管（跳过恢复六项校验，由现场承担结果；需双人确认）
            <div class="help">常规协助接管单人实名；强制接管必须由另一名操作者签发令牌。</div></span></label>` : ''}
        <div class="field"><label for="actReason">${esc(def.reasonLabel)}</label>
          <textarea class="textarea" id="actReason" rows="3" placeholder="例如：WMS 撤单 WMS-88231-REV2，现场确认 3 号口可停"></textarea>
          <div class="help">禁止写入令牌、密码或完整报文；原因随请求上报，服务端按动作/主体/对象落审计。</div>
        </div>
        <div class="form-error" data-form-error></div>
      </div>`,
    footer: '<button class="btn ghost" data-close>取消</button><button class="btn primary" data-submit>提交</button>',
    onMount: (wrap) => {
      const reasonEl = wrap.querySelector('#actReason');
      const forcedEl = wrap.querySelector('#actForced');
      const errBox = wrap.querySelector('[data-form-error]');
      const btn = wrap.querySelector('[data-submit]');
      btn.addEventListener('click', async () => {
        const reason = (reasonEl.value || '').trim();
        const isForced = Boolean(forcedEl && forcedEl.checked);
        errBox.textContent = '';
        if (def.reasonRequired && reason.length < 4) {
          errBox.textContent = '请填写不少于 4 个字符的原因（载货取消、改派、接管必须写原因）';
          return;
        }
        if (reason.length > 512) {
          errBox.textContent = '原因不得超过 512 字符';
          return;
        }
        const body = { operationId: opID(def.opPrefix), reason };
        const version = taskVersionOf(task);
        if (action === 'task.resume' && version) body.expectedTaskVersion = version;
        btn.disabled = true;
        try {
          const { reply, meta } = await submitTaskAction({ action, taskId, body, forced: isForced });
          closeModal();
          if (action === 'takeover.create' && reply.takeover) rememberTakeover(reply.takeover, taskId);
          showReceipt({ action, reply, meta, onChanged });
        } catch (err) {
          btn.disabled = false;
          // 双人确认：服务端判定需要令牌 → 进入 B 段（第二人签发），不在这里放弃。
          if ((err.reason || '') === 'DUAL_CONFIRMATION_REQUIRED') {
            openDualConfirm({
              action, taskId, task, reason, forced: isForced, body, stageHtml, onChanged,
            });
            return;
          }
          openModal({
            title: `${def.label}被拒绝 · ${taskId}`,
            wide: true,
            body: rejectionHtml(err),
            footer: '<button class="btn primary" data-close>知道了</button>',
          });
        }
      });
      if (dualSuspected && reasonEl) {
        reasonEl.placeholder = '该任务可能涉及载货：若服务端判定需双人确认，提交后会自动转到「第二人签发令牌」页面';
      }
    },
  });
}

// openTakeoverConfirm 是接管工单第二段（takeover.confirm）：单人实名 + 审计，不改任务状态。
export function openTakeoverConfirm({ takeoverId, taskId, onChanged = null }) {
  if (actionGuard('接管现场确认', taskId)) return;
  openModal({
    title: `现场确认接管工单 · ${takeoverId}`,
    wide: true,
    body: `${notice('', 'takeover.confirm（单人实名 + 审计）',
    '本段只登记现场确认，不改任务状态、不发物理动作；第三段「恢复运行」复用任务恢复（六项校验照旧）。')}
      <div class="mt14">${kv([
    ['takeoverId', `<span class="mono">${esc(takeoverId)}</span>`],
    ['taskId', `<span class="mono">${esc(taskId || '—')}</span>`],
    ['动作码', '<span class="mono">takeover.confirm</span>'],
  ])}</div>
      <div class="mt14"><div class="field"><label for="confirmNote">现场确认备注（选填）</label>
        <textarea class="textarea" id="confirmNote" rows="3" placeholder="例如：已核对模式/位姿/载荷/在途命令四项，货物在位"></textarea>
      </div>
      <div class="form-error" data-form-error></div></div>`,
    footer: '<button class="btn ghost" data-close>取消</button><button class="btn primary" data-submit>确认（实名）</button>',
    onMount: (wrap) => {
      const noteEl = wrap.querySelector('#confirmNote');
      const errBox = wrap.querySelector('[data-form-error]');
      const btn = wrap.querySelector('[data-submit]');
      btn.addEventListener('click', async () => {
        const note = (noteEl.value || '').trim();
        if (note.length > 512) {
          errBox.textContent = '备注不得超过 512 字符';
          return;
        }
        btn.disabled = true;
        try {
          const { reply, meta } = await submitTaskAction({
            action: 'takeover.confirm',
            body: { operationId: opID('takeover-confirm'), takeoverId, confirmNote: note },
          });
          rememberTakeover(reply.takeover, (reply.takeover && reply.takeover.taskId) || taskId);
          closeModal();
          showReceipt({ action: 'takeover.confirm', reply, meta, onChanged });
        } catch (err) {
          btn.disabled = false;
          openModal({
            title: '现场确认被拒绝',
            wide: true,
            body: rejectionHtml(err),
            footer: '<button class="btn primary" data-close>知道了</button>',
          });
        }
      });
    },
  });
}

// ---------- 本机未收尾接管工单（服务端暂无列表接口） ----------
// PR #70 只提供创建与确认；没有「按任务查工单」的只读接口，所以把本会话创建的工单
// 记在本机 localStorage，仅用于把第二段（现场确认）接上，并在界面明示这是本机记录。
const TAKEOVER_KEY = 'rcs-console-takeovers';

function readTakeovers() {
  try {
    const arr = JSON.parse(localStorage.getItem(TAKEOVER_KEY) || '[]');
    return Array.isArray(arr) ? arr : [];
  } catch {
    return [];
  }
}

function writeTakeovers(items) {
  try {
    localStorage.setItem(TAKEOVER_KEY, JSON.stringify(items.slice(-50)));
  } catch {
    // 隐私模式禁用存储时忽略：只影响第二段入口是否还在，不影响服务端事实。
  }
}

// rememberTakeover 记录/更新一条工单（按 takeoverId 覆盖）。
export function rememberTakeover(tv, taskId) {
  if (!tv || !tv.takeoverId) return;
  const items = readTakeovers().filter((x) => x.takeoverId !== tv.takeoverId);
  items.push({
    takeoverId: tv.takeoverId,
    taskId: taskId || tv.taskId || '',
    kind: tv.kind || '',
    forced: Boolean(tv.forced),
    state: tv.state || '',
    confirmedBy: tv.confirmedBy || '',
    createdAt: tv.createdAt || new Date().toISOString(),
  });
  writeTakeovers(items);
}

// localTakeovers 返回本机记录（可按 taskId 过滤），只用于渲染第二段入口。
export function localTakeovers(taskId = '') {
  const items = readTakeovers();
  return taskId ? items.filter((x) => x.taskId === taskId) : items;
}
