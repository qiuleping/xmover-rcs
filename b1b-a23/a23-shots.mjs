#!/usr/bin/env node
// A23 只读子集：站点接管七卡截图与断言脚本（fixture / live 两模式）。
//
// 被测实现：fix/b1b-console-gaps（PR #35，head 87bc435）控制台静态站点
//   rcs-runtime/web/console/static/assets/pages/system.js
//   rcs-runtime/web/console/static/assets/api.js
//   rcs-runtime/web/console/static/assets/styles.css
//
// 七卡锚点（system.js PV_IDS）：pv-mode / pv-gates / pv-epoch / pv-isolation /
//   pv-grant / pv-reconciliation / pv-lease。
//
// 模式：
//   fixture（默认）自带静态站点服务 + 拦截 /api/v1/**，用固定响应覆盖七卡与三态；
//                  不需要 PostgreSQL / rcs-core / rcs-api，结果可重复。
//   live           不打桩，直接访问真实 rcs-api；用 --expect 指定要套用的断言集，
//                  用于 A23「页面与库内状态一致」的真实取证。
//
// 用法：
//   node a23-shots.mjs --root=<console static 目录> --out=/tmp/a23
//   node a23-shots.mjs --mode=live --base=http://127.0.0.1:8080/console/ \
//        --site=site-b1b --token=ops-token --role=ops --expect=c1 --out=...
//
// 退出码：全部断言通过 0；任一失败 1；环境错误 2。

import http from 'node:http';
import fs from 'node:fs';
import fsp from 'node:fs/promises';
import path from 'node:path';
import crypto from 'node:crypto';
import { createRequire } from 'node:module';

const require = createRequire(import.meta.url);

// ---------- 参数 ----------
function parseArgs(argv) {
  const out = {};
  for (const raw of argv.slice(2)) {
    const m = /^--([^=]+)(?:=(.*))?$/.exec(raw);
    if (!m) continue;
    out[m[1]] = m[2] === undefined ? '1' : m[2];
  }
  return out;
}

const args = parseArgs(process.argv);
const here = path.dirname(new URL(import.meta.url).pathname);
const mode = (args.mode || 'fixture').toLowerCase();
const outDir = path.resolve(args.out || path.join(here, 'out'));
const viewport = { width: Number(args.width || 1440), height: Number(args.height || 900) };
const only = args.only ? args.only.split(',').map((s) => s.trim()).filter(Boolean) : null;
const siteId = args.site || 'site-b1b';
const queryToken = args.token || 'console-ops';
const chromePath = args.chrome || process.env.CHROME_PATH || '/usr/local/bin/chromium';

// playwright-core 可能装在共享目录：按顺序尝试解析。
function loadChromium() {
  const candidates = [
    'playwright-core',
    '/home/trae/pw/node_modules/playwright-core',
    process.env.PW_MODULE,
  ].filter(Boolean);
  const errs = [];
  for (const spec of candidates) {
    try {
      const mod = require(spec);
      if (mod && mod.chromium) return mod.chromium;
    } catch (err) {
      errs.push(`${spec}: ${err.message}`);
    }
  }
  console.error('无法加载 playwright-core，已尝试：\n  ' + errs.join('\n  '));
  process.exit(2);
}

// ---------- 固定响应（字段名对齐 protojson：64 位整数为字符串、false 省略） ----------
const T0 = '2026-12-22T02:10:00Z';
const T1 = '2026-12-22T03:10:00Z';

const PV_CARDS = ['pv-mode', 'pv-gates', 'pv-epoch', 'pv-isolation', 'pv-grant', 'pv-reconciliation', 'pv-lease'];

const D06_FIELDS = [
  'mode.updatedBy',
  'epoch.timelineId', 'epoch.promotedBy', 'epoch.reason',
  'gates[].approvers', 'gates[].scope', 'gates[].ticket', 'gates[].actor', 'gates[].bootId',
  'lease.holderNode', 'lease.holderInstance', 'lease.grantId',
  'degradedGrant.scopeJson', 'degradedGrant.approvedBy', 'degradedGrant.ticket',
];

// 门禁故意按 dispatch → ingress 顺序下发，用于验证前端固定排序（orderedGates）。
function gates(approved = true) {
  const mk = (name) => ({
    gate: name, siteId, approved, epoch: '1',
    actor: 'ops', ticket: 'CHG-B1B', approvers: ['ops-a', 'ops-b'], scope: 'site',
    bootId: 'boot-b1b', approvedAt: T0, expiresAt: T1, reason: '',
  });
  return [mk('dispatch'), mk('ingress')];
}

// fullState 是运维主体（system.read + system.read.sensitive）的全量响应。
function fullState(over = {}) {
  return {
    haEnabled: true,
    mode: {
      exists: true, mode: 'ACTIVE_SYNC', protectionLevel: 'ASYNC_WAL',
      siteEpoch: '1', leaseTokenPresent: true, reason: '接管完成',
      updatedBy: 'ops-lead', updatedAt: T0,
    },
    epoch: {
      hasEpoch: true, epoch: '1', timelineId: '1', enforcement: 'observe',
      promotedAt: T0, promotedBy: 'rcs-core', reason: 'promote',
    },
    gates: gates(),
    lease: {
      found: true, active: true, holderNode: 'node-a', holderInstance: 'boot-b1b',
      mode: 'ACTIVE', protectionTier: 'ASYNC_WAL', grantId: 'grant-lease-1',
      epoch: '1', heartbeatAt: T0, expiresAt: T1,
    },
    degradedGrant: {
      found: true, grantId: 'grant-d06', state: 'active', protectionLevel: 'DEGRADED',
      approvedBy: ['ops-a', 'ops-b'], requestedBy: 'ops-requester', ticket: 'CHG-D06',
      grantedAt: T0, expiresAt: T1, validNow: true,
      scopeJson: JSON.stringify({ allowedActions: ['dispatch', 'ingress.accept'], domains: ['dom-1'] }),
    },
    isolationEvidence: {
      present: true, path: '/run/rcs-ha/fence-evidence.json', readAt: T0,
      contentJson: JSON.stringify({ method: 'BMC', target: 'node-a', approvedBy: ['ops-a', 'ops-b'] }),
    },
    reconciliation: {
      activeTasks: 3, unknownCommandResults: 1, unknownOccupancy: 0,
      inFlightHandoffs: 1, outboxPending: 2, outboxReview: 1, frozenResources: 0, checkedAt: T0,
    },
    ...over,
  };
}

// dispatchState 是调度员主体（仅 system.read）的响应：业务字段可见、敏感字段打码。
function dispatchState(over = {}) {
  const base = fullState();
  delete base.isolationEvidence;
  return {
    ...base,
    mode: { ...base.mode, updatedBy: '' },
    epoch: { ...base.epoch, timelineId: '0', promotedBy: '', reason: '' },
    gates: base.gates.map((g) => ({ ...g, actor: '', ticket: '', approvers: [], scope: '', bootId: '' })),
    lease: { ...base.lease, holderNode: '', holderInstance: '', grantId: '' },
    degradedGrant: { ...base.degradedGrant, scopeJson: '', approvedBy: [], ticket: '' },
    redactedFields: D06_FIELDS,
    redactedBlocks: ['isolationEvidence'],
    ...over,
  };
}

// degradedState 是降级态 + 写入范围被打码（触发 write 派生 UNKNOWN）。
function degradedState() {
  const base = dispatchState();
  return {
    ...base,
    mode: { ...base.mode, mode: 'ACTIVE_DEGRADED', protectionLevel: 'DEGRADED', degradedGrantId: 'grant-d06' },
  };
}

// ---------- 用例：每个用例 = 一次响应 + 一组断言 ----------
// 断言类型：
//   text    sel 的 innerText 必须包含 has、不得包含 lacks
//   count   sel 命中数在 [min,max]
//   exists / absent
//   top     元素顶边在视口 [min,max] 内（深链定位校验）
//   scroll  页面纵向滚动量 >= min
//   order   多个元素按给定顺序出现（首项校验）
//   body    整页文本包含 / 不包含（用于整页红态、顶部提示）
const CASES = [
  {
    id: 'c1-ops-full',
    desc: '运维（system.read + system.read.sensitive）七卡全量，无打码、无降级',
    role: 'ops',
    token: 'console-ops',
    state: () => fullState(),
    waitFor: '#pv-mode',
    expects: [
      { kind: 'body', has: ['读取时间（本地）', 'requestId：', 'req-c1-ops-full'], lacks: ['字段级打码', '部分子块降级', 'HA 未启用'] },
      { kind: 'exists', sel: '#pv-mode' },
      { kind: 'exists', sel: '#pv-gates' },
      { kind: 'exists', sel: '#pv-epoch' },
      { kind: 'exists', sel: '#pv-isolation' },
      { kind: 'exists', sel: '#pv-grant' },
      { kind: 'exists', sel: '#pv-reconciliation' },
      { kind: 'exists', sel: '#pv-lease' },
      { kind: 'text', sel: '#pv-mode', has: ['ACTIVE_SYNC', 'ASYNC_WAL', 'ops-lead', '是（不返回令牌原文）'], lacks: ['无权限', '无生产状态行'] },
      { kind: 'text', sel: '#pv-epoch', has: ['站点代次', 'observe', 'rcs-core'], lacks: ['无代次记录'] },
      // bb806fe：#36 把派生 write 改成「ingress 与 dispatch 同时批准」，hint 与判定依据文案随之变化。
      { kind: 'text', sel: '#pv-gates', has: ['ingress / dispatch（write 由租约+代次+门禁派生）', '写入放行（OPEN）', '模式/租约/两条门禁同时成立', '已放行', 'CHG-B1B', 'dispatch 门禁', '已批准'], lacks: ['未放行', '三项必要条件同时成立'] },
      { kind: 'order', sel: '#pv-gates table.data tbody tr td:first-of-type', first: 'ingress', second: 'dispatch' },
      { kind: 'text', sel: '#pv-lease', has: ['持有中', 'node-a', 'boot-b1b', 'grant-lease-1'], lacks: ['未发现租约'] },
      { kind: 'text', sel: '#pv-grant', has: ['当前有效', 'grant-d06', '授权范围（scopeJson', 'CHG-D06'], lacks: ['授权范围被服务端打码', '无降级授权'] },
      { kind: 'text', sel: '#pv-isolation', has: ['已读取', 'fence-evidence.json', '证据内容（contentJson', 'BMC'], lacks: ['未提供隔离证据', '无权限查看隔离证据'] },
      { kind: 'text', sel: '#pv-reconciliation', has: ['在途对账', 'activeTasks', 'unknownCommandResults'], lacks: ['无在途对账视图'] },
      { kind: 'count', sel: '.locked', min: 0, max: 0 },
    ],
  },
  {
    id: 'c2-dispatcher-redacted',
    desc: '调度员（仅 system.read）灰锁：0 个 403、15 项字段打码、隔离证据整块隐藏',
    role: 'dispatcher',
    token: 'console-dispatch',
    state: () => dispatchState(),
    waitFor: '#pv-mode',
    expects: [
      { kind: 'body', has: ['字段级打码：无敏感授权（HTTP 200）', 'redactedBlocks：isolationEvidence'], lacks: ['部分子块降级', 'HA 未启用', '无权限：缺少动作码 system.read'] },
      { kind: 'text', sel: '#pv-mode', has: ['ACTIVE_SYNC', '已打码 1', '无权限'], lacks: ['无生产状态行'] },
      { kind: 'text', sel: '#pv-epoch', has: ['已打码 3', '站点代次'], lacks: ['无代次记录'] },
      { kind: 'text', sel: '#pv-gates', has: ['已打码 5', '写入放行（OPEN）', '已放行'], lacks: ['未放行'] },
      { kind: 'text', sel: '#pv-gates', has: ['site-b1b'], lacks: [] },
      { kind: 'text', sel: '#pv-lease', has: ['持有中', '已打码 3', '无权限'], lacks: ['未发现租约'] },
      { kind: 'text', sel: '#pv-grant', has: ['当前有效', '已打码 3', '授权范围被服务端打码（不是「未配置」）'], lacks: ['无降级授权'] },
      { kind: 'text', sel: '#pv-isolation', has: ['redactedBlocks: isolationEvidence', '无权限查看隔离证据'], lacks: ['未提供隔离证据', '读取失败'] },
      { kind: 'text', sel: '#pv-reconciliation', has: ['activeTasks', 'unknownCommandResults'], lacks: [] },
      { kind: 'count', sel: '#pv-mode .locked', min: 1, max: 1 },
      { kind: 'count', sel: '#pv-lease .locked', min: 3, max: 3 },
    ],
  },
  {
    id: 'c3-mode-block-error',
    desc: '特例一：mode 子块读失败 → 黄态降级，不得退化成「无生产状态行」',
    role: 'ops',
    token: 'console-ops',
    state: () => {
      const s = fullState();
      delete s.mode;
      s.blockErrors = [{ block: 'mode', code: 'BLOCK_UNAVAILABLE', message: '子块读取失败' }];
      s.unavailableBlocks = ['mode'];
      return s;
    },
    waitFor: '#pv-mode',
    expects: [
      { kind: 'body', has: ['部分子块降级展示（可重试）', '生产模式(BLOCK_UNAVAILABLE)'], lacks: [] },
      { kind: 'exists', sel: '[data-prod-retry]' },
      { kind: 'text', sel: '#pv-mode', has: ['生产模式暂不可用（可重试）', 'BLOCK_UNAVAILABLE', '读失败不等于 mode.exists=false'], lacks: ['无生产状态行', '已打码'] },
      { kind: 'text', sel: '#pv-gates', has: ['写入态未知（UNKNOWN）', '生产模式读取失败'], lacks: ['写入放行（OPEN）'] },
      { kind: 'text', sel: '#pv-epoch', has: ['站点代次', 'rcs-core'], lacks: [] },
      { kind: 'text', sel: '#pv-lease', has: ['持有中'], lacks: [] },
      { kind: 'text', sel: '#pv-isolation', has: ['已读取'], lacks: ['读取失败'] },
    ],
  },
  {
    id: 'c4-isolation-read-error',
    desc: '特例二：隔离证据 present=false + error → 红卡「读取失败」，不得说成「未提供证据」',
    role: 'ops',
    token: 'console-ops',
    state: () => fullState({
      isolationEvidence: {
        present: false, path: '/run/rcs-ha/fence-evidence.json', readAt: T0,
        error: '读取隔离证据失败',
      },
    }),
    waitFor: '#pv-isolation',
    expects: [
      { kind: 'text', sel: '#pv-isolation', has: ['读取失败', '隔离证据读取失败（不是「未提供证据」）', 'present=false', '读取隔离证据失败'], lacks: ['未提供隔离证据', '无权限查看隔离证据'] },
      // 隔离证据不参与 write 派生：其余条件满足时仍应 OPEN。
      { kind: 'text', sel: '#pv-gates', has: ['写入放行（OPEN）'], lacks: ['写入态未知（UNKNOWN）'] },
      { kind: 'body', has: [], lacks: ['部分子块降级展示'] },
    ],
  },
  {
    id: 'c5-degraded-scope-redacted',
    desc: '特例三：降级态 + scopeJson 打码 → write 派生 UNKNOWN（lock 色），不给 OPEN/CLOSED',
    role: 'dispatcher',
    token: 'console-dispatch',
    state: () => degradedState(),
    waitFor: '#pv-mode',
    expects: [
      { kind: 'text', sel: '#pv-mode', has: ['ACTIVE_DEGRADED', 'DEGRADED'], lacks: ['无生产状态行'] },
      { kind: 'text', sel: '#pv-grant', has: ['授权范围被服务端打码（不是「未配置」）', '当前有效'], lacks: ['无降级授权'] },
      { kind: 'text', sel: '#pv-gates', has: ['写入态未知（UNKNOWN）', '降级授权生效、写入范围待运维确认', '无权限'], lacks: ['写入放行（OPEN）', '写入受限（CLOSED）'] },
    ],
  },
  {
    id: 'c6-403-red',
    desc: '特例四：令牌缺 system.read → 整页红态，七卡全不渲染',
    role: 'dispatcher',
    token: 'console-nogrant',
    status: 403,
    body: {
      code: 'PermissionDenied',
      msg: '缺少动作码 system.read',
      reason: 'ACTION_ACCESS_DENIED',
      requestId: 'req-c6-403-red',
    },
    waitFor: '.state.error',
    expects: [
      { kind: 'body', has: ['无权限：缺少动作码 system.read（HTTP 403 PermissionDenied）', 'ACTION_ACCESS_DENIED', 'rcs_core.console_grants', 'req-c6-403-red'], lacks: ['无生产状态行'] },
      { kind: 'absent', sel: '#pv-mode' },
      { kind: 'absent', sel: '#pv-gates' },
      { kind: 'absent', sel: '#pv-epoch' },
      { kind: 'absent', sel: '#pv-isolation' },
      { kind: 'absent', sel: '#pv-grant' },
      { kind: 'absent', sel: '#pv-reconciliation' },
      { kind: 'absent', sel: '#pv-lease' },
      { kind: 'exists', sel: '.state.error' },
    ],
  },
  {
    id: 'c7-empty-standalone',
    desc: '空态：HA 未启用 + 无生产状态行 → 七卡空态语义，write 派生 CLOSED',
    role: 'ops',
    token: 'console-ops',
    state: () => ({
      haEnabled: false,
      mode: { exists: false },
      epoch: { hasEpoch: false },
      gates: [],
      lease: { found: false },
      degradedGrant: { found: false },
      isolationEvidence: { present: false, readAt: T0 },
      reconciliation: { activeTasks: 0, unknownCommandResults: 0, checkedAt: T0 },
    }),
    waitFor: '#pv-mode',
    expects: [
      { kind: 'body', has: ['HA 未启用'], lacks: ['字段级打码', '部分子块降级'] },
      { kind: 'text', sel: '#pv-mode', has: ['无生产状态行', 'mode.exists=false'], lacks: ['读取失败'] },
      { kind: 'text', sel: '#pv-gates', has: ['HA 未启用，门禁文件为空', '写入受限（CLOSED）'], lacks: ['写入放行（OPEN）'] },
      { kind: 'text', sel: '#pv-epoch', has: ['无代次记录'], lacks: [] },
      { kind: 'text', sel: '#pv-lease', has: ['未发现租约'], lacks: [] },
      { kind: 'text', sel: '#pv-grant', has: ['无降级授权'], lacks: [] },
      { kind: 'text', sel: '#pv-isolation', has: ['未提供隔离证据'], lacks: ['读取失败', '无权限查看隔离证据'] },
    ],
  },
  {
    id: 'c8-write-dispatch-denied',
    desc: 'bb806fe 新口径：ingress 已批准但 dispatch 未批准 → 派生写入态 CLOSED（停写以 dispatch 失效为准）',
    role: 'ops',
    token: 'console-ops',
    state: () => {
      const s = fullState();
      s.gates = s.gates.map((g) => (g.gate === 'dispatch' ? { ...g, approved: false, reason: 'dispatch 已撤销' } : g));
      return s;
    },
    waitFor: '#pv-gates',
    expects: [
      { kind: 'text', sel: '#pv-gates', has: ['写入受限（CLOSED）', '存在未满足的写入条件（停写以 dispatch 失效为准）', '未放行', 'dispatch 门禁', '未批准'], lacks: ['写入放行（OPEN）'] },
      { kind: 'body', has: [], lacks: ['部分子块降级展示'] },
    ],
  },
  {
    id: 'c9-gates-unavailable-only',
    desc: 'bb806fe 新口径：gates 仅在 unavailableBlocks（块已完整下发）→ 不按整块降级，write 仍可 OPEN',
    role: 'ops',
    token: 'console-ops',
    state: () => {
      const s = fullState();
      s.unavailableBlocks = ['gates'];
      s.gates = s.gates.map((g) => (g.gate === 'ingress' ? { ...g, error: 'gates[1].approvers 读取超时（逐项）' } : g));
      return s;
    },
    waitFor: '#pv-gates',
    expects: [
      { kind: 'text', sel: '#pv-gates', has: ['unavailableBlocks', '不按整块降级处理', '写入放行（OPEN）', 'gates[1].approvers 读取超时（逐项）'], lacks: ['本次未下发门禁条目', '写入态未知（UNKNOWN）'] },
      { kind: 'body', has: [], lacks: ['部分子块降级展示'] },
    ],
  },
  {
    id: 'c10-gates-block-error',
    desc: 'bb806fe 新口径：blockErrors 含 gates → 表格按已下发条目渲染、缺失字段「未下发」占位，write 一律 UNKNOWN',
    role: 'ops',
    token: 'console-ops',
    state: () => {
      const s = fullState();
      delete s.gates;
      s.gates = [{ gate: 'ingress', approved: true, epoch: '1', error: '门禁文件读取超时' }];
      s.blockErrors = [{ block: 'gates', code: 'BLOCK_UNAVAILABLE', message: '门禁子块读取失败' }];
      s.unavailableBlocks = ['gates'];
      return s;
    },
    waitFor: '#pv-gates',
    expects: [
      { kind: 'body', has: ['部分子块降级展示（可重试）'], lacks: [] },
      { kind: 'text', sel: '#pv-gates', has: ['门禁子块读失败（可重试）', '写入态未知（UNKNOWN）', '三重门禁读取失败', '未下发', '门禁自身错误：见上方降级提示'], lacks: ['写入放行（OPEN）', '本次未下发门禁条目'] },
    ],
  },
];

// LIVE_CASES 是真实环境（rcs-api + 真库）的断言集。与 fixture 的差别：
//   1) 降级授权在空库下不存在 → 授权卡必须是「无降级授权」，不能套 fixture 的「已打码 3」；
//   2) 只采真响应，不做任何打桩；响应原文逐案落盘，供 A23 与库内比对。
const LIVE_CASES = [
  {
    id: 'live-ops',
    desc: '运维主体（system.read + system.read.sensitive）：七卡全量、无灰锁',
    role: 'ops',
    token: 'ops-token',
    cards: true,
    waitFor: '#pv-mode',
    expects: [
      { kind: 'body', has: ['读取时间（本地）', 'requestId：'], lacks: ['字段级打码', '部分子块降级', 'HA 未启用', '无权限：'] },
      { kind: 'exists', sel: '#pv-mode' },
      { kind: 'exists', sel: '#pv-gates' },
      { kind: 'exists', sel: '#pv-epoch' },
      { kind: 'exists', sel: '#pv-isolation' },
      { kind: 'exists', sel: '#pv-grant' },
      { kind: 'exists', sel: '#pv-reconciliation' },
      { kind: 'exists', sel: '#pv-lease' },
      { kind: 'text', sel: '#pv-mode', has: ['ACTIVE_SYNC'], lacks: ['无权限', '无生产状态行'] },
      { kind: 'text', sel: '#pv-gates', has: ['写入放行（OPEN）', '模式/租约/两条门禁同时成立', '已放行', 'dispatch 门禁', '已批准', 'CHG-B1B'], lacks: ['未放行'] },
      { kind: 'text', sel: '#pv-epoch', has: ['站点代次', 'observe'], lacks: ['无代次记录'] },
      { kind: 'text', sel: '#pv-lease', has: ['持有中', 'node-b1b', 'boot-b1b'], lacks: ['未发现租约'] },
      { kind: 'text', sel: '#pv-grant', has: ['无降级授权'], lacks: ['授权范围被服务端打码'] },
      { kind: 'text', sel: '#pv-isolation', has: ['未提供隔离证据'], lacks: ['无权限查看隔离证据', '读取失败'] },
      { kind: 'text', sel: '#pv-reconciliation', has: ['在途对账', 'activeTasks'], lacks: [] },
      { kind: 'count', sel: '.locked', min: 0, max: 0 },
    ],
  },
  {
    id: 'live-dispatch',
    desc: '调度员主体（仅 system.read）：灰锁 + 隔离证据整块打码，且 0 个 403',
    role: 'dispatcher',
    token: 'dispatch-token',
    cards: true,
    waitFor: '#pv-mode',
    expects: [
      { kind: 'body', has: ['字段级打码：无敏感授权（HTTP 200）', 'redactedBlocks：isolationEvidence'], lacks: ['部分子块降级', '无权限：缺少动作码'] },
      { kind: 'text', sel: '#pv-mode', has: ['ACTIVE_SYNC', '已打码 1'], lacks: ['无生产状态行'] },
      { kind: 'text', sel: '#pv-epoch', has: ['已打码 3'], lacks: ['无代次记录'] },
      { kind: 'text', sel: '#pv-gates', has: ['已打码 5', '写入放行（OPEN）', '已放行'], lacks: ['未放行'] },
      { kind: 'text', sel: '#pv-lease', has: ['持有中', '已打码 3'], lacks: ['未发现租约'] },
      { kind: 'text', sel: '#pv-isolation', has: ['无权限查看隔离证据'], lacks: ['未提供隔离证据', '读取失败'] },
      { kind: 'text', sel: '#pv-grant', has: ['无降级授权'], lacks: [] },
      { kind: 'count', sel: '.locked', min: 15, max: 40 },
    ],
  },
  {
    id: 'live-403',
    desc: '越权三件套之页面：nogrant 令牌缺 system.read → 整页红态，七卡全不渲染',
    role: 'dispatcher',
    token: 'nogrant-token',
    waitFor: '.state.error',
    expects: [
      { kind: 'body', has: ['无权限：缺少动作码 system.read（HTTP 403 PermissionDenied）', 'ACTION_ACCESS_DENIED', 'rcs_core.console_grants'], lacks: ['无生产状态行'] },
      { kind: 'absent', sel: '#pv-mode' },
      { kind: 'absent', sel: '#pv-gates' },
      { kind: 'absent', sel: '#pv-epoch' },
      { kind: 'absent', sel: '#pv-isolation' },
      { kind: 'absent', sel: '#pv-grant' },
      { kind: 'absent', sel: '#pv-reconciliation' },
      { kind: 'absent', sel: '#pv-lease' },
      { kind: 'exists', sel: '.state.error' },
    ],
  },
];

// 深链用例：在 c1 的全量响应下校验 #/system/takeover?view=... 的定位。
// 首卡（mode）在页面顶部，其余卡必须真的滚动到位。
const DEEP_LINKS = [
  { view: 'gates', sel: '#pv-gates' },
  { view: 'isolationEvidence', sel: '#pv-isolation' },
  { view: 'reconciliation', sel: '#pv-reconciliation' },
  { view: 'lease', sel: '#pv-lease' },
  { view: 'epoch', sel: '#pv-epoch' },
  // 未登记的 view：按实现静默不滚动（pv-<view> 不存在），页面其余功能不受影响。
  { view: 'no-such-view', sel: null },
];

// ---------- 静态站点服务（fixture 模式） ----------
const MIME = {
  '.html': 'text/html; charset=utf-8',
  '.js': 'text/javascript; charset=utf-8',
  '.mjs': 'text/javascript; charset=utf-8',
  '.css': 'text/css; charset=utf-8',
  '.json': 'application/json; charset=utf-8',
  '.svg': 'image/svg+xml',
  '.png': 'image/png',
  '.ico': 'image/x-icon',
  '.woff2': 'font/woff2',
};

function startStaticServer(root) {
  const server = http.createServer(async (req, res) => {
    try {
      const urlPath = decodeURIComponent(new URL(req.url, 'http://x').pathname);
      let rel = urlPath.replace(/^\/+/, '');
      if (rel === '') rel = 'index.html';
      const target = path.join(root, rel);
      if (!target.startsWith(root)) {
        res.writeHead(403).end('forbidden');
        return;
      }
      let stat = await fsp.stat(target).catch(() => null);
      let file = target;
      if (!stat || stat.isDirectory()) {
        file = path.join(root, 'index.html');
        stat = await fsp.stat(file).catch(() => null);
      }
      if (!stat) {
        res.writeHead(404).end('not found');
        return;
      }
      res.writeHead(200, {
        'Content-Type': MIME[path.extname(file).toLowerCase()] || 'application/octet-stream',
        'Cache-Control': 'no-store',
      });
      fs.createReadStream(file).pipe(res);
    } catch (err) {
      res.writeHead(500).end(String(err));
    }
  });
  return new Promise((resolve) => {
    server.listen(Number(args.port || 0), '127.0.0.1', () => {
      resolve({ server, base: `http://127.0.0.1:${server.address().port}/` });
    });
  });
}

// ---------- 断言执行 ----------
async function textOf(page, sel) {
  const loc = page.locator(sel).first();
  if ((await loc.count()) === 0) return null;
  return (await loc.innerText()).replace(/\s+/g, ' ').trim();
}

async function runExpect(page, exp, rec) {
  const push = (ok, label, detail) => rec.push({ ok, label, detail: detail || '' });
  switch (exp.kind) {
    case 'body': {
      const body = (await page.locator('body').innerText()).replace(/\s+/g, ' ');
      for (const needle of exp.has || []) {
        push(body.includes(needle), `整页包含「${needle}」`, body.includes(needle) ? '' : '未出现');
      }
      for (const needle of exp.lacks || []) {
        push(!body.includes(needle), `整页不含「${needle}」`, body.includes(needle) ? '却出现了' : '');
      }
      break;
    }
    case 'text': {
      const text = await textOf(page, exp.sel);
      if (text === null) {
        push(false, `${exp.sel} 存在`, '元素缺失');
        break;
      }
      for (const needle of exp.has || []) {
        push(text.includes(needle), `${exp.sel} 含「${needle}」`, text.includes(needle) ? '' : `实际：${text.slice(0, 240)}`);
      }
      for (const needle of exp.lacks || []) {
        push(!text.includes(needle), `${exp.sel} 不含「${needle}」`, text.includes(needle) ? `实际：${text.slice(0, 240)}` : '');
      }
      break;
    }
    case 'count': {
      const n = await page.locator(exp.sel).count();
      const ok = n >= exp.min && n <= exp.max;
      push(ok, `${exp.sel} 命中 ${n} 个（期望 ${exp.min}–${exp.max}）`);
      break;
    }
    case 'exists': {
      const n = await page.locator(exp.sel).count();
      push(n > 0, `${exp.sel} 存在`, n > 0 ? '' : '未找到');
      break;
    }
    case 'absent': {
      const n = await page.locator(exp.sel).count();
      push(n === 0, `${exp.sel} 不存在`, n === 0 ? '' : `仍有 ${n} 个`);
      break;
    }
    case 'order': {
      const first = await textOf(page, exp.sel);
      push(first !== null && (first.includes(exp.first) || (exp.second && first.includes(exp.second))),
        `${exp.sel} 首行=${exp.first}`, `实际首行：${first}`);
      if (first !== null && exp.second) {
        push(first.includes(exp.first), `首行必须是 ${exp.first}（不是 ${exp.second}）`, `实际首行：${first}`);
      }
      break;
    }
    case 'top': {
      const box = await page.locator(exp.sel).first().boundingBox();
      if (!box) {
        push(false, `${exp.sel} 有可见框`, '无 boundingBox');
        break;
      }
      const ok = box.y >= exp.min && box.y <= exp.max;
      push(ok, `${exp.sel} 顶边 y=${Math.round(box.y)} 落在 [${exp.min},${exp.max}]`);
      break;
    }
    case 'scroll': {
      const y = await page.evaluate(() => window.scrollY);
      push(y >= exp.min, `页面滚动量 ${Math.round(y)} ≥ ${exp.min}`);
      break;
    }
    default:
      push(false, `未知断言类型 ${exp.kind}`);
  }
}

// ---------- 主流程 ----------
async function main() {
  if (mode === 'fixture' && !args.root) {
    console.error('fixture 模式必须给 --root=<console static 目录>');
    process.exit(2);
  }
  const rootDir = mode === 'fixture' ? path.resolve(args.root) : '';
  if (mode === 'fixture' && !fs.existsSync(path.join(rootDir, 'index.html'))) {
    console.error(`--root 下没有 index.html：${rootDir}`);
    process.exit(2);
  }
  if (mode === 'live' && !args.base) {
    console.error('live 模式必须给 --base=http://host:port/console/');
    process.exit(2);
  }

  await fsp.mkdir(path.join(outDir, 'shots'), { recursive: true });

  const chromium = loadChromium();
  const browser = await chromium.launch({
    executablePath: chromePath,
    args: ['--no-sandbox', '--disable-dev-shm-usage', '--force-device-scale-factor=1'],
  });

  let server = null;
  let base = args.base;
  if (mode === 'fixture') {
    const started = await startStaticServer(rootDir);
    server = started.server;
    base = started.base;
  }

  const results = [];
  const shots = [];
  const caseMeta = [];
  let failed = 0;

  // live 模式跑 LIVE_CASES（真响应）；--expect 可只跑其中一条。
  const cases = mode === 'fixture'
    ? CASES.filter((c) => !only || only.includes(c.id))
    : LIVE_CASES.filter((c) => (!only || only.includes(c.id)) && (!args.expect || c.id === args.expect));

  for (const c of cases) {
    const caseRole = args.role || c.role;
    const caseToken = args.token || c.token || queryToken;
    const context = await browser.newContext({ viewport, deviceScaleFactor: 1 });
    const prefs = { siteId, token: caseToken, opsToken: caseToken, roleId: caseRole, theme: 'dark' };
    await context.addInitScript((p) => {
      sessionStorage.setItem('rcs-console-prefs', JSON.stringify(p));
    }, prefs);

    const page = await context.newPage();
    page.on('pageerror', (err) => {
      results.push({ case: c.id, ok: false, label: '页面 JS 异常', detail: err.message });
      failed += 1;
    });

    // 抓 production-state 响应原文：fixture 用于核对打桩内容，live 是 A23 与库内比对的原始证据。
    let prodResp = null;
    page.on('response', async (resp) => {
      if (!resp.url().includes('/console/production-state')) return;
      try {
        prodResp = { status: resp.status(), headers: resp.headers(), body: await resp.text() };
      } catch { /* 响应体不可读时留空，不影响断言 */ }
    });

    if (mode === 'fixture') {
      await page.route('**/api/v1/**', async (route) => {
        const u = new URL(route.request().url());
        const json = (status, body, rid) => route.fulfill({
          status,
          headers: { 'Content-Type': 'application/json', 'X-Request-Id': rid },
          body: JSON.stringify(body),
        });
        if (u.pathname.endsWith('/console/production-state')) {
          const rid = `req-${c.id}`;
          if (c.status && c.status !== 200) return json(c.status, c.body, c.body.requestId || rid);
          return json(200, c.state(), rid);
        }
        if (u.pathname.endsWith('/ops/status')) {
          return json(200, {
            dependencies: [{ name: 'rcs-core', reachable: true, latencyMs: 3 }],
            health: { activeTasks: 3, waitingTasks: 0, runningTasks: 3, outboxPending: 2 },
          }, `req-ops-${c.id}`);
        }
        if (u.pathname.endsWith('/ops/outbox-backlog')) {
          return json(200, { pending: 2, review: 1, items: [] }, `req-outbox-${c.id}`);
        }
        if (u.pathname.endsWith('/ops/audit')) return json(200, { records: [] }, `req-audit-${c.id}`);
        return json(404, { code: 'NOT_FOUND', msg: 'fixture 未提供该端点' }, `req-404-${c.id}`);
      });
    }

    const url = `${base}#/system/takeover`;
    const startedAt = Date.now();
    await page.goto(url, { waitUntil: 'domcontentloaded' });
    try {
      await page.waitForSelector(c.waitFor || '#pv-mode', { timeout: 15000 });
    } catch {
      const body = (await page.locator('body').innerText().catch(() => '')).slice(0, 400);
      results.push({ case: c.id, ok: false, label: `等待 ${c.waitFor || '#pv-mode'} 超时`, detail: body });
      failed += 1;
    }
    // 等渲染稳定（mount 内 await 已结束，元信息行是最后一块）。
    await page.waitForTimeout(120);

    const rec = [];
    for (const exp of c.expects) await runExpect(page, exp, rec);

    const shot = path.join('shots', `${c.id}.png`);
    await page.screenshot({ path: path.join(outDir, shot), fullPage: true });
    shots.push(shot);

    // 元信息条（读取时间 + requestId）单独出图：每张卡截图都要能对上同一刻的请求。
    const metaText = (await page.locator('#pv-read-meta').innerText().catch(() => ''))
      .replace(/\s+/g, ' ').trim();
    if (metaText) {
      const metaShot = path.join('shots', `meta--${c.id}.png`);
      const metaLoc = page.locator('#pv-read-meta').first();
      if (await metaLoc.count()) {
        await metaLoc.screenshot({ path: path.join(outDir, metaShot) }).catch(() => {});
        shots.push(metaShot);
      }
    }

    // 七卡分卡图：fixture 全量用例与 live 两个角色都出。
    if (c.cards || c.id === 'c1-ops-full') {
      for (const id of PV_CARDS) {
        const loc = page.locator(`#${id}`).first();
        if (await loc.count()) {
          const name = path.join('shots', `card--${id}--${c.id}.png`);
          await loc.screenshot({ path: path.join(outDir, name) });
          shots.push(name);
        }
      }
    }

    // 响应原文落盘（含状态码与 X-Request-Id），供 A23 与库内逐项比对。
    let respFile = '';
    if (prodResp) {
      await fsp.mkdir(path.join(outDir, 'responses'), { recursive: true });
      respFile = path.join('responses', `production-state--${c.id}.json`);
      await fsp.writeFile(path.join(outDir, respFile), JSON.stringify(prodResp, null, 2));
      shots.push(respFile);
    }
    caseMeta.push({
      case: c.id,
      status: prodResp ? prodResp.status : 0,
      requestId: prodResp ? (prodResp.headers['x-request-id'] || '') : '',
      readMeta: metaText,
      responseFile: respFile,
    });

    const caseOk = rec.every((r) => r.ok);
    for (const r of rec) {
      results.push({ case: c.id, ...r });
      if (!r.ok) failed += 1;
    }
    results.push({
      case: c.id, ok: caseOk, label: `用例结论：${caseOk ? 'PASS' : 'FAIL'}`,
      detail: `${rec.filter((r) => r.ok).length}/${rec.length} 条断言通过，耗时 ${Date.now() - startedAt}ms`,
    });
    await context.close();
  }

  // 深链定位校验（fixture 模式，运维全量响应）。
  if (mode === 'fixture' && (!only || only.includes('deep-link'))) {
    const c1 = CASES.find((c) => c.id === 'c1-ops-full');
    for (const dl of DEEP_LINKS) {
      const context = await browser.newContext({ viewport, deviceScaleFactor: 1 });
      await context.addInitScript((p) => {
        sessionStorage.setItem('rcs-console-prefs', JSON.stringify(p));
      }, { siteId, token: 'console-ops', opsToken: 'console-ops', roleId: 'ops', theme: 'dark' });
      const page = await context.newPage();
      await page.route('**/api/v1/**', async (route) => {
        const u = new URL(route.request().url());
        if (u.pathname.endsWith('/console/production-state')) {
          return route.fulfill({
            status: 200,
            headers: { 'Content-Type': 'application/json', 'X-Request-Id': `req-deep-${dl.view}` },
            body: JSON.stringify(c1.state()),
          });
        }
        if (u.pathname.endsWith('/ops/status')) {
          return route.fulfill({ status: 200, headers: { 'Content-Type': 'application/json' }, body: '{"dependencies":[],"health":{}}' });
        }
        return route.fulfill({ status: 200, headers: { 'Content-Type': 'application/json' }, body: '{}' });
      });
      await page.goto(`${base}#/system/takeover?view=${dl.view}`, { waitUntil: 'domcontentloaded' });
      await page.waitForSelector('#pv-mode', { timeout: 15000 });
      await page.waitForTimeout(200);

      const rec = [];
      const scrollY = await page.evaluate(() => window.scrollY);
      if (dl.sel) {
        const box = await page.locator(dl.sel).first().boundingBox();
        if (!box) {
          rec.push({ ok: false, label: `${dl.sel} 可定位`, detail: '无 boundingBox' });
        } else {
          // 定位口径：scrollIntoView({block:'start'}) 后元素应完整落在视口内。
          // 末卡（如对账）受页面最大滚动量限制，只能贴底，因此判「完整可见」而非「贴顶」。
          const bottom = box.y + box.height;
          const ok = box.y >= -2 && bottom <= viewport.height + 2;
          rec.push({
            ok,
            label: `${dl.view} → 卡在视口内（y=${Math.round(box.y)}, 底=${Math.round(bottom)}, 视口高=${viewport.height}）`,
          });
        }
        // mode 在首屏时滚动量为 0 属正常；其余卡必须产生滚动。
        if (dl.sel !== '#pv-mode') {
          rec.push({ ok: scrollY > 200, label: `${dl.view} → 产生滚动（scrollY=${Math.round(scrollY)}）` });
        }
      } else {
        rec.push({ ok: scrollY === 0, label: `非法 view=${dl.view} 不滚动（scrollY=${Math.round(scrollY)}）` });
        rec.push({ ok: (await page.locator('#pv-gates').count()) > 0, label: '非法 view 不影响七卡渲染' });
      }

      const name = path.join('shots', `deep--${dl.view}.png`);
      await page.screenshot({ path: path.join(outDir, name), fullPage: false });
      shots.push(name);
      const ok = rec.every((r) => r.ok);
      for (const r of rec) {
        results.push({ case: `deep-${dl.view}`, ...r });
        if (!r.ok) failed += 1;
      }
      results.push({ case: `deep-${dl.view}`, ok, label: `深链结论：${ok ? 'PASS' : 'FAIL'}`, detail: '' });
      await context.close();
    }
  }

  await browser.close();
  if (server) server.close();

  // 产物清单 + 断言明细
  const files = [];
  for (const rel of shots) {
    const abs = path.join(outDir, rel);
    const buf = await fsp.readFile(abs);
    files.push({ name: rel, bytes: buf.length, sha256: crypto.createHash('sha256').update(buf).digest('hex') });
  }
  const rev = args.rev || '';
  const manifest = {
    generator: 'a23-shots.mjs',
    generatedAt: new Date().toISOString(),
    mode,
    implRef: rev,
    siteId,
    viewport,
    baseUrl: base,
    assertions: results,
    cases: caseMeta,
    summary: {
      total: results.length,
      failed,
      pass: failed === 0,
    },
    files,
  };
  await fsp.writeFile(path.join(outDir, 'manifest.json'), JSON.stringify(manifest, null, 2));

  // 控制台摘要
  const width = (s) => (s.length > 78 ? s.slice(0, 75) + '...' : s);
  for (const r of results) {
    const mark = r.ok ? 'PASS' : 'FAIL';
    console.log(`[${mark}] ${r.case} · ${width(r.label)}${r.ok || !r.detail ? '' : ` — ${width(r.detail)}`}`);
  }
  console.log(`\n断言 ${results.length} 条，失败 ${failed} 条；产物 ${files.length} 个 → ${outDir}`);
  if (failed) {
    console.log('结论：FAIL（不得计入 A23 通过）');
    process.exit(1);
  }
  console.log('结论：PASS');
}

main().catch((err) => {
  console.error('脚本异常：', err);
  process.exit(2);
});
