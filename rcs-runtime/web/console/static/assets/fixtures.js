// 原型兜底数据：仅在「无后端支撑」的页面上展示，且必须由页面标注来源。
//
// 来源：rcs-console-prototype/assets/mock.js（2026-12-18 修订版），字段名尽量对齐
// proto TaskView / V2.13 投影；时间以「相对当前时刻」生成，避免固定日期显得过期。

const minutesAgo = (m) => new Date(Date.now() - m * 60 * 1000).toISOString();

const VERSIONS = {
  releaseId: 'REL-20261218-0007',
  mapRevision: 'F1-A@31',
  domainRevision: 'DOM@14',
  deviceProfileRevision: 'XQE-201@1.0.3',
  workflowRevision: 'WF@9',
  policyRevision: 42,
};

export const FIXTURE_SOURCE = {
  label: '原型兜底数据',
  note: '该页所需聚合接口尚无 HTTP 出口（设计说明 §7.1），此处用原型演示数据兜底，仅用于查看布局与字段口径。',
};

export const TASKS = [
  {
    taskId: 'T-20261218-0007',
    externalTaskId: 'TASK-20261218-0007',
    sourceId: 'WMS-01',
    batchId: '',
    priorityClass: 'TASK_PRIORITY_HIGH',
    taskVersion: 11,
    state: 'TASK_RUNNING',
    currentStepId: 'STEP-04',
    wmsStatus: { state: 'unload', externalStationCode: 'CONV-02', layer: 2, vehicleId: 'XQE201-01', operationAt: minutesAgo(1.2) },
    reason: null,
    blockedByTaskIds: [],
    createdAt: minutesAgo(14),
    updatedAt: minutesAgo(0.4),
    dueAt: minutesAgo(-26),
    vehicleId: 'XQE201-01',
    machineType: 'XQE201',
    versions: VERSIONS,
    load: { loadId: 'TTV7-0001', loadType: 'TTV7', massKg: 480 },
    steps: [
      { stepId: 'STEP-01', kind: 'accept', title: '受理并固化版本组合', state: 'SUCCEEDED', startedAt: minutesAgo(14), endedAt: minutesAgo(13.9), evidence: 'SubmitTask 幂等键 WMS-01/TASK-20261218-0007' },
      { stepId: 'STEP-02', kind: 'assign', title: '选车与首段资源授权', state: 'SUCCEEDED', startedAt: minutesAgo(13.8), endedAt: minutesAgo(13.5), commandId: 'CMD-9002' },
      { stepId: 'STEP-03', kind: 'load', title: 'PICK-01 取货（节点动作 pick）', state: 'SUCCEEDED', startedAt: minutesAgo(11.2), endedAt: minutesAgo(5.4), commandId: 'CMD-9002', handoverId: 'HO-20261218-0041' },
      { stepId: 'STEP-04', kind: 'move', title: '跨区行驶至 F2-B 滚筒线', state: 'RUNNING', startedAt: minutesAgo(5.1), commandId: 'CMD-9003' },
      { stepId: 'STEP-05', kind: 'unload', title: 'CONV-02 放货与交接', state: 'WAITING' },
      { stepId: 'STEP-06', kind: 'callback', title: '回传 WMS 状态与交接', state: 'WAITING' },
    ],
    commands: [
      { commandId: 'CMD-9002', attemptNo: 1, deviceId: 'XQE201-01', actionType: 'robotAction', disposition: 'ATTEMPTED', execState: 'EXECUTION_SUCCEEDED', sentAt: minutesAgo(11.1), evidence: 'actionStates: pick FINISHED' },
      { commandId: 'CMD-9003', attemptNo: 1, deviceId: 'XQE201-01', actionType: 'robotOrder', disposition: 'ATTEMPTED', execState: 'EXECUTION_RUNNING', sentAt: minutesAgo(5.0), evidence: 'mobileRobotPosition 每 2s 上报' },
    ],
    handovers: [
      { handoverId: 'HO-20261218-0041', stepId: 'STEP-03', loadId: 'TTV7-0001', fromPointId: 'F1-A/PICK-01', toPointId: 'F1-A/PICK-01', outcome: 'CONFIRMED', occurredAt: minutesAgo(5.4), confirmedLoadPointId: 'F1-A/PICK-01' },
    ],
    callbacks: [
      { eventId: 'EVT-7783', taskVersion: 8, type: 'handover', occurredAt: minutesAgo(5.4), delivery: { state: 'DELIVERED', reqId: 'TASK-20261218-0007-9c33', attempt: 1 } },
      { eventId: 'EVT-7784', taskVersion: 11, type: 'statusChanged', occurredAt: minutesAgo(0.4), delivery: { state: 'RETRY_SCHEDULED', reqId: 'TASK-20261218-0007-a114', attempt: 2 } },
    ],
    handoff: {
      handoffId: 'HO-20261218-0044', state: 'COMMITTED', fromDomainId: 'D-F1A', toDomainId: 'D-F1B',
      controlVersion: 9, preparedAt: minutesAgo(9.5), committedAt: minutesAgo(9.1),
    },
    evidence: {
      commandId: 'CMD-9003',
      protocolRef: { protocolVersion: 'VDA 2.1.0', orderId: 'ORD-3301', orderUpdateId: 1, token: 'brk_7f3a9c1e5d2b8046' },
      executionState: 'EXECUTION_RUNNING',
      observedAt: minutesAgo(0.2),
      faults: [],
      snapshot: { vehicleId: 'XQE201-01', socPercent: 63, loadId: 'TTV7-0001', carryingToken: 'carrier_tok_9c31f7aa2e' },
    },
  },
  {
    taskId: 'T-20261218-0008',
    externalTaskId: 'TASK-20261218-0008',
    sourceId: 'WMS-01',
    batchId: '',
    priorityClass: 'TASK_PRIORITY_NORMAL',
    taskVersion: 7,
    state: 'TASK_RECONCILING',
    currentStepId: 'STEP-04',
    wmsStatus: { state: 'unload', externalStationCode: 'RACK-12', layer: 3, vehicleId: 'XNA151-16-01', operationAt: minutesAgo(6.4) },
    reason: { code: 'RESULT_UNKNOWN', subject: 'CMD-9007', message: '货叉动作已发送但车端未上报完成；会话 generation 77 后状态过期，相关资源保持保护' },
    blockedByTaskIds: [],
    createdAt: minutesAgo(28),
    updatedAt: minutesAgo(6.2),
    dueAt: minutesAgo(-4),
    vehicleId: 'XNA151-16-01',
    machineType: 'XNA151-16',
    versions: { ...VERSIONS, deviceProfileRevision: 'XNA-151@1.1.0' },
    load: { loadId: 'TTV7-0004', loadType: 'TTV7', massKg: 520 },
    steps: [
      { stepId: 'STEP-01', kind: 'accept', title: '受理并固化版本组合', state: 'SUCCEEDED', startedAt: minutesAgo(28), endedAt: minutesAgo(27.9) },
      { stepId: 'STEP-02', kind: 'assign', title: '指定车辆 XNA151-16-01', state: 'SUCCEEDED', startedAt: minutesAgo(27.8), endedAt: minutesAgo(27.4) },
      { stepId: 'STEP-03', kind: 'load', title: 'PICK-04 取货', state: 'SUCCEEDED', startedAt: minutesAgo(24), endedAt: minutesAgo(18), handoverId: 'HO-20261218-0040' },
      { stepId: 'STEP-04', kind: 'unload', title: 'RACK-12 放货（货叉侧移）', state: 'UNKNOWN', startedAt: minutesAgo(9), commandId: 'CMD-9007' },
      { stepId: 'STEP-05', kind: 'callback', title: '回传交接结果', state: 'WAITING' },
    ],
    commands: [
      { commandId: 'CMD-9007', attemptNo: 2, deviceId: 'XNA151-16-01', actionType: 'robotAction', disposition: 'RESULT_UNKNOWN', execState: 'EXECUTION_UNKNOWN', sentAt: minutesAgo(9.1), evidence: 'QueryExecution 返回 UNKNOWN，最后一次可信位姿 6 分钟前' },
      { commandId: 'CMD-9006', attemptNo: 1, deviceId: 'XNA151-16-01', actionType: 'robotAction', disposition: 'REJECTED_BEFORE_SEND', execState: 'EXECUTION_CONFIRMED_NOT_EXECUTED', sentAt: minutesAgo(10.6), evidence: '能力校验失败：侧移高度参数超范围' },
    ],
    handovers: [
      { handoverId: 'HO-20261218-0040', stepId: 'STEP-03', loadId: 'TTV7-0004', fromPointId: 'F1-A/PICK-04', toPointId: 'F1-A/PICK-04', outcome: 'CONFIRMED', occurredAt: minutesAgo(18), confirmedLoadPointId: 'F1-A/PICK-04' },
      { handoverId: 'HO-20261218-0044', stepId: 'STEP-04', loadId: 'TTV7-0004', fromPointId: 'F1-A/RACK-12', toPointId: 'F1-A/RACK-12', outcome: 'NEEDS_RECONCILIATION', occurredAt: minutesAgo(6.6), reason: { code: 'RESULT_UNKNOWN', subject: 'CMD-9007', message: '车端未回报货叉到位' } },
    ],
    callbacks: [
      { eventId: 'EVT-7790', taskVersion: 5, type: 'statusChanged', occurredAt: minutesAgo(18), delivery: { state: 'DELIVERED', reqId: 'TASK-20261218-0008-1a02', attempt: 1 } },
      { eventId: 'EVT-7791', taskVersion: 7, type: 'statusChanged', occurredAt: minutesAgo(6.4), delivery: { state: 'DELIVERED', reqId: 'TASK-20261218-0008-2b31', attempt: 1 } },
    ],
    handoff: {
      handoffId: 'HO-20261218-0044', state: 'RECONCILING', fromDomainId: 'D-F1A', toDomainId: 'D-F1A',
      controlVersion: 9, preparedAt: minutesAgo(9.5), committedAt: null,
      reason: '货叉结果未知，按同一 handoffId 恢复；目标域未取得推进权',
    },
    evidence: {
      commandId: 'CMD-9007',
      protocolRef: { protocolVersion: 'VDA 2.1.0', orderId: 'ORD-3307', orderUpdateId: 0, actionId: 'ACT-5512', token: 'brk_41c8ef03ba7d2691' },
      executionState: 'EXECUTION_UNKNOWN',
      observedAt: minutesAgo(6.0),
      faults: [{ code: 'FORK_NOT_CONFIRMED', subject: 'forkControl', message: '货叉侧移到位信号超时，执行结果未知' }],
      snapshot: { vehicleId: 'XNA151-16-01', socPercent: 41, loadId: 'TTV7-0004', carryingToken: 'carrier_tok_70bd31ce91' },
    },
  },
];

// 回传事件（22 契约 §4.2 列表项与 §5.2 详情的契约桩数据）。
// 字段严格对齐 CallbackEventView / CallbackEventDetail，不自造字段；
// 接口上线前由页面标注「接口待接入 · 契约桩」。
export const CALLBACK_EVENTS = [
  {
    eventId: 'evt-01J8Z3K4', destinationId: 'wms-primary', taskId: 'T-20261218-0007',
    externalTaskId: 'WMS-20261218-0007', eventType: 'statusChanged',
    status: 'NEEDS_REVIEW', deliveryAttempt: 5, manualResendCount: 0,
    lastHttpStatus: 200, lastErrorCode: 'WMS_BUSINESS_REJECTED',
    occurredAt: minutesAgo(6.4), nextAttemptAt: null,
    payloadDigest: 'sha256:5f0c...9a1b', reqId: 'REQ-017',
    reqTime: '2026-12-19T18:29:12+08:00', claimedBy: '',
  },
  {
    eventId: 'evt-01J8Z3M9', destinationId: 'wms-primary', taskId: 'T-20261218-0008',
    externalTaskId: 'WMS-20261218-0008', eventType: 'handover',
    status: 'PENDING', deliveryAttempt: 2, manualResendCount: 1,
    lastHttpStatus: 502, lastErrorCode: 'GATEWAY_BAD_GATEWAY',
    occurredAt: minutesAgo(9.2), nextAttemptAt: minutesAgo(-0.3),
    payloadDigest: 'sha256:7d21...40ce', reqId: 'REQ-018',
    reqTime: '2026-12-19T18:26:04+08:00', claimedBy: '',
  },
  {
    eventId: 'evt-01J8Z3N2', destinationId: 'wms-secondary', taskId: 'T-20261218-0007',
    externalTaskId: 'WMS-20261218-0007', eventType: 'statusChanged',
    status: 'DELIVERED', deliveryAttempt: 1, manualResendCount: 0,
    lastHttpStatus: 200, lastErrorCode: '',
    occurredAt: minutesAgo(14.1), nextAttemptAt: null,
    payloadDigest: 'sha256:11aa...7b39', reqId: 'REQ-016',
    reqTime: '2026-12-19T18:21:10+08:00', claimedBy: '',
  },
];

// 回传事件详情（§5.2）：payload 为脱敏后的原报文，maskedFields 由服务端给出。
export const CALLBACK_EVENT_DETAILS = {
  'evt-01J8Z3K4': {
    event: CALLBACK_EVENTS[0],
    payload: {
      reqId: 'REQ-017', reqTime: '2026-12-19T18:29:12+08:00', clientId: 'WMS-01',
      taskId: 'T-20261218-0007', status: 'unload',
    },
    maskedFields: ['carrierNo', 'vehicleTokenRef'],
  },
  'evt-01J8Z3M9': {
    event: CALLBACK_EVENTS[1],
    payload: {
      reqId: 'REQ-018', reqTime: '2026-12-19T18:26:04+08:00', clientId: 'WMS-01',
      taskId: 'T-20261218-0008', status: 'unknown',
    },
    maskedFields: ['carrierNo'],
  },
  'evt-01J8Z3N2': {
    event: CALLBACK_EVENTS[2],
    payload: {
      reqId: 'REQ-016', reqTime: '2026-12-19T18:21:10+08:00', clientId: 'WMS-01',
      taskId: 'T-20261218-0007', status: 'load',
    },
    maskedFields: [],
  },
};

// 交接证据（§5.2 HandoverEvidence）：carrierNosMasked 为服务端已脱敏值。
export const HANDOVER_EVIDENCE = [
  {
    handoverId: 'ho-01J8Z4A1', taskId: 'T-20261218-0008', stepId: 'STEP-04',
    loadId: 'TTV7-0004', fromPointId: 'F1-A/RACK-12', toPointId: 'F1-A/RACK-12',
    outcome: 'NEEDS_RECONCILIATION', occurredAt: minutesAgo(6.6), confirmedLoadPointId: '',
    reason: { code: 'HANDOVER_UNCONFIRMED', message: '目标工位未确认载荷' },
    carrierNosMasked: ['AB****XY'],
  },
  {
    handoverId: 'ho-01J8Z4A0', taskId: 'T-20261218-0008', stepId: 'STEP-03',
    loadId: 'TTV7-0004', fromPointId: 'F1-A/PICK-04', toPointId: 'F1-A/PICK-04',
    outcome: 'CONFIRMED', occurredAt: minutesAgo(18), confirmedLoadPointId: 'F1-A/PICK-04',
    reason: null, carrierNosMasked: ['CD****ZW'],
  },
  {
    handoverId: 'ho-01J8Z3K1', taskId: 'T-20261218-0007', stepId: 'STEP-03',
    loadId: 'TTV7-0001', fromPointId: 'F1-A/PICK-01', toPointId: 'F1-A/PICK-01',
    outcome: 'CONFIRMED', occurredAt: minutesAgo(5.4), confirmedLoadPointId: 'F1-A/PICK-01',
    reason: null, carrierNosMasked: [],
  },
];

// 命令执行证据（§5.2 CommandEvidence）。
export const COMMAND_EVIDENCE = [
  {
    commandId: 'cmd-01J8Z4B7', taskId: 'T-20261218-0008', stepId: 'STEP-04', deviceId: 'XNA151-16-01',
    attemptNo: 2, state: 'RESULT_UNKNOWN', sessionGeneration: '18',
    orderId: 'ord-7f2a', orderUpdateId: 0, actionId: 'act-3',
    sentAt: minutesAgo(9.1), lastEvidenceAt: minutesAgo(6.0),
    reason: { code: 'EVIDENCE_STALE', message: '最近现场证据超过新鲜度窗口' },
  },
  {
    commandId: 'cmd-01J8Z4B6', taskId: 'T-20261218-0008', stepId: 'STEP-04', deviceId: 'XNA151-16-01',
    attemptNo: 1, state: 'REJECTED_BEFORE_SEND', sessionGeneration: '17',
    orderId: 'ord-7f29', orderUpdateId: 0, actionId: 'act-2',
    sentAt: minutesAgo(10.6), lastEvidenceAt: minutesAgo(10.6),
    reason: { code: 'CAPABILITY_REJECTED', message: '能力校验失败：侧移高度参数超范围' },
  },
  {
    commandId: 'cmd-01J8Z4B1', taskId: 'T-20261218-0007', stepId: 'STEP-04', deviceId: 'XQE201-01',
    attemptNo: 1, state: 'ATTEMPTED', sessionGeneration: '31',
    orderId: 'ord-3301', orderUpdateId: 1, actionId: '',
    sentAt: minutesAgo(5.0), lastEvidenceAt: minutesAgo(0.2), reason: null,
  },
];

// Q12 派发门禁复核（§6.2 状态响应）：契约桩展示 STILL_BLOCKED 与 6 项检查。
export const DISPATCH_REEVALUATIONS = {
  'rve-01J8Z6D3': {
    reevaluationId: 'rve-01J8Z6D3',
    state: 'STILL_BLOCKED',
    target: { type: 'TASK', taskId: 'T-20261218-0008' },
    taskVersion: '7',
    requestedAt: minutesAgo(2.4),
    startedAt: minutesAgo(2.3),
    decidedAt: minutesAgo(2.3),
    expiresAt: minutesAgo(-2.6),
    nextEligibleAt: minutesAgo(-0.2),
    gate: { code: 'DEVICE_STATE_STALE', detail: '车辆 XNA151-16-01 最新样本已 43 s，超过 30 s 新鲜度' },
    checks: [
      { check: 'EPOCH_LEASE', result: 'PASS', evidenceAt: minutesAgo(2.3), detail: '' },
      { check: 'TASK_STATE', result: 'PASS', evidenceAt: minutesAgo(2.3), detail: '' },
      { check: 'DEVICE_STATE', result: 'FAIL', evidenceAt: minutesAgo(6.0), detail: '样本超过 30 s' },
      { check: 'RESOURCE_EVIDENCE', result: 'FAIL', evidenceAt: minutesAgo(6.0), detail: 'RACK-12 未知占用' },
      { check: 'COMMAND_RESULT', result: 'PASS', evidenceAt: minutesAgo(2.3), detail: '' },
      { check: 'HANDOVER_EVIDENCE', result: 'FAIL', evidenceAt: minutesAgo(6.6), detail: '交接 NEEDS_RECONCILIATION' },
    ],
  },
};


// 告警样本（无告警实体，仅用于查看骨架；页面标注「无后端支撑」）。
export const ALARMS = [
  { alarmId: 'ALM-2211', severity: 'critical', category: '设备', object: 'XNA151-16-01', title: '货叉结果未知', startedAt: minutesAgo(6.4), status: 'active', owner: '调度员', source: 'TASK_RECONCILING' },
  { alarmId: 'ALM-2209', severity: 'major', category: '回传', object: 'WMS-01', title: '回传连续失败 8 次', startedAt: minutesAgo(31), status: 'active', owner: '运维', source: 'Outbox 积压' },
  { alarmId: 'ALM-2204', severity: 'minor', category: '设施', object: 'ELEV-02', title: '电梯通道占用超时', startedAt: minutesAgo(74), status: 'acked', owner: '运维', source: 'facility' },
];

// 接管单样本（无接管接口，仅只读展示）。
export const TAKEOVERS = [
  {
    takeoverId: 'TO-20261218-0003', state: 'PREPARED', scopeType: 'domain', scopeId: 'D-F1A',
    reason: 'TASK_RECONCILING 且 RESULT_UNKNOWN，冻结相关资源授权', requestedBy: 'operator:dispatcher',
    requestedAt: minutesAgo(6), taskIds: ['T-20261218-0008'],
    checks: [
      { key: 'mode', label: '车端模式核对', done: false },
      { key: 'pose', label: '位姿核对', done: false },
      { key: 'load', label: '载荷核对', done: false },
      { key: 'order', label: '在途命令核对', done: false },
    ],
  },
];

// 车辆/设施样本（设备列表接口待建，仅只读展示）。
export const VEHICLES = [
  { vehicleId: 'XQE201-01', machineType: 'XQE201', domainId: 'D-F1A', state: 'work', mode: 'AUTOMATIC', socPercent: 63, taskId: 'T-20261218-0007', observedAt: minutesAgo(0.2), stale: false },
  { vehicleId: 'XNA151-16-01', machineType: 'XNA151-16', domainId: 'D-F1A', state: 'error', mode: 'MANUAL', socPercent: 41, taskId: 'T-20261218-0008', observedAt: minutesAgo(6.0), stale: true },
  { vehicleId: 'XS1-01', machineType: 'XS1', domainId: 'D-F1B', state: 'charging', mode: 'AUTOMATIC', socPercent: 88, taskId: '', observedAt: minutesAgo(0.2), stale: false },
];

export const RESOURCES = [
  { resourceId: 'F1-A/RACK-12', kind: 'station', domainId: 'D-F1A', capacity: 1, authState: 'UNKNOWN', authVersion: 96, holderTaskId: 'T-20261218-0008', waitingTaskIds: ['T-20261218-0012', 'T-20261218-0013'], frozen: true },
  { resourceId: 'F1-A/AISLE-6', kind: 'lane', domainId: 'D-F1A', capacity: 2, authState: 'OCCUPIED', authVersion: 118, holderTaskId: 'T-20261218-0007', waitingTaskIds: [], frozen: false },
  { resourceId: 'F1-B/WAIT-2', kind: 'station', domainId: 'D-F1B', capacity: 1, authState: 'RESERVED', authVersion: 87, holderTaskId: 'T-20261218-0011', waitingTaskIds: ['T-20261218-0014'], frozen: false },
];

// 报表样本（聚合接口无出口，口径待 Q4 定版）。
export const REPORTS = {
  tasks: { total: 128, succeeded: 116, failed: 4, canceled: 8, onTimeRate: 0.94, waitP95Sec: 42 },
  outbox: { delivered: 341, retried: 18, needsReview: 2, successRate: 0.95 },
  charging: { queueP95Min: 6.5, detourPerDay: 12, protectionTriggered: 3 },
};
