/* k6p 控制台：零依赖单页应用。
 * 刻意不引入前端框架与 CDN，内网压测环境通常拿不到外网资源。
 */

const app = document.getElementById('app');
// 深链参数：?actor=alice 记住「我是谁」，?members=checkout 打开项目成员面板。
// 严格模式下每个请求都要带 X-K6P-Actor，没有它连场景列表都是 401——
// 浏览器里又没法自己加头，所以给一个能写进 localStorage 的入口。
const pageParams = new URLSearchParams(location.search);
if (pageParams.get('actor')) {
  try { localStorage.setItem('k6p.actor', pageParams.get('actor')); } catch (e) { /* 隐私模式下写不了，忽略 */ }
}
const nav = document.getElementById('nav');
const healthEl = document.getElementById('health');

const state = {
  view: 'dash',
  scenarios: [],
  runs: [],
  agents: [],
  current: null,      // 当前执行详情
  series: [],         // 实时曲线数据点
  changePoint: null,  // p95 时间线上的拐点（报告给出后标到曲线上）
  es: null,           // EventSource
  streamRun: '',      // 当前流绑定的执行 ID：断线重连时用它判断「还在这条上」
};

/* ------------------------------------------------------------------ 基础 */

/* 控制面开了 K6P_API_TOKEN 时，令牌存在 localStorage，所有请求带上。 */
function token() {
  try { return localStorage.getItem('k6p.token') || ''; } catch (e) { return ''; }
}

/* 会话令牌：登录成功后由服务端发一次，存在 localStorage。
   它比手填的名字强：服务端每次请求都回库校验，退出登录、改密码、删账号都立刻失效。 */
function session() {
  try { return localStorage.getItem('k6p.session') || ''; } catch (e) { return ''; }
}
function setSession(v) {
  try {
    if (v) localStorage.setItem('k6p.session', v);
    else localStorage.removeItem('k6p.session');
  } catch (e) { /* 隐私模式忽略 */ }
}

/* 「我是谁」：服务端登录体系关着时，身份只能是自报的，存在 localStorage。
   它决定执行记录算在谁头上、按人配额算给谁——不是鉴权，别拿它当权限。 */
function actor() {
  try { return localStorage.getItem('k6p.actor') || ''; } catch (e) { return ''; }
}

/* 启动时从 /auth/status 拿到的「这个部署要不要登录」。默认按关闭处理：
   服务端不可达时也不会硬弹一个登录框挡住整个控制台。 */
const authInfo = { enabled: false, actor: '', admin: false, source: '', strict: false };

/* project 是「我现在看哪个项目」。它只影响概览上的项目配额读数，
   执行归哪个项目由场景决定——请求头改不了执行归属，那是故意的。 */
function project() {
  try { return localStorage.getItem('k6p.project') || ''; } catch (e) { return ''; }
}

async function api(path, opts = {}) {
  const headers = { 'Content-Type': 'application/json', ...(opts.headers || {}) };
  const s = session();
  const t = token();
  if (s) headers['Authorization'] = 'Bearer ' + s;
  else if (t) headers['Authorization'] = 'Bearer ' + t;
  // 登录之后身份由令牌决定，再带名字头只会让人以为「改个名字就能换身份」。
  if (!s) {
    const who = actor();
    if (who) headers['X-K6P-Actor'] = who;
  }
  const proj = project();
  if (proj) headers['X-K6P-Project'] = proj;
  const res = await fetch(path, { ...opts, headers });
  const text = await res.text();
  let data = null;
  try { data = text ? JSON.parse(text) : null; } catch (e) { data = { raw: text }; }
  if (res.status === 401) {
    if (authInfo.enabled) {
      // 没登录过就别吓人：「登录已失效」只对本来有令牌的人说。
      const had = !!session();
      setSession('');
      showLogin(had ? '登录已失效，请重新登录' : '');
      throw new Error('需要登录');
    }
    askToken();
    throw new Error('需要访问令牌');
  }
  if (!res.ok) {
    const msg = (data && (data.error || data.message)) || res.status + ' ' + res.statusText;
    throw new Error(msg);
  }
  return data;
}

/* ------------------------------------------------------------------ 登录 */

/* showLogin 画登录框。?login=1 可以直接打开它——浏览器里点不了按钮，
   截图和排查都得有个能直达的入口。 */
function showLogin(reason) {
  const mask = document.getElementById('login');
  if (!mask) return;
  mask.hidden = false;
  mask.innerHTML = `<form class="login-card" id="login-form">
    <h3>登录 k6p</h3>
    <div class="muted" style="font-size:12px">身份由服务端签发，不是自己填的名字。${authInfo.strict ? '这个部署开了可见性隔离：登录之后才看得见自己的项目。' : ''}</div>
    <label>账号</label>
    <input id="login-actor" autocomplete="username" autofocus>
    <label>密码</label>
    <input id="login-pass" type="password" autocomplete="current-password">
    <div class="login-err" id="login-err">${esc(reason || '')}</div>
    <div class="row">
      <button class="btn primary" type="submit">登录</button>
      <button class="btn" type="button" id="login-cancel">取消</button>
    </div>
  </form>`;
  document.getElementById('login-cancel').onclick = () => { mask.hidden = true; };
  document.getElementById('login-form').onsubmit = async (ev) => {
    ev.preventDefault();
    const who = document.getElementById('login-actor').value.trim();
    const pass = document.getElementById('login-pass').value;
    const err = document.getElementById('login-err');
    err.textContent = '';
    try {
      const res = await fetch('/api/v1/auth/login', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ actor: who, password: pass }),
      });
      const data = await res.json().catch(() => ({}));
      if (!res.ok) throw new Error(data.error || res.status + ' ' + res.statusText);
      setSession(data.token);
      mask.hidden = true;
      location.reload();
    } catch (e) {
      err.textContent = e.message;
    }
  };
}

/* 令牌输入：只在 401 后弹出，避免每次打开控制台都打扰。 */
let tokenPrompting = false;
function askToken() {
  if (tokenPrompting) return;
  tokenPrompting = true;
  const v = window.prompt('控制面已开启访问控制，请输入 API Token：', token());
  tokenPrompting = false;
  if (v != null) {
    try { localStorage.setItem('k6p.token', v.trim()); } catch (e) { /* 隐私模式忽略 */ }
    location.reload();
  }
}

function toast(msg, isError = false) {
  const el = document.createElement('div');
  el.className = 'toast' + (isError ? ' error' : '');
  el.textContent = msg;
  document.body.appendChild(el);
  setTimeout(() => el.remove(), 4000);
}

function esc(s) {
  return String(s == null ? '' : s).replace(/[&<>"']/g, c => (
    { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]
  ));
}

function fmt(n, digits = 0) {
  if (n == null || isNaN(n)) return '-';
  return Number(n).toLocaleString('zh-CN', { maximumFractionDigits: digits });
}

function fmtMs(n) {
  if (!n) return '0';
  return n >= 1000 ? (n / 1000).toFixed(2) + 's' : Math.round(n) + 'ms';
}

function timeAgo(iso) {
  if (!iso) return '-';
  const d = new Date(iso);
  const s = (Date.now() - d.getTime()) / 1000;
  if (s < 60) return Math.floor(s) + ' 秒前';
  if (s < 3600) return Math.floor(s / 60) + ' 分钟前';
  if (s < 86400) return Math.floor(s / 3600) + ' 小时前';
  return Math.floor(s / 86400) + ' 天前';
}

// queuePanel 是排队中的执行该看的东西：排在哪儿、被什么挡住、等了多久、还剩多久。
// 这时候画曲线、列分片都是空的，只会让人以为「跑了但没数据」。
function queuePanel(data) {
  const q = data.queue || {};
  const pos = q.position === 1
    ? '队头，下一棒就是它'
    : `第 ${q.position} 位，前面还有 ${q.ahead} 个`;
  const planned = [
    `计划 ${data.run.PlannedVUs || 0} VU`,
    `${data.run.Shards || 0} 个分片`,
    `发起人 ${data.run.Actor || 'anonymous'}`,
  ].join(' · ');
  return `<div class="card" style="margin-bottom:16px;border-color:#5a4a2a">
    <h3>排队中 · ${esc(pos)}</h3>
    <div class="row">
      <span>占着槽位：<b>${esc(q.blocked || '-')}</b></span>
      <span class="muted">已等 ${waitText(q.waitedSec)}</span>
      ${q.maxWaitSec ? `<span class="muted">最多等 ${waitText(q.maxWaitSec)}</span>` : '<span class="muted">不限等待时长</span>'}
    </div>
    <div class="muted" style="font-size:12px;margin-top:8px">${esc(planned)}</div>
    <div class="muted" style="font-size:12px;margin-top:4px">每 ${q.tickSec} 秒看一次槽位，一空就自动开始，按上面写的分片数起。不想等就点右上角「退出队列」。</div>
  </div>`;
}

// waitText 把秒数说成「1 分 20 秒」这种读得出来的样子。
function waitText(sec) {
  const n = Math.max(0, Math.round(sec || 0));
  if (n < 60) return n + ' 秒';
  const m = Math.floor(n / 60), r = n % 60;
  return r ? `${m} 分 ${r} 秒` : `${m} 分`;
}

function statusTag(s) {
  const map = {
    pass: 'pass', fail: 'fail', doubtful: 'doubtful',
    completed: 'pass', running: '', queued: '', pending: '',
    failed: 'fail', aborted: 'doubtful', sync_failed: 'fail', orphaned: 'doubtful',
  };
  return `<span class="tag ${map[s] || ''}">${esc(s || '-')}</span>`;
}

// 空跑结果：重点是「每个步骤有没有被真的请求到」和 k6 的报错。
function dryrunHTML(res) {
  const okTag = res.ok ? '<span class="tag pass">跑得起来</span>' : '<span class="tag fail">跑不起来</span>';
  const rows = (res.steps || []).map(s => `
    <tr>
      <td>${s.hits > 0 ? '<span class="tag pass">走到</span>' : '<span class="tag fail">没走到</span>'}</td>
      <td class="mono">${esc(s.id)}</td>
      <td class="mono" style="font-size:12px">${esc(s.path)}</td>
      <td class="num">${fmt(s.hits)}</td>
      <td class="mono" style="font-size:12px">${esc(s.sample || '-')}</td>
    </tr>`).join('');
  const notes = (res.notes || []).map(n => `<div class="muted" style="font-size:12px;margin-top:4px">注意：${esc(n)}</div>`).join('');
  const stderr = res.stderr ? `
    <div class="muted" style="font-size:12px;margin-top:10px">k6 输出（末尾）</div>
    <pre class="mono" style="font-size:12px;white-space:pre-wrap;max-height:220px;overflow:auto">${esc(res.stderr)}</pre>` : '';
  return `<div class="card" style="margin-top:16px">
    <h3>空跑一遍 ${okTag}
      <span class="muted" style="font-size:12px">${res.elapsedMs}ms · k6 退出码 ${res.exitCode}</span></h3>
    <div class="muted" style="font-size:12px;margin-bottom:8px">打的是本地假目标，不碰真实服务；用来验证脚本能跑通，不代表性能。</div>
    <table>
      <thead><tr><th>结果</th><th>步骤</th><th>路径</th><th>次数</th><th>实际请求</th></tr></thead>
      <tbody>${rows || `<tr><td colspan="5" class="muted">没有步骤</td></tr>`}</tbody>
    </table>
    ${notes}${stderr}
  </div>`;
}

function conclusionText(c) {
  return { pass: '达标', fail: '未达标', doubtful: '结论存疑' }[c] || (c || '-');
}

// 预检结果：三档固定语义。pass 查过没问题 / warn 能跑但先看一眼 / fail 发起也会被拒。
function preflightHTML(res) {
  const map = {
    pass: ['pass', '可以发起'],
    warn: ['doubtful', '能跑，但先看一眼'],
    fail: ['fail', '不能跑'],
  };
  const [cls, label] = map[res.verdict] || ['', res.verdict || '-'];
  const rows = (res.checks || []).map(c => {
    const tag = c.level === 'pass' ? '<span class="tag pass">通过</span>'
      : c.level === 'fail' ? '<span class="tag fail">阻断</span>'
      : '<span class="tag doubtful">注意</span>';
    return `<tr>
      <td>${tag}</td>
      <td class="mono" style="font-size:12px">${esc(c.name)}</td>
      <td>${esc(c.detail)}${c.hint ? `<div class="muted" style="font-size:12px;margin-top:2px">${esc(c.hint)}</div>` : ''}</td>
    </tr>`;
  }).join('');
  return `<div class="card" style="margin-top:16px">
    <h3>跑前预检 <span class="tag ${cls}">${label}</span>
      <span class="muted" style="font-size:12px">${res.elapsedMs}ms${res.baseUrl ? ' · ' + esc(res.baseUrl) : ''}</span></h3>
    <table>
      <thead><tr><th>结果</th><th>检查</th><th>说明</th></tr></thead>
      <tbody>${rows || `<tr><td colspan="3" class="muted">没有检查项</td></tr>`}</tbody>
    </table>
  </div>`;
}

/* ------------------------------------------------------------------ 路由 */

function parseHash() {
  const raw = (location.hash || '#/dash').slice(2);
  const [view, id] = raw.split('/');
  return { view: view || 'dash', id };
}

function navigate(hash) {
  location.hash = hash;
}

window.addEventListener('hashchange', () => {
  const { view, id } = parseHash();
  state.view = view;
  [...nav.children].forEach(b => b.classList.toggle('active', b.dataset.view === view));
  route(view, id);
});

nav.addEventListener('click', e => {
  const b = e.target.closest('button[data-view]');
  if (b) navigate('#/' + b.dataset.view);
});

async function route(view, id) {
  closeStream();
  if (view === 'dash') return renderDash();
  if (view === 'scenarios') return renderScenarios();
  if (view === 'scenario') return renderScenarioEditor(id);
  if (view === 'runs') return renderRuns();
  if (view === 'run') return renderRunDetail(id);
  if (view === 'agents') return renderAgents();
  if (view === 'projects') return renderProjects();
  if (view === 'schedules') return renderSchedules();
  renderDash();
}

/* ------------------------------------------------------------------ 概览 */

// 场景修订历史：改过的脚本要能回答「谁在什么时候改成了什么样」。
//
// 列表只给摘要（改了 4 处：load 2、flow 2），差异按需展开——
// 一个跑了几十个版本的脚本，全展开是一屏骂人。
async function loadScenarioRevisions(scenarioId) {
  const box = document.getElementById('revisions');
  if (!box) return;
  let data;
  try {
    data = await api('/api/v1/scenarios/' + encodeURIComponent(scenarioId) + '/revisions');
  } catch (e) {
    box.innerHTML = `<div class="card">修订历史读取失败：${esc(e.message)}</div>`;
    return;
  }
  const revs = data.revisions || [];
  if (!revs.length) {
    box.innerHTML = '<div class="card"><h3>修订历史</h3><div class="muted">还没有修订记录。</div></div>';
    return;
  }

  // 最新一版的差异默认展开：人打开这一页，十有八九想知道「刚才那次改了什么」。
  const openRev = (revs.find((r) => (r.changes || []).length) || {}).rev;
  const rows = revs.map((r) => {
    const n = (r.changes || []).length;
    const hidden = r.rev === openRev ? '' : 'display:none';
    return `<tr>
      <td>v${r.rev}</td>
      <td title="${esc(r.createdAt)}">${esc(timeAgo(r.createdAt))}</td>
      <td>${esc(r.actor || '-')}</td>
      <td>${esc(r.note || '')}</td>
      <td>${esc(r.summary || '')}</td>
      <td>${n ? `<button class="btn" data-rev="${r.rev}">看差异</button>` : '<span class="muted">起点</span>'}</td>
    </tr>
    <tr id="rev-diff-${r.rev}" style="${hidden}"><td colspan="6">${diffTable(r.changes)}</td></tr>`;
  }).join('');

  box.innerHTML = `<div class="card">
    <h3>修订历史 <span class="tag">${revs.length} 版</span></h3>
    <div class="muted">每次保存都留一份完整快照，所以「上周那次跑的是哪版脚本」问得清。</div>
    <table style="margin-top:12px">
      <thead><tr><th>版本</th><th>时间</th><th>人</th><th>说明</th><th>变化</th><th></th></tr></thead>
      <tbody>${rows}</tbody>
    </table>
  </div>`;

  box.querySelectorAll('button[data-rev]').forEach((b) => {
    b.onclick = () => {
      const row = document.getElementById('rev-diff-' + b.dataset.rev);
      if (!row) return;
      row.style.display = row.style.display === 'none' ? '' : 'none';
    };
  });
}

// diffTable 把结构差异画成三色表：绿加、红减、黄改。
function diffTable(changes) {
  if (!changes || !changes.length) return '<div class="muted">没有差异。</div>';
  const color = { added: '#0a7', removed: '#c33', changed: '#b70' };
  const label = { added: '新增', removed: '删除', changed: '修改' };
  return `<table>
    <thead><tr><th style="width:40%">位置</th><th>旧值</th><th>新值</th></tr></thead>
    <tbody>${changes.map((c) => `<tr>
      <td><code>${esc(c.path)}</code> <span class="tag" style="color:${color[c.kind] || '#666'}">${label[c.kind] || esc(c.kind)}</span></td>
      <td class="muted">${c.old === undefined ? '-' : esc(c.old)}</td>
      <td>${c.new === undefined ? '-' : esc(c.new)}</td>
    </tr>`).join('')}</tbody>
  </table>`;
}

// 场景历史趋势：单次报告看「这次行不行」，趋势看「一路在变差还是就这一次抖了」。
async function loadScenarioTrend(scenarioId) {
  const box = document.getElementById('trend');
  if (!box) return;
  let tr;
  try {
    tr = await api('/api/v1/scenarios/' + encodeURIComponent(scenarioId) + '/trend');
  } catch (e) {
    return;
  }
  const pt = tr.points || [];
  const cls = { rising: 'fail', falling: 'pass', stable: 'pass', insufficient: 'doubtful' }[tr.verdict] || '';
  const label = { rising: '在变慢', falling: '在变快', stable: '平稳', insufficient: '数据不足' }[tr.verdict] || tr.verdict;

  box.innerHTML = `
    <div class="card">
      <div class="row" style="justify-content:space-between;margin-bottom:8px">
        <h3 style="margin:0">历史趋势 <span class="tag ${cls}">${esc(label)}</span></h3>
        <span class="muted" style="font-size:12px">最近 ${pt.length} 次已完成执行 · 纵轴 p95</span>
      </div>
      <div style="margin-bottom:10px">${esc(tr.summary || '')}</div>
      ${pt.length >= 2 ? `<canvas id="trend-chart" width="1200" height="200" style="height:200px"></canvas>` : ''}
      ${pt.length ? `<table style="margin-top:12px">
        <thead><tr><th>时间</th><th>p95</th><th>p99</th><th>RPS</th><th>错误率</th><th>结论</th></tr></thead>
        <tbody>${pt.map(p => `<tr>
          <td class="mono" style="font-size:12px">${esc((p.at || '').slice(0, 16).replace('T', ' '))}</td>
          <td class="num">${fmt(p.p95, 1)} ms</td>
          <td class="num">${fmt(p.p99, 1)} ms</td>
          <td class="num">${fmt(p.rps, 1)}</td>
          <td class="num">${((p.errorRate || 0) * 100).toFixed(2)}%</td>
          <td>${statusTag(p.conclusion)}</td>
        </tr>`).join('')}</tbody>
      </table>` : `<div class="muted">还没有已完成的执行。</div>`}
    </div>`;

  drawTrendChart(pt);
}

function drawTrendChart(points) {
  const canvas = document.getElementById('trend-chart');
  if (!canvas || points.length < 2) return;
  const ctx = canvas.getContext('2d');
  const w = canvas.width, h = canvas.height;
  ctx.clearRect(0, 0, w, h);

  const vals = points.map(p => p.p95 || 0);
  const max = Math.max(...vals, 1);
  const min = Math.min(...vals, 0);
  const span = Math.max(max - min, 1);

  ctx.strokeStyle = 'rgba(42,50,61,.8)';
  ctx.lineWidth = 1;
  for (let i = 0; i <= 4; i++) {
    const y = (h / 4) * i;
    ctx.beginPath();
    ctx.moveTo(0, y);
    ctx.lineTo(w, y);
    ctx.stroke();
  }

  const x = i => (i / (points.length - 1)) * (w - 16) + 8;
  const y = v => h - ((v - min) / span) * (h - 24) - 12;

  ctx.beginPath();
  points.forEach((p, i) => {
    i === 0 ? ctx.moveTo(x(i), y(p.p95 || 0)) : ctx.lineTo(x(i), y(p.p95 || 0));
  });
  ctx.strokeStyle = '#4f9cf9';
  ctx.lineWidth = 2;
  ctx.stroke();

  points.forEach((p, i) => {
    ctx.beginPath();
    ctx.arc(x(i), y(p.p95 || 0), 3, 0, Math.PI * 2);
    ctx.fillStyle = p.conclusion === 'pass' ? '#3fb950' : p.conclusion === 'fail' ? '#f85149' : '#d29922';
    ctx.fill();
  });
}

async function renderDash() {
  app.innerHTML = `<div class="muted">加载中…</div>`;
  let stats = {}, runs = [], policy = {};
  try {
    [stats, runs, policy] = await Promise.all([
      api('/api/v1/stats'), api('/api/v1/runs'), api('/api/v1/policy'),
    ]);
  } catch (e) {
    app.innerHTML = `<div class="card">加载失败：${esc(e.message)}</div>`;
    return;
  }

  const guards = [];
  if (policy.prodGuardActive) {
    guards.push(`<span class="tag doubtful">生产保护已开启</span><span class="muted">${esc((policy.prodHosts || []).join(', '))}</span>`);
  }
  if (policy.apiAuth) guards.push(`<span class="tag pass">访问控制</span>`);
  if (policy.agentAuth) guards.push(`<span class="tag pass">Agent 令牌</span>`);
  // 保留期：只在开了的时候出现，0 天＝永久保留，不用写出来占地方。
  const rt = policy.retention || {};
  const rtItems = [];
  if (rt.runs > 0) rtItems.push(`执行 ${rt.runs} 天`);
  if (rt.samples > 0) rtItems.push(`采样 ${rt.samples} 天`);
  if (rt.audit > 0) rtItems.push(`审计 ${rt.audit} 天`);
  if (rtItems.length) {
    guards.push(`<span class="tag">数据保留</span><span class="muted">${rtItems.join(' · ')}，过期由后台清理</span>`);
  }

  // 配额：只显示开了的那几条。超了用橙色标签，让人知道下一次发起会被 429。
  const q = policy.quota || {};
  const quotaItems = [];
  if (q.maxActive) {
    quotaItems.push(`<span class="tag ${q.active >= q.maxActive ? 'doubtful' : 'pass'}">进行中 ${q.active}/${q.maxActive}</span>`);
  }
  if (q.maxDaily) {
    quotaItems.push(`<span class="tag ${q.today >= q.maxDaily ? 'doubtful' : 'pass'}">今日 ${q.today}/${q.maxDaily}</span>`);
  }
  if (q.maxVUs) quotaItems.push(`<span class="tag pass">单次 ≤ ${q.maxVUs} VU</span>`);
  // 按人配额：全局还剩多少是一回事，我还能不能再跑是另一回事。
  // 只有真的配了才显示，否则「我 0/不限」会占满一行还什么都说明不了。
  // 按项目：一行「checkout 进行中 1/2」。项目名来自右上角的项目按钮。
  const pu = q.projectUsage || {};
  if (q.perProject && q.project) {
    const pj = esc(q.project);
    if (pu.maxActive) {
      quotaItems.push(`<span class="tag ${pu.active >= pu.maxActive ? 'doubtful' : 'pass'}">项目 ${pj} 进行中 ${pu.active}/${pu.maxActive}</span>`);
    }
    if (pu.maxDaily) {
      quotaItems.push(`<span class="tag ${pu.today >= pu.maxDaily ? 'doubtful' : 'pass'}">项目 ${pj} 今日 ${pu.today}/${pu.maxDaily}</span>`);
    }
  }
  const mine = q.mine || {};
  if (q.perUser && q.actor) {
    const who = esc(q.actor);
    if (mine.maxActive) {
      quotaItems.push(`<span class="tag ${mine.active >= mine.maxActive ? 'doubtful' : 'pass'}">${who} 进行中 ${mine.active}/${mine.maxActive}</span>`);
    }
    if (mine.maxDaily) {
      quotaItems.push(`<span class="tag ${mine.today >= mine.maxDaily ? 'doubtful' : 'pass'}">${who} 今日 ${mine.today}/${mine.maxDaily}</span>`);
    }
  }

  app.innerHTML = `
    <div class="grid cols-4" style="margin-bottom:16px">
      <div class="card"><h3>场景</h3><div class="kpi">${fmt(stats.scenarios)}</div></div>
      <div class="card"><h3>执行总数</h3><div class="kpi">${fmt(stats.runs)}</div></div>
      <div class="card"><h3>达标 / 未达标</h3><div class="kpi">${fmt(stats.passed)}<small>/ ${fmt(stats.failed)}</small></div></div>
      <div class="card"><h3>正在运行</h3><div class="kpi">${fmt(stats.activeRuns)}</div></div>
    </div>
    ${guards.length ? `<div class="card"><h3>安全策略</h3><div class="row">${guards.join('')}</div></div>` : ''}
    ${quotaItems.length ? `<div class="card"><h3>配额</h3><div class="row">${quotaItems.join('')}<span class="muted">超限时发起会被直接拒绝（HTTP 429），不会留下失败记录</span></div></div>` : ''}

    <div class="card">
      <div class="row" style="justify-content:space-between;margin-bottom:8px">
        <h3 style="margin:0">最近执行</h3>
        <button class="btn" id="new-scenario">新建场景</button>
      </div>
      ${runs.length === 0 ? `<div class="muted">还没有执行记录。先建一个场景，再发起压测。</div>` : `
      <table>
        <thead><tr><th>场景</th><th>状态</th><th>结论</th><th>分片</th><th>开始</th></tr></thead>
        <tbody>
          ${runs.slice(0, 10).map(r => `
            <tr>
              <td><a href="#/run/${esc(r.ID)}">${esc(r.ScenarioName || r.ScenarioID)}</a></td>
              <td>${statusTag(r.Status)}</td>
              <td>${conclusionText(r.Conclusion)}</td>
              <td class="num">${fmt(r.AgentCount)}</td>
              <td class="muted">${timeAgo(r.CreatedAt)}</td>
            </tr>`).join('')}
        </tbody>
      </table>`}
    </div>
  `;
  document.getElementById('new-scenario').onclick = () => navigate('#/scenario/new');
}

/* ------------------------------------------------------------------ 场景 */

async function renderScenarios() {
  app.innerHTML = `<div class="muted">加载中…</div>`;
  try {
    state.scenarios = await api('/api/v1/scenarios');
  } catch (e) {
    app.innerHTML = `<div class="card">加载失败：${esc(e.message)}</div>`;
    return;
  }
  let tpls = [];
  try { tpls = await api('/api/v1/templates'); } catch (e) { tpls = []; }

  app.innerHTML = `
    <div class="card">
      <div class="row" style="justify-content:space-between;margin-bottom:8px">
        <h3 style="margin:0">场景列表</h3>
        <button class="btn primary" id="create">新建场景</button>
      </div>
      ${state.scenarios.length === 0 ? `<div class="muted">还没有场景。</div>` : `
      <table>
        <thead><tr><th>名称</th><th>负载模型</th><th>步骤</th><th>版本</th><th>更新</th><th></th></tr></thead>
        <tbody>
          ${state.scenarios.map(s => `
            <tr>
              <td><a href="#/scenario/${esc(s.ID)}">${esc(s.Name)}</a></td>
              <td class="mono">${esc(s.Spec?.load?.model || '-')}</td>
              <td class="num">${(s.Spec?.flow || []).length}</td>
              <td class="num">v${s.SpecVersion}</td>
              <td class="muted">${timeAgo(s.UpdatedAt)}</td>
              <td><button class="btn run" data-id="${esc(s.ID)}">发起</button></td>
            </tr>`).join('')}
        </tbody>
      </table>`}
    </div>
    ${tpls.length === 0 ? '' : `
    <div class="card">
      <h3>从模板开始</h3>
      <div class="muted" style="font-size:12px;margin-bottom:10px">
        模板不是空壳：每份都通过了结构校验、脚本编译和空跑，判据和断言都填好了。选一个，填上目标地址，就是可发起的场景。
      </div>
      ${tpls.map(t => `
        <div class="tpl" data-id="${esc(t.id)}" style="border-top:1px solid #23272f;padding:10px 0">
          <div class="row" style="justify-content:space-between">
            <div>
              <b>${esc(t.name)}</b>
              <span class="muted mono" style="font-size:11px;margin-left:6px">${esc(t.id)}</span>
            </div>
            <button class="btn use-tpl" data-id="${esc(t.id)}">用这个模板</button>
          </div>
          <div class="muted" style="font-size:12px;margin-top:4px">${esc(t.summary || '')}</div>
          <div style="margin-top:6px">
            ${(t.tags || []).map(x => `<span class="tag" style="font-size:11px">${esc(x)}</span>`).join(' ')}
            <span class="muted" style="font-size:11px">${t.steps} 步</span>
          </div>
          <div class="tpl-form" data-for="${esc(t.id)}" style="display:none;margin-top:8px">
            <input class="tpl-url" data-id="${esc(t.id)}" placeholder="目标地址，例如 https://staging.example.com" style="min-width:360px">
            <button class="btn primary tpl-ok" data-id="${esc(t.id)}" style="margin-left:6px">创建场景</button>
          </div>
        </div>`).join('')}
    </div>`}
  `;

  document.getElementById('create').onclick = () => navigate('#/scenario/new');
  app.querySelectorAll('button.run').forEach(b => {
    b.onclick = () => startRunDialog(b.dataset.id);
  });
  app.querySelectorAll('button.use-tpl').forEach(b => {
    b.onclick = () => {
      const form = app.querySelector(`.tpl-form[data-for="${b.dataset.id}"]`);
      form.style.display = form.style.display === 'none' ? 'block' : 'none';
      const input = form.querySelector('.tpl-url');
      if (!input.value) input.value = 'https://staging.example.com';
      input.focus();
    };
  });
  app.querySelectorAll('button.tpl-ok').forEach(b => {
    b.onclick = () => createFromTemplate(b.dataset.id, b);
  });
}

// 模板落成场景：只改名字和目标地址，其余（负载、断言、判据）原样保留——
// 模板里那些东西才是它的价值，让人从零改反而容易改错。
async function createFromTemplate(id, btn) {
  const form = app.querySelector(`.tpl-form[data-for="${id}"]`);
  const baseUrl = form.querySelector('.tpl-url').value.trim();
  if (!/^https?:\/\/.+/.test(baseUrl)) {
    toast('目标地址要以 http:// 或 https:// 开头', true);
    return;
  }
  btn.disabled = true;
  btn.textContent = '创建中…';
  try {
    const t = await api('/api/v1/templates/' + encodeURIComponent(id));
    const spec = t.spec;
    spec.target = Object.assign({}, spec.target, { baseUrl });
    const created = await api('/api/v1/scenarios', {
      method: 'POST',
      body: JSON.stringify({ name: t.name + ' · 副本', spec }),
    });
    toast('已从模板创建');
    navigate('#/scenario/' + created.ID);
  } catch (e) {
    toast(e.message, true);
    btn.disabled = false;
    btn.textContent = '创建场景';
  }
}

const DEFAULT_SPEC = {
  version: 1,
  name: "示例：登录后下单",
  mode: "load",
  target: { baseUrl: "https://api.example.com", env: "staging" },
  load: {
    model: "constant-arrival-rate",
    rate: 50,
    timeUnit: "1s",
    duration: "2m",
    preAllocatedVUs: 20,
    maxVUs: 200
  },
  flow: [
    {
      id: "login",
      method: "POST",
      path: "/api/login",
      body: { username: "demo", password: "demo" },
      extract: [{ var: "token", from: "json", expr: "$.data.token" }],
      checks: [{ name: "login 200", expr: "r.status === 200" }]
    },
    {
      id: "create-order",
      method: "POST",
      path: "/api/order",
      headers: { Authorization: "Bearer ${token}" },
      body: { sku: "sku-001", qty: 1 },
      checks: [{ name: "order ok", expr: "r.status >= 200 && r.status < 300" }]
    }
  ],
  slo: { p95: 800, errorRate: 0.01 }
};

async function renderScenarioEditor(id) {
  let scenario = null;
  if (id !== 'new') {
    try {
      scenario = await api('/api/v1/scenarios/' + encodeURIComponent(id));
    } catch (e) {
      app.innerHTML = `<div class="card">场景不存在：${esc(e.message)}</div>`;
      return;
    }
  }

  const spec = scenario ? scenario.Spec : DEFAULT_SPEC;
  const name = scenario ? scenario.Name : '';

  app.innerHTML = `
    <div class="grid cols-2">
      <div class="card">
        <h3>${scenario ? '编辑场景' : '新建场景'}</h3>
        <div class="field">
          <label>名称</label>
          <input id="name" value="${esc(name)}" placeholder="例如 订单主链路">
        </div>
        <div class="field">
          <label>项目（按项目配额按它算，留空就是 default）</label>
          <input id="project" value="${esc(scenario ? scenario.ProjectID || 'default' : 'default')}" placeholder="default">
        </div>
        <div class="field">
          <label>TestSpec（JSON）</label>
          <textarea id="spec">${esc(JSON.stringify(spec, null, 2))}</textarea>
        </div>
        <div class="field">
          <label>用一句话描述需求，让 AI 生成 TestSpec</label>
          <div class="row">
            <input id="ai-prompt" style="flex:1" placeholder="例如：登录后查订单列表，50 RPS，p95 控制在 500ms 内">
            <button class="btn" id="ai-gen">AI 生成</button>
          </div>
        </div>
        <div class="row">
          <button class="btn" id="validate">校验</button>
          <button class="btn" id="preflight-btn">跑前预检</button>
          <button class="btn" id="dryrun-btn">空跑一遍</button>
          <button class="btn primary" id="save">保存</button>
          ${scenario ? `<button class="btn" id="compile">看编译产物</button>` : ''}
          ${scenario ? `<button class="btn danger" id="del">删除</button>` : ''}
        </div>
        <div id="hint" class="muted" style="margin-top:10px"></div>
      </div>
      <div class="card">
        <h3>编译预览</h3>
        <div id="preview" class="muted">点「校验」或「看编译产物」后，这里会显示生成的 k6 脚本。</div>
      </div>
    </div>
    <div id="preflight"></div>
    ${scenario ? `<div id="trend" style="margin-top:16px"></div>` : ''}
    ${scenario ? `<div id="revisions" style="margin-top:16px"></div>` : ''}
  `;

  if (scenario) {
    loadScenarioTrend(scenario.ID);
    loadScenarioRevisions(scenario.ID);
  }

  const hint = document.getElementById('hint');
  const preview = document.getElementById('preview');

  const readForm = () => {
    const raw = document.getElementById('spec').value;
    let parsed;
    try {
      parsed = JSON.parse(raw);
    } catch (e) {
      throw new Error('JSON 解析失败：' + e.message);
    }
    return {
      name: document.getElementById('name').value.trim(),
      spec: parsed,
      projectId: document.getElementById('project').value.trim() || 'default',
    };
  };

  document.getElementById('ai-gen').onclick = async () => {
    const prompt = document.getElementById('ai-prompt').value.trim();
    if (!prompt) return toast('先写一句需求', true);
    const btn = document.getElementById('ai-gen');
    btn.disabled = true;
    btn.textContent = '生成中…';
    try {
      const res = await api('/api/v1/ai/spec', {
        method: 'POST',
        body: JSON.stringify({
          prompt,
          baseUrl: (spec.target && spec.target.baseUrl) || '',
          name: document.getElementById('name').value.trim(),
        }),
      });
      document.getElementById('spec').value = JSON.stringify(res.spec, null, 2);
      toast('已生成，先点「校验」确认可编译');
    } catch (e) {
      toast(e.message, true);
    } finally {
      btn.disabled = false;
      btn.textContent = 'AI 生成';
    }
  };

  document.getElementById('validate').onclick = async () => {
    hint.textContent = '';
    try {
      const body = readForm();
      const res = await api('/api/v1/validate', { method: 'POST', body: JSON.stringify(body.spec) });
      if (!res.valid) throw new Error(res.error);
      hint.innerHTML = `<span class="tag pass">校验通过</span> 预计 ${fmt(res.totalVus)} VUs / ${fmt(res.totalRps)} RPS`;
      preview.textContent = res.script;
    } catch (e) {
      hint.innerHTML = `<span class="tag fail">校验失败</span> ${esc(e.message)}`;
    }
  };

  // 预检用编辑器里的当前内容，不要求先保存——写一半就想知道能不能跑是常态。
  document.getElementById('preflight-btn').onclick = async () => {
    const box = document.getElementById('preflight');
    box.innerHTML = `<div class="card muted" style="margin-top:16px">正在预检：编译、目标守卫、逐个接口试一次…</div>`;
    try {
      const body = readForm();
      const res = await api('/api/v1/preflight', {
        method: 'POST',
        body: JSON.stringify({ spec: body.spec }),
      });
      box.innerHTML = preflightHTML(res);
    } catch (e) {
      box.innerHTML = `<div class="card" style="margin-top:16px"><span class="tag fail">预检没跑成</span> ${esc(e.message)}</div>`;
    }
  };

  // 空跑：对着内置假目标跑几次迭代，只验证「脚本跑得起来」。
  // 它和预检是两件事：预检问「目标通不通」，空跑问「脚本对不对」。
  document.getElementById('dryrun-btn').onclick = async () => {
    const box = document.getElementById('preflight');
    box.innerHTML = `<div class="card muted" style="margin-top:16px">正在空跑：起一个本地假目标，跑 3 次迭代…</div>`;
    try {
      const body = readForm();
      const res = await api('/api/v1/dryrun', {
        method: 'POST',
        body: JSON.stringify({ spec: body.spec, iterations: 3 }),
      });
      box.innerHTML = dryrunHTML(res);
    } catch (e) {
      box.innerHTML = `<div class="card" style="margin-top:16px"><span class="tag fail">空跑没能开始</span> ${esc(e.message)}</div>`;
    }
  };

  document.getElementById('save').onclick = async () => {
    try {
      const body = readForm();
      if (scenario) {
        const up = await api('/api/v1/scenarios/' + scenario.ID, {
          method: 'PUT',
          body: JSON.stringify({ name: body.name, spec: body.spec, projectId: body.projectId }),
        });
        toast('已保存 v' + up.SpecVersion);
        navigate('#/scenario/' + up.ID);
      } else {
        const created = await api('/api/v1/scenarios', {
          method: 'POST',
          body: JSON.stringify({ name: body.name, spec: body.spec, projectId: body.projectId }),
        });
        toast('场景已创建');
        navigate('#/scenario/' + created.ID);
      }
    } catch (e) {
      toast(e.message, true);
    }
  };

  if (scenario) {
    document.getElementById('compile').onclick = async () => {
      try {
        const r = await api('/api/v1/scenarios/' + scenario.ID + '/compile', { method: 'POST' });
        preview.textContent = r.script;
        hint.innerHTML = `<span class="tag">sha256 ${esc(r.hash.slice(0, 12))}</span>`;
      } catch (e) {
        hint.innerHTML = `<span class="tag fail">编译失败</span> ${esc(e.message)}`;
      }
    };
    document.getElementById('del').onclick = async () => {
      if (!confirm('删除后不可恢复，历史执行会保留。确认删除？')) return;
      try {
        await api('/api/v1/scenarios/' + scenario.ID, { method: 'DELETE' });
        toast('已删除');
        navigate('#/scenarios');
      } catch (e) {
        toast(e.message, true);
      }
    };
  }
}

/* ------------------------------------------------------------------ 发起 */

async function startRunDialog(scenarioId) {
  const shards = prompt('分片数（本机多进程并发，建议 2~4）：', '2');
  if (shards === null) return;
  const baseUrl = prompt('目标地址（留空则用环境变量 K6P_BASE_URL）：', '');
  if (baseUrl === null) return;

  // 目标看起来像生产（或命中平台的生产清单）时，先要审批信息再提交。
  const body = {
    scenarioId,
    shards: parseInt(shards, 10) || 1,
    baseUrl: baseUrl.trim(),
    triggeredBy: 'console',
  };
  let policy = {};
  try { policy = await api('/api/v1/policy'); } catch (e) { policy = {}; }
  const host = (baseUrl.trim().match(/^https?:\/\/([^/:]+)/i) || [])[1] || '';
  const isProd = (policy.prodHosts || []).some(p => (
    p.startsWith('*.') ? host.endsWith(p.slice(1)) || host === p.slice(2) : host === p
  ));
  if (isProd || /(^|\\.)prod(\\.|$)|-prod\\./.test(host)) {
    const need = policy.prodApprovals || 2;
    if (!confirm(`目标 ${host} 看起来是生产环境。压生产需要 ${need} 位审批人复核，发起人不能给自己批。是否继续？`)) return;
    const me = prompt('你是（发起人）：', '');
    if (!me) return;
    const list = [];
    for (let i = 0; i < need; i++) {
      const by = prompt(`第 ${i + 1} 位审批人：`, '');
      if (!by) return;
      if (by.trim().toLowerCase() === me.trim().toLowerCase()) {
        toast(`${by.trim()} 是发起人本人，不能给自己审批`, true);
        return;
      }
      if (list.some(x => x.toLowerCase() === by.trim().toLowerCase())) {
        toast(`${by.trim()} 已经批过了，需要 ${need} 位不同的人`, true);
        return;
      }
      list.push(by.trim());
    }
    const ticket = prompt('工单号：', '');
    if (!ticket) return;
    body.triggeredBy = me.trim();
    body.approvers = list;
    body.ticket = ticket.trim();
  }

  try {
    const run = await api('/api/v1/runs', {
      method: 'POST',
      body: JSON.stringify(body),
    });
    toast('已发起 ' + run.ID.slice(0, 8));
    navigate('#/run/' + run.ID);
  } catch (e) {
    // 被配额挡下不是死路：槽位会空出来。这里把「排队」作为一个明确的选择给出来，
    // 而不是偷偷替用户改成排队——被拒本身是有效信息，只有想要的人才该等。
    if (/上限/.test(e.message) && confirm(`槽位满了：${e.message}\n\n要排队等一个槽位吗？轮到时会自动开始，也可以随时退出队列。`)) {
      body.queue = true;
      try {
        const run = await api('/api/v1/runs', { method: 'POST', body: JSON.stringify(body) });
        toast('已排队 ' + run.ID.slice(0, 8));
        navigate('#/run/' + run.ID);
      } catch (e2) {
        toast(e2.message, true);
      }
      return;
    }
    toast(e.message, true);
  }
}

/* ------------------------------------------------------------------ 执行 */

/* triggeredLabel：只在不是人手点的时候补一个后缀（定时 / CLI），
   人手发起是最常见的情况，标出来只是噪音。 */
function triggeredLabel(by) {
  if (by === 'schedule') return ' <span class="tag">定时</span>';
  if (by === 'cli') return ' <span class="tag">CLI</span>';
  return '';
}

async function renderRuns() {
  app.innerHTML = `<div class="muted">加载中…</div>`;
  try {
    state.runs = await api('/api/v1/runs');
  } catch (e) {
    app.innerHTML = `<div class="card">加载失败：${esc(e.message)}</div>`;
    return;
  }

  app.innerHTML = `
    <div class="card">
      <h3>执行记录</h3>
      ${state.runs.length === 0 ? `<div class="muted">还没有执行。</div>` : `
      <table>
        <thead><tr><th>ID</th><th>场景</th><th>发起人</th><th>状态</th><th>结论</th><th>VUs</th><th>RPS</th><th>开始</th></tr></thead>
        <tbody>
          ${state.runs.map(r => `
            <tr>
              <td class="mono"><a href="#/run/${esc(r.ID)}">${esc(r.ID.slice(0, 10))}</a></td>
              <td>${esc(r.ScenarioName)}</td>
              <td class="muted">${esc(r.Actor || '-')}${triggeredLabel(r.TriggeredBy)}</td>
              <td>${statusTag(r.Status)}</td>
              <td>${conclusionText(r.Conclusion)}</td>
              <td class="num">${fmt(r.PlannedVUs)}</td>
              <td class="num">${fmt(r.PlannedRPS)}</td>
              <td class="muted">${timeAgo(r.CreatedAt)}</td>
            </tr>`).join('')}
        </tbody>
      </table>`}
    </div>
  `;
}

async function renderRunDetail(id) {
  app.innerHTML = `<div class="muted">加载中…</div>`;
  let data;
  try {
    data = await api('/api/v1/runs/' + encodeURIComponent(id));
  } catch (e) {
    app.innerHTML = `<div class="card">执行不存在：${esc(e.message)}</div>`;
    return;
  }

  state.current = data.run;
  state.series = [];
  state.changePoint = null;

  app.innerHTML = `
    <div class="row" style="justify-content:space-between;margin-bottom:12px">
      <div>
        <div style="font-size:16px;font-weight:600">${esc(data.run.ScenarioName)}</div>
        <div class="muted mono" style="font-size:12px">${esc(data.run.ID)}${data.run.ProjectID ? ` · 项目 ${esc(data.run.ProjectID)}` : ''}${data.run.Actor ? ` · ${esc(data.run.Actor)}` : ''}</div>
      </div>
      <div class="row">
        <span id="run-status">${statusTag(data.run.Status)}</span>
        <button class="btn danger" id="stop">${data.queue ? '退出队列' : '停止'}</button>
      </div>
    </div>
    ${data.queue ? queuePanel(data) : ''}
    ${data.run.Error && !data.queue ? `<div class="card" style="margin-bottom:16px;border-color:#5a2a2a">
      <h3>为什么是这个状态</h3>
      <div class="mono" style="font-size:12px;color:#ff9c9c;white-space:pre-wrap">${esc(data.run.Error)}</div>
    </div>` : ''}

    ${data.queue ? '' : `
    <div class="grid cols-4" style="margin-bottom:16px">
      <div class="card"><h3>RPS</h3><div class="kpi" id="kpi-rps">-</div></div>
      <div class="card"><h3>VUs</h3><div class="kpi" id="kpi-vus">-</div></div>
      <div class="card"><h3>p95</h3><div class="kpi" id="kpi-p95">-</div></div>
      <div class="card"><h3>错误率</h3><div class="kpi" id="kpi-err">-</div></div>
    </div>

    <div class="card" style="margin-bottom:16px">
      <h3 id="chart-title">实时曲线</h3>
      <canvas id="chart" width="1200" height="180"></canvas>
      <div class="muted" style="font-size:12px;margin-top:6px">蓝线 RPS，红虚线 p95(ms)</div>
    </div>

    <div class="grid cols-2">
      <div class="card">
        <h3>分片</h3>
        <table id="shards"><thead><tr><th>#</th><th>压测机</th><th>目标</th><th>状态</th><th>退出码</th></tr></thead><tbody></tbody></table>
      </div>
      <div class="card">
        <h3>事件</h3>
        <div class="log" id="events"><div class="muted">暂无事件</div></div>
      </div>
    </div>

    <div id="report" style="margin-top:16px"></div>`}
  `;

  renderShards(data.shards || []);
  renderEvents(data.insights || []);

  const queued = !!data.queue;
  document.getElementById('stop').onclick = async () => {
    if (!confirm(queued ? '确认退出队列？退出后不会轮到你。' : '确认停止本次压测？')) return;
    try {
      await api('/api/v1/runs/' + data.run.ID + '/stop', {
        method: 'POST',
        body: JSON.stringify({ mode: 'graceful' }),
      });
      toast(queued ? '已退出队列' : '已发送停止指令');
    } catch (e) {
      toast(e.message, true);
    }
  };

  // 终态直接出报告，否则连 SSE 看实时
  if (['completed', 'failed', 'aborted', 'sync_failed', 'orphaned'].includes(data.run.Status)) {
    loadTimeline(data.run.ID);
    loadReport(data.run.ID);
  } else {
    connectStream(data.run.ID);
  }
}

// loadTimeline 把已结束执行的采样时间线画到「实时曲线」上。
// 采样是常开的，历史执行本来就有完整曲线，只是之前没去拉。
async function loadTimeline(runId) {
  try {
    const d = await api('/api/v1/runs/' + encodeURIComponent(runId) + '/timeline');
    state.series = (d.points || []).map(p => ({ rps: p.rps || 0, p95: p.p95 || 0 }));
    const title = document.getElementById('chart-title');
    if (title && state.series.length >= 2) title.textContent = '压力曲线（采样回放）';
    drawChart();
  } catch (e) { /* 没有采样点时留空画布，不影响报告 */ }
}

function renderShards(shards) {
  const tbody = document.querySelector('#shards tbody');
  if (!tbody) return;
  tbody.innerHTML = shards.map(s => `
    <tr>
      <td class="num">${s.Seq}</td>
      <td class="mono" style="font-size:12px">${esc(s.AgentID || '本机')}</td>
      <td class="mono" style="font-size:12px">${esc(s.Target || s.Segment || '-')}</td>
      <td>${statusTag(s.Status)}</td>
      <td class="num">${s.ExitCode}</td>
    </tr>${s.Error ? `
    <tr><td colspan="5" class="mono" style="font-size:12px;color:#ff9c9c;padding-top:0">${esc(s.Error)}</td></tr>` : ''}`).join('')
    || `<tr><td colspan="5" class="muted">无分片</td></tr>`;
}

function renderEvents(insights) {
  const box = document.getElementById('events');
  if (!box) return;
  if (!insights.length) {
    box.innerHTML = `<div class="muted">暂无事件</div>`;
    return;
  }
  box.innerHTML = insights.map(i => `
    <div><span class="tag ${i.Severity === 'error' ? 'fail' : 'doubtful'}">${esc(i.Type)}</span>
    ${esc(i.Title)}<div class="muted">${esc(i.Detail)}</div></div>`).join('');
}

async function connectStream(runId) {
  closeStream();
  // EventSource 不能自定义 header，长期令牌不能塞进 URL（会进访问日志和 Referer）：
  // 先用正常身份换一张 60 秒、只对这条执行有效的票，再把票放进 query。
  state.streamRun = runId;
  let q = '';
  try {
    const d = await api('/api/v1/runs/' + encodeURIComponent(runId) + '/stream-ticket', { method: 'POST' });
    q = '?ticket=' + encodeURIComponent(d.ticket);
  } catch (e) {
    // 没开账号体系、又没配 API 令牌时服务端不设防；换不到票就直接连，
    // 别因为一个可选步骤把「看得到执行详情」也弄丢。
    const t = token();
    if (t) q = '?token=' + encodeURIComponent(t);
  }
  if (state.streamRun !== runId) return;   // 等票期间已经切走了
  const es = new EventSource('/api/v1/runs/' + encodeURIComponent(runId) + '/stream' + q);
  state.es = es;

  es.addEventListener('status', ev => {
    const d = JSON.parse(ev.data);
    const el = document.getElementById('run-status');
    if (el) el.innerHTML = statusTag(d.data?.status);
  });

  es.addEventListener('metric', ev => {
    const d = JSON.parse(ev.data).data;
    if (!d) return;
    const set = (id, v) => { const el = document.getElementById(id); if (el) el.textContent = v; };
    set('kpi-rps', fmt(d.rps, 1));
    set('kpi-vus', fmt(d.vus));
    set('kpi-p95', fmtMs(d.p95));
    set('kpi-err', (d.errorRate * 100).toFixed(2) + '%');

    state.series.push({ rps: d.rps || 0, p95: d.p95 || 0 });
    if (state.series.length > 180) state.series.shift();
    drawChart();
  });

  es.addEventListener('insight', ev => {
    const d = JSON.parse(ev.data).data;
    const box = document.getElementById('events');
    if (box && d) {
      if (box.querySelector('.muted')) box.innerHTML = '';
      const div = document.createElement('div');
      div.innerHTML = `<span class="tag doubtful">${esc(d.Type)}</span> ${esc(d.Title)}<div class="muted">${esc(d.Detail)}</div>`;
      box.prepend(div);
    }
  });

  es.addEventListener('done', () => {
    closeStream();
    loadReport(runId);
  });

  es.onerror = () => {
    // 票据 60 秒就过期，浏览器的自动重连会一直撞 401：关掉它，用新票重连。
    if (state.es !== es) return;               // 已经切走或主动关了
    closeStream();
    setTimeout(() => {
      if (state.streamRun === runId) connectStream(runId);
    }, 2000);
  };
}

function closeStream() {
  state.streamRun = '';
  if (state.es) {
    state.es.close();
    state.es = null;
  }
}

function drawChart() {
  const canvas = document.getElementById('chart');
  if (!canvas) return;
  const ctx = canvas.getContext('2d');
  const w = canvas.width, h = canvas.height;
  ctx.clearRect(0, 0, w, h);

  const data = state.series;
  if (data.length < 2) return;

  const maxRps = Math.max(...data.map(d => d.rps), 1);
  const maxP95 = Math.max(...data.map(d => d.p95), 1);

  const grid = 'rgba(42,50,61,.8)';
  ctx.strokeStyle = grid;
  ctx.lineWidth = 1;
  for (let i = 1; i < 4; i++) {
    const y = (h / 4) * i;
    ctx.beginPath();
    ctx.moveTo(0, y);
    ctx.lineTo(w, y);
    ctx.stroke();
  }

  const x = i => (i / (data.length - 1)) * (w - 8) + 4;

  ctx.beginPath();
  data.forEach((d, i) => {
    const y = h - (d.rps / maxRps) * (h - 12) - 6;
    i === 0 ? ctx.moveTo(x(i), y) : ctx.lineTo(x(i), y);
  });
  ctx.strokeStyle = '#4f9cf9';
  ctx.lineWidth = 2;
  ctx.stroke();

  ctx.beginPath();
  data.forEach((d, i) => {
    const y = h - (d.p95 / maxP95) * (h - 12) - 6;
    i === 0 ? ctx.moveTo(x(i), y) : ctx.lineTo(x(i), y);
  });
  ctx.strokeStyle = '#f85149';
  ctx.setLineDash([4, 4]);
  ctx.stroke();
  ctx.setLineDash([]);

  // 拐点：在曲线上标一条竖线，省得对着一条斜坡猜「哪一分钟开始变慢」。
  const cp = state.changePoint;
  if (cp && cp.index > 0 && cp.index < data.length) {
    const cx = x(cp.index);
    ctx.strokeStyle = 'rgba(210,153,34,.85)';
    ctx.lineWidth = 1;
    ctx.setLineDash([2, 3]);
    ctx.beginPath();
    ctx.moveTo(cx, 0);
    ctx.lineTo(cx, h);
    ctx.stroke();
    ctx.setLineDash([]);

    const label = `${cp.shiftPct >= 0 ? '+' : ''}${(cp.shiftPct * 100).toFixed(0)}%`;
    ctx.font = '12px ui-monospace, monospace';
    ctx.fillStyle = '#d29922';
    const tw = ctx.measureText(label).width;
    const lx = Math.min(Math.max(cx + 6, 4), w - tw - 8);
    ctx.fillText(label, lx, 14);
  }
}

async function loadReport(runId) {
  const box = document.getElementById('report');
  if (!box) return;
  box.innerHTML = `<div class="card muted">生成报告中…</div>`;
  try {
    const [rep, cmp] = await Promise.all([
      api('/api/v1/runs/' + encodeURIComponent(runId) + '/report'),
      api('/api/v1/runs/' + encodeURIComponent(runId) + '/compare').catch(() => null),
    ]);
    renderReport(box, rep, cmp);
    // 拐点标到曲线上：报告先出还是采样先回放都能标上。
    if (rep.changePoint) {
      state.changePoint = rep.changePoint;
      drawChart();
    }
    // 终态执行的实时卡片没有 SSE 喂数据，用聚合值回填，避免满屏「-」。
    fillLiveKPI(rep.aggregate || {});
  } catch (e) {
    box.innerHTML = `<div class="card">报告生成失败：${esc(e.message)}</div>`;
  }
}

// fillLiveKPI 只在 KPI 还空着时填，正在跑的实时数据优先。
function fillLiveKPI(agg) {
  const set = (id, v) => {
    const el = document.getElementById(id);
    if (el && el.textContent.trim() === '-') el.textContent = v;
  };
  set('kpi-rps', fmt(agg.rps, 1));
  set('kpi-p95', fmtMs(agg.overall?.p95));
  set('kpi-err', ((agg.errorRate || 0) * 100).toFixed(2) + '%');
  const ld = state.current?.Spec?.load;
  if (ld && ld.vus) set('kpi-vus', fmt(ld.vus));
}

function renderCompare(cmp) {
  const rows = (cmp.deltas || []).map(d => {
    const pct = d.pct == null ? '-' : (d.pct >= 0 ? '+' : '') + d.pct.toFixed(1) + '%';
    return `<tr>
      <td>${esc(d.metric)}</td>
      <td class="num">${fmt(d.base, 2)} ${esc(d.unit)}</td>
      <td class="num">${fmt(d.current, 2)} ${esc(d.unit)}</td>
      <td class="num">${pct}</td>
      <td>${d.worse ? '<span class="tag fail">回退</span>' : '<span class="tag pass">正常</span>'}</td>
    </tr>`;
  }).join('');

  return `
    <div class="card" style="margin-bottom:16px">
      <div class="row" style="justify-content:space-between;margin-bottom:8px">
        <h3 style="margin:0">与基线对比</h3>
        <span class="muted" style="font-size:12px">基线 ${esc(cmp.baseRunId.slice(0, 12))} · 结论 ${esc(cmp.baseConclusion || '-')}</span>
      </div>
      <div style="margin-bottom:8px">${esc(cmp.summary || '')}</div>
      <table>
        <thead><tr><th>指标</th><th>基线</th><th>本次</th><th>变化</th><th>判定</th></tr></thead>
        <tbody>${rows}</tbody>
      </table>
    </div>`;
}

/* 观测段配色：p95 固定红，避免和服务端序列混淆。 */
const OBS_COLORS = ['#4f9cf9', '#3fb950', '#d29922', '#a371f7', '#39c5cf', '#f0883e'];

function renderObserve(ob) {
  if (!ob || !ob.enabled) return '';
  const series = ob.series || [];
  const corr = ob.correlations || [];

  const legend = [
    `<span class="lg"><i style="background:#f85149"></i>客户端 p95 · ms</span>`,
    ...series.map((s, i) =>
      `<span class="lg"><i style="background:${OBS_COLORS[i % OBS_COLORS.length]}"></i>${esc(s.name)}${s.unit ? ' · ' + esc(s.unit) : ''}</span>`),
  ].join('');

  const rows = corr.map(c => `<tr>
      <td class="mono">${esc(c.series)}</td>
      <td class="num">${c.r >= 0 ? '+' : ''}${c.r.toFixed(2)}</td>
      <td class="num">${c.samples}</td>
      <td>${esc(c.strength)}</td>
      <td class="muted">${esc(c.verdict || '')}</td>
    </tr>`).join('');

  return `
    <div class="card" style="margin-bottom:16px">
      <div class="row" style="justify-content:space-between;margin-bottom:8px">
        <h3 style="margin:0">被测系统观测</h3>
        <span class="muted" style="font-size:12px">${esc(ob.prometheus || '')} · 每 ${ob.intervalSec || 5}s 采样</span>
      </div>
      <div style="margin-bottom:10px">${esc(ob.summary || '')}</div>
      <canvas id="obs-chart" width="1200" height="240" style="height:240px"></canvas>
      <div class="obs-legend">${legend}</div>
      ${rows ? `
      <table style="margin-top:12px">
        <thead><tr><th>服务端指标</th><th>r</th><th>配对样本</th><th>强弱</th><th>解读</th></tr></thead>
        <tbody>${rows}</tbody>
      </table>` : ''}
      <div class="muted" style="font-size:12px;margin-top:8px">
        每条曲线按自身量程拉伸，只用于看走势是否同步，不要横向比较幅度。
      </div>
    </div>`;
}

function renderSoak(sk) {
  if (!sk || !sk.enabled) return '';
  const cls = { stable: 'pass', degrading: 'fail', noisy: 'doubtful' }[sk.verdict] || '';
  const label = { stable: '稳定', degrading: '疑似劣化', noisy: '抖动过大' }[sk.verdict] || sk.verdict;
  return `
    <div class="card" style="margin-bottom:16px">
      <div class="row" style="justify-content:space-between;margin-bottom:8px">
        <h3 style="margin:0">长稳稳定性 <span class="tag ${cls}">${esc(label)}</span></h3>
        <span class="muted" style="font-size:12px">${sk.points} 个采样点 · ${sk.windowMin} 分钟</span>
      </div>
      <div style="margin-bottom:10px">${esc(sk.summary || '')}</div>
      <table>
        <thead><tr><th>前半段 p95</th><th>后半段 p95</th><th>漂移</th><th>斜率</th><th>变异系数</th></tr></thead>
        <tbody><tr>
          <td class="num">${fmt(sk.firstHalfP95, 1)} ms</td>
          <td class="num">${fmt(sk.secondHalfP95, 1)} ms</td>
          <td class="num">${sk.driftPct >= 0 ? '+' : ''}${(sk.driftPct * 100).toFixed(0)}%</td>
          <td class="num">${sk.slopeMsPerMin >= 0 ? '+' : ''}${sk.slopeMsPerMin.toFixed(2)} ms/min</td>
          <td class="num">${sk.cv.toFixed(2)}</td>
        </tr></tbody>
      </table>
    </div>`;
}

// renderChangePoint 独立成卡：短测（< 5 分钟）没有 soak，但拐点 1 分钟就能判出来。
function renderChangePoint(cp) {
  if (!cp) return '';
  const up = cp.shiftPct >= 0;
  return `
    <div class="card" style="margin-bottom:16px">
      <div class="row" style="justify-content:space-between;margin-bottom:8px">
        <h3 style="margin:0">拐点 <span class="tag ${up ? 'fail' : 'pass'}">${up ? '开始变慢' : '开始恢复'}</span></h3>
        <span class="muted" style="font-size:12px">在压力曲线上标为橙色竖线</span>
      </div>
      <div style="margin-bottom:10px">${esc(cp.summary || '')}</div>
      <table>
        <thead><tr><th>出现时刻</th><th>拐点前 p95</th><th>拐点后 p95</th><th>变化</th><th>t 统计量</th></tr></thead>
        <tbody><tr>
          <td class="num">${fmt(cp.atSec, 0)} s</td>
          <td class="num">${fmt(cp.beforeP95, 1)} ms</td>
          <td class="num">${fmt(cp.afterP95, 1)} ms</td>
          <td class="num">${up ? '+' : ''}${(cp.shiftPct * 100).toFixed(0)}%</td>
          <td class="num">${cp.tStat.toFixed(1)}</td>
        </tr></tbody>
      </table>
    </div>`;
}

function drawObserveChart(ob) {
  const canvas = document.getElementById('obs-chart');
  if (!canvas || !ob || !ob.enabled) return;
  const ctx = canvas.getContext('2d');
  const w = canvas.width, h = canvas.height;
  ctx.clearRect(0, 0, w, h);

  const p95 = ob.clientP95 || [];
  const series = ob.series || [];
  const ts = [...p95.map(p => p.t), ...series.flatMap(s => (s.points || []).map(p => p.t))];
  if (ts.length < 2) return;
  const t0 = Math.min(...ts), t1 = Math.max(...ts);
  const span = Math.max(t1 - t0, 1);

  ctx.strokeStyle = 'rgba(42,50,61,.8)';
  ctx.lineWidth = 1;
  for (let i = 0; i <= 4; i++) {
    const y = 6 + ((h - 16) / 4) * i;
    ctx.beginPath();
    ctx.moveTo(0, y);
    ctx.lineTo(w, y);
    ctx.stroke();
  }

  const X = t => 6 + ((t - t0) / span) * (w - 12);
  // 每条线各自归一化到绘图区，量纲不同也能看相位。
  const draw = (pts, color, dashed) => {
    if (pts.length < 2) return;
    const vs = pts.map(p => p.v);
    const lo = Math.min(...vs), hi = Math.max(...vs);
    const rng = hi - lo || 1;
    ctx.beginPath();
    pts.forEach((p, i) => {
      const y = h - 10 - ((p.v - lo) / rng) * (h - 20);
      i === 0 ? ctx.moveTo(X(p.t), y) : ctx.lineTo(X(p.t), y);
    });
    ctx.strokeStyle = color;
    ctx.lineWidth = 2;
    ctx.setLineDash(dashed ? [5, 4] : []);
    ctx.stroke();
    ctx.setLineDash([]);
  };

  draw(p95, '#f85149', true);
  series.forEach((s, i) => draw(s.points || [], OBS_COLORS[i % OBS_COLORS.length], false));
}

function renderReport(box, rep, cmp) {
  const agg = rep.aggregate || {};
  const concl = rep.conclusion;
  const t = token();

  box.innerHTML = `
    <div class="card" style="margin-bottom:16px">
      <div class="row" style="justify-content:space-between">
        <div>
          <h3 style="margin:0 0 6px">结论</h3>
          <div style="font-size:20px;font-weight:600">
            <span class="tag ${concl}">${conclusionText(concl)}</span>
            ${esc(rep.headline || '')}
          </div>
          ${rep.status === 'aborted' ? `<div class="muted" style="margin-top:6px;font-size:13px">
            ⚠ 本次执行被平台自动熔断，指标只覆盖停止前的部分。${esc((rep.insights || []).find(i => i.Type === 'auto_abort')?.Detail || '')}
          </div>` : ''}
          ${rep.status === 'orphaned' ? `<div class="muted" style="margin-top:6px;font-size:13px">
            ⚠ 平台重启时这次执行还没结束，已停掉残留的压测进程。指标只覆盖中断前的部分，不能当作完整结论。
            ${esc((rep.insights || []).find(i => i.Type === 'recovered')?.Detail || '')}
          </div>` : ''}
        </div>
        <div class="muted" style="font-size:12px;text-align:right">
          ${fmt(agg.shardsOk)}/${fmt(agg.shards)} 分片有数据 ·
          时长 ${fmtMs(agg.durationMs)} · p95 算法 ${esc(agg.p95Method || '-')}
          <div style="margin-top:8px;display:flex;gap:6px;justify-content:flex-end">
            <a class="btn" href="/api/v1/runs/${encodeURIComponent(rep.runId)}/export${t ? '?token=' + encodeURIComponent(t) : ''}" target="_blank" rel="noopener">导出 Markdown</a>
            <a class="btn" href="/api/v1/runs/${encodeURIComponent(rep.runId)}/export?format=html${t ? '&token=' + encodeURIComponent(t) : ''}" rel="noopener">导出 HTML</a>
          </div>
        </div>
      </div>
    </div>

    ${agg.estimated ? `<div class="card" style="margin-bottom:16px;border-left:4px solid #d97706">
      <div><b>下面四个数字是推算的，不是 k6 的原始摘要</b></div>
      <div class="muted" style="margin-top:6px">${esc(agg.estimateNote || '采样缺失')}</div>
      <div class="muted" style="margin-top:4px">被中止、控制面被杀、摘要没写出来时，采样是唯一还活着的证据。它够回答「大概打了多少」，不够判定达标。</div>
    </div>` : ''}
    <div class="grid cols-4" style="margin-bottom:16px">
      <div class="card"><h3>总请求${agg.estimated ? '（估算）' : ''}</h3><div class="kpi">${fmt(agg.requests)}</div></div>
      <div class="card"><h3>平均 RPS${agg.estimated ? '（估算）' : ''}</h3><div class="kpi">${fmt(agg.rps, 1)}</div></div>
      <div class="card"><h3>p95${agg.estimated ? '（估算）' : ''}</h3><div class="kpi">${fmtMs(agg.overall?.p95)}</div></div>
      <div class="card"><h3>错误率${agg.estimated ? '（估算）' : ''}</h3><div class="kpi">${((agg.errorRate || 0) * 100).toFixed(2)}<small>%</small></div></div>
    </div>

    ${cmp && cmp.baseRunId ? renderCompare(cmp) : ''}

    ${renderObserve(rep.observe)}
    ${renderSoak(rep.soak)}
    ${renderChangePoint(rep.changePoint)}

    <div class="grid cols-2">
      <div class="card">
        <h3>阈值复算</h3>
        <table>
          <thead><tr><th>指标</th><th>统计量</th><th>要求</th><th>实际</th><th>结果</th></tr></thead>
          <tbody>
            ${(rep.thresholds || []).map(t => `
              <tr>
                <td class="mono">${esc(t.metric)}${t.selector ? '{' + esc(t.selector) + '}' : ''}</td>
                <td>${esc(t.stat)}</td>
                <td class="num">${esc(t.op)} ${fmt(t.value, 2)}</td>
                <td class="num">${fmt(t.actual, 2)}</td>
                <td>${(t.note || '').indexOf('no data') === 0
                     ? '<span class="tag">无数据</span>'
                     : (t.note || '').indexOf('估算') >= 0
                       ? `<span class="tag">估算</span> <span class="muted">${esc(t.note)}</span>`
                       : (t.passed ? '<span class="tag pass">通过</span>' : '<span class="tag fail">未通过</span>')}</td>
              </tr>`).join('') || `<tr><td colspan="5" class="muted">没有配置阈值</td></tr>`}
          </tbody>
        </table>
      </div>

      <div class="card">
        <h3>接口维度</h3>
        <table>
          <thead><tr><th>步骤</th><th>请求</th><th>p95</th><th>错误率</th></tr></thead>
          <tbody>
            ${(rep.steps || []).map(s => `
              <tr>
                <td class="mono">${esc(s.name)}</td>
                <td class="num">${agg.estimated && !s.requests ? '—' : fmt(s.requests)}</td>
                <td class="num">${agg.estimated && !s.requests ? '—' : fmtMs(s.p95)}</td>
                <td class="num">${agg.estimated && !s.requests ? '—' : (s.errorRate * 100).toFixed(2) + '%'}</td>
              </tr>`).join('') || `<tr><td colspan="4" class="muted">无数据</td></tr>`}
          </tbody>
        </table>
      </div>
    </div>

    <div class="card" style="margin-top:16px">
      <div class="row" style="justify-content:space-between">
        <h3 style="margin:0">AI 解读</h3>
        <button class="btn" id="ai-analyze">分析这次结果</button>
      </div>
      <div id="ai-text" class="muted" style="margin-top:10px">
        由模型基于聚合指标给出归因假设与下一步建议。判定结论只由阈值复算决定，不受模型影响。
      </div>
    </div>
  `;

  const aiBtn = document.getElementById('ai-analyze');
  drawObserveChart(rep.observe);
  aiBtn.onclick = async () => {
    const box = document.getElementById('ai-text');
    aiBtn.disabled = true;
    aiBtn.textContent = '分析中…';
    box.className = 'muted';
    box.textContent = '正在请求模型…';
    try {
      const res = await api('/api/v1/runs/' + encodeURIComponent(rep.runId) + '/analyze', { method: 'POST' });
      box.className = '';
      box.innerHTML = esc(res.analysis).replace(/\n/g, '<br>');
    } catch (e) {
      box.className = 'muted';
      box.textContent = e.message;
    } finally {
      aiBtn.disabled = false;
      aiBtn.textContent = '分析这次结果';
    }
  };
}

/* ------------------------------------------------------------------ 压测机 */

async function renderAgents() {
  app.innerHTML = `<div class="muted">加载中…</div>`;
  try {
    state.agents = await api('/api/v1/agents');
  } catch (e) {
    app.innerHTML = `<div class="card">加载失败：${esc(e.message)}</div>`;
    return;
  }

  app.innerHTML = `
    <div class="card">
      <h3>压测机池</h3>
      ${state.agents.length === 0 ? `
        <div class="muted">
          还没有 Agent 注册。在压测机上运行：<br>
          <code class="mono">k6p-agent --server=http://&lt;控制面&gt;:8080 --labels=region=sz --max-vu=3000</code>
        </div>` : `
      <table>
        <thead><tr><th>ID</th><th>主机</th><th>标签</th><th>CPU</th><th>网卡</th><th>最大 VU</th><th>k6</th><th>心跳</th></tr></thead>
        <tbody>
          ${state.agents.map(a => `
            <tr>
              <td class="mono">${esc(a.ID.slice(0, 12))}</td>
              <td>${esc(a.Hostname)}</td>
              <td>${Object.entries(a.Labels || {}).map(([k, v]) => `<span class="tag">${esc(k)}=${esc(v)}</span>`).join('')}</td>
              <td class="num">${fmt(a.CPUCores)}c</td>
              <td class="num">${fmt(a.NetMbps)}M</td>
              <td class="num">${fmt(a.MaxVU)}</td>
              <td class="mono" style="font-size:12px">${esc((a.K6Versions || []).join(','))}</td>
              <td>${a.online ? '<span class="tag pass">在线</span>' : '<span class="tag fail">离线</span>'}</td>
            </tr>`).join('')}
        </tbody>
      </table>`}
    </div>
  `;
}

/* ------------------------------------------------------------------ 定时 */

// 定时执行：每行一条规则。这里不做「人性化 cron」，只在下一次触发时间上给人看真话——
// 「每天 3:00」写错了表达式，下一次触发时间会立刻暴露出来。
/* ------------------------------------------------------------------ 项目 */

// 项目页回答的是「这套系统在我们这儿是个什么东西」：
// 有几个场景、一共跑过多少次、今天还剩多少额度。
// 它不是权限表——没有成员、没有可见性，这一层只做归属与用量。
// showMembers 画出某个项目的成员，并就地增删。
//
// 只有严格模式（K6P_TENANT_STRICT=1）下这张表才决定可见性；宽松模式下它是「以后要用的名单」，
// 加了也不影响谁能看到什么——界面上得说清这一点，否则会以为加了就等于隔离。
async function showMembers(id) {
  const box = document.getElementById('pj-members');
  if (!box) return;
  box.innerHTML = `<div class="card"><h3>项目 <span style="text-transform:none">${esc(id)}</span> · 成员</h3><div class="muted">加载中…</div></div>`;
  let list = [];
  try {
    list = await api('/api/v1/projects/' + encodeURIComponent(id) + '/members');
  } catch (e) {
    box.innerHTML = `<div class="card"><h3>项目 <span style="text-transform:none">${esc(id)}</span> · 成员</h3>
      <div><span class="tag fail">看不了</span> ${esc(e.message)}</div>
      <div class="muted" style="margin-top:8px">严格模式下只有成员才能看成员；找这个项目的 owner 把你加进去。</div></div>`;
    return;
  }
  const roleTag = r => `<span class="tag ${r === 'owner' ? 'pass' : r === 'editor' ? 'doubtful' : ''}">${esc(r)}</span>`;
  box.innerHTML = `
    <div class="card">
      <h3>项目 <span style="text-transform:none">${esc(id)}</span> · 成员（${list.length}）</h3>
      ${list.length === 0 ? `<div class="muted">还没有成员。严格模式下这里空着，就意味着只有管理员进得来。</div>` : `
      <table>
        <thead><tr><th>谁</th><th>角色</th><th>加入时间</th><th></th></tr></thead>
        <tbody>
          ${list.map(m => `
            <tr>
              <td class="mono">${esc(m.actor)}${m.actor === (session() ? authInfo.actor : (localStorage.getItem('k6p.actor') || '')) ? ' <span class="tag pass">我</span>' : ''}</td>
              <td>${roleTag(m.role)}</td>
              <td class="muted">${m.createdAt ? new Date(m.createdAt).toLocaleString('zh-CN') : ''}</td>
              <td class="row"><button class="btn" data-rm="${esc(m.actor)}">移出</button></td>
            </tr>`).join('')}
        </tbody>
      </table>`}
      <div class="row" style="margin-top:10px">
        <input id="mb-actor" class="mono" placeholder="谁（如 bob）" style="width:180px">
        <select id="mb-role">
          <option value="viewer">viewer：只能看</option>
          <option value="editor">editor：能改能跑</option>
          <option value="owner">owner：还能管人</option>
        </select>
        <button class="btn primary" id="mb-add">加进来</button>
        <span class="muted">owner ⊃ editor ⊃ viewer；加人不给角色默认 viewer。</span>
      </div>
    </div>`;

  const add = document.getElementById('mb-add');
  if (add) {
    add.onclick = async () => {
      const actor = document.getElementById('mb-actor').value.trim();
      if (!actor) return;
      try {
        await api('/api/v1/projects/' + encodeURIComponent(id) + '/members', {
          method: 'POST',
          body: JSON.stringify({ actor, role: document.getElementById('mb-role').value }),
        });
        showMembers(id);
      } catch (e) {
        alert('加人失败：' + e.message);
      }
    };
  }
  box.querySelectorAll('[data-rm]').forEach(b => {
    b.onclick = async () => {
      const actor = b.dataset.rm;
      if (!confirm(`把 ${actor} 移出项目 ${id}？`)) return;
      try {
        await api('/api/v1/projects/' + encodeURIComponent(id) + '/members/' + encodeURIComponent(actor),
          { method: 'DELETE' });
        showMembers(id);
      } catch (e) {
        alert('移出失败：' + e.message);
      }
    };
  });
}

async function renderProjects() {
  app.innerHTML = `<div class="muted">加载中…</div>`;
  let list = [];
  try {
    list = await api('/api/v1/projects');
  } catch (e) {
    app.innerHTML = `<div class="card">加载失败：${esc(e.message)}</div>`;
    return;
  }
  const cur = project();
  const bar = (used, max) => {
    if (!max) return '<span class="muted">不限</span>';
    const cls = used >= max ? 'fail' : used / max >= 0.8 ? 'doubtful' : 'pass';
    return `<span class="tag ${cls}">${used}/${max}</span>`;
  };

  app.innerHTML = `
    <div class="card">
      <h3>新建项目</h3>
      <div class="row">
        <input id="pj-id" class="mono" placeholder="id，例如 checkout" style="width:200px">
        <input id="pj-name" placeholder="显示名（可空，默认同 id）" style="width:260px">
        <input id="pj-desc" placeholder="备注（可空）" style="width:260px">
        <button class="btn" id="pj-create">创建</button>
        <span class="muted">id 只能用字母、数字与 - _ .；建好后场景里填同名 id 就归到这儿。</span>
      </div>
    </div>
    <div class="card">
      <h3>项目（${list.length}）</h3>
      ${list.length === 0 ? `<div class="muted">目录是空的——先建一个，或者在场景里填个项目 id，它会自动登记。</div>` : `
      <table>
        <thead><tr><th>项目</th><th>显示名</th><th>场景</th><th>执行</th><th>今天</th><th>进行中</th><th>配额</th><th></th></tr></thead>
        <tbody>
          ${list.map(p => `
            <tr>
              <td class="mono">${esc(p.ID)}${p.ID === cur ? ' <span class="tag pass">当前</span>' : ''}</td>
              <td>${esc(p.Name || '')}</td>
              <td class="num"><a href="#/scenarios">${fmt(p.scenarios)}</a></td>
              <td class="num">${fmt(p.runs)}</td>
              <td class="num">${fmt(p.today)}</td>
              <td class="num">${bar(p.active, p.maxActive)}</td>
              <td>${p.underQuota ? bar(p.today, p.maxDaily) : '<span class="muted">未配置</span>'}</td>
              <td class="row">
                <button class="btn" data-use="${esc(p.ID)}">切到</button>
                <button class="btn" data-members="${esc(p.ID)}">成员</button>
                <button class="btn" data-rename="${esc(p.ID)}">改名</button>
                ${p.ID === 'default' ? '' : `<button class="btn" data-del="${esc(p.ID)}">删除</button>`}
              </td>
            </tr>`).join('')}
        </tbody>
      </table>`}
      <div class="muted" style="margin-top:10px;font-size:12px">
        「今天」按自然日零点算，和日配额同一个口径。删除只允许空项目——有场景或执行还引用它时删不掉，
        否则下次一引用又会自动建回来。
      </div>
    </div>
    <div id="pj-members"></div>
  `;

  const create = document.getElementById('pj-create');
  if (create) {
    create.onclick = async () => {
      const id = document.getElementById('pj-id').value.trim();
      if (!id) return;
      try {
        await api('/api/v1/projects', {
          method: 'POST',
          body: JSON.stringify({
            id,
            name: document.getElementById('pj-name').value.trim(),
            description: document.getElementById('pj-desc').value.trim(),
          }),
        });
        renderProjects();
      } catch (e) {
        alert('创建失败：' + e.message);
      }
    };
  }

  app.querySelectorAll('[data-use]').forEach(b => {
    b.onclick = () => {
      localStorage.setItem('k6p.project', b.dataset.use);
      renderProjects();
    };
  });
  app.querySelectorAll('[data-members]').forEach(b => {
    b.onclick = () => showMembers(b.dataset.members);
  });
  if (pageParams.get('members')) showMembers(pageParams.get('members'));
  app.querySelectorAll('[data-rename]').forEach(b => {
    b.onclick = async () => {
      const id = b.dataset.rename;
      const name = prompt('显示名', id);
      if (name === null) return;
      try {
        await api('/api/v1/projects/' + encodeURIComponent(id), {
          method: 'PUT', body: JSON.stringify({ name }),
        });
        renderProjects();
      } catch (e) {
        alert('改名失败：' + e.message);
      }
    };
  });
  app.querySelectorAll('[data-del]').forEach(b => {
    b.onclick = async () => {
      const id = b.dataset.del;
      if (!confirm(`删除项目 ${id}？`)) return;
      try {
        await api('/api/v1/projects/' + encodeURIComponent(id), { method: 'DELETE' });
        if (project() === id) localStorage.removeItem('k6p.project');
        renderProjects();
      } catch (e) {
        alert('删除失败：' + e.message);
      }
    };
  });
}

async function renderSchedules() {
  app.innerHTML = `<div class="muted">加载中…</div>`;
  let list = [], scenarios = [];
  try {
    [list, scenarios] = await Promise.all([
      api('/api/v1/schedules'), api('/api/v1/scenarios'),
    ]);
  } catch (e) {
    app.innerHTML = `<div class="card">加载失败：${esc(e.message)}</div>`;
    return;
  }

  const rel = iso => {
    if (!iso) return '—';
    const t = new Date(iso);
    const diff = (t - Date.now()) / 1000;
    const abs = Math.abs(diff);
    if (abs < 60) return diff >= 0 ? '马上' : '刚刚';
    const unit = abs < 3600 ? [Math.round(abs / 60), '分钟'] : abs < 86400 ? [Math.round(abs / 3600), '小时'] : [Math.round(abs / 86400), '天'];
    return diff >= 0 ? `${unit[0]} ${unit[1]}后` : `${unit[0]} ${unit[1]}前`;
  };

  app.innerHTML = `
    <div class="card">
      <h3>新建定时执行</h3>
      <div class="row">
        <select id="sch-scenario">
          ${scenarios.map(s => `<option value="${esc(s.ID)}">${esc(s.Name)}</option>`).join('')}
        </select>
        <input id="sch-cron" class="mono" placeholder="*/30 * * * *" style="width:160px">
        <button class="btn" id="sch-create">添加</button>
        <span class="muted">五字段 cron（分 时 日 月 周），按控制面本地时区。生产目标不允许定时。</span>
      </div>
    </div>
    <div class="card">
      <h3>规则（${list.length}）</h3>
      ${list.length === 0 ? `<div class="muted">还没有定时规则。适合放「每天上班前跑一次冒烟」这种固定节奏。</div>` : `
      <table>
        <thead><tr><th>场景</th><th>表达式</th><th>下次</th><th>上次</th><th>分片</th><th>状态</th><th></th></tr></thead>
        <tbody>
          ${list.map(s => `
            <tr>
              <td>${s.ScenarioName ? `<a href="#/scenario/${esc(s.ScenarioID)}">${esc(s.ScenarioName)}</a>` : `<span class="muted">${esc(s.ScenarioID)}</span>`}</td>
              <td class="mono">${esc(s.Cron)}</td>
              <td>${rel(s.NextRunAt)}</td>
              <td>${rel(s.LastRunAt)}</td>
              <td class="num">${fmt(s.Shards)}</td>
              <td>${s.Enabled ? '<span class="tag pass">启用</span>' : '<span class="tag">停用</span>'}</td>
              <td class="row">
                <button class="btn" data-toggle="${esc(s.ID)}" data-on="${s.Enabled}">${s.Enabled ? '停用' : '启用'}</button>
                <button class="btn" data-del="${esc(s.ID)}">删除</button>
              </td>
            </tr>`).join('')}
        </tbody>
      </table>`}
    </div>
  `;

  const create = document.getElementById('sch-create');
  if (create) {
    create.onclick = async () => {
      const scenarioId = document.getElementById('sch-scenario').value;
      const expr = document.getElementById('sch-cron').value.trim();
      if (!expr) return toast('先填一个 cron 表达式', true);
      try {
        await api('/api/v1/schedules', {
          method: 'POST',
          body: JSON.stringify({ scenarioId, cron: expr, shards: 2 }),
        });
        toast('已添加');
        renderSchedules();
      } catch (e) {
        toast(e.message, true);
      }
    };
  }

  app.querySelectorAll('button[data-toggle]').forEach(b => {
    b.onclick = async () => {
      try {
        await api('/api/v1/schedules/' + encodeURIComponent(b.dataset.toggle), {
          method: 'PUT',
          body: JSON.stringify({ enabled: b.dataset.on !== 'true' }),
        });
        renderSchedules();
      } catch (e) {
        toast(e.message, true);
      }
    };
  });
  app.querySelectorAll('button[data-del]').forEach(b => {
    b.onclick = async () => {
      if (!confirm('删掉这条定时规则？已经在跑的执行不受影响。')) return;
      try {
        await api('/api/v1/schedules/' + encodeURIComponent(b.dataset.del), { method: 'DELETE' });
        renderSchedules();
      } catch (e) {
        toast(e.message, true);
      }
    };
  });
}

/* ------------------------------------------------------------------ 启动 */

async function pollHealth() {
  try {
    const h = await api('/healthz');
    healthEl.className = 'pill ok';
    healthEl.textContent = `v${h.version} · k6 ${h.k6 || 'n/a'}`;
  } catch (e) {
    healthEl.className = 'pill bad';
    healthEl.textContent = '控制面不可达';
  }
}

/* 启动时问一次「这个部署要不要登录」。/auth/status 是公开的：
   控制台在没登录的时候也得知道该显示登录框还是「未署名」。 */
async function loadAuthStatus() {
  try {
    const st = await api('/api/v1/auth/status');
    authInfo.enabled = !!st.enabled;
    authInfo.actor = st.actor || '';
    authInfo.admin = !!st.admin;
    authInfo.source = st.source || '';
    authInfo.strict = !!st.strict;
    authInfo.trustHeader = !!st.trustHeader;
  } catch (e) { /* 拿不到就按「没开账号体系」处理：不挡住人来用平台 */ }
}

/* 登录按钮：没登录就是「登录」，登录了就显示是谁，点一下退出。 */
function bindAuth() {
  const btn = document.getElementById('auth-btn');
  if (!btn) return;
  const paint = () => {
    if (!authInfo.enabled) {
      btn.hidden = true;
      return;
    }
    btn.hidden = false;
    const me = authInfo.actor && authInfo.actor !== 'anonymous' ? authInfo.actor : '';
    if (me) {
      btn.textContent = me + (authInfo.admin ? ' · 管理员' : '');
      btn.className = 'pill ok';
      btn.title = authInfo.source === 'session'
        ? `已登录：${me}。身份由令牌决定，点一下退出登录`
        : `身份来自请求头（过渡模式）：${me}`;
      btn.onclick = async () => {
        if (authInfo.source !== 'session') return toast('这个身份来自请求头，不归登录管');
        if (!window.confirm(`退出 ${me}？`)) return;
        try { await api('/api/v1/auth/logout', { method: 'POST' }); } catch (e) { /* 令牌可能已过期 */ }
        setSession('');
        location.reload();
      };
    } else {
      btn.textContent = '登录';
      btn.className = 'pill';
      btn.title = '登录：登录之后身份由令牌决定，不再认手填的名字';
      btn.onclick = () => showLogin('');
    }
  };
  paint();
  if (authInfo.enabled && authInfo.source !== 'session' && !session()) {
    // 开了账号体系却没登录：直接把登录框摆出来，别让人先撞一堆 401。
    showLogin('');
  }
}

/* 「我是谁」按钮：点一下改名字。没有登录体系，身份是自报的——它只决定账算在谁头上。 */
function bindActor() {
  const btn = document.getElementById('actor-btn');
  if (!btn) return;
  if (authInfo.enabled) {
    // 登录体系开着，手填名字就是个摆设：留着按钮只会让人以为「改个名字就换了身份」。
    btn.hidden = true;
    return;
  }
  const paint = () => {
    const who = actor();
    btn.textContent = who ? who : '未署名';
    btn.className = 'pill' + (who ? ' ok' : '');
    btn.title = who
      ? `当前身份：${who}（点一下修改）。执行记录和按人配额都算在这个名字上`
      : '点一下填名字：执行记录会算在你头上，按人配额也按它计';
  };
  btn.onclick = () => {
    const v = window.prompt('你的名字（执行记录与按人配额按它计算，留空则算 anonymous）：', actor());
    if (v == null) return;
    try { localStorage.setItem('k6p.actor', v.trim()); } catch (e) { /* 隐私模式忽略 */ }
    paint();
    route(parseHash().view, parseHash().id);
  };
  paint();
}

function bindProject() {
  const btn = document.getElementById('project-btn');
  if (!btn) return;
  const paint = () => {
    const p = project();
    btn.textContent = p ? p : '未选项目';
    btn.className = 'pill' + (p ? ' ok' : '');
    btn.title = p
      ? `当前项目：${p}（点一下修改）。只影响概览上的项目配额读数，执行归属看场景`
      : '点一下填项目名，概览上就会显示本项目还能跑几次';
  };
  btn.onclick = () => {
    const v = window.prompt('你所在的项目（按项目配额按它算；留空表示不看）：', project());
    if (v == null) return;
    try { localStorage.setItem('k6p.project', v.trim()); } catch (e) { /* 隐私模式忽略 */ }
    paint();
    route(parseHash().view, parseHash().id);
  };
  paint();
}

(async function boot() {
  await loadAuthStatus();
  bindAuth();
  bindActor();
  bindProject();
  await pollHealth();
  setInterval(pollHealth, 20000);
  if (pageParams.get('login')) showLogin('');
  // 开了账号体系又还没登录：先把登录框摆出来，别让首页先渲染一条「加载失败」。
  if (authInfo.enabled && (authInfo.actor || 'anonymous') === 'anonymous') {
    showLogin('');
    app.innerHTML = `<div class="card">
      <h3>需要登录</h3>
      <div class="muted">这个部署开了账号体系：项目、曲线、执行记录都按身份可见。登录之后就能看到自己的东西。</div>
    </div>`;
    return;
  }
  const { view, id } = parseHash();
  state.view = view;
  [...nav.children].forEach(b => b.classList.toggle('active', b.dataset.view === view));
  route(view, id);
})();