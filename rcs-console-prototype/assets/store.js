// 原型状态与模拟业务动作。
// 说明：这里的“调度”“发布”“接管”等均为前端模拟的状态机，不调用任何后端接口。
// 状态与字段命名对齐 proto / V2.13 文档，便于后续与真实接口替换。

import * as M from './mock.js';

const clone = (v) => JSON.parse(JSON.stringify(v));

function newId(prefix, seq) {
  const d = new Date();
  return `${prefix}-${d.getFullYear()}${String(d.getMonth() + 1).padStart(2, '0')}${String(d.getDate()).padStart(2, '0')}-${String(seq).padStart(4, '0')}`;
}

class Store {
  constructor() {
    this.site = { ...M.SITE };
    this.roles = M.ROLES;
    this.permissions = M.PERMISSIONS;
    this.roleId = localStorage.getItem('rcs-proto-role') || 'dispatcher';

    this.tasks = clone(M.TASKS);
    this.vehicles = clone(M.VEHICLES).map((v) => ({
      ...v,
      charge: M.VEHICLE_CHARGE[v.vehicleId] || { state: 'IDLE', protectThreshold: 18, dispatchable: v.dispatchEnabled, decision: '—' },
    }));
    this.facilities = clone(M.FACILITIES).map((f) => ({
      ...f,
      queue: M.CHARGER_QUEUES[f.facilityId] || null,
    }));
    this.alarms = clone(M.ALARMS);
    this.drafts = clone(M.DRAFTS);
    this.releases = clone(M.RELEASES);
    this.policies = clone(M.POLICIES);
    this.audit = clone(M.AUDIT);
    this.outbox = clone(M.OUTBOX);
    this.health = { ...M.HEALTH };
    this.domains = clone(M.DOMAINS);
    this.dependencies = clone(M.DEPENDENCIES);
    this.wmsClients = clone(M.WMS_CLIENTS);
    this.wmsConfig = clone(M.WMS_CONFIG);
    this.callbackFeed = clone(M.CALLBACK_FEED);
    this.takeovers = clone(M.TAKEOVERS);
    this.resources = clone(M.RESOURCES);
    this.waits = clone(M.WAITS);
    this.domainHandoffs = clone(M.DOMAIN_HANDOFFS);
    this.outboxEvents = clone(M.OUTBOX_EVENTS);
    this.layoutReceipts = clone(M.LAYOUT_RECEIPTS);
    this.decisions = clone(M.DECISIONS);
    this.production = clone(M.PRODUCTION);
    this.events = [];
    this.seq = 30;

    // 演示与页面局部状态
    this.view = {
      taskTab: 'overview', mapTab: 'drafts', alarmTab: 'active', systemTab: 'services',
      fleetTab: 'vehicles', wmsTab: 'overview', wmsSample: 'publish',
    };
    this.selectedDraftId = 'D-0042';
    this.demo = { taskId: null, index: 0, running: false };
    this.expectedActiveBaseline = this.site.activeActivationId;
    this.lastOperation = null;

    this.listeners = new Set();
    this.addEvent('system', '原型载入', '全部数据为前端模拟，非真实站点数据', 'info');
  }

  // ---------- 基础 ----------
  subscribe(fn) { this.listeners.add(fn); return () => this.listeners.delete(fn); }
  emit() { this.listeners.forEach((fn) => fn()); }
  navigate(hash) {
    if (location.hash === hash) { this.emit(); return; }
    location.hash = hash;
  }
  role() { return this.roles.find((r) => r.roleId === this.roleId) || this.roles[0]; }
  setRole(id) {
    this.roleId = id;
    try { localStorage.setItem('rcs-proto-role', id); } catch (e) { /* 演示站点忽略存储异常 */ }
    this.addEvent('system', `切换角色为「${this.role().name}」`, '页面按钮按权限即时收敛', 'info');
    this.emit();
  }
  can(perm) { return this.role().perms.includes(perm); }
  permLabel(perm) { return (this.permissions.find((p) => p.code === perm) || {}).label || perm; }

  task(id) { return this.tasks.find((t) => t.taskId === id); }
  vehicle(id) { return this.vehicles.find((v) => v.vehicleId === id); }
  facility(id) { return this.facilities.find((f) => f.facilityId === id); }
  alarm(id) { return this.alarms.find((a) => a.alarmId === id); }
  draft(id) { return this.drafts.find((d) => d.draftId === id); }
  release(id) { return this.releases.find((r) => r.activationId === id); }
  policy(kind) { return this.policies.find((p) => p.kind === kind); }
  takeover(id) { return this.takeovers.find((t) => t.takeoverId === id); }
  activeTakeover() { return this.takeovers.find((t) => t.state !== 'CLOSED'); }
  resource(id) { return this.resources.find((r) => r.resourceId === id); }
  domain(id) { return this.domains.find((d) => d.domainId === id); }
  handoffsOf(taskId) { return this.domainHandoffs.filter((h) => h.taskId === taskId); }
  stuckHandoffs() { return this.domainHandoffs.filter((h) => h.state !== 'COMMITTED' && h.state !== 'ABORTED'); }
  outboxEvent(id) { return this.outboxEvents.find((e) => e.eventId === id); }

  // 数据范围（Q10）：一期站点级 + 区域级只读范围；写动作高危的接管/冻结要求域归属。
  dataScope(roleId = this.roleId) {
    const map = {
      dispatcher: { type: 'domain', label: 'F1 A 区、F1 B 区（D-F1A/D-F1B）', ids: ['D-F1A', 'D-F1B'] },
      ops: { type: 'site', label: '全站点（设备与链路）', ids: [this.site.siteId] },
      field: { type: 'area', label: '现场区域 F1-B / NARROW-01', ids: ['F1-B/NARROW-01'] },
      admin: { type: 'site', label: '全站点', ids: [this.site.siteId] },
      viewer: { type: 'site', label: '全站点只读', ids: [this.site.siteId] },
    };
    return map[roleId] || { type: 'site', label: '全站点', ids: [this.site.siteId] };
  }

  // 控制台任务控制走管理路由（待建），返回 OperationView 形状而非 V2.13 信封。
  newOperation(action, taskId) {
    this.lastOperation = {
      operationId: `OP-${this.seq++}`, action, taskId,
      state: 'ACCEPTED', acceptedAt: new Date(), appliedAt: null,
      principalId: `operator:${this.roleId}`,
    };
    return this.lastOperation;
  }
  finishOperation(state = 'SUCCEEDED') {
    if (!this.lastOperation) return null;
    this.lastOperation.state = state;
    this.lastOperation.appliedAt = new Date();
    return this.lastOperation;
  }

  addEvent(kind, title, desc = '', tone = 'info') {
    this.events.unshift({ at: new Date(), kind, title, desc, tone });
    if (this.events.length > 40) this.events.pop();
  }

  addAudit(action, objectKey, result = 'ok', detail = '') {
    this.audit.unshift({
      auditId: `A-${9000 + this.seq}`, requestId: Math.random().toString(16).slice(2, 12),
      principalId: `operator:${this.roleId}`, action, objectKey,
      result, occurredAt: new Date(), detail,
    });
  }

  // ---------- 任务控制（管理路由 POST /tasks/{id}/control，返回 OperationView） ----------
  cancelTask(taskId) {
    const t = this.task(taskId);
    if (!t) return { ok: false, msg: '任务不存在' };
    if (t.state === 'TASK_RUNNING' || t.state === 'TASK_PAUSED') {
      // 02 §2：执行中取消先进入 CANCELING，确认停止/载荷/位置后再终态。
      t.state = 'TASK_CANCELING';
      t.reason = { code: 'CANCEL_REQUESTED', subject: taskId, message: '已请求核心取消：等待车辆停止回执与载荷/位置确认' };
      t.taskVersion += 1;
      t.updatedAt = new Date();
      const op = this.newOperation('CANCEL', taskId);
      this.addAudit('task.control', taskId, 'ok', `CANCEL → CANCELING · operationId=${op.operationId}`);
      this.addEvent('task', `任务 ${t.externalTaskId} 进入 CANCELING`, '等待车辆停止回执；结果未知时转 RECONCILING', 'warn');
      this.emit();
      return { ok: true, msg: '已提交取消（OperationView=APPLYING）；确认停止后进入 CANCELED' };
    }
    if (!['TASK_ACCEPTED', 'TASK_READY', 'TASK_WAITING_DEPENDENCY', 'TASK_CANCELING'].includes(t.state)) {
      return { ok: false, msg: `当前状态 ${t.state} 不允许取消` };
    }
    t.state = 'TASK_CANCELED';
    t.wmsStatus = { ...t.wmsStatus, state: 'cancel', operationAt: new Date() };
    t.taskVersion += 1;
    t.updatedAt = new Date();
    t.reason = { code: 'CANCELED', subject: taskId, message: '由调度员经管理路由取消（携带 reason 与 expectedTaskVersion）' };
    t.steps = t.steps.map((s) => (['WAITING', 'RUNNING', 'CANCELING'].includes(s.state) ? { ...s, state: 'CANCELED' } : s));
    const op = this.newOperation('CANCEL', taskId);
    this.finishOperation();
    this.pushCallback(t, 'statusChanged');
    this.addAudit('task.control', taskId, 'ok', `CANCEL · operationId=${op.operationId} · expectedTaskVersion=${t.taskVersion}`);
    this.addEvent('task', `任务 ${t.externalTaskId} 已取消`, '管理路由取消，审计主体为人员（operator）', 'warn');
    this.emit();
    return { ok: true, msg: '已取消（OperationView=SUCCEEDED）' };
  }

  changePriority(taskId, cls) {
    const t = this.task(taskId);
    if (!t) return { ok: false, msg: '任务不存在' };
    if (!['TASK_ACCEPTED', 'TASK_READY', 'TASK_WAITING_DEPENDENCY'].includes(t.state)) {
      return { ok: false, msg: '仅 WAIT 状态任务可调整优先级' };
    }
    t.priorityClass = cls;
    if (cls === 'TASK_PRIORITY_NONE') {
      t.reason = { code: 'PRIORITY_NONE', subject: taskId, message: '优先级 none：保持 wait，不进入可分配队列' };
    } else {
      t.reason = null;
      t.state = 'TASK_READY';
    }
    t.taskVersion += 1;
    t.updatedAt = new Date();
    const op = this.newOperation('CHANGE_PRIORITY', taskId);
    this.finishOperation();
    this.addAudit('task.control', taskId, 'ok', `CHANGE_PRIORITY → ${cls} · operationId=${op.operationId}`);
    this.addEvent('task', `任务 ${t.externalTaskId} 优先级调整为 ${cls.replace('TASK_PRIORITY_', '')}`, '管理路由控制，携带 expectedTaskVersion', 'info');
    this.emit();
    return { ok: true, msg: '优先级已提交（OperationView=SUCCEEDED）' };
  }

  pauseTask(taskId) {
    const t = this.task(taskId);
    if (!t) return { ok: false, msg: '任务不存在' };
    if (t.state !== 'TASK_RUNNING') return { ok: false, msg: '仅执行中任务可暂停' };
    t.state = 'TASK_PAUSED';
    t.reason = { code: 'PAUSED_AT_SAFE_POINT', subject: taskId, message: '核心在安全等待点确认后暂停；占用继续计入容量' };
    t.taskVersion += 1;
    t.updatedAt = new Date();
    const op = this.newOperation('PAUSE', taskId);
    this.finishOperation();
    this.addAudit('task.control', taskId, 'ok', `PAUSE · operationId=${op.operationId}`);
    this.emit();
    return { ok: true, msg: '已暂停：核心在安全等待点确认后生效（OperationView=SUCCEEDED）' };
  }

  resumeTask(taskId) {
    const t = this.task(taskId);
    if (!t) return { ok: false, msg: '任务不存在' };
    if (t.state !== 'TASK_PAUSED') return { ok: false, msg: '仅暂停任务可恢复' };
    t.state = 'TASK_RUNNING';
    t.reason = null;
    t.taskVersion += 1;
    t.updatedAt = new Date();
    const op = this.newOperation('RESUME', taskId);
    this.finishOperation();
    this.addAudit('task.control', taskId, 'ok', `RESUME · operationId=${op.operationId}`);
    this.emit();
    return { ok: true, msg: '已恢复（重查车辆、任务版本与授权）' };
  }

  archiveTask(taskId) {
    const t = this.task(taskId);
    if (!t) return { ok: false, msg: '任务不存在' };
    if (!['TASK_SUCCEEDED', 'TASK_FAILED', 'TASK_CANCELED'].includes(t.state)) {
      return { ok: false, msg: '仅已确认终态且无未决指令的任务可归档' };
    }
    const op = this.newOperation('ARCHIVE', taskId);
    this.addAudit('task.archive', taskId, 'ok', `ARCHIVE · operationId=${op.operationId}`);
    this.tasks = this.tasks.filter((x) => x.taskId !== taskId);
    this.addEvent('task', `任务 ${t.externalTaskId} 已归档`, '保留审计、幂等记录与对账证据', 'info');
    this.emit();
    return { ok: true, msg: '已归档（ARCHIVE）' };
  }

  // ---------- WMS 接入 → 调度 → 执行 → 回传 演示 ----------
  submitWmsTask(payload) {
    const data = payload.Data;
    const actions = data.Tasks.map((a) => ({
      type: a.Type.toUpperCase(), externalStationCode: a.Station, layer: a.Layer, state: 'WAITING',
    }));
    const now = new Date();
    const id = newId('T', this.seq++);
    const task = {
      taskId: id, externalTaskId: data.Id, sourceId: 'WMS-01', clientId: payload.ClientId,
      batchId: null, priorityClass: 'TASK_PRIORITY_NORMAL', taskVersion: 1,
      state: 'TASK_ACCEPTED', currentStepId: 'STEP-01',
      wmsStatus: { state: 'wait', externalStationCode: null, layer: null, vehicleId: null, operationAt: now },
      reason: null, blockedByTaskIds: [],
      createdAt: now, updatedAt: now, dueAt: null,
      vehicleId: null, requestedVehicleId: data.VehicleId || '', machineType: data.MachineType || '',
      versions: { releaseId: this.site.activeActivationId === 'ACT-20261218-0003' ? 'REL-0031' : 'REL-0031', mapRevision: 'F1-A@31', domainRevision: 'D-F1A@3', deviceProfileRevision: 'XQE-201@1.1.0', workflowRevision: 'WF-INBOUND@7', policyRevision: 'POL-2026.12.1' },
      load: { loadId: 'TTV7-NEW', loadType: 'TTV7', massKg: 350 },
      program: { actions },
      steps: [
        { stepId: 'STEP-01', stepKey: 'accept', iteration: 1, title: '受理并固化版本组合', state: 'SUCCEEDED', startedAt: now, endedAt: now, evidence: `幂等键 WMS-01/${data.Id}` },
        { stepId: 'STEP-02', stepKey: 'assign', iteration: 1, title: '选车与首段资源授权', state: 'WAITING' },
        { stepId: 'STEP-03', stepKey: 'load', iteration: 1, title: `${actions[0].externalStationCode} 取货`, state: 'WAITING' },
        { stepId: 'STEP-04', stepKey: 'move', iteration: 1, title: `行驶至 ${actions[1].externalStationCode}`, state: 'WAITING' },
        { stepId: 'STEP-05', stepKey: 'unload', iteration: 1, title: `${actions[1].externalStationCode} 放货与交接`, state: 'WAITING' },
        { stepId: 'STEP-06', stepKey: 'callback', iteration: 1, title: '回传 WMS', state: 'WAITING' },
      ],
      commands: [], handovers: [], callbacks: [], events: [],
      _demo: true, _demoIndex: 0,
    };
    this.tasks.unshift(task);
    this.health.activeTasks += 1;
    this.health.waitingTasks += 1;
    this.addAudit('task.submit', id, 'ok', `externalTaskId=${data.Id}`);
    this.addEvent('wms', `WMS 提交任务 ${data.Id}`, 'SubmitTask 受理，TaskView.state=ACCEPTED，wmsStatus=wait', 'ok');
    this.demo = { taskId: id, index: 0, running: true };
    this.emit();
    return task;
  }

  demoNext(taskId) {
    const t = this.task(taskId);
    if (!t || !t._demo) return { done: true };
    const seq = [
      { state: 'TASK_READY', wms: 'wait', step: 'STEP-02', stepState: 'WAITING', title: '进入候选队列（READY）', desc: '依赖满足、能力与地图可用；记录等待原因，等待选车', tone: 'info' },
      { state: 'TASK_ASSIGNED', wms: 'dispatch', step: 'STEP-02', stepState: 'SUCCEEDED', title: '选定 XQE201-02 并提交首段授权（ASSIGNED）', desc: '同一事务锁定车辆、首段资源与命令意图；dispatchEpoch=41', tone: 'violet' },
      { state: 'TASK_RUNNING', wms: 'load', step: 'STEP-03', stepState: 'RUNNING', title: 'PICK-01 取货执行中（load）', desc: 'CheckCommandPermit 通过 → SendCommand ATTEMPTED → 车端 pick RUNNING', tone: 'ok' },
      { state: 'TASK_RUNNING', wms: 'dispatch', step: 'STEP-04', stepState: 'RUNNING', title: '跨区行驶至 CONV-02', desc: '订单 updateId 递增；位姿上报持续推进，路段授权逐段放行', tone: 'ok' },
      { state: 'TASK_RUNNING', wms: 'unload', step: 'STEP-05', stepState: 'RUNNING', title: 'CONV-02 放货与交接（unload）', desc: '滚筒线工位就绪 → drop 动作 → 交接证据待确认', tone: 'ok' },
      { state: 'TASK_SUCCEEDED', wms: 'finished', step: 'STEP-06', stepState: 'SUCCEEDED', title: '完成并回传 WMS（finished）', desc: '交接 CONFIRMED；Outbox statusChanged 投递成功（IsSuccess=true）', tone: 'ok' },
    ];
    const i = t._demoIndex || 0;
    if (i >= seq.length) return { done: true };
    const s = seq[i];
    t.state = s.state;
    t.wmsStatus = { ...t.wmsStatus, state: s.wms, operationAt: new Date(), vehicleId: i >= 1 ? 'XQE201-02' : null };
    t.taskVersion += 1;
    t.updatedAt = new Date();
    t._demoIndex = i + 1;
    t.currentStepId = s.step;

    t.steps = t.steps.map((st) => {
      if (st.stepId === s.step) {
        return { ...st, state: s.stepState, startedAt: st.startedAt || new Date(), evidence: s.desc };
      }
      if (s.stepState === 'SUCCEEDED' && Number(st.stepId.slice(-2)) < Number(s.step.slice(-2))) {
        return { ...st, state: 'SUCCEEDED', startedAt: st.startedAt || new Date(), endedAt: st.endedAt || new Date() };
      }
      return st;
    });
    if (i === 2) t.program.actions[0].state = 'RUNNING';
    if (i === 3) t.program.actions[0].state = 'SUCCEEDED';
    if (i === 4) t.program.actions[1].state = 'RUNNING';
    if (i === 5) t.program.actions.forEach((a) => { a.state = 'SUCCEEDED'; });
    if (i === 1) {
      t.vehicleId = 'XQE201-02';
      const v = this.vehicle('XQE201-02');
      if (v) { v.taskId = t.taskId; v.agvState = 'work'; v.dispatchEnabled = true; }
      t.commands.push({ commandId: `CMD-${9100 + i}`, attemptNo: 1, deviceId: 'XQE201-02', actionType: 'robotOrder', disposition: 'ATTEMPTED', execState: 'EXECUTION_ACCEPTED', sentAt: new Date(), protocolRef: { protocolVersion: 'VDA 2.1.0', orderId: 'ORD-3401', orderUpdateId: 0 }, evidence: '订单已下发，等待车端受理' });
      this.domainHandoffs.unshift({
        handoffId: `HO-20261218-${70 + i}`, taskId: t.taskId, state: 'PREPARED',
        fromDomainId: 'D-F1A', toDomainId: 'D-F2B', controlVersion: 1,
        entryResourceId: 'F1-A/RAMP-F2', exitResourceId: 'F2-B/CONV-2',
        preparedAt: new Date(), committedAt: null, stuckForMs: 0,
        reason: '演示任务跨域：来源域保留推进权，等待目标域入口授权',
      });
    }
    if (i === 3) {
      const h = this.domainHandoffs.find((x) => x.taskId === t.taskId);
      if (h) { h.state = 'TRANSFERRING'; h.reason = '车辆进入坡道，等待目标域落点等待位确认'; }
    }
    if (i === 4) {
      const h = this.domainHandoffs.find((x) => x.taskId === t.taskId);
      if (h) { h.state = 'COMMITTED'; h.committedAt = new Date(); h.reason = '控制版本递增，目标域取得推进权'; }
    }
    if (i >= 2 && i <= 4) {
      const last = t.commands[t.commands.length - 1];
      if (last) { last.execState = 'EXECUTION_RUNNING'; last.evidence = `orderUpdateId=${Math.max(0, i - 2)}，位姿与动作进度正常`; }
    }
    if (i === 5) {
      const ho = { handoverId: `HO-20261218-00${50 + i}`, stepId: 'STEP-05', loadId: t.load.loadId, fromPointId: 'F1-A/PICK-01', toPointId: 'F1-B/CONV-02', outcome: 'CONFIRMED', occurredAt: new Date(), confirmedLoadPointId: 'F1-B/CONV-02' };
      t.handovers.push(ho);
      t.callbacks.push({ eventId: `EVT-${7900 + i}`, taskVersion: t.taskVersion, type: 'handover', occurredAt: new Date(), delivery: { state: 'DELIVERED', reqId: `${t.externalTaskId}-h0${i}`, attempt: 1, isSuccess: true } });
      this.health.activeTasks = Math.max(0, this.health.activeTasks - 1);
      this.health.runningTasks = Math.max(0, this.health.runningTasks - 1);
      const v = this.vehicle('XQE201-02');
      if (v) { v.taskId = null; v.agvState = 'idle'; }
    }
    this.pushCallback(t, 'statusChanged');
    this.addAudit('task.state', t.taskId, 'ok', `${s.state} / wmsStatus=${s.wms}`);
    this.addEvent('task', `${t.externalTaskId} · ${s.title}`, s.desc, s.tone);
    this.emit();
    return { done: i + 1 >= seq.length, step: s, index: i + 1, total: seq.length };
  }

  pushCallback(task, type) {
    const version = task.taskVersion;
    const eventId = `EVT-${7000 + Math.floor(Math.random() * 900)}`;
    const reqId = `${task.externalTaskId}-${Math.random().toString(16).slice(2, 8)}`;
    task.callbacks.push({
      eventId,
      taskVersion: version, type, occurredAt: new Date(),
      delivery: { state: 'DELIVERED', reqId, attempt: 1, isSuccess: true },
    });
    this.outboxEvents.unshift({
      eventId, destinationId: task.sourceId || 'WMS-01', taskId: task.taskId,
      externalTaskId: task.externalTaskId, type, state: 'DELIVERED', attempt: 1,
      nextRetryAt: null, httpStatus: 200, error: '',
      reqId, reqTime: new Date().toISOString(),
      payload: {
        ReqId: reqId, ClientId: task.clientId === 'WMS-002' ? '300002' : '300001',
        ReqTime: new Date().toISOString().slice(0, 19),
        Data: {
          Id: task.externalTaskId, Status: task.wmsStatus.state,
          Station: task.wmsStatus.externalStationCode, Layer: task.wmsStatus.layer,
          VehicleId: task.wmsStatus.vehicleId, OpTime: new Date().toISOString().slice(0, 19),
        },
      },
    });
    this.outbox.totalPending += 1;
    this.health.outboxPending = this.outbox.totalPending;
  }

  // ---------- 地图：校验 / 修复 / 发布 / 排空 / 回退 ----------
  validateDraft(draftId) {
    const d = this.draft(draftId);
    if (!d) return { ok: false, msg: '草稿不存在' };
    const blockers = d.issues.filter((i) => i.severity === 'SEVERITY_BLOCKING');
    d.validatedRevision = d.draftRevision;
    d.validationState = blockers.length ? 'failed' : 'passed';
    d.lastValidation = { at: new Date(), blockers: blockers.length };
    this.addAudit('map.validate', `${draftId}@${d.draftRevision}`, blockers.length ? 'failed' : 'ok', `SEVERITY_BLOCKING ${blockers.length} 项`);
    this.addEvent('map', `草稿 ${draftId} 校验${blockers.length ? '未通过' : '通过'}`, `draftRevision=${d.draftRevision}，阻断问题 ${blockers.length} 项`, blockers.length ? 'danger' : 'ok');
    this.emit();
    return { ok: true, passed: !blockers.length, blockers };
  }

  fixDraftIssue(draftId, code) {
    const d = this.draft(draftId);
    if (!d) return;
    const issue = d.issues.find((i) => i.code === code);
    d.issues = d.issues.filter((i) => i.code !== code);
    d.draftRevision += 1;
    d.updatedAt = new Date();
    d.validationState = 'stale';
    this.addAudit('map.edit', `${draftId}@${d.draftRevision}`, 'ok', `修复 ${code}${issue ? `：${issue.fix}` : ''}`);
    this.addEvent('map', `修复草稿问题 ${code}`, issue ? issue.fix : '', 'ok');
    this.emit();
  }

  // 排空阻断由 rcs-core 用当前状态判定：这里模拟核心的判定函数，前端只读。
  computeDrainIssues() {
    // 只有执行中的任务占用旧版本资源与推进权；等待中任务尚未取得授权，可改绑新版本。
    const affected = this.tasks.filter((t) => t.state === 'TASK_RUNNING');
    return affected.map((t) => ({
      severity: 'SEVERITY_BLOCKING',
      code: 'DRAIN_TASK_ACTIVE',
      subject: t.taskId,
      message: `任务 ${t.externalTaskId} 处于 ${t.state}，仍绑定旧激活版本；需到达安全交接点或暂停后才能激活新版本`,
      documentId: null,
      objectId: t.taskId,
      fieldPath: null,
    }));
  }

  publishDraft(draftId) {
    const d = this.draft(draftId);
    if (!d) return { ok: false, msg: '草稿不存在' };
    if (d.validationState !== 'passed') return { ok: false, msg: '当前修订未通过组合校验，不能发布' };
    if (d.validatedRevision !== d.draftRevision) return { ok: false, msg: '校验后草稿已变更，请重新校验' };
    if (this.expectedActiveBaseline !== this.site.activeActivationId) {
      const expected = this.expectedActiveBaseline;
      const current = this.site.activeActivationId;
      this.expectedActiveBaseline = current;
      this.addAudit('release.request', draftId, 'conflict', `409 EXPECTED_ACTIVE_MISMATCH expected=${expected} current=${current}`);
      return {
        ok: false, conflict: true,
        msg: `409 EXPECTED_ACTIVE_MISMATCH：页面加载时激活为 ${expected}，当前已变为 ${current}`,
      };
    }
    const activationId = newId('ACT', this.seq++);
    const relNums = this.releases
      .map((r) => parseInt(String(r.releaseId || '').replace(/\D/g, ''), 10))
      .filter((n) => !Number.isNaN(n));
    const releaseId = `REL-${String((relNums.length ? Math.max(...relNums) : 0) + 1).padStart(4, '0')}`;
    const act = {
      activationId, releaseId, state: 'PENDING', requestedAt: new Date(),
      operator: `operator:${this.roleId}`, note: d.title,
      draftId: d.draftId, draftRevision: d.draftRevision, activeActivationId: this.site.activeActivationId,
      issues: [], artifacts: [
        { artifactId: `art-map-${releaseId}`, contentType: 'application/x-protobuf', sizeBytes: 186_112, sha256: 'b71e…9c04' },
        { artifactId: `art-policy-${releaseId}`, contentType: 'application/x-protobuf', sizeBytes: 2_112, sha256: '4a0c…11ee' },
      ],
      _target: { draftId: d.draftId, draftRevision: d.draftRevision },
    };
    this.releases.unshift(act);
    this.addAudit('release.request', activationId, 'ok', `draft=${d.draftId}@${d.draftRevision} releaseId=${releaseId} expectedActive=${this.site.activeActivationId}`);
    this.addEvent('map', `发布已受理 ${activationId}`, `HTTP 202 · draft=${d.draftId}@${d.draftRevision}`, 'info');
    this.emit();
    return { ok: true, activationId };
  }

  pollRelease(activationId) {
    const r = this.release(activationId);
    if (!r) return;
    if (r.state === 'PENDING') { r.state = 'VALIDATING'; r.issues = []; }
    else if (r.state === 'VALIDATING') {
      const blockers = this.computeDrainIssues();
      r.issues = blockers;
      r.state = blockers.length ? 'WAITING_DRAIN' : 'ACTIVE';
      if (r.state === 'ACTIVE') this.activate(r);
    } else if (r.state === 'WAITING_DRAIN') {
      // 核心用当前状态复核；前端不清空 issues，只轮询结果。
      const blockers = this.computeDrainIssues();
      r.issues = blockers;
      if (!blockers.length) {
        r.state = 'ACTIVE';
        this.activate(r);
        this.addEvent('map', `核心复核通过，激活 ${r.activationId}`, '受影响任务已到安全交接点，旧版授权已释放', 'ok');
      } else {
        this.addEvent('map', '核心复核：排空未完成', `仍有 ${blockers.length} 项阻断（DRAIN_TASK_ACTIVE）`, 'warn');
      }
    }
    this.addEvent('map', `激活状态 ${r.state}`, `${activationId}${r.state === 'WAITING_DRAIN' ? '：需排空受影响区域' : ''}`, r.state === 'ACTIVE' ? 'ok' : 'info');
    this.emit();
  }

  requestDrainReview(activationId) {
    const r = this.release(activationId);
    if (!r || r.state !== 'WAITING_DRAIN') return;
    r.drainReview = { requestedAt: new Date(), requestedBy: `operator:${this.roleId}` };
    this.addAudit('release.drain_request', activationId, 'ok', '请求核心复核排空（前端不清空阻断）');
    this.addEvent('map', `已请求核心复核排空 ${activationId}`, 'rcs-core 以当前任务与资源状态判定，前端按 GET /releases/{id} 轮询', 'info');
    this.emit();
  }

  // 演示 expectedActiveActivationId 冲突：另一管理员抢先切换激活。
  simulateConcurrentActivation() {
    const activationId = `ACT-20261218-${String(90 + (this.seq++ % 9)).padStart(4, '0')}`;
    this.releases.forEach((x) => { if (x.state === 'ACTIVE') x.state = 'SUPERSEDED'; });
    this.releases.unshift({
      activationId, releaseId: 'REL-0001', state: 'ACTIVE', requestedAt: new Date(),
      operator: 'operator:admin-wang', note: '另一管理员抢先激活（冲突演示）',
      draftId: null, draftRevision: 0, activeActivationId: this.site.activeActivationId,
      issues: [], artifacts: [],
    });
    this.site.activeActivationId = activationId;
    this.health.activationId = activationId;
    this.addAudit('release.activate', activationId, 'ok', '并发激活（演示）');
    this.addEvent('map', '另一管理员已切换激活版本', `当前激活 ${activationId}；本页 expectedActiveActivationId 已过期`, 'warn');
    this.emit();
    return activationId;
  }

  activate(r) {
    this.releases.forEach((x) => {
      if (x.activationId !== r.activationId && x.state === 'ACTIVE') x.state = 'SUPERSEDED';
    });
    this.site.activeActivationId = r.activationId;
    this.health.activationId = r.activationId;
    this.health.activationState = 'ACTIVE';
    r.activeActivationId = null;
    this.expectedActiveBaseline = r.activationId;
    if (r.draftId) {
      const d = this.draft(r.draftId);
      if (d) d.validationState = 'released';
    }
    this.addAudit('release.activate', r.activationId, 'ok', `releaseId=${r.releaseId}`);
  }

  rollbackRelease(releaseId) {
    const target = this.releases.find((r) => r.releaseId === releaseId);
    if (!target) return { ok: false, msg: '目标发布不存在' };
    if (this.expectedActiveBaseline !== this.site.activeActivationId) {
      const expected = this.expectedActiveBaseline;
      const current = this.site.activeActivationId;
      this.expectedActiveBaseline = current;
      this.addAudit('release.request', releaseId, 'conflict', `409 EXPECTED_ACTIVE_MISMATCH expected=${expected} current=${current}`);
      return {
        ok: false, conflict: true,
        msg: `409 EXPECTED_ACTIVE_MISMATCH：页面加载时激活为 ${expected}，当前已变为 ${current}`,
      };
    }
    const activationId = newId('ACT', this.seq++);
    const r = {
      activationId, releaseId: target.releaseId, state: 'VALIDATING', requestedAt: new Date(),
      operator: `operator:${this.roleId}`, note: `回退至 ${target.releaseId}（${target.note}）`,
      draftId: null, draftRevision: 0, activeActivationId: this.site.activeActivationId,
      issues: [], artifacts: target.artifacts || [], _rollbackTo: target.releaseId,
    };
    this.releases.unshift(r);
    this.addAudit('release.request', activationId, 'ok', `rollbackReleaseId=${target.releaseId} expectedActive=${this.site.activeActivationId}`);
    this.addEvent('map', `回退已受理 ${activationId}`, `rollbackReleaseId=${target.releaseId}`, 'warn');
    this.emit();
    return { ok: true, activationId };
  }

  // ---------- 人工接管 ----------
  startTakeover({ scopeType, scopeId, reason, taskId }) {
    const t = {
      takeoverId: newId('TK', this.seq++), scopeType, scopeId, reason,
      state: 'PREPARED', requestedBy: `operator:${this.roleId}`, requestedAt: new Date(),
      fieldOperator: null, fieldConfirmedAt: null, closedAt: null, result: null,
      affectedTasks: taskId ? [taskId] : this.tasks.filter((x) => x.vehicleId === scopeId).map((x) => x.taskId),
      frozenResources: taskId ? (this.task(taskId)?.handovers?.length ? ['F1-A/RACK-12', 'NARROW-01'] : ['NARROW-01']) : ['NARROW-01'],
      evidence: {},
    };
    this.takeovers.unshift(t);
    const task = taskId ? this.task(taskId) : null;
    if (task) {
      task.state = 'TASK_PAUSED';
      task.reason = { code: 'MANUAL_TAKEOVER', subject: t.takeoverId, message: '人工接管进行中：新分配关闭，相关授权冻结' };
      task.taskVersion += 1;
      task.updatedAt = new Date();
    }
    const v = this.vehicles.find((x) => x.vehicleId === scopeId);
    if (v) { v.dispatchEnabled = false; v.agvState = 'manual'; v.mode = 'MANUAL'; }
    this.addAudit('takeover.request', t.takeoverId, 'ok', `scope=${scopeType}:${scopeId}`);
    this.addEvent('takeover', `发起人工接管 ${t.takeoverId}`, `范围 ${scopeType}:${scopeId}；已冻结新分配与授权`, 'warn');
    this.emit();
    return t;
  }

  confirmFieldTakeover(takeoverId, evidence) {
    const t = this.takeover(takeoverId);
    if (!t) return;
    t.state = 'ACTIVE';
    t.fieldOperator = evidence.operator ? `field:${evidence.operator}` : `field:${this.roleId}`;
    t.fieldConfirmedAt = new Date();
    t.evidence = { ...t.evidence, ...evidence };
    this.addAudit('takeover.confirm', takeoverId, 'ok', `mode=${evidence.mode || 'MANUAL'}`);
    this.addEvent('takeover', `现场确认接管 ${takeoverId}`, '控制责任移交现场；状态未知资源继续保护', 'warn');
    this.emit();
  }

  recoverTakeover(takeoverId, { result, note }) {
    const t = this.takeover(takeoverId);
    if (!t) return;
    t.state = 'CLOSED';
    t.closedAt = new Date();
    t.result = result;
    t.note = note;
    const task = t.affectedTasks.length ? this.task(t.affectedTasks[0]) : null;
    const v = this.vehicles.find((x) => x.vehicleId === (t.scopeType === 'vehicle' ? t.scopeId : ''));
    if (v) { v.dispatchEnabled = true; v.agvState = 'idle'; v.mode = 'AUTOMATIC'; v.stale = false; v.faults = []; }
    if (task) {
      task.taskVersion += 1;
      task.updatedAt = new Date();
      if (result === 'FINISH_MANUAL') {
        task.state = 'TASK_SUCCEEDED';
        task.wmsStatus = { ...task.wmsStatus, state: 'finished_manual', operationAt: new Date() };
        task.reason = null;
        task.steps = task.steps.map((s) => (['RUNNING', 'UNKNOWN', 'WAITING', 'PAUSED'].includes(s.state) ? { ...s, state: 'SUCCEEDED', endedAt: new Date(), evidence: `${s.evidence || ''} 现场核对确认`.trim() } : s));
        task.handovers.push({ handoverId: `HO-20261218-00${60 + this.seq % 30}`, stepId: 'STEP-04', loadId: task.load.loadId, fromPointId: 'F1-A/RACK-12', toPointId: 'F1-A/RACK-12', outcome: 'CONFIRMED', occurredAt: new Date(), confirmedLoadPointId: 'F1-A/RACK-12' });
        this.pushCallback(task, 'statusChanged');
        this.health.activeTasks = Math.max(0, this.health.activeTasks - 1);
      } else if (result === 'CONTINUE') {
        task.state = 'TASK_RUNNING';
        task.reason = null;
        task.steps = task.steps.map((s) => (s.state === 'UNKNOWN' ? { ...s, state: 'RUNNING', evidence: '现场确认未执行，重新授权后续动作' } : s));
      } else {
        task.state = 'TASK_CANCELED';
        task.wmsStatus = { ...task.wmsStatus, state: 'cancel', operationAt: new Date() };
        task.reason = { code: 'TAKEOVER_ENDED', subject: takeoverId, message: '现场核对后结束任务' };
        this.pushCallback(task, 'statusChanged');
        this.health.activeTasks = Math.max(0, this.health.activeTasks - 1);
      }
    }
    this.addAudit('takeover.recover', takeoverId, 'ok', `result=${result} ${note || ''}`);
    this.addEvent('takeover', `接管 ${takeoverId} 已关闭`, `结论 ${result}；受影响区域重新授权`, 'ok');
    this.emit();
  }

  // ---------- 资源授权 / 交通 / 域排空 ----------
  freezeResource(resourceId, reason) {
    const r = this.resource(resourceId);
    if (!r) return { ok: false, msg: '资源不存在' };
    r.frozen = true;
    r.authState = 'UNKNOWN';
    r.freshness = 'STALE';
    r.updatedAt = new Date();
    r.note = reason;
    this.health.frozenResources = this.resources.filter((x) => x.frozen).length;
    this.addAudit('resource.freeze', resourceId, 'ok', reason);
    this.addEvent('resource', `资源 ${resourceId} 已冻结`, `${reason}；容量保留，不参与新分配`, 'danger');
    this.emit();
    return { ok: true };
  }

  unfreezeResource(resourceId, evidence) {
    const r = this.resource(resourceId);
    if (!r) return { ok: false, msg: '资源不存在' };
    r.frozen = false;
    r.authState = 'RELEASED';
    r.freshness = 'FRESH';
    r.updatedAt = new Date();
    r.note = evidence || '现场证据确认后解除';
    this.health.frozenResources = this.resources.filter((x) => x.frozen).length;
    this.addAudit('resource.unfreeze', resourceId, 'ok', r.note);
    this.addEvent('resource', `资源 ${resourceId} 已解除冻结`, r.note, 'ok');
    this.emit();
    return { ok: true };
  }

  setDomainDrain(domainId, mode, reason) {
    const d = this.domain(domainId);
    if (!d) return { ok: false, msg: '调度域不存在' };
    if (mode === 'DRAINING') {
      d.state = 'frozen';
      d.drainState = 'DRAINING';
    } else if (mode === 'FROZEN') {
      d.state = 'frozen';
      d.drainState = 'DRAINED';
    } else {
      d.state = 'active';
      d.drainState = 'OPEN';
    }
    this.addAudit(`domain.${mode === 'OPEN' ? 'reopen' : 'drain'}`, domainId, 'ok', reason);
    this.addEvent('resource', `调度域 ${domainId} → ${d.drainState}`, `${reason}；域内新放行${mode === 'OPEN' ? '已恢复' : '已暂停'}`, mode === 'OPEN' ? 'ok' : 'warn');
    this.emit();
    return { ok: true };
  }

  // ---------- 回传处置（Q9：需 reason、二次确认、写审计） ----------
  retryOutbox(eventId, reason) {
    const e = this.outboxEvent(eventId);
    if (!e) return { ok: false, msg: '事件不存在' };
    e.state = 'RETRY_SCHEDULED';
    e.attempt += 1;
    e.nextRetryAt = new Date(Date.now() + 30_000);
    e.retryReason = reason;
    e.retriedBy = `operator:${this.roleId}`;
    this.outbox.totalReview = Math.max(0, this.outbox.totalReview - 1);
    this.outbox.totalPending += 1;
    this.addAudit('outbox.retry', eventId, 'ok', `reason=${reason}；沿用原 ReqId=${e.reqId}（ReqTime 不变）`);
    this.addEvent('wms', `回传事件 ${eventId} 已重投`, `沿用原 ReqId=${e.reqId}，attempt=${e.attempt}；原因：${reason}`, 'warn');
    this.emit();
    return { ok: true };
  }

  markOutboxHandled(eventId, note) {
    const e = this.outboxEvent(eventId);
    if (!e) return { ok: false, msg: '事件不存在' };
    e.state = 'HANDLED';
    e.handledAt = new Date();
    e.handledNote = note;
    this.outbox.totalReview = Math.max(0, this.outbox.totalReview - 1);
    this.addAudit('outbox.review', eventId, 'ok', note);
    this.addEvent('wms', `回传事件 ${eventId} 已标记处理`, `保留原始报文供对账；说明：${note}`, 'ok');
    this.emit();
    return { ok: true };
  }

  // ---------- D18 生产控制面 ----------
  setGate(name, state, reason) {
    if (!this.production.gates[name]) return;
    this.production.gates[name] = { state, reason };
    this.addAudit('production.gate', name, 'ok', `${state} · ${reason}`);
    this.addEvent('system', `门禁 ${name} → ${state}`, reason, state === 'OPEN' ? 'ok' : 'danger');
    this.emit();
  }

  completeProductionStep(key) {
    const s = this.production.steps.find((x) => x.key === key);
    if (!s || s.done) return;
    s.done = true;
    s.at = new Date();
    s.by = `operator:${this.roleId}`;
    this.addAudit('production.step', key, 'ok', s.label);
    this.addEvent('system', `D18 步骤完成：${s.label}`, `dispatchEpoch=${this.production.dispatchEpoch}`, 'ok');
    this.emit();
  }

  revokeGrant() {
    if (!this.production.degradationGrant) return;
    this.production.degradationGrant.state = 'REVOKED';
    this.addAudit('production.grant', this.production.degradationGrant.grantId, 'ok', '撤销降级授权');
    this.addEvent('system', '降级授权已撤销', '写入门禁回到正常判定', 'warn');
    this.emit();
  }

  // ---------- 告警 ----------
  ackAlarm(id) {
    const a = this.alarm(id);
    if (!a) return;
    a.status = 'acked';
    a.ackBy = `operator:${this.roleId}`;
    this.addAudit('alarm.ack', id, 'ok');
    this.emit();
  }
  silenceAlarm(id, minutes) {
    const a = this.alarm(id);
    if (!a) return;
    a.status = 'silenced';
    a.silencedUntil = new Date(Date.now() + minutes * 60000);
    this.addAudit('alarm.silence', id, 'ok', `${minutes} 分钟`);
    this.emit();
  }
  resolveAlarm(id) {
    const a = this.alarm(id);
    if (!a) return;
    a.status = 'resolved';
    a.resolvedAt = new Date();
    this.addAudit('alarm.resolve', id, 'ok');
    this.emit();
  }

  // ---------- 策略 ----------
  savePolicy(kind, params) {
    const p = this.policy(kind);
    if (!p) return { ok: false, msg: '策略不存在' };
    const errs = [];
    p.defs.forEach((d) => {
      const v = Number(params[d.key]);
      if (Number.isNaN(v)) errs.push(`${d.label} 必须为数字`);
      else if (d.min != null && v < d.min) errs.push(`${d.label} 必须 ≥ ${d.min}`);
      else if (d.max != null && v > d.max) errs.push(`${d.label} 必须 ≤ ${d.max}`);
    });
    const reserve = Number(params.reserveThreshold);
    const idle = Number(params.idleThreshold);
    if (kind === 'charging' && !Number.isNaN(reserve) && !Number.isNaN(idle) && reserve > idle) {
      errs.push('电量保护阈值必须 ≤ 空闲补电阈值（reserveThreshold ≤ idleThreshold）');
    }
    if (errs.length) return { ok: false, msg: errs.join('；') };
    p.params = { ...params };
    p.dirty = true;
    this.addAudit('policy.save', kind, 'ok', JSON.stringify(params));
    this.addEvent('policy', `策略参数已暂存（${p.label}）`, '需随发布组合激活后生效', 'info');
    this.emit();
    return { ok: true, msg: '参数已暂存；需通过地图/配置发布组合激活' };
  }

  publishPolicy(kind) {
    const p = this.policy(kind);
    if (!p) return { ok: false, msg: '策略不存在' };
    p.dirty = false;
    p.publishedAt = new Date();
    this.addAudit('policy.publish', kind, 'ok', `policyRevision=${p.implementationVersion}`);
    this.addEvent('policy', `策略参数已提交发布（${p.label}）`, 'HTTP 契约未定义，当前仅在原型内模拟', 'warn');
    this.emit();
    return { ok: true };
  }
}

export const store = new Store();
