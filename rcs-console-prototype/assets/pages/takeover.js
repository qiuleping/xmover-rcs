// 人工接管工作台：发起 → 现场确认 → 恢复核对 → 关闭
import {
  card, table, badge, kv, notice, apiPanel, flow, esc, toast, openModal, confirmDialog,
  timeline, emptyState, releaseBadge, outcomeBadge,
} from '../ui.js';

export const meta = {
  title: '人工接管',
  group: '运营',
  subtitle: '接管期间关闭新分配并冻结授权；现场确认模式与载荷后，由调度员给出继续 / 补偿 / 结束结论。',
};

const p2 = (n) => String(n).padStart(2, '0');
function ts(d) {
  if (!d) return '—';
  const x = d instanceof Date ? d : new Date(d);
  return `${p2(x.getMonth() + 1)}-${p2(x.getDate())} ${p2(x.getHours())}:${p2(x.getMinutes())}:${p2(x.getSeconds())}`;
}

const STATE_LABEL = {
  PREPARED: ['已冻结·待现场确认', 'warn'],
  ACTIVE: ['现场已接管', 'danger'],
  CLOSED: ['已关闭', 'ok'],
};

function tkBadge(state) {
  const [label, tone] = STATE_LABEL[state] || [state, ''];
  return badge(label, tone);
}

function steps(t, store) {
  const idx = t.state === 'PREPARED' ? 0 : t.state === 'ACTIVE' ? 1 : 3;
  return flow([
    { name: '发起并冻结', meta: '关闭新分配 / 保留容量', state: idx > 0 ? 'done' : 'active' },
    { name: '现场确认接管', meta: '模式 / 位置 / 载荷 / 在途命令', state: idx > 1 ? 'done' : idx === 1 ? 'active' : '' },
    { name: '恢复核对', meta: '任务 / 货物 / 设备 / 地图', state: idx > 1 ? 'done' : '' },
    { name: '重新授权', meta: '按原阶段恢复或结束', state: t.state === 'CLOSED' ? 'done' : '' },
  ]);
}

function listView(store) {
  const canRequest = store.can('takeover.request');
  const vehicles = store.vehicles.filter((v) => v.agvState !== 'offline');
  return `
    <div class="page-head">
      <div>
        <h1>人工接管</h1>
        <div class="sub">${esc(meta.subtitle)}</div>
      </div>
      <div class="head-actions">
        <button class="btn ghost" data-go="#/tasks">待对账任务</button>
        <button class="btn" data-go="#/fleet/vehicles">车辆列表</button>
      </div>
    </div>
    ${notice('', '接管是流程能力，不是单按钮操作', '依据 04 §4：发起后先冻结；现场确认进入约定模式才移交控制责任；恢复前必须核对未完成任务、载荷、设备反馈与地图版本。当前仓库无接管实体与接口，本页为流程原型。')}

    ${store.takeovers.filter((t) => t.state !== 'CLOSED').map((t) => notice('warn', `进行中的接管：${esc(t.takeoverId)}`,
    `${esc(t.scopeType)}:${esc(t.scopeId)} · ${esc(t.state)} <a data-go="#/takeover/${esc(t.takeoverId)}">进入工作台 →</a>`)).join('')}

    <div class="grid side section mt14">
      ${card({
    title: '发起人工接管',
    hint: '需 takeover.request',
    body: `<div class="form-grid">
        <div class="field"><label>范围类型</label>
          <select id="tkScope" ${canRequest ? '' : 'disabled'}>
            <option value="vehicle">车辆</option>
            <option value="area">区域 / 通道</option>
            <option value="facility">设施</option>
          </select>
        </div>
        <div class="field"><label>对象</label>
          <select id="tkObject" ${canRequest ? '' : 'disabled'}>
            ${vehicles.map((v) => `<option value="${esc(v.vehicleId)}" data-type="vehicle">${esc(v.vehicleId)} · ${esc(v.name)}${v.taskId ? ` · ${esc(v.taskId)}` : ''}</option>`).join('')}
            <option value="F1-B / NARROW-01" data-type="area">F1-B / NARROW-01（区域）</option>
            <option value="LIFT-F1F2-02" data-type="facility">LIFT-F1F2-02（电梯）</option>
          </select>
        </div>
      </div>
      <div class="field"><label>接管原因（写入审计与告警）</label>
        <textarea id="tkReason" rows="3" ${canRequest ? '' : 'disabled'}>货叉动作结果未知，需现场核实载荷与位置</textarea>
      </div>
      <div class="hstack">
        <button class="btn danger ${canRequest ? '' : 'disabled'}" id="tkStart" ${canRequest ? '' : 'title="需要 takeover.request"'}>发起接管并冻结</button>
        <span class="tiny muted-2">冻结后：新分配关闭、授权保留、状态未知资源继续保护</span>
      </div>`,
  })}
      <div class="vstack" style="gap:12px">
        ${card({
    title: '接管前后检查清单',
    body: `<div class="steps">
          ${[
      ['冻结范围', '车辆、区域或设施及其影响的共享资源'],
      ['现场确认', '已进入约定模式；记录位置、载荷、工位、在途命令'],
      ['恢复核对', '未完成任务、货物位置、设备反馈、地图与版本'],
      ['结论与审计', '继续 / 补偿 / 结束，各留业务结论与操作人'],
    ].map(([t, d], i) => `<div class="step-row ${i === 0 ? 'active' : ''}">
        <div class="step-idx">${i + 1}</div><div><div class="s-title">${esc(t)}</div><div class="s-desc">${esc(d)}</div></div></div>`).join('')}
        </div>`,
  })}
        ${card({
    title: '权限说明',
    body: `<div class="tiny muted" style="line-height:1.9">
      发起：<span class="mono">takeover.request</span>（调度员）<br>
      现场确认与恢复：<span class="mono">takeover.confirm</span>（现场负责人）<br>
      资源解冻需再次确认物理状态；无法核对的目标继续隔离。</div>`,
  })}
      </div>
    </div>

    ${card({
    title: '接管记录',
    hint: `${store.takeovers.length} 条`,
    flush: true,
    body: table({
      columns: [
        { label: '接管单', render: (t) => `<a class="mono" data-go="#/takeover/${esc(t.takeoverId)}">${esc(t.takeoverId)}</a>` },
        { label: '范围', render: (t) => `<span class="mono tiny">${esc(t.scopeType)}</span><div class="sub mono">${esc(t.scopeId)}</div>` },
        { label: '原因', render: (t) => `<span class="small">${esc(t.reason)}</span>` },
        { label: '状态', render: (t) => tkBadge(t.state) },
        { label: '发起', render: (t) => `<span class="tiny mono">${esc(t.requestedBy)}</span><div class="sub mono">${ts(t.requestedAt)}</div>` },
        { label: '现场', render: (t) => `<span class="tiny mono">${esc(t.fieldOperator || '—')}</span><div class="sub mono">${ts(t.fieldConfirmedAt)}</div>` },
        { label: '结论', render: (t) => (t.result ? outcomeBadge(t.result === 'CONTINUE' ? 'CONFIRMED' : t.result === 'FINISH_MANUAL' ? 'CONFIRMED' : 'FAILED') : '—') },
        { label: '关闭', render: (t) => `<span class="tiny mono">${ts(t.closedAt)}</span>` },
      ],
      rows: store.takeovers,
      empty: '暂无接管记录',
      emptyDesc: '发起一次接管后会在此显示完整流程与审计线索',
    }),
  })}`;
}

function detailView(store, t) {
  const task = t.affectedTasks[0] ? store.task(t.affectedTasks[0]) : null;
  const canConfirm = store.can('takeover.confirm');
  const evidence = t.evidence || {};

  return `
  <div class="page-head">
    <div>
      <h1>${esc(t.takeoverId)} ${tkBadge(t.state)}</h1>
      <div class="sub">范围 <span class="mono">${esc(t.scopeType)}:${esc(t.scopeId)}</span> · 发起人 ${esc(t.requestedBy)} · ${ts(t.requestedAt)}</div>
    </div>
    <div class="head-actions">
      ${t.state === 'PREPARED' ? `<button class="btn ${canConfirm ? 'primary' : 'disabled'}" id="confirmField" ${canConfirm ? '' : 'title="需要 takeover.confirm"'}>现场确认已接管</button>` : ''}
      ${t.state === 'ACTIVE' ? `<button class="btn ${canConfirm ? 'primary' : 'disabled'}" id="recoverBtn" ${canConfirm ? '' : 'title="需要 takeover.confirm"'}>恢复核对并关闭</button>` : ''}
      ${t.state === 'CLOSED' ? badge('流程已关闭', 'ok') : ''}
      <button class="btn ghost" data-go="#/takeover">返回列表</button>
    </div>
  </div>

  ${notice(t.state === 'PREPARED' ? 'warn' : t.state === 'ACTIVE' ? 'danger' : 'ok', '接管原因', esc(t.reason))}

  <div class="section mt14">${steps(t, store)}</div>

  <div class="grid side mt14">
    <div class="vstack" style="gap:12px">
      ${card({
    title: '现场证据',
    hint: '记录车辆、位置、载荷、设备与在途命令',
    body: Object.keys(evidence).length ? kv([
      ['运行模式', `<span class="mono">${esc(evidence.mode || '—')}</span>`],
      ['位置', esc(evidence.pose || '—')],
      ['载荷', esc(evidence.load || '—')],
      ['活动订单', `<span class="mono">${esc(evidence.activeOrder || '—')}</span>`],
      ['在途命令', `<span class="mono">${esc(evidence.command || '—')}</span>`],
      ['现场人员', `<span class="mono">${esc(t.fieldOperator || '—')}</span>`],
    ]) : emptyState('尚未现场确认', '等待现场人员核对并提交模式、位置、载荷与在途命令'),
  })}

      ${card({
    title: '受影响任务与资源',
    flush: true,
    body: `${table({
      compact: true,
      columns: [
        { label: '任务', render: (id) => `<a class="mono" data-go="#/tasks/${esc(id)}">${esc(id)}</a>` },
        { label: '状态', render: (id) => { const x = store.task(id); return x ? badge(x.state.replace('TASK_', ''), x.state === 'TASK_PAUSED' ? 'warn' : 'info', 'mono') : '—'; } },
        { label: 'WMS 投影', render: (id) => { const x = store.task(id); return x ? `<span class="mono tiny">${esc(x.wmsStatus.state)}</span>` : '—'; } },
      ],
      rows: t.affectedTasks,
    })}
      <div class="divider"></div>
      <div class="tiny muted">冻结资源：${t.frozenResources.map((r) => `<span class="mono">${esc(r)}</span>`).join('、') || '—'}</div>`,
  })}

      ${card({
    title: '审计线索',
    hint: '接管全流程需可追溯',
    body: timeline([
      { title: '发起接管并冻结', time: ts(t.requestedAt), desc: `操作人 ${esc(t.requestedBy)} · 原因：${esc(t.reason)}`, tone: 'warn' },
      ...(t.fieldConfirmedAt ? [{ title: '现场确认接管', time: ts(t.fieldConfirmedAt), desc: `现场人员 ${esc(t.fieldOperator)} · 模式 ${esc(t.evidence.mode || 'MANUAL')}`, tone: 'danger' }] : []),
      ...(t.closedAt ? [{ title: '恢复并关闭', time: ts(t.closedAt), desc: `结论 ${esc(t.result)}${t.note ? ` · ${esc(t.note)}` : ''}`, tone: 'ok' }] : []),
    ]),
  })}
    </div>

    <div class="vstack" style="gap:12px">
      ${card({
    title: '接管期间的调度约束',
    body: `<ul class="small" style="margin:0;padding-left:18px;color:var(--muted);line-height:1.95">
      <li>关闭该车辆 / 区域的新分配，已发放未执行的授权冻结保留</li>
      <li>状态未知的物理资源继续保护，不因接管自动释放</li>
      <li>任务不可取消或改优先级，除非现场结论为结束</li>
      <li>域内其他独立资源可继续调度（区域接管时按影响范围收敛）</li>
      <li>恢复必须核对地图版本与车型能力，避免旧版车辆进入新拓扑</li>
    </ul>`,
  })}
      ${task ? card({
    title: '关联任务摘要',
    right: `<button class="btn sm ghost" data-go="#/tasks/${esc(task.taskId)}">详情</button>`,
    body: kv([
      ['任务', `<span class="mono">${esc(task.externalTaskId)}</span>`],
      ['内部状态', badge(task.state.replace('TASK_', ''), 'info', 'mono')],
      ['当前步骤', esc((task.steps.find((s) => s.stepId === task.currentStepId) || {}).title || '—')],
      ['阻塞原因', esc(task.reason ? task.reason.code : '—')],
      ['版本组合', `<span class="mono tiny">${esc(task.versions.releaseId)} / ${esc(task.versions.mapVersion || task.versions.mapRevision)}</span>`],
    ]),
  }) : ''}
      ${t.state === 'CLOSED' ? card({
    title: '接管结论',
    body: kv([
      ['结论', t.result === 'CONTINUE' ? '继续执行（重新授权后续动作）' : t.result === 'FINISH_MANUAL' ? '现场确认完成（finished_manual）' : '结束任务'],
      ['说明', esc(t.note || '—')],
      ['关闭时间', `<span class="mono">${ts(t.closedAt)}</span>`],
    ]),
  }) : ''}
    </div>
  </div>

  <div class="section mt14">${apiPanel([
    { path: 'gRPC TaskControl.ControlTask(PAUSE/RESUME)', status: 'grpc', note: '任务级暂停/恢复存在；不覆盖设备接管语义' },
    { path: 'gRPC DeviceEvents.ReportControlEvent(modeOrFault)', status: 'grpc', note: '设备模式与故障证据上报存在，但无人工接管编排' },
    { path: 'POST /vehicles/{id}/takeover · /takeover/{id}/confirm · /recover', status: 'none', note: '无接管实体、状态机与接口（04 §4 仅流程描述）' },
    { path: 'GET /api/v1/sites/{siteId}/ops/audit', status: 'existing', note: '现有：接管操作可复用审计查询（若落 RecordAudit）' },
  ])}</div>`;
}

export function render(store, params) {
  if (params.rest && params.rest[0]) {
    const t = store.takeover(decodeURIComponent(params.rest[0]));
    if (!t) return emptyState('接管单不存在', '请返回列表重新选择');
    return detailView(store, t);
  }
  return listView(store);
}

export function mount(root, store, params) {
  if (params.rest && params.rest[0]) {
    const t = store.takeover(decodeURIComponent(params.rest[0]));
    if (!t) return;

    root.querySelector('#confirmField')?.addEventListener('click', () => {
      if (!store.can('takeover.confirm')) { toast('403', '当前角色无 takeover.confirm 权限', 'danger'); return; }
      openModal({
        title: `现场确认接管 · ${t.takeoverId}`,
        body: `
          ${notice('warn', '确认后控制责任移交现场', '请先确认设备已进入约定模式，并记录位置、载荷与在途命令；状态未知资源继续保护。')}
          <div class="form-grid mt10">
            <div class="field"><label>运行模式</label>
              <select id="evMode"><option>AUTOMATIC</option><option selected>MANUAL</option><option>FAULTED</option></select>
            </div>
            <div class="field"><label>现场人员</label><input id="evOp" value="field-liu"></div>
            <div class="field"><label>位置</label><input id="evPose" value="F1-A @ (31.9, 12.6) · 最后可信 6 分钟前"></div>
            <div class="field"><label>载荷</label><input id="evLoad" value="PRESENT / TTV7-0004"></div>
          </div>
          <div class="field"><label>在途命令与设备反馈</label>
            <input id="evCmd" value="CMD-9007 attempt2 RESULT_UNKNOWN；货叉到位信号缺失">
          </div>`,
        footer: '<button class="btn ghost" data-close>取消</button><button class="btn primary" id="evOk">确认已接管</button>',
        onMount: (wrap) => {
          wrap.querySelector('#evOk').addEventListener('click', () => {
            const evidence = {
              mode: wrap.querySelector('#evMode').value,
              pose: wrap.querySelector('#evPose').value,
              load: wrap.querySelector('#evLoad').value,
              activeOrder: 'ORD-3307 updateId=0',
              command: wrap.querySelector('#evCmd').value,
              operator: wrap.querySelector('#evOp').value,
            };
            store.confirmFieldTakeover(t.takeoverId, evidence);
            wrap.remove();
            toast('现场已确认接管', '控制责任已移交，资源保护继续', 'warn');
          });
        },
      });
    });

    root.querySelector('#recoverBtn')?.addEventListener('click', () => {
      if (!store.can('takeover.confirm')) { toast('403', '当前角色无 takeover.confirm 权限', 'danger'); return; }
      openModal({
        title: `恢复核对 · ${t.takeoverId}`,
        body: `
          ${notice('', '逐项核对后再关闭', '恢复前需核对未完成任务、载荷、设备反馈与地图版本；结论不同会写入不同的 WMS 状态投影。')}
          <div class="steps mt10">
            ${[
        ['模式恢复自动', '车辆已切回 AUTOMATIC，故障已确认清除'],
        ['载荷与位置核对', '货物位置与任务步骤一致，或已确认需补偿'],
        ['设备反馈', '相关资源实占与设施状态已重新取得可信证据'],
        ['地图与版本', '车辆地图版本与激活版本兼容'],
      ].map(([t1, d], i) => `<label class="step-row" style="cursor:pointer">
          <div class="step-idx">${i + 1}</div>
          <div><div class="s-title">${esc(t1)}</div><div class="s-desc">${esc(d)}</div></div>
          <div><input type="checkbox" class="chk" style="width:auto"></div>
        </label>`).join('')}
          </div>
          <div class="field mt10"><label>结论</label>
            <select id="recResult">
              <option value="FINISH_MANUAL">现场确认完成（finished_manual，货物已就位）</option>
              <option value="CONTINUE">继续执行（重新授权后续动作）</option>
              <option value="END">结束任务（cancel）</option>
            </select>
          </div>
          <div class="field"><label>核对说明</label>
            <textarea id="recNote" rows="2">现场确认货物已放入 RACK-12，货叉归位，误差在允许范围。</textarea>
          </div>
          <div id="recWarn" class="tiny" style="color:#fca5a5"></div>`,
        footer: '<button class="btn ghost" data-close>取消</button><button class="btn primary" id="recOk">关闭接管并恢复调度</button>',
        onMount: (wrap) => {
          wrap.querySelector('#recOk').addEventListener('click', () => {
            const checks = [...wrap.querySelectorAll('.chk')];
            if (!checks.every((c) => c.checked)) {
              wrap.querySelector('#recWarn').textContent = '请逐项勾选核对项后再提交。';
              return;
            }
            store.recoverTakeover(t.takeoverId, {
              result: wrap.querySelector('#recResult').value,
              note: wrap.querySelector('#recNote').value,
            });
            wrap.remove();
            toast('接管已关闭', '受影响区域重新授权，结论已写入审计与回传', 'ok');
          });
        },
      });
    });
    return;
  }

  root.querySelector('#tkStart')?.addEventListener('click', async () => {
    if (!store.can('takeover.request')) { toast('403', '当前角色无 takeover.request 权限', 'danger'); return; }
    const scopeSel = root.querySelector('#tkScope');
    const objSel = root.querySelector('#tkObject');
    const reason = root.querySelector('#tkReason').value.trim() || '调度员发起人工接管';
    const scopeType = scopeSel.value;
    const scopeId = objSel.value;
    const ok = await confirmDialog({
      title: '确认发起人工接管？',
      message: `范围 ${scopeType}:${scopeId}。将关闭相关新分配并冻结授权，等待现场确认。`,
      confirmText: '发起接管',
      tone: 'danger',
      needPerm: 'takeover.request',
      session: store,
    });
    if (!ok) return;
    const taskId = scopeType === 'vehicle' ? (store.vehicle(scopeId)?.taskId || null) : null;
    const t = store.startTakeover({ scopeType, scopeId, reason, taskId });
    toast('接管已发起', `${t.takeoverId} · PREPARED`, 'warn');
    store.navigate(`#/takeover/${t.takeoverId}`);
  });
}
