// 用固定的状态渲染界面并截图，检查各种情况下的样子。
//   node tests/ui_shots.js <输出目录> [scale]
const { chromium } = require('playwright');
const http = require('http'), fs = require('fs'), path = require('path');

const web = path.join(__dirname, '../engine/web');
const out = process.argv[2] || '/tmp/dd-shots';
const scale = Number(process.argv[3] || 1);
const now = Date.now();

const me = { name: '小雨的 MacBook Pro', kind: 'laptop', nat: 'cone', cloudErr: '', published: true, account: 'xiaoyu.chen@icloud.com',
  dest: '/Users/yu/Downloads/DirectDrop', destShort: '~/Downloads/DirectDrop', login: true, canLogin: true, native: true, version: '1.0.0', update: { state: '' },
  cloud: { state: 'uploaded', error: '', since: 0, pending: 0 } };
const update = (o) => Object.assign({}, me, { update: Object.assign({ state: 'available', version: '1.2.0', percent: 0, canInstall: true }, o) });
const imac = { id: 'a1', name: '书房的 iMac', kind: 'desktop', online: true, path: '互联网直连', rtt: 28, lanes: 4, lastSeen: now, hint: '' };
const air = { id: 'b2', name: 'MacBook Air', kind: 'laptop', online: false, path: '', rtt: 0, lanes: 0, lastSeen: now - 3 * 3600e3, hint: 'offline' };
const t = (o) => Object.assign({ peer: 'a1', peerName: '书房的 iMac', dir: 'out', count: 1, created: now, done: 0, speed: 0, elapsed: 0 }, o);
const busy = [
  t({ id: '1', name: '2026 婚礼成片 ProRes.mov', size: 48.2e9, done: 17.9e9, speed: 11.6e6, status: 'active' }),
  t({ id: '2', name: '客户素材 等 3 项', count: 1284, size: 6.4e9, done: 5.9e9, speed: 2.1e6, status: 'active', dir: 'in' }),
  t({ id: '3', name: '合同扫描件.pdf', size: 4.2e6, status: 'waiting' }),
  t({ id: '4', name: 'Lightroom 目录备份', count: 5321, size: 12.8e9, done: 12.8e9, status: 'done', finished: now - 40 * 60e3, elapsed: 1124e3, dir: 'in' }),
  t({ id: '5', name: '虚拟机镜像.dmg', size: 31e9, done: 9e9, status: 'failed', error: '对方：磁盘空间不足，还需要 14.2 GB', finished: now - 3600e3 }),
  t({ id: '6', name: '旧项目归档.zip', size: 2.2e9, status: 'canceled', finished: now - 26 * 3600e3 }),
];
const STATES = {
  busy: { me, peers: [imac], transfers: busy },
  idle: { me, peers: [Object.assign({}, imac, { lanes: 1, path: '局域网直连', rtt: 1 })], transfers: [] },
  offline: { me, peers: [Object.assign({}, air, { id: 'a1', name: '书房的 iMac', kind: 'desktop' })],
    transfers: [t({ id: '3', name: '合同扫描件.pdf 等 12 项', count: 12, size: 84.2e6, status: 'waiting' })] },
  blocked: { me, peers: [Object.assign({}, imac, { online: false, hint: 'blocked' })], transfers: [] },
  update: { me: update({}), peers: [imac], transfers: busy },
  updating: { me: update({ state: 'downloading', percent: 43 }), peers: [imac], transfers: [] },
  upfail: { me: update({ state: 'failed', error: '系统不允许替换应用，请到下载页手动更新' }), peers: [imac], transfers: [] },
  half: { me, peers: [Object.assign({}, air, { hint: 'silent', lastSeen: 0 })], transfers: [] },
  nonet: { me: Object.assign({}, me, { public: false }), peers: [Object.assign({}, air, { hint: 'nonet', lastSeen: 0 })], transfers: [] },
  peernonet: { me, peers: [Object.assign({}, air, { hint: 'peernonet', lastSeen: 0 })], transfers: [] },
  setupwait: { me: Object.assign({}, me, { cloud: { state: 'uploading', error: '', since: now - 4.5 * 60e3, pending: 1 } }), peers: [], transfers: [] },
  setup27: { me: Object.assign({}, me, { account: '' }), peers: [], transfers: [] },
  setup: { me: Object.assign({}, me), peers: [], transfers: [] },
  nocloud: { me: Object.assign({}, me, { published: false, cloudErr: '找不到 iCloud 云盘。请在 系统设置 → Apple 账户 → iCloud 中打开“iCloud 云盘”' }), peers: [], transfers: [] },
  multi: { me, peers: [imac, air, { id: 'c3', name: '工作室 Mac Studio', kind: 'desktop', online: false, hint: 'connecting', lastSeen: 0 }], transfers: busy.slice(0, 3) },
};
const SHOTS = [
  ['busy', 720, 620, 'light'], ['busy', 720, 620, 'dark'], ['busy', 520, 460, 'light'],
  ['idle', 720, 620, 'light'], ['offline', 720, 620, 'light'], ['blocked', 720, 620, 'dark'],
  ['setup', 720, 620, 'light'], ['nocloud', 720, 620, 'light'], ['multi', 720, 620, 'light'], ['multi', 520, 620, 'dark'],
  ['drag', 720, 620, 'light'], ['diag', 720, 620, 'light'], ['web', 900, 640, 'light'],
  ['update', 720, 620, 'light'], ['update', 520, 460, 'dark'], ['updating', 720, 620, 'dark'], ['setup27', 720, 620, 'dark'], ['setupwait', 720, 620, 'light'],
  ['link', 720, 620, 'light'], ['link', 520, 460, 'dark'], ['linkbad', 720, 620, 'light'], ['linkhalf', 720, 620, 'light'], ['linkdone', 720, 620, 'dark'], ['half', 720, 620, 'light'], ['nonet', 720, 620, 'light'], ['peernonet', 720, 620, 'dark'], ['linknonet', 720, 620, 'light'], ['upfail', 520, 620, 'light'],
];

(async () => {
  const types = { '.html': 'text/html', '.css': 'text/css', '.js': 'text/javascript' };
  const server = http.createServer((req, res) => {
    const u = req.url.split('?')[0];
    if (u === '/api/diag') return res.end('DirectDrop 1.0.0\n本机: 小雨的 MacBook Pro (a66abacc)\nNAT: cone\niCloud: 正常\n');
    if (u === '/api/link-code') { res.writeHead(200, { 'Content-Type': 'application/json' }); return res.end('{"code":"DirectDrop-abc"}'); }
    if (u === '/api/link') {
      let body = '';
      req.on('data', (c) => { body += c; }).on('end', () => {
        const code = JSON.parse(body).code, bad = code === 'linkbad';
        res.writeHead(bad ? 409 : 200, { 'Content-Type': 'application/json' });
        res.end(bad ? '{"error":"连接码不完整，请在另一台 Mac 上重新拷贝"}' : JSON.stringify({ id: 'linkhalf' === code ? 'b2' : 'a1' }));
      });
      return;
    }
    if (u.startsWith('/api/')) { res.writeHead(200, { 'Content-Type': 'application/json' }); return res.end('{"ok":true}'); }
    const f = path.join(web, u === '/' ? 'index.html' : u);
    fs.readFile(f, (err, b) => { res.writeHead(err ? 404 : 200, { 'Content-Type': types[path.extname(f)] || 'text/plain' }); res.end(b); });
  });
  await new Promise((ok) => server.listen(0, '127.0.0.1', ok));
  const base = `http://127.0.0.1:${server.address().port}/`;
  fs.mkdirSync(out, { recursive: true });
  const browser = await chromium.launch();
  const problems = [];
  await Promise.all(SHOTS.map(async ([name, w, hgt, scheme]) => {
    const ctx = await browser.newContext({ viewport: { width: w, height: hgt }, colorScheme: scheme, deviceScaleFactor: scale, reducedMotion: 'reduce' });
    const page = await ctx.newPage();
    page.on('pageerror', (e) => problems.push(`${name}: ${e.message}`));
    page.on('console', (m) => { if (m.type() === 'error' && name !== 'linkbad') problems.push(`${name}: ${m.text()}`); });
    // 模拟原生外壳提供的桥
    if (name !== 'web') await page.addInitScript(() => { window.webkit = { messageHandlers: { dd: { postMessage: (m) => (window.__sent = (window.__sent || []).concat(m)) } } }; });
    const state = STATES[{ link: 'setup27', linkbad: 'setup27', linkhalf: 'half', linknonet: 'nonet', linkdone: 'busy' }[name] || name] || STATES.busy;
    await page.route('**/api/events', (r) => r.fulfill({ contentType: 'text/event-stream', body: `data: ${JSON.stringify(state)}\n\n` }));
    await page.goto(base);
    await page.waitForSelector(name.startsWith('setup') || name === 'nocloud' || ['link', 'linkbad'].includes(name) ? '#setup:not([hidden])' : '.peer');
    if (name.startsWith('link')) {
      if (name === 'link') await page.click('[data-link]'); else await page.evaluate(() => window.dd.openLink());
      await page.waitForTimeout(100);
      if (name === 'linkhalf') await page.click('#link-copy');
      if (!['link', 'linknonet'].includes(name)) { await page.fill('#link-paste', name); await page.waitForTimeout(200); }
    }
    if (name === 'drag') await page.evaluate(() => window.dd.dragOver(300, 300));
    if (name === 'diag') { await page.click('#diag-open'); await page.waitForSelector('#diag:not([hidden])'); }
    // 内容不能横向溢出，文字不能被裁到看不见
    const overflow = await page.evaluate(() => document.documentElement.scrollWidth > window.innerWidth);
    if (overflow) problems.push(`${name} ${w}: 横向溢出`);
    const sent = await page.evaluate(() => window.__sent || []);
    if (name !== 'web' && !sent.some((m) => m.includes('ready'))) problems.push(`${name}: 没有通知外壳 ready`);
    await page.screenshot({ path: path.join(out, `${name}-${w}-${scheme}.png`) });
    await ctx.close();
  }));
  await browser.close();
  server.close();
  console.log(problems.length ? problems.join('\n') : 'ok');
  process.exit(problems.length ? 1 : 0);
})();
