// UI smoke test: runs the real app.js inside jsdom against a live gateway and
// asserts that each page renders its data.
import { JSDOM, VirtualConsole } from 'jsdom';
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const HERE = path.dirname(fileURLToPath(import.meta.url));
const ROOT = path.resolve(HERE, '../..');
const BASE = 'http://127.0.0.1:18084';
const DATA = path.join(HERE, 'tmp-ui');

const appJs = fs.readFileSync(path.join(ROOT, 'internal/server/web/static/app.js'), 'utf8');

let cookie = '';
let failures = 0;
let checks = 0;
function check(name, cond, extra = '') {
  checks++;
  console.log(`[${cond ? 'PASS' : 'FAIL'}] ${name}${extra ? ' — ' + extra : ''}`);
  if (!cond) failures++;
}
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

async function waitUp(url, seconds = 20) {
  const end = Date.now() + seconds * 1000;
  while (Date.now() < end) {
    try { const r = await fetch(url); if (r.ok) return true; } catch { /* retry */ }
    await sleep(200);
  }
  return false;
}

function sessionCookie(res) {
  const raw = res.headers.getSetCookie ? res.headers.getSetCookie() : [res.headers.get('set-cookie')];
  const line = (raw || []).find((c) => c && c.startsWith('apihub_session='));
  return line ? line.split(';')[0] : '';
}

async function api(method, p, body) {
  const res = await fetch(BASE + p, {
    method,
    headers: { 'Content-Type': 'application/json', 'X-Apihub-CSRF': '1', Cookie: cookie },
    body: body === undefined ? undefined : JSON.stringify(body)
  });
  return { status: res.status, data: await res.json().catch(() => ({})), res };
}

async function render(p) {
  const res = await fetch(BASE + p, { headers: { Cookie: cookie } });
  const html = await res.text();
  const errors = [];
  const vc = new VirtualConsole();
  vc.on('jsdomError', (e) => errors.push(String(e.message || e)));
  const dom = new JSDOM(html, { url: BASE + p, runScripts: 'outside-only', pretendToBeVisual: true, virtualConsole: vc });
  const w = dom.window;
  w.addEventListener('error', (e) => errors.push(String(e.message || e)));
  w.fetch = async (url, opts = {}) => {
    const u = new URL(url, BASE);
    const headers = Object.assign({}, opts.headers, { Cookie: cookie });
    return fetch(u, { ...opts, headers });
  };
  w.eval(appJs);
  return { dom, w, errors };
}

async function waitFor(fn, ms = 4000) {
  const end = Date.now() + ms;
  while (Date.now() < end) {
    try { if (fn()) return true; } catch { /* not ready */ }
    await sleep(100);
  }
  return false;
}

if (fs.existsSync(DATA)) fs.rmSync(DATA, { recursive: true, force: true });
fs.mkdirSync(DATA, { recursive: true });

const mock = spawn('python3', [path.join(ROOT, 'e2e/mock_upstream.py')], { stdio: 'ignore' });
const gw = spawn(path.join(ROOT, 'apihub'), [], { env: { ...process.env, ADDR: ':18084', DATA_DIR: DATA }, stdio: 'ignore' });

try {
  check('网关启动', await waitUp(BASE + '/healthz'));
  check('上游模拟启动', await waitUp('http://127.0.0.1:9102/v1/models'));

  const setup = await fetch(BASE + '/api/setup', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ password: 'testpass123', site_name: '界面测试' })
  });
  cookie = sessionCookie(setup);
  const key = (await setup.json()).api_key;
  check('登录会话建立', cookie.includes('apihub_session'));

  await api('POST', '/api/channels', { name: '主渠道', base_url: 'http://127.0.0.1:9102', api_key: 'k', model: 'ui-model', priority: 10 });
  await api('POST', '/api/channels', { name: '备用渠道', base_url: 'http://127.0.0.1:9102', api_key: 'k2', model: 'ui-model', priority: 20 });
  await api('POST', '/api/channels', { name: '故障渠道', base_url: 'http://127.0.0.1:9104', api_key: 'k3', model: 'bad-model', priority: 5 });
  await api('POST', '/api/channels', { name: '兜底渠道', base_url: 'http://127.0.0.1:9102', api_key: 'k4', model: 'bad-model', priority: 6 });

  for (let i = 0; i < 2; i++) {
    await fetch(BASE + '/v1/chat/completions', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', Authorization: 'Bearer ' + key },
      body: JSON.stringify({ model: 'ui-model', messages: [{ role: 'user', content: 'hi' }] })
    });
    await fetch(BASE + '/v1/chat/completions', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', Authorization: 'Bearer ' + key },
      body: JSON.stringify({ model: 'bad-model', messages: [{ role: 'user', content: 'hi' }] })
    });
  }

  // dashboard
  {
    const { w, errors } = await render('/');
    const ok = await waitFor(() => w.document.querySelectorAll('#cards .card').length === 6
      && w.document.querySelectorAll('#channelTable tbody tr').length >= 4
      && w.document.querySelectorAll('#recentTable tbody tr').length >= 1);
    check('概览：6 张指标卡 + 渠道表 + 最近调用', ok,
      `cards=${w.document.querySelectorAll('#cards .card').length} rows=${w.document.querySelectorAll('#channelTable tbody tr').length}`);
    check('概览：静态资源带版本号', !!w.document.querySelector('script[src*="/static/app.js?v="]')
      && !!w.document.querySelector('link[href*="/static/app.css?v="]'));
    const bodyText = w.document.body.textContent || '';
    check('概览：并发 / RPM / TPM 指标', bodyText.includes('当前并发') && bodyText.includes('当前 RPM') && bodyText.includes('当前 TPM'));
    check('概览：无图表 + 日期筛选', !w.document.querySelector('#chart')
      && !!w.document.querySelector('#dateFrom') && !!w.document.querySelector('#applyDate'));
    check('概览：运行模式切换存在', w.document.querySelectorAll('#modeSeg button').length === 2);
    const manualBtn = w.document.querySelector('#modeSeg button[data-mode="manual"]');
    if (manualBtn) manualBtn.click();
    await sleep(700);
    const modeNow = (await api('GET', '/api/settings')).data.mode;
    check('概览：可切换为手动模式', modeNow === 'manual', modeNow);
    await api('PUT', '/api/settings', { mode: 'auto' });
    check('概览：无 JS 运行错误', errors.length === 0, errors[0] || '');
    w.close();
  }

  // channels
  {
    const { w, errors } = await render('/channels');
    const ok = await waitFor(() => w.document.querySelectorAll('#channelTable tbody tr').length === 4);
    check('渠道列表渲染 4 行', ok, w.document.querySelectorAll('#channelTable tbody tr').length);
    check('渠道状态徽标包含手动恢复', w.document.body.innerHTML.includes('需手动恢复'));
    check('渠道列表含排序箭头', w.document.querySelectorAll('#channelTable button[data-act="up"]').length === 4
      && w.document.querySelectorAll('#channelTable button[data-act="down"]').length === 4);
    check('首行上移按钮禁用', w.document.querySelector('#channelTable tbody tr button[data-act="up"]').disabled === true);
    check('渠道页：右上角添加/保存按钮', !!w.document.querySelector('#addBtn')
      && !!w.document.querySelector('#saveBtn') && w.document.querySelector('#saveBtn').disabled === true);
    const down = w.document.querySelector('#channelTable tbody tr button[data-act="down"]');
    if (down) down.click();
    await sleep(200);
    const saveBtn = w.document.querySelector('#saveBtn');
    check('渠道页：调序后进入待保存状态', saveBtn.disabled === false && saveBtn.textContent.includes('保存'));
    check('渠道页：每行有编辑/测试/删除', w.document.querySelectorAll('#channelTable button[data-act="edit"]').length === 4
      && w.document.querySelectorAll('#channelTable button[data-act="test"]').length === 4
      && w.document.querySelectorAll('#channelTable button[data-act="del"]').length === 4);
    check('渠道页：最右列显示最后一次报错', w.document.querySelector('#channelTable thead').textContent.includes('最后一次报错')
      && !!w.document.querySelector('#channelTable .last-err .err-text'));
    check('渠道页：手动恢复渠道带恢复按钮', w.document.querySelectorAll('#channelTable .actions button[data-act="recover"]').length >= 1);
    check('渠道页：正常渠道带停用按钮', w.document.querySelectorAll('#channelTable .actions button[data-act="disable"]').length >= 1);
    check('渠道页：无 JS 运行错误', errors.length === 0, errors[0] || '');
    w.close();
  }

  // channel detail
  {
    const first = (await api('GET', '/api/channels')).data.channels.find((c) => c.name === '主渠道');
    const { w, errors } = await render('/channels/' + first.id);
    const ok = await waitFor(() => w.document.querySelectorAll('#cards .card').length === 4
      && w.document.querySelectorAll('#configBox .kv .v').length >= 4);
    check('渠道详情：统计卡 + 配置区', ok);
    check('渠道详情：趋势图已绘制', !!w.document.querySelector('#chart svg path.line'));
    check('渠道详情：无 JS 运行错误', errors.length === 0, errors[0] || '');
    w.close();
  }

  // logs
  {
    const { w, errors } = await render('/logs');
    const ok = await waitFor(() => w.document.querySelectorAll('#logsTable tbody tr').length >= 1
      && w.document.querySelectorAll('#fChannel option').length >= 5);
    check('日志页：列表 + 渠道筛选下拉', ok,
      `rows=${w.document.querySelectorAll('#logsTable tbody tr').length} opts=${w.document.querySelectorAll('#fChannel option').length}`);
    check('日志页：时间/密钥/渠道筛选齐全', !!w.document.querySelector('#fRange')
      && !!w.document.querySelector('#fKey')
      && w.document.querySelectorAll('#fKey option').length >= 2
      && !!w.document.querySelector('#customFromWrap'));
    const labelled = w.document.querySelectorAll('#logsTable tbody td[data-label]').length;
    check('日志页：单元格带响应式标签', labelled >= 10, labelled);
    check('日志页：分页信息', w.document.querySelector('#pager .pages') !== null);
    check('日志页：无 JS 运行错误', errors.length === 0, errors[0] || '');
    w.close();
  }

  // keys
  {
    const { w, errors } = await render('/keys');
    const ok = await waitFor(() => w.document.querySelectorAll('#keysBox tbody tr').length >= 1);
    check('密钥页：列表渲染', ok, w.document.querySelectorAll('#keysBox tbody tr').length);
    check('密钥页：添加/显示/复制/停止/删除按钮', !!w.document.querySelector('#addKeyBtn')
      && w.document.querySelectorAll('#keysBox button[data-kact="show"]').length >= 1
      && w.document.querySelectorAll('#keysBox button[data-kact="copy"]').length >= 1
      && w.document.querySelectorAll('#keysBox button[data-kact="toggle"]').length >= 1
      && w.document.querySelectorAll('#keysBox button[data-kact="del"]').length >= 1);
    check('密钥页：调用地址', w.document.querySelector('#baseUrl').textContent.includes('/v1'));
    w.document.querySelector('#addKeyBtn').click();
    await sleep(150);
    check('密钥页：添加弹窗', !!w.document.querySelector('#newKeyName'));
    check('密钥页：无 JS 运行错误', errors.length === 0, errors[0] || '');
    w.close();
  }

  // settings
  {
    const { w, errors } = await render('/settings');
    const ok = await waitFor(() => (w.document.querySelector('#failThreshold').value || '') !== ''
      && w.document.querySelector('#baseUrl').textContent.includes('/v1'));
    check('设置页：调用地址 + 密钥入口', ok && !!w.document.querySelector('a[href="/keys"]'));
    check('布局：移动端导航标签与主题色', w.document.querySelectorAll('.nav a .lbl').length === 5
      && !!w.document.querySelector('meta[name="theme-color"]'));
    check('设置页：故障转移参数已填充', (w.document.querySelector('#failThreshold').value || '') !== '');
    check('设置页：对外模型与 SMTP 字段存在', !!w.document.querySelector('#publicModel')
      && !!w.document.querySelector('#smtpHost') && !!w.document.querySelector('#testMail'));
    check('设置页：管理 API 卡片与生成按钮', !!w.document.querySelector('#adminTokensBox')
      && !!w.document.querySelector('#addAdminTokenBtn'));
    const waitTok = await waitFor(() => w.document.querySelector('#adminTokensBox') !== null);
    if (waitTok) {
      w.document.querySelector('#addAdminTokenBtn').click();
      await sleep(150);
      check('设置页：生成管理 Token 弹窗', !!w.document.querySelector('#newTokenName'));
    }
    check('设置页：无 JS 运行错误', errors.length === 0, errors[0] || '');
    w.close();
  }
} finally {
  gw.kill('SIGTERM');
  mock.kill('SIGTERM');
  await sleep(300);
  if (!gw.killed) gw.kill('SIGKILL');
  if (!mock.killed) mock.kill('SIGKILL');
}

console.log(`\n${checks - failures}/${checks} UI checks passed`);
process.exit(failures ? 1 : 0);
