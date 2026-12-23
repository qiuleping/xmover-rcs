// 仅用于本地验证的 mock 服务：静态托管控制台 + 按真实响应形状伪造接管路由。
const http = require('http');
const fs = require('fs');
const path = require('path');

const ROOT = '/workspace/xmover-rcs-clb3ylz4/rcs-runtime/web/console/static';
const SITE = 'site-a';
const now = Date.now();
const iso = (ms) => new Date(ms).toISOString();

function makeTask(id, state, version, extra = {}) {
  return {
    taskId: id,
    externalTaskId: `WMS-${id}`,
    sourceId: 'wms',
    state,
    taskVersion: String(version),
    priorityClass: 'TASK_PRIORITY_NORMAL',
    vehicleId: 'AGV-01',
    machineType: 'LIFT',
    currentStepId: 'step-3',
    createdAt: iso(now - 3600_000),
    updatedAt: iso(now - 60_000),
    ...extra,
  };
}

function takeovers() {
  return {
    'T-DEMO-1': [
      {
        takeoverId: 'tk-f1', taskId: 'T-DEMO-1', kind: 'FORCED', state: 'PENDING', forced: true,
        reason: '强制接管：人工避障', createdBy: 'alice', issuedBy: 'bob-issuer',
        issuedAt: iso(now - 60_000), expiresAt: iso(now + 9 * 60_000),
        confirmedBy: null, confirmedAt: null, confirmNote: '', cargoId: '', positionNode: '',
        createdAt: iso(now - 120_000), updatedAt: iso(now - 60_000),
      },
      {
        takeoverId: 'tk-f2', taskId: 'T-DEMO-1', kind: 'FORCED', state: 'ACKNOWLEDGED', forced: true,
        reason: '强制接管：载货现场处置', createdBy: 'alice', issuedBy: 'bob-issuer',
        issuedAt: iso(now - 20 * 60_000), expiresAt: iso(now - 10 * 60_000),
        confirmedBy: 'field-lead', confirmedAt: iso(now - 15 * 60_000), confirmNote: '四项核对完成',
        cargoId: 'C-9001', positionNode: 'N-12',
        createdAt: iso(now - 21 * 60_000), updatedAt: iso(now - 15 * 60_000),
      },
      {
        takeoverId: 'tk-a1', taskId: 'T-DEMO-1', kind: 'ASSIST', state: 'PENDING', forced: false,
        reason: '常规协助：现场挪车', createdBy: 'carol', issuedBy: null, issuedAt: null, expiresAt: null,
        confirmedBy: null, confirmedAt: null, confirmNote: '', cargoId: '', positionNode: '',
        createdAt: iso(now - 5 * 60_000), updatedAt: iso(now - 5 * 60_000),
      },
      {
        takeoverId: 'tk-c1', taskId: 'T-DEMO-1', kind: 'CARGO_DROP', state: 'PENDING', forced: false,
        reason: '载货取消自动开单', createdBy: 'system', issuedBy: null, issuedAt: null, expiresAt: null,
        confirmedBy: null, confirmedAt: null, confirmNote: '', cargoId: 'C-1002', positionNode: 'N-07',
        createdAt: iso(now - 3 * 60_000), updatedAt: iso(now - 3 * 60_000),
      },
      {
        takeoverId: 'tk-s1', taskId: 'T-DEMO-1', kind: 'FORCED', state: 'SETTLED', forced: true,
        reason: '强制恢复：已人工复位', createdBy: 'alice', issuedBy: 'bob-issuer',
        issuedAt: iso(now - 70 * 60_000), expiresAt: iso(now - 60 * 60_000),
        confirmedBy: 'field-lead', confirmedAt: iso(now - 65 * 60_000), confirmNote: '现场拆解完成',
        cargoId: '', positionNode: '',
        createdAt: iso(now - 70 * 60_000), updatedAt: iso(now - 50 * 60_000),
      },
    ],
    'T-CREATE-1': [],
    'T-RECOVER-1': [
      {
        takeoverId: 'tk-rec-1', taskId: 'T-RECOVER-1', kind: 'FORCED', state: 'ACKNOWLEDGED', forced: true,
        reason: '强制接管：等待恢复', createdBy: 'alice', issuedBy: 'bob-issuer',
        issuedAt: iso(now - 8 * 60_000), expiresAt: iso(now + 2 * 60_000),
        confirmedBy: 'field-lead', confirmedAt: iso(now - 4 * 60_000), confirmNote: '现场就绪',
        cargoId: 'C-2002', positionNode: 'N-21',
        createdAt: iso(now - 9 * 60_000), updatedAt: iso(now - 4 * 60_000),
      },
    ],
    'T-DENY-1': [],
    'T-BADTOKEN-1': [],
    'T-READ-DISABLED': [],
  };
}

const state = {
  tasks: {
    'T-DEMO-1': makeTask('T-DEMO-1', 'TASK_RUNNING', 7),
    'T-CREATE-1': makeTask('T-CREATE-1', 'TASK_PAUSED', 3),
    'T-RECOVER-1': makeTask('T-RECOVER-1', 'TASK_RUNNING', 12),
    'T-DENY-1': makeTask('T-DENY-1', 'TASK_RUNNING', 2),
    'T-BADTOKEN-1': makeTask('T-BADTOKEN-1', 'TASK_RUNNING', 2),
    'T-READ-DISABLED': makeTask('T-READ-DISABLED', 'TASK_RUNNING', 1),
  },
  takeovers: takeovers(),
  requests: [],
  tokens: new Map(),
};

function send(res, status, obj) {
  const body = JSON.stringify(obj);
  res.writeHead(status, {
    'Content-Type': 'application/json',
    'X-Request-Id': obj.requestId || 'req-mock',
  });
  res.end(body);
}

function readBody(req) {
  return new Promise((resolve) => {
    let raw = '';
    req.on('data', (c) => { raw += c; });
    req.on('end', () => {
      try { resolve(raw ? JSON.parse(raw) : {}); } catch { resolve({}); }
    });
  });
}

function bearer(req) {
  const auth = req.headers.authorization || '';
  return auth.startsWith('Bearer ') ? auth.slice(7) : '';
}

function taskDetail(id) {
  const summary = state.tasks[id];
  return { summary, steps: [], versions: {}, blockErrors: [], unavailableBlocks: ['payload'] };
}

const server = http.createServer(async (req, res) => {
  const u = new URL(req.url, 'http://127.0.0.1');
  const p = decodeURIComponent(u.pathname);

  if (p === '/__requests') return send(res, 200, state.requests);
  if (p === '/__reset') { state.requests = []; return send(res, 200, { ok: true }); }

  if (p === '/seed') {
    const task = u.searchParams.get('task') || 'T-DEMO-1';
    const token = u.searchParams.get('token') || 'tok-a';
    res.writeHead(200, { 'Content-Type': 'text/html; charset=utf-8' });
    res.end(`<!doctype html><meta charset="utf-8"><script>
      sessionStorage.setItem('rcs-console-prefs', JSON.stringify({
        siteId: '${SITE}', token: '${token}', opsToken: '', roleId: 'admin', theme: 'light'
      }));
      location.replace('/console/#/takeover?taskId=${encodeURIComponent(task)}');
    </script>`);
    return;
  }

  if (p === '/console' || p === '/console/' || p === '/console/index.html') {
    res.writeHead(200, { 'Content-Type': 'text/html; charset=utf-8' });
    res.end(fs.readFileSync(path.join(ROOT, 'index.html')));
    return;
  }
  if (p.startsWith('/console/')) {
    const file = path.join(ROOT, p.slice('/console/'.length));
    if (file.startsWith(ROOT) && fs.existsSync(file) && fs.statSync(file).isFile()) {
      const ext = path.extname(file);
      const type = ext === '.js' ? 'text/javascript' : ext === '.css' ? 'text/css' : 'application/octet-stream';
      res.writeHead(200, { 'Content-Type': `${type}; charset=utf-8` });
      res.end(fs.readFileSync(file));
      return;
    }
  }

  const prefix = `/api/v1/sites/${SITE}`;
  if (!p.startsWith(prefix)) {
    res.writeHead(404); res.end('not found'); return;
  }
  const rest = p.slice(prefix.length);

  if (rest === '/ops/status') return send(res, 200, { health: { failedTasks: 0, activationId: 'act-1' }, dependencies: [] });
  if (rest === '/ops/outbox-backlog') return send(res, 200, { totalPending: 0, totalReview: 0 });

  const mTask = /^\/console\/tasks\/([^/]+)$/.exec(rest);
  if (mTask && req.method === 'GET') {
    const id = mTask[1];
    const summary = state.tasks[id];
    if (!summary) return send(res, 404, { code: 'NotFound', msg: `TASK_NOT_FOUND: 任务 ${id} 不存在`, requestId: 'req-task-404' });
    return send(res, 200, taskDetail(id));
  }

  const mList = /^\/console\/tasks\/([^/]+)\/takeovers$/.exec(rest);
  if (mList && req.method === 'GET') {
    const id = mList[1];
    if (id === 'T-READ-DISABLED') {
      return send(res, 503, {
        code: 'Unavailable', reason: 'CONSOLE_TAKEOVER_READ_DISABLED',
        msg: '接管工单只读查询未配置', requestId: 'req-read-disabled',
      });
    }
    if (!state.tasks[id]) return send(res, 404, { code: 'NotFound', msg: `TASK_NOT_FOUND: 任务 ${id} 不存在`, requestId: 'req-list-404' });
    return send(res, 200, { taskId: id, items: state.takeovers[id] || [] });
  }

  if (rest === '/console/task-action-tokens' && req.method === 'POST') {
    const body = await readBody(req);
    const issuerToken = bearer(req);
    const issuer = issuerToken === 'tok-b' ? 'bob' : 'alice';
    const token = body.targetId === 'T-BADTOKEN-1' ? 'cfm-bad' : `cfm-ok-${state.tokens.size + 1}`;
    state.tokens.set(token, { action: body.action, targetId: body.targetId, issuer });
    state.requests.push({ method: req.method, path: rest, body, token: issuerToken, issuer });
    return send(res, 200, {
      action: body.action, targetKind: body.targetKind || 'TASK', targetId: body.targetId,
      confirmationToken: token, expiresAt: iso(Date.now() + 10 * 60_000), issuerPrincipalId: issuer,
    });
  }

  if (rest === '/console/takeovers' && req.method === 'POST') {
    const body = await readBody(req);
    state.requests.push({ method: req.method, path: rest, body, token: bearer(req) });
    if (body.taskId === 'T-DENY-1') {
      return send(res, 403, {
        code: 'PermissionDenied',
        msg: 'ACTION_ACCESS_DENIED: 缺少 takeover.create 授权',
        requestId: 'req-deny',
      });
    }
    if (body.forced && !body.confirmationToken) {
      return send(res, 409, {
        code: 'FailedPrecondition',
        msg: 'DUAL_CONFIRMATION_REQUIRED: 该动作需要第二操作者确认，请先发放并在提交时携带确认令牌',
        requestId: 'req-dual-required',
      });
    }
    if (body.confirmationToken === 'cfm-bad') {
      return send(res, 409, {
        code: 'FailedPrecondition',
        msg: 'DUAL_CONFIRMATION_INVALID: 双人确认需由另一操作者提交',
        requestId: 'req-dual-invalid',
      });
    }
    const id = `tk-new-${(state.takeovers[body.taskId] || []).length + 1}`;
    const row = {
      takeoverId: id, taskId: body.taskId, kind: body.forced ? 'FORCED' : 'ASSIST', state: 'PENDING',
      forced: Boolean(body.forced), reason: body.reason || '', createdBy: 'alice',
      issuedBy: body.confirmationToken ? 'bob' : null,
      issuedAt: body.confirmationToken ? iso(Date.now() - 1000) : null,
      expiresAt: body.confirmationToken ? iso(Date.now() + 9 * 60_000) : null,
      confirmedBy: null, confirmedAt: null, confirmNote: '', cargoId: '', positionNode: '',
      createdAt: iso(Date.now()), updatedAt: iso(Date.now()),
    };
    state.takeovers[body.taskId] = [row, ...(state.takeovers[body.taskId] || [])];
    return send(res, 200, {
      action: 'takeover.create', taskId: body.taskId,
      takeover: { takeoverId: id, taskId: body.taskId, kind: row.kind, state: 'PENDING', forced: row.forced, reason: row.reason, createdBy: 'alice', createdAt: row.createdAt, updatedAt: row.updatedAt },
    });
  }

  const mConfirm = /^\/console\/takeovers\/([^/]+)\/confirm$/.exec(rest);
  if (mConfirm && req.method === 'POST') {
    const id = mConfirm[1];
    const body = await readBody(req);
    state.requests.push({ method: req.method, path: rest, body, token: bearer(req) });
    const row = Object.values(state.takeovers).flat().find((t) => t.takeoverId === id);
    if (!row) return send(res, 404, { code: 'NotFound', msg: `TAKEOVER_NOT_FOUND: 接管工单 ${id} 不存在`, requestId: 'req-confirm-404' });
    if (row.state !== 'PENDING') {
      return send(res, 409, { code: 'FailedPrecondition', msg: `TAKEOVER_STATE_CONFLICT: 接管工单当前状态 ${row.state}，只有 PENDING 可确认`, requestId: 'req-confirm-conflict' });
    }
    row.state = 'ACKNOWLEDGED';
    row.confirmedBy = 'field-lead-2';
    row.confirmedAt = iso(Date.now());
    row.confirmNote = body.confirmNote || '';
    row.updatedAt = iso(Date.now());
    return send(res, 200, {
      action: 'takeover.confirm', taskId: row.taskId,
      takeover: { takeoverId: id, taskId: row.taskId, kind: row.kind, state: row.state, forced: row.forced, reason: row.reason, createdBy: row.createdBy, confirmedBy: row.confirmedBy, confirmNote: row.confirmNote, createdAt: row.createdAt, updatedAt: row.updatedAt },
    });
  }

  const mRecover = /^\/console\/takeovers\/([^/]+)\/recover$/.exec(rest);
  if (mRecover && req.method === 'POST') {
    const id = mRecover[1];
    const body = await readBody(req);
    state.requests.push({ method: req.method, path: rest, body, token: bearer(req) });
    const row = Object.values(state.takeovers).flat().find((t) => t.takeoverId === id);
    if (!row) return send(res, 404, { code: 'NotFound', msg: `TAKEOVER_NOT_FOUND: 接管工单 ${id} 不存在`, requestId: 'req-recover-404' });
    if (row.state !== 'ACKNOWLEDGED') {
      return send(res, 409, { code: 'FailedPrecondition', msg: row.state === 'PENDING' ? 'TAKEOVER_NOT_ACKNOWLEDGED: 工单仍为 PENDING，须先完成现场实名确认' : `TAKEOVER_STATE_CONFLICT: 工单当前状态 ${row.state}，只有 ACKNOWLEDGED 可强制恢复`, requestId: 'req-recover-state' });
    }
    if (!body.confirmationToken) {
      return send(res, 409, { code: 'FailedPrecondition', msg: 'DUAL_CONFIRMATION_REQUIRED: 该动作需要第二操作者确认，请先发放并在提交时携带确认令牌', requestId: 'req-recover-dual' });
    }
    if (String(body.forceNote || '').trim().length < 8) {
      return send(res, 409, { code: 'FailedPrecondition', msg: 'FORCE_NOTE_REQUIRED: 强制恢复必须填写不少于 8 个字符的现场理由', requestId: 'req-recover-note' });
    }
    row.state = 'SETTLED';
    row.updatedAt = iso(Date.now());
    return send(res, 200, {
      action: 'takeover.recover', taskId: row.taskId,
      takeover: { takeoverId: id, taskId: row.taskId, kind: row.kind, state: row.state, forced: row.forced, reason: row.reason, createdBy: row.createdBy, confirmedBy: row.confirmedBy, createdAt: row.createdAt, updatedAt: row.updatedAt },
    });
  }

  res.writeHead(404); res.end(JSON.stringify({ code: 'NOT_FOUND', msg: 'mock route not found', requestId: 'req-mock-404' }));
});

server.listen(Number(process.env.PORT || 8123), '127.0.0.1', () => {
  console.log(`mock console server on http://127.0.0.1:${server.address().port}`);
});
