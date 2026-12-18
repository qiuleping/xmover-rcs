// 任务详情（含异常、步骤、命令、交接、回传与演示推进）
import {
  card, table, kv, badge, taskStateBadge, wmsBadge, outcomeBadge, flow, notice, tabs,
  apiPanel, jsonBlock, openModal, confirmDialog, toast, esc, emptyState,
} from '../ui.js';

export const meta = {
  title: '任务详情',
  group: '运营',
  subtitle: '内部状态机、步骤证据、命令与交接、WMS 回传的单一事实视图。',
};

const p2 = (n) => String(n).padStart(2, '0');
function ts(d) {
  if (!d) return '—';
  const x = d instanceof Date ? d : new Date(d);
  return `${p2(x.getMonth() + 1)}-${p2(x.getDate())} ${p2(x.getHours())}:${p2(x.getMinutes())}:${p2(x.getSeconds())}`;
}
function fullTs(d) {
  if (!d) return '—';
  const x = d instanceof Date ? d : new Date(d);
  return `${x.getFullYear()}-${p2(x.getMonth() + 1)}-${p2(x.getDate())}T${p2(x.getHours())}:${p2(x.getMinutes())}:${p2(x.getSeconds())}+08:00`;
}

const HANDOFF_LABEL = {
  PREPARED: ['PREPARED', 'info'], TRANSFERRING: ['TRANSFERRING', 'violet'],
  COMMITTED: ['COMMITTED', 'ok'], ABORTED: ['ABORTED', ''], RECONCILING: ['RECONCILING', 'danger'],
};

const PRIORITY_LABEL = {
  TASK_PRIORITY_HIGH: 'high', TASK_PRIORITY_NORMAL: 'normal',
  TASK_PRIORITY_LOW: 'low', TASK_PRIORITY_NONE: 'none',
};

function stepDone(t, key) {
  const arr = t.steps.filter((s) => s.stepKey === key);
  return arr.length > 0 && arr.every((s) => s.state === 'SUCCEEDED');
}
function stepsDone(t, keys) {
  const arr = t.steps.filter((s) => keys.includes(s.stepKey));
  return arr.length > 0 && arr.every((s) => s.state === 'SUCCEEDED');
}
function stepActive(t, key) {
  return t.steps.some((s) => s.stepKey === key && ['RUNNING', 'UNKNOWN', 'PAUSED'].includes(s.state));
}

function flowNodes(t) {
  const abnormal = ['TASK_RECONCILING', 'TASK_FAILED'].includes(t.state);
  const n = [];
  n.push({ name: 'WMS 提交', meta: 'V2.13 POST', state: 'done' });
  n.push({ name: '受理 / 依赖', meta: 'ACCEPTED→READY', state: stepDone(t, 'accept') ? 'done' : 'active' });
  n.push({
    name: '调度分配',
    meta: '车辆 + 首段授权',
    state: stepDone(t, 'assign') ? 'done' : (['TASK_READY', 'TASK_ACCEPTED', 'TASK_WAITING_DEPENDENCY'].includes(t.state) ? 'active' : ''),
  });
  const execState = stepsDone(t, ['load', 'move']) ? 'done' : (stepActive(t, 'load') || stepActive(t, 'move') ? (abnormal ? 'blocked' : 'active') : '');
  n.push({ name: '设备执行', meta: '订单 / 动作', state: execState });
  n.push({ name: '货物交接', meta: 'handover 证据', state: stepsDone(t, ['unload']) ? 'done' : (stepActive(t, 'unload') ? (abnormal ? 'blocked' : 'active') : '') });
  n.push({ name: '回传 WMS', meta: 'Outbox 回调', state: stepDone(t, 'callback') ? 'done' : (t.state === 'TASK_SUCCEEDED' ? 'active' : '') });
  return n;
}

function actionButtons(store, t) {
  const btn = (label, act, perm, tone = '', cond = true) => {
    if (!cond) return '';
    if (store.can(perm)) return `<button class="btn ${tone}" data-act="${act}">${label}</button>`;
    return `<button class="btn ${tone} disabled" title="需要权限 ${perm}">${label}</button>`;
  };
  const isWait = ['TASK_ACCEPTED', 'TASK_READY', 'TASK_WAITING_DEPENDENCY'].includes(t.state);
  const isTerminal = ['TASK_SUCCEEDED', 'TASK_FAILED', 'TASK_CANCELED'].includes(t.state);
  const taskTk = store.takeovers.find((k) => k.state !== 'CLOSED' && k.affectedTasks.includes(t.taskId));
  return `
    ${t._demo ? `<button class="btn primary" data-act="advance">推进模拟 ${t._demoIndex}/6</button>` : ''}
    ${btn('暂停', 'pause', 'task.control', '', t.state === 'TASK_RUNNING')}
    ${btn('恢复', 'resume', 'task.control', '', t.state === 'TASK_PAUSED')}
    ${btn('改优先级', 'priority', 'task.control', '', isWait)}
    ${btn('取消', 'cancel', 'task.control', 'danger', isWait)}
    ${btn('归档', 'archive', 'task.archive', 'ghost', isTerminal)}
    ${taskTk ? `<button class="btn" data-go="#/takeover/${esc(taskTk.takeoverId)}">查看接管 ${esc(taskTk.takeoverId.slice(-4))}</button>` : btn('发起人工接管', 'takeover', 'takeover.request', 'danger', !isTerminal)}
    <button class="btn ghost" data-go="#/tasks">返回列表</button>`;
}

function tabContent(store, t, tab) {
  if (tab === 'steps') {
    return `
      <div class="grid two">
        ${card({
          title: '步骤（execution_step）',
          hint: `taskId + stepKey + iteration 唯一`,
          flush: true,
          body: table({
            compact: true,
            columns: [
              { label: '#', render: (s) => `<span class="mono tiny">${esc(s.stepId)}</span>` },
              { label: '步骤', render: (s) => `<div>${esc(s.title)}</div><div class="sub mono">${esc(s.stepKey)} · it${s.iteration}</div>` },
              { label: '状态', render: (s) => badge(s.state, s.state === 'SUCCEEDED' ? 'ok' : s.state === 'RUNNING' ? 'info' : s.state === 'UNKNOWN' ? 'danger' : s.state === 'PAUSED' ? 'warn' : '', 'mono') },
              { label: '检查点 / 补偿', render: (s) => `<span class="mono tiny">${esc(s.checkpoint || (s.endedAt ? `CP-${s.stepId}` : '—'))}</span>${s.compensation ? `<div class="mt6">${badge('补偿步骤', 'warn', 'mono')}</div>` : ''}` },
              { label: '开始', render: (s) => `<span class="tiny mono">${ts(s.startedAt)}</span>` },
              { label: '结束', render: (s) => `<span class="tiny mono">${ts(s.endedAt)}</span>` },
              { label: '证据 / 命令', render: (s) => `<span class="tiny">${esc(s.evidence || '—')}</span>${s.commandId ? `<div class="mono tiny muted-2">${esc(s.commandId)}</div>` : ''}` },
            ],
            rows: t.steps,
          }),
        })}
        ${card({
          title: '命令（command / command_attempt）',
          hint: '重试复用原 commandId，attemptNo 递增',
          flush: true,
          body: table({
            compact: true,
            columns: [
              { label: 'commandId', render: (c) => `<span class="mono">${esc(c.commandId)}</span><div class="sub">attempt ${c.attemptNo}</div>` },
              { label: '设备 / 类型', render: (c) => `<span class="mono tiny">${esc(c.deviceId)}</span><div class="sub">${esc(c.actionType)}</div>` },
              { label: '发送结果', render: (c) => outcomeBadge(c.disposition) },
              { label: '执行证据', render: (c) => badge(c.execState.replace('EXECUTION_', ''), c.execState === 'EXECUTION_SUCCEEDED' ? 'ok' : c.execState === 'EXECUTION_UNKNOWN' ? 'danger' : 'info', 'mono') },
              { label: '协议关联', render: (c) => `<span class="tiny mono">${esc(c.protocolRef.orderId || c.protocolRef.peripheralRequestId || '')}${c.protocolRef.orderUpdateId != null ? ` u${c.protocolRef.orderUpdateId}` : ''}${c.protocolRef.actionId ? ` ${c.protocolRef.actionId}` : ''}</span>` },
              { label: '', render: (c) => `<button class="btn sm ghost" data-cmd="${esc(c.commandId)}">证据</button>` },
            ],
            rows: t.commands,
            empty: '尚无命令',
            emptyDesc: '任务尚未进入派发阶段',
          }),
        })}
      </div>`;
  }
  if (tab === 'handovers') {
    return card({
      title: '交接记录（HandoverResult）',
      hint: '稳定 handoverId；库存与回传对账依据',
      flush: true,
      body: table({
        columns: [
          { label: 'handoverId', render: (h) => `<span class="mono">${esc(h.handoverId)}</span>` },
          { label: '步骤', render: (h) => `<span class="mono tiny">${esc(h.stepId)}</span>` },
          { label: '载荷', render: (h) => esc(h.loadId) },
          { label: '起 / 讫点位', render: (h) => `<span class="mono tiny">${esc(h.fromPointId)} → ${esc(h.toPointId)}</span>` },
          { label: '结果', render: (h) => outcomeBadge(h.outcome) },
          { label: '确认点位', render: (h) => `<span class="mono tiny">${esc(h.confirmedLoadPointId || '—')}</span>` },
          { label: '发生时间', render: (h) => `<span class="tiny mono">${ts(h.occurredAt)}</span>` },
        ],
        rows: t.handovers,
        empty: '尚无交接记录',
        emptyDesc: '取货 / 放货步骤完成并取得设备证据后产生交接事件',
      }),
    });
  }
  if (tab === 'callbacks') {
    const last = t.callbacks[t.callbacks.length - 1];
    const payload = last ? {
      ReqId: last.delivery.reqId,
      ClientId: t.clientId === 'WMS-002' ? '300002' : '300001',
      ReqTime: fullTs(last.occurredAt),
      Data: {
        Id: t.externalTaskId,
        Status: t.wmsStatus.state,
        Station: t.wmsStatus.externalStationCode,
        Layer: t.wmsStatus.layer,
        VehicleId: t.wmsStatus.vehicleId,
        OpTime: fullTs(t.wmsStatus.operationAt),
      },
    } : null;
    return `
      <div class="grid side">
        ${card({
          title: '回传事件（CallbackEvent / Outbox）',
          hint: '状态与交接同事务落库，按目的端顺序投递',
          flush: true,
          body: table({
            compact: true,
            columns: [
              { label: 'eventId', render: (c) => `<span class="mono">${esc(c.eventId)}</span>` },
              { label: '类型', render: (c) => badge(c.type, c.type === 'statusChanged' ? 'info' : c.type === 'handover' ? 'violet' : 'warn', 'mono') },
              { label: 'taskVersion', cls: 'num', render: (c) => `<span class="mono">v${c.taskVersion}</span>` },
              { label: '投递', render: (c) => outcomeBadge(c.delivery.state) },
              { label: 'attempt', cls: 'num', render: (c) => c.delivery.attempt },
              { label: 'WMS 回执', render: (c) => (c.delivery.isSuccess ? badge('IsSuccess=true', 'ok') : badge('IsSuccess=false', 'warn')) },
              { label: '时间', render: (c) => `<span class="tiny mono">${ts(c.occurredAt)}</span>` },
            ],
            rows: t.callbacks,
            empty: '尚无回传事件',
            emptyDesc: '状态投影变化后才产生 Outbox 事件',
          }),
        })}
        <div class="vstack" style="gap:12px">
          ${card({
            title: '最近一次回调报文',
            hint: 'V2.13 PascalCase',
            body: payload ? jsonBlock(payload, { label: `POST WMS /external/v2.0/task/status`, method: 'RCS → WMS' })
              : emptyState('暂无报文', '任务未产生可回传的状态'),
          })}
          ${card({
            title: '投递规则',
            hint: '09 §4',
            body: `<ul class="small" style="margin:0;padding-left:18px;color:var(--muted)">
              <li>HTTP 成功且响应 <span class="mono">IsSuccess: true</span> 才登记送达</li>
              <li>重投沿用同一 <span class="mono">ReqId</span> 与业务快照，WMS 以 ClientId+ReqId 去重</li>
              <li>超过重试上限进入 <span class="mono">NEEDS_REVIEW</span>，任务与交接仍可查询</li>
              <li>失败早期事件未处置时不越过其发送后续状态</li>
            </ul>`,
          })}
        </div>
      </div>`;
  }
  if (tab === 'domain') {
    const hs = store.handoffsOf(t.taskId);
    return `
      <div class="grid side">
        ${card({
      title: '域交接（domain_handoff）',
      hint: '03 §4 · 原子切换车辆及任务推进归属',
      flush: true,
      body: table({
        compact: true,
        columns: [
          { label: 'handoffId', render: (h) => `<span class="mono tiny">${esc(h.handoffId)}</span>` },
          { label: '状态', render: (h) => `<span class="badge mono ${HANDOFF_LABEL[h.state] ? HANDOFF_LABEL[h.state][1] : ''}">${esc(h.state)}</span>` },
          { label: '起 → 讫域', render: (h) => `<span class="mono tiny">${esc(h.fromDomainId)} → ${esc(h.toDomainId)}</span>` },
          { label: '控制版本', render: (h) => `<span class="mono tiny">v${h.controlVersion}</span>` },
          { label: '入口 / 出口授权', render: (h) => `<span class="mono tiny">${esc(h.entryResourceId)} / ${esc(h.exitResourceId)}</span>` },
          { label: '卡住', render: (h) => (h.stuckForMs ? `<span class="tiny" style="color:var(--danger)">${Math.round(h.stuckForMs / 60000)}m</span>` : '—') },
          { label: '证据时间', render: (h) => `<span class="tiny mono">${h.committedAt ? `COMMITTED ${ts(h.committedAt)}` : `PREPARED ${ts(h.preparedAt)}`}</span>` },
        ],
        rows: hs,
        empty: '无跨域交接',
        emptyDesc: '任务仅在单一调度域内推进时不产生 domain_handoff',
      }),
    })}
        <div class="vstack" style="gap:12px">
          ${card({
      title: '交接状态与推进权',
      body: `<ul class="small" style="margin:0;padding-left:18px;color:var(--muted);line-height:1.95">
        <li><span class="mono">PREPARED</span>：来源域准备交接，仍保留推进权</li>
        <li><span class="mono">TRANSFERRING</span>：车辆/载荷处于交接区，双方都不得重复推进</li>
        <li><span class="mono">COMMITTED</span>：事务提交并递增控制版本，目标域取得推进权</li>
        <li><span class="mono">ABORTED</span>：中止并回退归属，保留证据</li>
        <li><span class="mono">RECONCILING</span>：结果未知，按同一 handoffId 恢复，不新建交接单</li>
      </ul>`,
    })}
          ${card({
      title: '受影响资源',
      flush: true,
      body: `${table({
        compact: true,
        columns: [
          { label: '资源', render: (h) => `<span class="mono tiny">${esc(h.entryResourceId)}</span>` },
          { label: '角色', render: () => '<span class="tiny">入口授权</span>' },
        ],
        rows: hs,
        empty: '无关联资源',
      })}
        <div class="tiny muted" style="padding:8px 12px">点资源名可跳「资源与交通」查看授权五态与等待图。<a data-go="#/fleet/resources?focus=handoff">打开资源视图 →</a></div>`,
    })}
        </div>
      </div>`;
  }
  if (tab === 'api') {
    const audits = store.audit.filter((a) => a.objectKey === t.taskId);
    return `
      <div class="grid side">
        ${card({
          title: '任务相关审计',
          hint: 'audit_log',
          flush: true,
          body: table({
            compact: true,
            columns: [
              { label: '时间', render: (a) => `<span class="tiny mono">${ts(a.occurredAt)}</span>` },
              { label: '操作者', render: (a) => `<span class="mono tiny">${esc(a.principalId)}</span>` },
              { label: '动作', render: (a) => `<span class="mono tiny">${esc(a.action)}</span>` },
              { label: '结果', render: (a) => badge(a.result, a.result === 'ok' ? 'ok' : a.result.startsWith('denied') ? 'danger' : 'warn', 'mono') },
              { label: 'requestId', render: (a) => `<span class="mono tiny">${esc(a.requestId)}</span>` },
            ],
            rows: audits,
            empty: '无该任务审计记录',
            emptyDesc: '原型仅生成演示所需的少量记录',
          }),
        })}
        <div>${apiPanel([
      { path: 'gRPC TaskControl.GetTask', status: 'grpc', note: '返回 TaskView（state/currentStepId/reason/wmsStatus/versions），无步骤与命令明细' },
      { path: 'gRPC TaskControl.ListTaskHandovers', status: 'grpc', note: '按 handoverId 分页返回货物交接；不含 domain_handoff' },
      { path: 'gRPC TaskControl.GetOperation', status: 'grpc', note: '按 operationId 查询控制操作结果' },
      { path: 'POST /ep/rcs/v2.0/task/status', status: 'wms', note: '仅 WMS 投影字段；控制台控制动作不得调用 V2.13 入口' },
      { path: 'POST /api/v1/sites/{siteId}/tasks/{taskId}/control', status: 'none', note: '待建管理路由：返回 OperationView（ACCEPTED/APPLYING/SUCCEEDED），审计主体为人员' },
      { path: '任务步骤 / 命令 / 证据查询', status: 'none', note: 'command_intent、send_attempts、control_events 无对外查询出口' },
      { path: 'GET /domain-handoffs?taskId=', status: 'none', note: '跨域交接五态无查询接口；本页为模拟数据' },
      { path: 'POST /tasks/{id}/takeover', status: 'none', note: '人工接管无接口、无持久实体（04 §4 仅描述流程）' },
    ])}</div>
      </div>`;
  }

  // overview
  const versions = t.versions;
  return `
    <div class="grid two">
      ${card({
        title: 'WMS 状态投影',
        hint: 'wmsStatus · 查询与回调共用',
        body: kv([
          ['Status', wmsBadge(t.wmsStatus.state)],
          ['Station', `<span class="mono">${esc(t.wmsStatus.externalStationCode || 'null')}</span>`],
          ['Layer', `<span class="mono">${t.wmsStatus.layer ?? 'null'}</span>`],
          ['VehicleId', `<span class="mono">${esc(t.wmsStatus.vehicleId || 'null')}</span>`],
          ['OpTime', `<span class="mono tiny">${fullTs(t.wmsStatus.operationAt)}</span>`],
          ['外部任务号', `<span class="mono">${esc(t.externalTaskId)}</span>`],
        ]),
      })}
      ${card({
        title: '内部任务（TaskView + 任务规格）',
        hint: '任务规格字段无单独查询出口',
        body: kv([
          ['taskId', `<span class="mono">${esc(t.taskId)}</span>`],
          ['state', taskStateBadge(t.state)],
          ['taskVersion', `<span class="mono">v${t.taskVersion}</span>`],
          ['currentStepId', `<span class="mono">${esc(t.currentStepId || '—')}</span>`],
          ['priorityClass', `<span class="mono">${PRIORITY_LABEL[t.priorityClass] || '—'}</span>`],
          ['来源 sourceId', `<span class="mono">${esc(t.sourceId)} / ${esc(t.clientId)}</span>`],
          ['车辆', t.vehicleId ? `<a data-go="#/fleet/vehicles">${esc(t.vehicleId)}</a>` : '<span class="muted-2">未分配</span>'],
          ['批次', t.batchId ? `<span class="mono">${esc(t.batchId)}</span>` : '—'],
          ['创建 / 更新', `<span class="mono tiny">${ts(t.createdAt)} → ${ts(t.updatedAt)}</span>`],
          ['截止 dueAt', `<span class="mono tiny">${ts(t.dueAt)}</span>`],
        ]),
      })}
    </div>

    <div class="grid two mt14">
      ${card({
        title: '版本组合（VersionSet）',
        hint: '任务受理时固定，在途任务不随发布漂移',
        body: kv([
          ['releaseId', `<span class="mono">${esc(versions.releaseId)}</span>`],
          ['mapRevision', `<span class="mono">${esc(versions.mapRevision)}</span>`],
          ['domainRevision', `<span class="mono">${esc(versions.domainRevision)}</span>`],
          ['deviceProfileRevision', `<span class="mono">${esc(versions.deviceProfileRevision)}</span>`],
          ['workflowRevision', `<span class="mono">${esc(versions.workflowRevision)}</span>`],
          ['policyRevision', `<span class="mono">${esc(versions.policyRevision)}</span>`],
        ]),
      })}
      ${card({
        title: '业务动作（program.actions）',
        hint: 'V2.13 Tasks 原序',
        body: `<div class="steps">${t.program.actions.map((a, i) => `
          <div class="step-row ${a.state === 'SUCCEEDED' ? 'done' : a.state === 'RUNNING' ? 'active' : ''}">
            <div class="step-idx">${i + 1}</div>
            <div>
              <div class="s-title">${esc(a.type)} · ${esc(a.externalStationCode)}${a.layer != null ? ` · layer ${a.layer}` : ''}</div>
              <div class="s-desc">映射为 program.actions[${i}]，由发布版本的库位映射解析 stationPointId</div>
            </div>
            <div>${badge(a.state, a.state === 'SUCCEEDED' ? 'ok' : a.state === 'RUNNING' ? 'info' : '', 'mono')}</div>
          </div>`).join('')}</div>
        ${t.blockedByTaskIds.length ? `<div class="divider"></div><div class="tiny muted">阻塞来源：${t.blockedByTaskIds.map((id) => `<a data-go="#/tasks/${esc(id)}" class="mono">${esc(id)}</a>`).join('、')}</div>` : ''}`,
      })}
    </div>`;
}

export function render(store, params) {
  const t = store.task(params.taskId);
  if (!t) {
    return `
      <div class="page-head"><div><h1>任务详情</h1><div class="sub">未找到任务 <span class="mono">${esc(params.taskId)}</span></div></div></div>
      ${emptyState('任务不存在或已归档', '请返回任务列表重新选择；归档任务保留审计与幂等记录，不在此视图展示。',
    '<button class="btn" data-go="#/tasks">返回任务列表</button>')}`;
  }

  const tab = store.view.taskTab || 'overview';
  const abnormal = ['TASK_RECONCILING', 'TASK_PAUSED', 'TASK_FAILED'].includes(t.state);
  const tabItems = [
    { key: 'overview', label: '概览' },
    { key: 'steps', label: '步骤与命令', count: t.steps.length },
    { key: 'domain', label: '域与交接', count: store.handoffsOf(t.taskId).length },
    { key: 'handovers', label: '货物交接', count: t.handovers.length },
    { key: 'callbacks', label: '回传', count: t.callbacks.length },
    { key: 'api', label: '接口与审计' },
  ];

  const reasonTone = t.state === 'TASK_RECONCILING' || t.state === 'TASK_FAILED' ? 'danger' : 'warn';
  const exceptionPanel = abnormal && t.reason ? notice(reasonTone, `${esc(t.reason.code)} · ${esc(t.reason.subject || '')}`,
    `<div>${esc(t.reason.message)}</div>
     <div class="hstack mt10">
       <button class="btn sm" data-act="evidence">查询执行证据（QueryExecution）</button>
       ${store.can('takeover.request') ? '<button class="btn sm danger" data-act="takeover">发起人工接管</button>' : ''}
       <button class="btn sm ghost" data-go="#/alarms">关联告警</button>
     </div>`) : '';

  const demoPanel = t._demo ? notice('', '流程演示 · 可在本页逐步推进',
    `当前 ${t.state} / wmsStatus=<span class="mono">${esc(t.wmsStatus.state)}</span>，已推进 ${t._demoIndex || 0}/6。
     点击右上「推进模拟」按 02 §2 生命周期依次进入 READY → ASSIGNED → RUNNING(load/move/unload) → SUCCEEDED，并生成 Outbox 回传事件。`) : '';

  return `
  <div class="page-head">
    <div>
      <h1>${esc(t.externalTaskId)} ${taskStateBadge(t.state)} ${wmsBadge(t.wmsStatus.state)}</h1>
      <div class="sub">
        <span class="mono">${esc(t.taskId)}</span> · 来源 ${esc(t.sourceId)} / ${esc(t.clientId)}
        · 优先级 ${esc(PRIORITY_LABEL[t.priorityClass] || '—')} · 车辆 ${esc(t.vehicleId || '未分配')}
        · taskVersion v${t.taskVersion}
      </div>
    </div>
    <div class="head-actions">${actionButtons(store, t)}</div>
  </div>

  ${exceptionPanel}
  ${demoPanel ? `<div class="mt10">${demoPanel}</div>` : ''}

  <div class="section mt14">
    ${flow(flowNodes(t))}
  </div>

  <div class="mt14">
    ${tabs(tabItems, tab, 'tasktab')}
    <div id="taskTabContent">${tabContent(store, t, tab)}</div>
  </div>`;
}

function showEvidence(store, t) {
  const cmd = t.commands[t.commands.length - 1];
  if (!cmd) { toast('无命令', '任务尚未产生设备命令', 'warn'); return; }
  const reply = {
    evidence: {
      commandId: cmd.commandId,
      protocolRef: cmd.protocolRef,
      state: cmd.execState,
      observedAt: fullTs(new Date()),
      evidenceSource: 'rcs-vda5050',
      reason: t.reason ? { code: t.reason.code, subject: t.reason.subject, message: t.reason.message } : null,
    },
    snapshot: {
      session: { deviceId: cmd.deviceId, sessionGeneration: 77 },
      observedAt: fullTs(new Date(Date.now() - 6 * 60000)),
      mode: 'OPERATING_MODE_MANUAL',
      socPercent: 42,
      load: { state: 'PRESENT', load: { loadId: t.load.loadId, loadType: t.load.loadType } },
      faults: [{ code: 'FORK_NOT_CONFIRMED', subject: 'forkControl', message: '货叉侧移到位信号超时' }],
    },
  };
  openModal({
    title: `执行证据查询 · ${cmd.commandId}`,
    wide: true,
    body: `${notice('warn', '结果未知不等于失败', '证据缺失时保留资源保护与授权，不自动释放；确认未执行且旧命令无法生效后，才允许按新 ID 重新派发。')}
      <div class="mt10">${jsonBlock(reply, { label: 'gRPC RobotAdapter.QueryExecution Reply（示例）', method: 'gRPC' })}</div>`,
    footer: '<button class="btn ghost" data-close>关闭</button><button class="btn" id="copyEv">复制证据</button>',
    onMount: (wrap) => {
      wrap.querySelector('#copyEv').addEventListener('click', () => {
        navigator.clipboard?.writeText(JSON.stringify(reply, null, 2));
        toast('已复制（演示）', '真实产品应登记证据导出审计', 'ok');
      });
    },
  });
}

function openTakeoverModal(store, t) {
  openModal({
    title: `发起人工接管 · ${t.externalTaskId}`,
    body: `${notice('warn', '接管影响', `<ul><li>车辆 ${esc(t.vehicleId || '—')} 派发门禁关闭，新分配停止</li><li>相关资源容量保留，不自动释放</li><li>现场确认后由调度员给出继续 / 补偿 / 结束结论</li></ul>`)}
      <div class="field mt10"><label>接管原因（写入审计）</label>
      <input type="text" id="tkReason" value="${esc(t.reason ? t.reason.message : '调度员发起人工接管')}"></div>
      <div class="field"><label>范围</label><input type="text" value="${esc(t.vehicleId || t.taskId)}（车辆）" disabled></div>`,
    footer: '<button class="btn ghost" data-close>取消</button><button class="btn danger" id="tkOk">发起接管并冻结</button>',
    onMount: (wrap) => {
      wrap.querySelector('#tkOk').addEventListener('click', () => {
        if (!store.can('takeover.request')) { toast('403', '当前角色无 takeover.request 权限', 'danger'); return; }
        const reason = wrap.querySelector('#tkReason').value || '人工接管';
        const tk = store.startTakeover({ scopeType: 'vehicle', scopeId: t.vehicleId || t.taskId, reason, taskId: t.taskId });
        wrap.remove();
        toast('接管已发起', `${tk.takeoverId} · PREPARED`, 'warn');
        store.navigate(`#/takeover/${tk.takeoverId}`);
      });
    },
  });
}

export function mount(root, store, params) {
  const t = store.task(params.taskId);
  if (!t) return;

  root.querySelectorAll('[data-tasktab]').forEach((el) => {
    el.addEventListener('click', () => {
      const key = el.getAttribute('data-tasktab');
      store.view.taskTab = key;
      root.querySelectorAll('[data-tasktab]').forEach((x) => x.classList.toggle('active', x === el));
      const box = root.querySelector('#taskTabContent');
      if (box) box.innerHTML = tabContent(store, t, key);
      bindContent(box, store, t);
    });
  });
  bindContent(root.querySelector('#taskTabContent'), store, t);

  root.querySelectorAll('[data-act]').forEach((btn) => {
    btn.addEventListener('click', async () => {
      const act = btn.getAttribute('data-act');
      if (act === 'advance') {
        const r = store.demoNext(t.taskId);
        if (r.done) toast('流程已完成', '任务已 SUCCEEDED，回传事件见「回传」页签', 'ok');
        else toast(`已推进：${r.step.title}`, r.step.desc, 'ok');
      }
      if (act === 'evidence') showEvidence(store, t);
      if (act === 'takeover') openTakeoverModal(store, t);
      if (act === 'cancel') {
        const ok = await confirmDialog({
          title: `取消任务 ${t.externalTaskId}？`,
          message: '控制台取消走管理路由 POST /tasks/{id}/control（task.control + expectedTaskVersion + reason + operationId），不走 WMS V2.13 入口。等待态直接取消；执行中先转 CANCELING。',
          confirmText: '提交取消',
          tone: 'danger',
          needPerm: 'task.control',
          session: store,
        });
        if (!ok) return;
        if (!store.can('task.control')) { toast('403', '当前角色无 task.control 权限', 'danger'); return; }
        const r = store.cancelTask(t.taskId);
        toast(r.ok ? '已取消' : '业务拒绝', r.msg, r.ok ? 'ok' : 'danger');
      }
      if (act === 'archive') {
        const ok = await confirmDialog({
          title: `归档任务 ${t.externalTaskId}？`,
          message: '仅已确认终态、无未决指令与资源占用的任务可 ARCHIVE；归档后从活动视图移除，保留审计与幂等记录。',
          confirmText: '归档',
          needPerm: 'task.archive',
          session: store,
        });
        if (!ok) return;
        if (!store.can('task.archive')) { toast('403', '当前角色无 task.archive 权限', 'danger'); return; }
        const r = store.archiveTask(t.taskId);
        toast(r.ok ? '已归档' : '拒绝', r.msg, r.ok ? 'ok' : 'danger');
        if (r.ok) store.navigate('#/tasks');
      }
      if (act === 'pause') {
        const r = store.pauseTask(t.taskId);
        toast(r.ok ? '已提交暂停' : '拒绝', r.msg, r.ok ? 'ok' : 'danger');
      }
      if (act === 'resume') {
        const r = store.resumeTask(t.taskId);
        toast(r.ok ? '已提交恢复' : '拒绝', r.msg, r.ok ? 'ok' : 'danger');
      }
      if (act === 'priority') {
        const r = store.changePriority(t.taskId, t.priorityClass === 'TASK_PRIORITY_HIGH' ? 'TASK_PRIORITY_NORMAL' : 'TASK_PRIORITY_HIGH');
        toast(r.ok ? '优先级已提交' : '拒绝', r.msg, r.ok ? 'ok' : 'danger');
      }
    });
  });
}

function bindContent(box, store, t) {
  if (!box) return;
  box.querySelectorAll('[data-go]').forEach((el) => el.addEventListener('click', () => store.navigate(el.getAttribute('data-go'))));
  box.querySelectorAll('[data-cmd]').forEach((el) => {
    el.addEventListener('click', () => {
      const cmd = t.commands.find((c) => c.commandId === el.getAttribute('data-cmd'));
      if (!cmd) return;
      openModal({
        title: `命令 ${cmd.commandId}`,
        wide: true,
        body: `${jsonBlock({
          commandId: cmd.commandId,
          attemptNo: cmd.attemptNo,
          target: { deviceId: cmd.deviceId, sessionGeneration: 77 },
          actionType: cmd.actionType,
          disposition: cmd.disposition,
          protocolRef: cmd.protocolRef,
          executionState: cmd.execState,
          evidence: cmd.evidence,
        }, { label: 'SendCommand / QueryExecution 摘要（示例字段）', method: 'gRPC' })}`,
        footer: '<button class="btn ghost" data-close>关闭</button>',
      });
    });
  });
}
