// V1.1 签收包 · A23 七卡两角色浏览器级证据采集（Playwright + Chromium，真 rcs-api/rcs-core/PG）
//
// 证据构成（共 56 个文件，与基线 fixture 口径一致）：
//   7 张卡 × 2 角色 × 2 视口 = 28 张卡片截图（PNG）
//   7 张卡 × 2 角色 × (1 请求 + 1 响应) = 28 个请求/响应文件（JSON）
// 请求/响应口径：七卡同源一个只读端点 GET /api/v1/sites/{siteId}/console/production-state，
//   故「请求」记录该次真实 HTTP 请求（令牌按别名脱敏）与请求 ID，
//   「响应」记录该卡在该次响应里的字段切片 + 打码/降级登记，均为服务端原文。
import { chromium } from '/home/trae/pw/node_modules/playwright-core/index.mjs';
import fs from 'node:fs';
import path from 'node:path';
import crypto from 'node:crypto';

const BASE = process.env.BASE || 'http://127.0.0.1:18100';
const OUT = process.env.OUT || '/tmp/v11run/evidence/a23';
const SITE = process.env.SITE || 'v11-site';
fs.mkdirSync(OUT, { recursive: true });

const CARDS = [
  { key: 'pv-mode', field: 'mode', label: '生产模式' },
  { key: 'pv-epoch', field: 'epoch', label: '站点代次' },
  { key: 'pv-gates', field: 'gates', label: '三重门禁' },
  { key: 'pv-lease', field: 'lease', label: '生产租约' },
  { key: 'pv-grant', field: 'degradedGrant', label: '降级授权' },
  { key: 'pv-isolation', field: 'isolationEvidence', label: '隔离证据' },
  { key: 'pv-reconciliation', field: 'reconciliation', label: '在途对账' },
];

const ROLES = [
  { roleId: 'ops', name: '运维', token: 'tok-ops', principal: 'ops-zhang', opsToken: 'admin-ops-token',
    grants: ['task.read', 'fleet.read', 'alarm.read', 'system.read', 'system.read.sensitive'] },
  { roleId: 'dispatcher', name: '调度员', token: 'tok-dispatcher', principal: 'disp-li', opsToken: '',
    grants: ['task.read', 'fleet.read', 'alarm.read', 'system.read'] },
];

const VIEWPORTS = [
  { w: 1440, h: 900, tag: '1440' },
  { w: 1200, h: 800, tag: '1200' },
];

const log = [];
const consoleErrors = [];
const sha256 = (buf) => crypto.createHash('sha256').update(buf).digest('hex');

const browser = await chromium.launch({
  executablePath: '/home/trae/.cache/ms-playwright/chromium-1148/chrome-linux/chrome',
  args: ['--no-sandbox', '--disable-dev-shm-usage'],
});

for (const role of ROLES) {
  for (const vp of VIEWPORTS) {
    const ctx = await browser.newContext({ viewport: { width: vp.w, height: vp.h }, deviceScaleFactor: 1 });
    const page = await ctx.newPage();
    page.on('console', (m) => { if (m.type() === 'error') consoleErrors.push(`[${role.roleId}/${vp.tag}] ${m.text()}`); });
    page.on('pageerror', (e) => consoleErrors.push(`[${role.roleId}/${vp.tag}] pageerror: ${e.message}`));

    // 采集 production-state 的请求/响应原文（每个角色只取一次，供后续 7 卡共享）
    let captured = null;
    page.on('response', async (resp) => {
      if (!resp.url().includes('/console/production-state')) return;
      try {
        const body = await resp.json();
        const req = resp.request();
        captured = {
          status: resp.status(),
          requestId: resp.headers()['x-request-id'] || body.requestId || '',
          request: {
            method: req.method(),
            url: resp.url(),
            headers: {
              Authorization: `Bearer ${role.token.slice(0, 4)}***（RCS_API_CONSOLE_TOKENS 条目，principal=${role.principal}）`,
              Accept: 'application/json',
            },
            at: new Date().toISOString(),
            browser: `Chromium headless (playwright-core 1.56.0), viewport ${vp.w}x${vp.h}`,
          },
          body,
        };
      } catch { /* 忽略非 JSON 响应 */ }
    });

    await page.goto(`${BASE}/console/`, { waitUntil: 'domcontentloaded' });
    // 通过页面「连接设置」抽屉录入站点与令牌（真实 UI 交互，不注入 sessionStorage）
    await page.click('[data-settings]');
    await page.fill('#setSite', SITE);
    await page.fill('#setToken', role.token);
    if (role.opsToken) await page.fill('#setOpsToken', role.opsToken);
    await page.click('[data-save]');
    // 切换角色（前端展示收敛；服务端仍按 console_grants 判定）
    await page.selectOption('#roleSel', role.roleId);
    await page.goto(`${BASE}/console/#/system/takeover`, { waitUntil: 'domcontentloaded' });
    await page.waitForSelector('#pv-isolation', { timeout: 30000 });
    await page.waitForFunction(() => {
      const n = document.querySelector('#pv-isolation');
      return n && !n.textContent.includes('正在读取生产控制面');
    }, { timeout: 30000 });
    await page.waitForTimeout(800);

    // 各卡片逐张截图（元素级），文件名含卡片/角色/视口
    for (const card of CARDS) {
      const el = await page.$('#' + card.key);
      if (!el) { log.push({ level: 'error', msg: `未找到卡片 ${card.key}` }); continue; }
      const file = path.join(OUT, `a23-${card.key}-${role.roleId}-${vp.tag}.png`);
      await el.screenshot({ path: file });
      const buf = fs.readFileSync(file);
      log.push({ kind: 'screenshot', card: card.field, role: role.roleId, viewport: vp.tag, file: path.basename(file),
        bytes: buf.length, sha256: sha256(buf) });
    }
    // 整页留档（support，不计入 56）
    const supportDir = path.join(OUT, '..', 'support');
    fs.mkdirSync(supportDir, { recursive: true });
    await page.screenshot({ path: path.join(supportDir, `a23-page-system-takeover-${role.roleId}-${vp.tag}.png`), fullPage: true });

    if (!captured) { log.push({ level: 'error', msg: `未捕获 production-state 响应 (${role.roleId}/${vp.tag})` }); await ctx.close(); continue; }

    // 每角色每视口落一份请求/响应（同一响应 7 卡共用），仅在 1440 视口写 56 份主证据
    if (vp.tag === '1440') {
      for (const card of CARDS) {
        const reqFile = path.join(OUT, `a23-${card.key}-${role.roleId}.request.json`);
        const respFile = path.join(OUT, `a23-${card.key}-${role.roleId}.response.json`);
        const reqDoc = {
          evidence: `A23/${card.label}`,
          card: card.field,
          role: { roleId: role.roleId, name: role.name, principal: role.principal, consoleGrants: role.grants },
          site: SITE,
          endpoint: `GET /api/v1/sites/${SITE}/console/production-state`,
          http: captured.request,
          httpStatus: captured.status,
          requestId: captured.requestId,
          note: '七张卡同源同一只读端点；本文件记录该次真实请求，响应对应 response.json 的字段切片。',
        };
        const reqBuf = Buffer.from(JSON.stringify(reqDoc, null, 2) + '\n');
        const body = captured.body;
        const respDoc = {
          evidence: `A23/${card.label}`,
          card: card.field,
          role: { roleId: role.roleId, name: role.name, principal: role.principal },
          httpStatus: captured.status,
          requestId: captured.requestId,
          receivedAt: captured.request.at,
          haEnabled: body.haEnabled,
          payload: body[card.field] === undefined ? null : body[card.field],
          redactedFields: body.redactedFields || [],
          redactedBlocks: body.redactedBlocks || [],
          blockErrors: body.blockErrors || [],
          unavailableBlocks: body.unavailableBlocks || [],
          fieldRedacted: (body.redactedFields || []).filter((p) => p.startsWith(card.field.replace('degradedGrant', 'degradedGrant') + '') || p.includes(card.field.replace('degradedGrant', 'degradedGrant'))),
          blockRedacted: (body.redactedBlocks || []).includes(card.field),
        };
        const respBuf = Buffer.from(JSON.stringify(respDoc, null, 2) + '\n');
        fs.writeFileSync(reqFile, reqBuf);
        fs.writeFileSync(respFile, respBuf);
        log.push({ kind: 'request', card: card.field, role: role.roleId, file: path.basename(reqFile), bytes: reqBuf.length, sha256: sha256(reqBuf) });
        log.push({ kind: 'response', card: card.field, role: role.roleId, file: path.basename(respFile), bytes: respBuf.length, sha256: sha256(respBuf) });
      }
    }
    await ctx.close();
  }
}

await browser.close();

// 采集摘要：卡片可见状态断言（与库内快照比对由 shell 侧完成）
const summary = {
  generatedAt: new Date().toISOString(),
  base: BASE,
  site: SITE,
  files: log.length,
  consoleErrors,
  items: log,
};
fs.writeFileSync(path.join(OUT, '..', 'support', 'a23-collect-log.json'), JSON.stringify(summary, null, 2));
console.log(`采集完成：${log.filter((x) => x.kind === 'screenshot').length} 张截图，` +
  `${log.filter((x) => x.kind === 'request').length} 请求，${log.filter((x) => x.kind === 'response').length} 响应`);
console.log(`浏览器 console 错误：${consoleErrors.length}`);
if (consoleErrors.length) console.log(consoleErrors.join('\n'));
