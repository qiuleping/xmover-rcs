// headless Chrome 验证：通过 CDP 驱动真实页面，mock 服务按真实响应形状返回。
const { spawn } = require('child_process');
const fs = require('fs');
const http = require('http');
const path = require('path');

const APP_PORT = 8123;
const DBG_PORT = 9333;
const EVID = '/home/trae/console-takeover-page/evidence';
fs.mkdirSync(EVID, { recursive: true });

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

function getJSON(url) {
  return new Promise((resolve, reject) => {
    http.get(url, (res) => {
      let raw = '';
      res.on('data', (c) => { raw += c; });
      res.on('end', () => {
        try { resolve(JSON.parse(raw)); } catch (e) { reject(e); }
      });
    }).on('error', reject);
  });
}

class CDP {
  constructor(wsUrl) {
    this.ws = new WebSocket(wsUrl);
    this.id = 0;
    this.pending = new Map();
    this.ws.onmessage = (ev) => {
      const msg = JSON.parse(ev.data);
      if (msg.id && this.pending.has(msg.id)) {
        const { resolve, reject } = this.pending.get(msg.id);
        this.pending.delete(msg.id);
        if (msg.error) reject(new Error(`${msg.error.code}: ${msg.error.message}`));
        else resolve(msg.result);
      }
    };
  }
  open() {
    return new Promise((resolve, reject) => {
      this.ws.onopen = resolve;
      this.ws.onerror = reject;
    });
  }
  send(method, params = {}) {
    return new Promise((resolve, reject) => {
      const id = ++this.id;
      this.pending.set(id, { resolve, reject });
      this.ws.send(JSON.stringify({ id, method, params }));
    });
  }
  async eval(expression) {
    const r = await this.send('Runtime.evaluate', {
      expression, returnByValue: true, awaitPromise: true,
    });
    if (r.exceptionDetails) {
      throw new Error(`evaluate failed: ${r.exceptionDetails.text} ${(r.exceptionDetails.exception || {}).description || ''}`);
    }
    return r.result.value;
  }
}

const results = [];
function check(name, cond, detail = '') {
  results.push({ name, pass: Boolean(cond), detail: String(detail).slice(0, 500) });
  console.log(`${cond ? 'PASS' : 'FAIL'} ${name}${detail ? ` :: ${String(detail).slice(0, 200)}` : ''}`);
}

(async () => {
  const server = spawn(process.execPath, ['/tmp/takeover-mock-server.js'], {
    env: { ...process.env, PORT: String(APP_PORT) }, stdio: ['ignore', 'pipe', 'inherit'],
  });
  server.stdout.on('data', (d) => process.stdout.write(`[mock] ${d}`));

  const chrome = spawn('/opt/google/chrome/chrome', [
    '--headless=new', '--no-sandbox', '--disable-gpu', '--disable-dev-shm-usage',
    '--hide-scrollbars', '--window-size=1440,1000',
    `--remote-debugging-port=${DBG_PORT}`,
    `--user-data-dir=/tmp/takeover-chrome-${Date.now()}`,
    'about:blank',
  ], { stdio: 'ignore' });

  try {
    let version = null;
    for (let i = 0; i < 60 && !version; i += 1) {
      try { version = await getJSON(`http://127.0.0.1:${DBG_PORT}/json/version`); } catch { await sleep(200); }
    }
    if (!version) throw new Error('chrome devtools not ready');

    let targets = await getJSON(`http://127.0.0.1:${DBG_PORT}/json/list`);
    let page = targets.find((t) => t.type === 'page');
    if (!page) {
      page = await getJSON(`http://127.0.0.1:${DBG_PORT}/json/new?about:blank`);
    }
    const cdp = new CDP(page.webSocketDebuggerUrl);
    await cdp.open();
    await cdp.send('Page.enable');
    await cdp.send('Runtime.enable');
    await cdp.send('Emulation.setDeviceMetricsOverride', { width: 1440, height: 1000, deviceScaleFactor: 1, mobile: false });

    const shots = [];
    const screenshot = async (name) => {
      const r = await cdp.send('Page.captureScreenshot', { format: 'png', captureBeyondViewport: false });
      const file = path.join(EVID, name);
      fs.writeFileSync(file, Buffer.from(r.data, 'base64'));
      shots.push(name);
    };
    const waitFor = async (expr, timeout = 10000, label = expr) => {
      const start = Date.now();
      while (Date.now() - start < timeout) {
        try {
          if (await cdp.eval(`(()=>{try{return Boolean(${expr})}catch(e){return false}})()`)) return true;
        } catch { /* page may be navigating */ }
        await sleep(120);
      }
      let dump = '';
      try {
        const modal = await cdp.eval(`document.querySelector('.overlay .modal')?.innerText||''`);
        const body = await cdp.eval(`document.body.innerText.slice(0,1200)`);
        dump = `\nMODAL:${modal}\nBODY:${body}`;
      } catch { /* ignore */ }
      throw new Error(`wait timeout: ${label}${dump}`);
    };
    const text = (sel) => cdp.eval(`document.querySelector(${JSON.stringify(sel)})?.innerText || ''`);
    const click = async (sel) => {
      const ok = await cdp.eval(`(()=>{const el=document.querySelector(${JSON.stringify(sel)}); if(!el) return false; el.click(); return true;})()`);
      if (!ok) throw new Error(`click not found: ${sel}`);
    };
    const fill = async (sel, value) => {
      const ok = await cdp.eval(`(()=>{const el=document.querySelector(${JSON.stringify(sel)}); if(!el) return false; el.value=${JSON.stringify(value)}; el.dispatchEvent(new Event('input',{bubbles:true})); return true;})()`);
      if (!ok) throw new Error(`fill not found: ${sel}`);
    };
    const select = (sel, value) => cdp.eval(`(()=>{const el=document.querySelector(${JSON.stringify(sel)}); if(!el) return false; el.value=${JSON.stringify(value)}; el.dispatchEvent(new Event('change',{bubbles:true})); return true;})()`);
    const rows = () => cdp.eval(`Array.from(document.querySelectorAll('[data-list-slot] table.data tbody tr')).map(tr=>({id:tr.getAttribute('data-takeover-id'), text:tr.innerText, buttons:Array.from(tr.querySelectorAll('button')).map(b=>({act:b.getAttribute('data-act'),disabled:b.disabled,title:b.title}))}))`);
    const rowById = async (id) => (await rows()).find((r) => r.id === id);
    const goto = async (task, label) => {
      await cdp.eval(`document.querySelectorAll('.overlay,.drawer-wrap').forEach(n=>n.remove()); true`);
      await cdp.eval(`location.hash='#/takeover${task ? `?taskId=${encodeURIComponent(task)}` : ''}'; true`);
      if (task) await waitFor(`(()=>{const t=document.querySelector('[data-task-block]')?.innerText||''; return t.includes(${JSON.stringify(task)}) || t.includes('任务与工单查询失败');})()`, 10000, label || task);
    };
    const closeOverlay = async () => {
      await cdp.eval(`document.querySelectorAll('.overlay [data-close], .overlay .x').forEach(n=>n.click()); true`);
      await waitFor(`!document.querySelector('.overlay')`, 3000, 'overlay closed');
    };
    const requests = async () => getJSON(`http://127.0.0.1:${APP_PORT}/__requests`);

    // 1) 初始列表 + 详情 + 倒计时 + 过滤
    await cdp.send('Page.navigate', { url: `http://127.0.0.1:${APP_PORT}/seed?task=T-DEMO-1` });
    await waitFor(`document.querySelectorAll('[data-list-slot] table.data tbody tr').length===5`, 12000, 'T-DEMO-1 rows');
    let listText = await text('[data-list-slot]');
    check('初始列表渲染 5 张工单', (await rows()).length === 5, listText.slice(0, 80));
    check('列表含签发人/有效期/确认人字段', ['签发人', '有效期倒计时', '确认人 / 确认时间'].every((x) => listText.includes(x)), listText.slice(0, 120));
    check('任务概要渲染 TASK_RUNNING 与 v7', (await text('[data-task-block]')).includes('执行中') && (await text('[data-task-block]')).includes('v7'));
    check('存在未收尾工单时创建按钮置灰', await cdp.eval(`document.querySelector('[data-create]').disabled`), await cdp.eval(`document.querySelector('[data-create]').title`));
    const cd1 = await text('[data-takeover-expires]');
    await sleep(2300);
    const cd2 = await text('[data-takeover-expires]');
    check('有效期倒计时每秒递减', cd1 !== cd2 && cd1.startsWith('剩') && cd2.startsWith('剩'), `${cd1} -> ${cd2}`);
    await screenshot('01-takeover-list.png');

    await select('#tkKind', 'FORCED');
    await waitFor(`document.querySelectorAll('[data-list-slot] table.data tbody tr').length===3`, 3000, 'kind FORCED');
    check('类型过滤 FORCED 命中 3 张', (await rows()).length === 3);
    await select('#tkState', 'SETTLED');
    await waitFor(`document.querySelectorAll('[data-list-slot] table.data tbody tr').length===1`, 3000, 'kind FORCED + SETTLED');
    check('类型+状态组合过滤命中 1 张', (await rows()).length === 1);
    await select('#tkKind', '');
    await select('#tkState', '');
    await waitFor(`document.querySelectorAll('[data-list-slot] table.data tbody tr').length===5`, 3000, 'filters reset');

    const f1 = await rowById('tk-f1');
    const f2 = await rowById('tk-f2');
    const a1 = await rowById('tk-a1');
    const s1 = await rowById('tk-s1');
    check('PENDING 工单现场确认可用', !f1.buttons.find((b) => b.act === 'confirm').disabled);
    check('SETTLED 工单现场确认置灰', s1.buttons.find((b) => b.act === 'confirm').disabled);
    check('FORCED/ACKNOWLEDGED 工单强制恢复可用', !f2.buttons.find((b) => b.act === 'recover').disabled);
    check('PENDING FORCED 工单强制恢复置灰（TAKEOVER_NOT_ACKNOWLEDGED）', f1.buttons.find((b) => b.act === 'recover').disabled && f1.buttons.find((b) => b.act === 'recover').title.includes('TAKEOVER_NOT_ACKNOWLEDGED'));
    check('ASSIST 工单强制恢复置灰（FORCED_RECOVERY_NOT_APPLICABLE）', a1.buttons.find((b) => b.act === 'recover').disabled && a1.buttons.find((b) => b.act === 'recover').title.includes('FORCED_RECOVERY_NOT_APPLICABLE'));

    await click('[data-takeover-id="tk-f1"] [data-act="detail"]');
    await waitFor(`document.querySelector('.drawer')`, 3000, 'drawer');
    let drawer = await text('.drawer');
    check('详情抽屉显示签发人 bob-issuer', drawer.includes('bob-issuer'), drawer.slice(0, 100));
    check('详情抽屉显示有效期倒计时与未确认', drawer.includes('有效期（双人确认令牌）') && drawer.includes('剩 ') && drawer.includes('未确认'));
    await screenshot('02-takeover-detail.png');
    await cdp.eval(`document.querySelector('.drawer [data-close]').click(); true`);
    await waitFor(`!document.querySelector('.drawer')`, 3000, 'drawer closed');

    // 2) 现场确认 + 确认后重查
    await click('[data-takeover-id="tk-f1"] [data-act="confirm"]');
    await waitFor(`document.querySelector('.overlay .modal')`, 3000, 'confirm modal');
    let modal = await text('.overlay .modal');
    check('现场确认弹窗展示 takeoiver.confirm 口径与签发人', modal.includes('takeover.confirm（单人实名 + 审计）') && modal.includes('bob-issuer'));
    await fill('#tkConfirmNote', '四项核对完成，货物在位');
    await click('.overlay [data-submit]');
    await waitFor(`(document.querySelector('.overlay .modal-head h3')?.innerText||'').includes('现场确认已受理')`, 8000, 'confirm receipt');
    const receipt = await text('.overlay .modal');
    check('确认回执含确认人 field-lead-2', receipt.includes('field-lead-2'), receipt.slice(0, 120));
    await waitFor(`(()=>{const r=Array.from(document.querySelectorAll('[data-list-slot] table.data tbody tr')).find(x=>x.getAttribute('data-takeover-id')==='tk-f1'); return r && r.innerText.includes('已现场确认') && r.innerText.includes('field-lead-2');})()`, 8000, 'confirm recheck');
    const f1After = await rowById('tk-f1');
    check('确认后重新查询显示已现场确认 + 确认时间', f1After.text.includes('已现场确认') && f1After.text.includes('field-lead-2'), f1After.text.slice(0, 100));
    await screenshot('03-confirm-recheck.png');
    await closeOverlay();

    // 3) 创建 + 双人确认（A 发起 → B 签发 → A 带令牌提交）
    await getJSON(`http://127.0.0.1:${APP_PORT}/__reset`);
    await goto('T-CREATE-1', 'T-CREATE-1');
    await waitFor(`!document.querySelector('[data-create]').disabled`, 5000, 'create enabled');
    check('无未收尾工单时创建按钮可用', !(await cdp.eval(`document.querySelector('[data-create]').disabled`)));
    await click('[data-create]');
    await waitFor(`document.querySelector('.overlay .modal')`, 3000, 'create modal');
    await cdp.eval(`document.querySelector('#tkForced').checked = true; true`);
    await fill('#tkReason', '强制接管：mock 双人确认流程');
    await click('.overlay [data-submit]');
    await waitFor(`(document.querySelector('.overlay .modal-head h3')?.innerText||'').includes('双人确认 · 强制接管')`, 5000, 'dual modal');
    modal = await text('.overlay .modal');
    check('双人确认弹窗写明 A 发起 → B 签发 → A 提交', modal.includes('A 发起') && modal.includes('B 签发令牌') && modal.includes('DUAL_CONFIRMATION_REQUIRED'));
    let reqs = await requests();
    check('首次创建请求未携带 confirmationToken', reqs.some((r) => r.path === '/console/takeovers' && r.body && r.body.forced === true && !r.body.confirmationToken), JSON.stringify(reqs.filter((r) => r.path === '/console/takeovers')));
    await fill('#tkIssuerToken', 'tok-b');
    await click('.overlay [data-issue]');
    await waitFor(`(document.querySelector('.overlay .modal-head h3')?.innerText||'').includes('发起接管已受理')`, 8000, 'create receipt');
    await waitFor(`document.querySelector('[data-takeover-id="tk-new-1"]')`, 8000, 'new row');
    const newRow = await rowById('tk-new-1');
    check('创建后重查出现 FORCED/PENDING 新工单', newRow && newRow.text.includes('强制接管') && newRow.text.includes('待现场确认'), newRow && newRow.text.slice(0, 100));
    check('创建后重查显示第二操作者签发人 bob', newRow.text.includes('bob'), newRow.text.slice(0, 100));
    reqs = await requests();
    check('第二次创建请求携带 confirmationToken', reqs.some((r) => r.path === '/console/takeovers' && r.body && r.body.confirmationToken), '');
    check('令牌签发请求使用第二操作者令牌 tok-b', reqs.some((r) => r.path === '/console/task-action-tokens' && r.token === 'tok-b'), '');
    await screenshot('04-create-dual-confirm.png');
    await closeOverlay();

    // 4) 强制恢复 + 双人确认
    await goto('T-RECOVER-1', 'T-RECOVER-1');
    await waitFor(`document.querySelector('[data-takeover-id="tk-rec-1"]')`, 8000, 'recover row');
    await click('[data-takeover-id="tk-rec-1"] [data-act="recover"]');
    await waitFor(`document.querySelector('.overlay .modal')`, 3000, 'recover modal');
    modal = await text('.overlay .modal');
    check('强制恢复弹窗展示 takeoiver.recover 口径', modal.includes('takeover.recover（强制恢复）') && modal.includes('forceNote'));
    await fill('#tkForceNote', '现场');
    await click('.overlay [data-submit]');
    let formErr = await text('.overlay [data-form-error]');
    check('forceNote 少于 8 字符时前端拦截并提示', formErr.includes('不得少于 8'), formErr);
    await fill('#tkForceNote', '现场已人工复位车辆与货物，确认安全');
    await fill('#tkEvidenceRefs', 'photo://inc-1/1, workorder://INC-1');
    await click('.overlay [data-submit]');
    await waitFor(`(document.querySelector('.overlay .modal-head h3')?.innerText||'').includes('双人确认 · 强制恢复')`, 5000, 'recover dual');
    modal = await text('.overlay .modal');
    check('强制恢复恒需双人确认（弹窗含 DUAL_CONFIRMATION_REQUIRED）', modal.includes('DUAL_CONFIRMATION_REQUIRED') && modal.includes('TASK · T-RECOVER-1'));
    await fill('#tkIssuerToken', 'tok-b');
    await click('.overlay [data-issue]');
    await waitFor(`(document.querySelector('.overlay .modal-head h3')?.innerText||'').includes('强制恢复已受理')`, 8000, 'recover receipt');
    await waitFor(`(()=>{const r=Array.from(document.querySelectorAll('[data-list-slot] table.data tbody tr')).find(x=>x.getAttribute('data-takeover-id')==='tk-rec-1'); return r && r.innerText.includes('已收尾');})()`, 8000, 'recover recheck');
    const recAfter = await rowById('tk-rec-1');
    check('强制恢复后重查工单为已收尾', recAfter.text.includes('已收尾'), recAfter.text.slice(0, 100));
    const recReq = (await requests()).filter((r) => r.path === '/console/takeovers/tk-rec-1/recover');
    check('强制恢复先 409 再带令牌提交', recReq.length >= 2 && !recReq[0].body.confirmationToken && recReq[1].body.confirmationToken, JSON.stringify(recReq.map((r) => Boolean(r.body.confirmationToken))));
    check('强制恢复请求包含 forceNote 与 evidenceRefs', recReq[1].body.forceNote.length >= 8 && Array.isArray(recReq[1].body.evidenceRefs) && recReq[1].body.evidenceRefs.length === 2, JSON.stringify(recReq[1].body));
    await screenshot('05-recover-dual-confirm.png');
    await closeOverlay();

    // 5) 错误码：ACTION_ACCESS_DENIED
    await goto('T-DENY-1', 'T-DENY-1');
    await waitFor(`!document.querySelector('[data-create]').disabled`, 5000, 'deny create enabled');
    await click('[data-create]');
    await waitFor(`document.querySelector('.overlay .modal')`, 3000, 'deny create modal');
    await fill('#tkReason', '权限拒绝场景验证');
    await click('.overlay [data-submit]');
    await waitFor(`(document.querySelector('.overlay .modal-head h3')?.innerText||'').includes('发起接管被拒绝')`, 5000, 'deny modal');
    modal = await text('.overlay .modal');
    check('ACTION_ACCESS_DENIED 独立文案并点名动作码', modal.includes('ACTION_ACCESS_DENIED') && modal.includes('缺少动作码 takeover.create'), modal.slice(0, 200));
    await screenshot('06-error-access-denied.png');
    await closeOverlay();

    // 6) 错误码：DUAL_CONFIRMATION_INVALID
    await goto('T-BADTOKEN-1', 'T-BADTOKEN-1');
    await waitFor(`!document.querySelector('[data-create]').disabled`, 5000, 'bad token create enabled');
    await click('[data-create]');
    await waitFor(`document.querySelector('.overlay .modal')`, 3000, 'bad token create modal');
    await cdp.eval(`document.querySelector('#tkForced').checked = true; true`);
    await fill('#tkReason', '令牌失效场景验证');
    await click('.overlay [data-submit]');
    await waitFor(`(document.querySelector('.overlay .modal-head h3')?.innerText||'').includes('双人确认 · 强制接管')`, 5000, 'bad token dual');
    await fill('#tkIssuerToken', 'tok-b');
    await click('.overlay [data-issue]');
    await waitFor(`(document.querySelector('[data-dual-error]')?.innerText||'').includes('DUAL_CONFIRMATION_INVALID')`, 5000, 'bad token error');
    const dualErr = await text('[data-dual-error]');
    check('DUAL_CONFIRMATION_INVALID 独立文案', dualErr.includes('确认令牌不可用') && dualErr.includes('过期'), dualErr.slice(0, 200));
    await screenshot('07-error-dual-invalid.png');
    await closeOverlay();

    // 7) 错误码：CONSOLE_TAKEOVER_READ_DISABLED
    await goto('T-READ-DISABLED', 'T-READ-DISABLED');
    await waitFor(`(document.querySelector('[data-list-slot]')?.innerText||'').includes('本环境未开启接管查询（503）')`, 5000, 'read disabled');
    let listErr = await text('[data-list-slot]');
    check('CONSOLE_TAKEOVER_READ_DISABLED 独立文案', listErr.includes('CONSOLE_TAKEOVER_READ_DISABLED') && listErr.includes('RCS_CONSOLE_TAKEOVER_DSN'), listErr.slice(0, 200));
    await screenshot('08-error-read-disabled.png');

    // 8) 错误码：TASK_NOT_FOUND
    await goto('T-NOTFOUND', 'T-NOTFOUND');
    await waitFor(`(document.querySelector('[data-task-block]')?.innerText||'').includes('任务不存在（404）')`, 5000, 'task not found');
    const notFound = await text('[data-task-block]');
    check('TASK_NOT_FOUND 独立文案', notFound.includes('TASK_NOT_FOUND') && notFound.includes('任务不存在（404）'), notFound.slice(0, 200));
    check('任务不存在时不请求工单列表', (await text('[data-list-slot]')).includes('未查询工单'));
    await screenshot('09-error-task-not-found.png');

    // 9) 未输入任务号
    await goto('', 'empty takeover');
    await waitFor(`(document.querySelector('[data-task-block]')?.innerText||'').includes('等待输入任务号')`, 5000, 'empty task');
    check('未输入任务号时提示等待输入且创建置灰', (await cdp.eval(`document.querySelector('[data-create]').disabled`)));
    await screenshot('10-empty-task.png');

    const evidence = {
      generatedAt: new Date().toISOString(),
      base: 'origin/master',
      viewport: '1440x1000',
      screenshots: shots,
      results,
      passed: results.filter((r) => r.pass).length,
      failed: results.filter((r) => !r.pass).length,
      requests: await requests(),
    };
    fs.writeFileSync(path.join(EVID, 'headless-results.json'), JSON.stringify(evidence, null, 2));
    console.log(`\n${evidence.passed} passed, ${evidence.failed} failed`);
    if (evidence.failed) process.exitCode = 1;
  } finally {
    try { chrome.kill('SIGKILL'); } catch { /* ignore */ }
    try { server.kill('SIGKILL'); } catch { /* ignore */ }
  }
})().catch((err) => {
  console.error('TEST DRIVER ERROR', err);
  fs.writeFileSync(path.join(EVID, 'headless-results.json'), JSON.stringify({ error: String(err && err.stack || err), results }, null, 2));
  process.exitCode = 2;
});
