/* API 聚合台 控制台脚本 */
(function () {
  'use strict';

  const $ = (s, el) => (el || document).querySelector(s);
  const $$ = (s, el) => Array.from((el || document).querySelectorAll(s));
  const page = document.body.dataset.page;
  let PUBLIC_MODEL = '';

  // ---------- helpers ----------
  function esc(s) {
    return String(s == null ? '' : s).replace(/[&<>"']/g, (c) => ({
      '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;'
    }[c]));
  }
  const nfmt = (x) => (Number(x) || 0).toLocaleString('en-US');
  function compact(x) {
    x = Number(x) || 0;
    if (x >= 1e9) return (x / 1e9).toFixed(2).replace(/\.00$/, '') + 'B';
    if (x >= 1e6) return (x / 1e6).toFixed(2).replace(/\.00$/, '') + 'M';
    if (x >= 1e4) return (x / 1e3).toFixed(1).replace(/\.0$/, '') + 'k';
    return nfmt(x);
  }
  function pct(a, b) {
    if (!b) return '—';
    return ((a / b) * 100).toFixed(a === b ? 0 : 1) + '%';
  }
  function dur(ms) {
    if (!ms) return '—';
    if (ms < 1000) return ms + 'ms';
    return (ms / 1000).toFixed(2) + 's';
  }
  function pad(n) { return n < 10 ? '0' + n : '' + n; }
  function time(ts, full) {
    if (!ts) return '—';
    const d = new Date(ts * 1000);
    const base = pad(d.getMonth() + 1) + '-' + pad(d.getDate()) + ' ' + pad(d.getHours()) + ':' + pad(d.getMinutes()) + ':' + pad(d.getSeconds());
    return full ? d.getFullYear() + '-' + base : base;
  }
  function ago(ts) {
    if (!ts) return '从未';
    const s = Math.max(0, Date.now() / 1000 - ts);
    if (s < 60) return Math.floor(s) + ' 秒前';
    if (s < 3600) return Math.floor(s / 60) + ' 分钟前';
    if (s < 86400) return Math.floor(s / 3600) + ' 小时前';
    return Math.floor(s / 86400) + ' 天前';
  }

  function toast(msg, kind) {
    const box = $('#toast');
    if (!box) return alert(msg);
    const el = document.createElement('div');
    el.className = kind === 'bad' ? 'bad' : (kind === 'ok' ? 'ok' : '');
    el.textContent = msg;
    box.appendChild(el);
    setTimeout(() => { el.style.opacity = '0'; el.style.transition = 'opacity .3s'; }, 2600);
    setTimeout(() => el.remove(), 3000);
  }

  async function copyText(text) {
    try {
      await navigator.clipboard.writeText(text);
      return true;
    } catch (e) { /* clipboard API needs https; fall through */ }
    const ta = document.createElement('textarea');
    ta.value = text;
    ta.setAttribute('readonly', '');
    ta.style.position = 'fixed';
    ta.style.top = '-1000px';
    document.body.appendChild(ta);
    ta.select();
    let ok = false;
    try { ok = document.execCommand('copy'); } catch (e) { /* ignore */ }
    ta.remove();
    return ok;
  }

  async function api(path, opts) {
    opts = opts || {};
    const headers = {};
    if (opts.body !== undefined) headers['Content-Type'] = 'application/json';
    if ((opts.method || 'GET') !== 'GET') headers['X-Apihub-CSRF'] = '1';
    const res = await fetch(path, {
      method: opts.method || 'GET',
      headers: headers,
      body: opts.body !== undefined ? JSON.stringify(opts.body) : undefined,
      credentials: 'same-origin'
    });
    if (res.status === 401) {
      location.href = '/login';
      throw new Error('未登录');
    }
    let data = {};
    try { data = await res.json(); } catch (e) { /* ignore */ }
    if (!res.ok) throw new Error(data.error || ('HTTP ' + res.status));
    return data;
  }

  function statusBadge(ch) {
    if (ch.status === 'active') return '<span class="badge g"><span class="dot g"></span>正常</span>';
    if (ch.status === 'auto_down') {
      const left = Math.max(0, (ch.down_until || 0) - Math.floor(Date.now() / 1000));
      return '<span class="badge a"><span class="dot a"></span>自动降级' + (left > 0 ? ' · ' + left + 's' : '') + '</span>';
    }
    return '<span class="badge r"><span class="dot r"></span>需手动恢复</span>';
  }

  const resultBadge = (ok, status) => ok
    ? '<span class="badge g">成功</span>'
    : (status === 499 ? '<span class="badge n">客户端中断</span>' : '<span class="badge r">失败</span>');

  // ---------- chart ----------
  function niceMax(v) {
    if (v <= 4) return 4;
    const pow = Math.pow(10, Math.floor(Math.log10(v)));
    const m = v / pow;
    const step = m <= 1 ? 1 : m <= 2 ? 2 : m <= 5 ? 5 : 10;
    return step * pow;
  }

  function drawChart(el, series, opts) {
    opts = opts || {};
    if (!el) return;
    if (!el.__ro && window.ResizeObserver) {
      el.__ro = new ResizeObserver(() => {
        const w = el.clientWidth;
        if (Math.abs(w - (el.__w || 0)) < 30) return;
        el.__w = w;
        if (el.__series) drawChart(el, el.__series, el.__opts);
      });
      el.__ro.observe(el);
    }
    el.__series = series;
    el.__opts = opts;
    el.__w = el.clientWidth || 640;
    if (!series || !series.length) {
      el.innerHTML = '<div class="empty">该时间段还没有调用数据</div>';
      return;
    }
    const W = Math.max(el.clientWidth || 640, 320);
    const H = 220, padL = 46, padR = 14, padT = 12, padB = 26;
    const innerW = W - padL - padR, innerH = H - padT - padB;
    const maxReq = niceMax(Math.max.apply(null, series.map((s) => s.requests || 0)));
    const x = (i) => padL + (series.length <= 1 ? innerW / 2 : (i / (series.length - 1)) * innerW);
    const y = (v) => padT + innerH - (v / maxReq) * innerH;

    let grid = '';
    for (let i = 0; i <= 4; i++) {
      const gy = padT + (innerH / 4) * i;
      const val = Math.round(maxReq - (maxReq / 4) * i);
      grid += `<line class="grid-line" x1="${padL}" y1="${gy}" x2="${W - padR}" y2="${gy}"/>`;
      grid += `<text class="axis" x="${padL - 8}" y="${gy + 3.5}" text-anchor="end">${compact(val)}</text>`;
    }

    let area = `M ${x(0)} ${y(series[0].requests || 0)}`;
    let line = area, line2 = '';
    series.forEach((s, i) => {
      if (i > 0) {
        area += ` L ${x(i)} ${y(s.requests || 0)}`;
        line += ` L ${x(i)} ${y(s.requests || 0)}`;
      }
    });
    area += ` L ${x(series.length - 1)} ${padT + innerH} L ${x(0)} ${padT + innerH} Z`;
    series.forEach((s, i) => {
      line2 += (i === 0 ? 'M' : 'L') + ` ${x(i)} ${y(s.success || 0)} `;
    });

    const step = Math.max(1, Math.ceil(series.length / 6));
    let xlabels = '';
    series.forEach((s, i) => {
      if (i % step && i !== series.length - 1) return;
      const d = new Date(s.ts * 1000);
      const lbl = (series.length > 60)
        ? (pad(d.getMonth() + 1) + '-' + pad(d.getDate()))
        : (pad(d.getHours()) + ':' + pad(d.getMinutes()));
      xlabels += `<text class="axis" x="${x(i)}" y="${H - 6}" text-anchor="middle">${lbl}</text>`;
    });

    el.innerHTML = `<svg class="chart" viewBox="0 0 ${W} ${H}" width="100%" height="${H}" preserveAspectRatio="none">
      <defs><linearGradient id="areaGrad" x1="0" y1="0" x2="0" y2="1">
        <stop offset="0" stop-color="#5b8cff" stop-opacity=".28"/>
        <stop offset="1" stop-color="#5b8cff" stop-opacity="0"/>
      </linearGradient></defs>
      ${grid}${xlabels}
      <path class="area" d="${area}"/>
      <path class="line" d="${line}"/>
      <path class="line2" d="${line2}"/>
      <line class="hover-line" id="hoverLine" x1="0" y1="${padT}" x2="0" y2="${padT + innerH}" style="display:none"/>
      <circle class="chart-dot" id="hoverDot" r="3.5" style="display:none"/>
      <rect id="hitArea" x="${padL}" y="${padT}" width="${innerW}" height="${innerH}" fill="transparent"/>
    </svg>`;

    const svg = el.querySelector('svg');
    const hoverLine = $('#hoverLine', svg);
    const dot = $('#hoverDot', svg);
    const tip = $('#tooltip');
    const hit = $('#hitArea', svg);
    hit.addEventListener('mousemove', (ev) => {
      const rect = svg.getBoundingClientRect();
      const px = (ev.clientX - rect.left) * (W / rect.width);
      let idx = Math.round(((px - padL) / innerW) * (series.length - 1));
      idx = Math.max(0, Math.min(series.length - 1, idx));
      const s = series[idx];
      hoverLine.setAttribute('x1', x(idx));
      hoverLine.setAttribute('x2', x(idx));
      hoverLine.style.display = '';
      dot.setAttribute('cx', x(idx));
      dot.setAttribute('cy', y(s.requests || 0));
      dot.style.display = '';
      tip.style.display = 'block';
      tip.style.left = Math.min(window.innerWidth - 190, ev.clientX + 14) + 'px';
      tip.style.top = Math.max(8, ev.clientY - 64) + 'px';
      tip.innerHTML = `<b>${time(s.ts, true)}</b><br>请求 ${nfmt(s.requests)} · 成功 ${nfmt(s.success)}<br>Token ${compact(s.tokens)}`;
    });
    hit.addEventListener('mouseleave', () => {
      hoverLine.style.display = 'none';
      dot.style.display = 'none';
      tip.style.display = 'none';
    });
  }

  // ---------- table helpers ----------
  function tableHTML(headers, rows, emptyText) {
    if (!rows.length) {
      return `<div class="empty"><b>暂无数据</b>${esc(emptyText || '')}</div>`;
    }
    return `<div class="table-wrap"><table><thead><tr>${headers.map((h) =>
      `<th class="${h.cls || ''}">${h.label}</th>`).join('')}</tr></thead><tbody>${rows.join('')}</tbody></table></div>`;
  }

  // Copy header labels onto cells so small screens can render each row as a
  // stacked card (CSS uses td::before{content:attr(data-label)}).
  function decorateTables() {
    document.querySelectorAll('.table-wrap table').forEach((t) => {
      const heads = [...t.querySelectorAll('thead th')];
      t.querySelectorAll('tbody tr').forEach((tr) => {
        [...tr.children].forEach((td, i) => {
          const h = heads[i];
          if (!h) return;
          const label = h.textContent.trim();
          if (label) td.setAttribute('data-label', label);
          if (h.classList.contains('opt')) td.classList.add('opt');
          if (h.classList.contains('num')) td.classList.add('num');
        });
      });
    });
  }
  let decorateTimer = 0;
  new MutationObserver(() => {
    clearTimeout(decorateTimer);
    decorateTimer = setTimeout(decorateTables, 20);
  }).observe(document.body, { childList: true, subtree: true });

  // ---------- modal ----------
  function openModal(title, bodyHTML, footerHTML) {
    const bg = $('#modal');
    const box = $('#modalBox');
    box.innerHTML = `<header><h2>${esc(title)}</h2><button class="x" id="modalClose">✕</button></header>
      <div class="body">${bodyHTML}</div>
      <footer>${footerHTML || '<button class="btn" id="modalCancel">取消</button>'}</footer>`;
    bg.classList.add('open');
    const close = () => { bg.classList.remove('open'); box.innerHTML = ''; };
    $('#modalClose', box).onclick = close;
    const cancel = $('#modalCancel', box);
    if (cancel) cancel.onclick = close;
    bg.onclick = (e) => { if (e.target === bg) close(); };
    return { box: box, close: close };
  }
  function confirmModal(title, text, okText, onOK, danger) {
    const m = openModal(title, `<p style="margin:0;color:var(--muted);line-height:1.7">${esc(text)}</p>`,
      `<button class="btn" id="modalCancel">取消</button><button class="btn ${danger ? 'danger' : 'primary'}" id="modalOK">${esc(okText)}</button>`);
    $('#modalOK', m.box).onclick = async () => {
      try { await onOK(); m.close(); } catch (e) { toast(e.message, 'bad'); }
    };
  }

  $('#logout') && ($('#logout').onclick = async (e) => {
    e.preventDefault();
    try { await api('/api/logout', { method: 'POST' }); } catch (err) { /* ignore */ }
    location.href = '/login';
  });

  // ================= dashboard =================
  function initDashboard() {
    let range = '24h';
    let from = 0, to = 0;
    const load = async () => {
      try {
        const q = (from && to) ? `from=${from}&to=${to}` : `range=${range}`;
        const d = await api('/api/overview?' + q);
        const t = d.totals || {};
        const live = d.live || {};
        $('#cards').innerHTML = [
          card('当前并发', nfmt(d.concurrency || 0), '<span class="dot g"></span>', '正在处理的调用'),
          card('当前 RPM', nfmt(live.rpm || 0), '<span class="dot b"></span>', '最近 60 秒请求数'),
          card('当前 TPM', compact(live.tpm || 0), '<span class="dot b"></span>', '最近 60 秒 Token'),
          card('请求数', nfmt(t.requests), '<span class="dot b"></span>', `成功 ${nfmt(t.success)} · 失败 ${nfmt(t.failed)}`),
          card('Token 总量', compact(t.total_tokens), '<span class="dot b"></span>', `输入 ${compact(t.prompt_tokens)} · 输出 ${compact(t.completion_tokens)}`),
          card('成功率', t.requests ? pct(t.success, t.requests) : '—', `<span class="dot ${t.failed ? 'a' : 'g'}"></span>`,
            `平均 ${t.requests ? dur(t.avg_latency_ms) : '—'} · 自动切换 ${nfmt(t.failovers)}`)
        ].join('');
        $('#updatedAt').textContent = '更新于 ' + time(Math.floor(Date.now() / 1000));

        const mode = d.mode === 'manual' ? 'manual' : 'auto';
        const opts = (d.channels || []).map((c) =>
          `<option value="${c.id}" ${String(c.id) === String(d.manual_channel_id) ? 'selected' : ''}>${esc(c.name)}</option>`
        ).join('');
        $('#modeCard').innerHTML = `<div class="row" style="gap:20px;flex-wrap:wrap;align-items:flex-end">
          <div>
            <div class="dim" style="font-size:12px;margin-bottom:6px">运行模式</div>
            <div class="seg" id="modeSeg">
              <button data-mode="auto" class="${mode === 'auto' ? 'on' : ''}">自动切换</button>
              <button data-mode="manual" class="${mode === 'manual' ? 'on' : ''}">手动指定</button>
            </div>
          </div>
          <div id="manualWrap" style="display:${mode === 'manual' ? 'block' : 'none'}">
            <div class="dim" style="font-size:12px;margin-bottom:6px">固定使用的渠道</div>
            <select id="manualSel" style="width:100%;max-width:220px">${opts || '<option value="0">（暂无渠道）</option>'}</select>
          </div>
          <div class="grow"></div>
          <div class="dim" style="font-size:12px;max-width:430px;line-height:1.7">
            ${mode === 'manual'
              ? '只走所选渠道，报错直接返回，不会切换。'
              : '按优先级调用；可自愈错误连续 2 次自动降级，静默 15 分钟后重试主渠道。'}
            ${d.public_model ? `　对外模型 <span class="mono">${esc(d.public_model)}</span>` : ''}
          </div>
        </div>`;
        $$('#modeSeg button').forEach((b) => {
          b.onclick = async () => {
            if (b.classList.contains('on')) return;
            try {
              await api('/api/settings', { method: 'PUT', body: { mode: b.dataset.mode } });
              toast(b.dataset.mode === 'manual' ? '已切换为手动模式' : '已切换为自动模式', 'ok');
              load();
            } catch (e) { toast(e.message, 'bad'); }
          };
        });
        const sel = $('#manualSel');
        if (sel) {
          sel.onchange = async () => {
            try {
              await api('/api/settings', { method: 'PUT', body: { mode: 'manual', manual_channel_id: +sel.value } });
              toast('已指定渠道', 'ok');
              load();
            } catch (e) { toast(e.message, 'bad'); }
          };
        }

        const rows = (d.channels || []).map((c) => `<tr>
          <td>${statusBadge(c)}</td>
          <td><a class="link" href="/channels/${c.id}">${esc(c.name)}</a></td>
          <td class="mono">${esc(c.upstream_model || c.model)}</td>
          <td class="num">${c.priority}</td>
          <td class="num">${nfmt(c.attempts)}</td>
          <td class="num">${pct(c.successes, c.attempts)}</td>
          <td class="num">${compact(c.total_tokens)}</td>
          <td class="err-cell" title="${esc(c.last_error)}">${esc(c.last_error || '—')}</td>
        </tr>`);
        $('#channelTable').innerHTML = tableHTML([
          { label: '状态' }, { label: '渠道' }, { label: '模型 ID' }, { label: '优先级', cls: 'num' },
          { label: '请求', cls: 'num' }, { label: '成功率', cls: 'num' }, { label: 'Token', cls: 'num opt' },
          { label: '最近错误', cls: 'opt' }
        ], rows, '去「渠道」添加第一个提供商');

        const errs = (d.errors || []).map((e) => `<div class="row" style="justify-content:space-between;padding:7px 0;border-bottom:1px solid var(--line-soft)">
          <div style="min-width:0">
            <div class="mono" style="font-size:12px;color:#ffb4b9">${e.status_code || '—'}</div>
            <div class="dim" style="font-size:12px;overflow:hidden;text-overflow:ellipsis;white-space:nowrap;max-width:320px" title="${esc(e.error)}">${esc(e.error || '未知错误')}</div>
          </div>
          <span class="pill">${nfmt(e.count)}</span>
        </div>`).join('');
        $('#errorsBox').innerHTML = errs || '<div class="empty" style="padding:24px">没有失败记录</div>';

        const recent = (d.recent || []).map((l) => `<tr>
          <td class="mono dim nowrap">${time(l.ts)}</td>
          <td>${esc(l.channel_name || '—')}</td>
          <td class="mono">${esc(l.channel_model || l.req_model)}</td>
          <td class="num">${compact(l.total_tokens)}</td>
          <td class="num">${dur(l.latency_ms)}</td>
          <td>${resultBadge(l.ok, l.status_code)}</td>
          <td class="err-cell" title="${esc(l.err)}">${esc(l.err || '—')}</td>
        </tr>`);
        $('#recentTable').innerHTML = tableHTML([
          { label: '时间' }, { label: '渠道' }, { label: '模型' }, { label: 'Token', cls: 'num' },
          { label: '耗时', cls: 'num' }, { label: '结果' }, { label: '错误' }
        ], recent, '还没有调用记录');
      } catch (e) { toast(e.message, 'bad'); }
    };
    $$('#rangeSeg button').forEach((b) => {
      b.onclick = () => {
        $$('#rangeSeg button').forEach((x) => x.classList.remove('on'));
        b.classList.add('on');
        range = b.dataset.range;
        from = to = 0;
        $('#dateFrom').value = '';
        $('#dateTo').value = '';
        load();
      };
    });
    $('#applyDate').onclick = () => {
      const f = $('#dateFrom').value, t = $('#dateTo').value;
      if (!f || !t) { toast('请选择开始和结束日期', 'bad'); return; }
      const fromTs = Math.floor(new Date(f + 'T00:00:00').getTime() / 1000);
      const toTs = Math.floor(new Date(t + 'T23:59:59').getTime() / 1000);
      if (toTs <= fromTs) { toast('结束日期不能早于开始日期', 'bad'); return; }
      from = fromTs; to = toTs;
      $$('#rangeSeg button').forEach((x) => x.classList.remove('on'));
      load();
    };
    $('#clearDate').onclick = () => {
      from = to = 0;
      $('#dateFrom').value = '';
      $('#dateTo').value = '';
      range = '24h';
      $$('#rangeSeg button').forEach((x) => x.classList.toggle('on', x.dataset.range === '24h'));
      load();
    };
    $('#refreshBtn').onclick = load;
    load();
    setInterval(() => {
      if (!document.hidden) load();
    }, 15000);
  }

  function card(label, value, dot, meta) {
    return `<div class="card stat"><div class="label">${dot}${label}</div><div class="value">${value}</div><div class="meta">${meta}</div></div>`;
  }

  // ================= channels =================

  function channelForm(ch) {
    ch = ch || {};
    return `<div class="form-grid">
      <label class="field full">模型 ID <span class="req">*</span>
        <input type="text" id="f_model" value="${esc(ch.upstream_model || ch.model || '')}" placeholder="供应商那边的模型名，例如 deepseek-chat">
      </label>
      <label class="field full">URL <span class="req">*</span>
        <input type="text" id="f_url" value="${esc(ch.base_url || '')}" placeholder="https://api.example.com/v1">
        <span class="form-help">填到 /v1 即可，不带 /chat/completions。</span>
      </label>
      <label class="field full">Key <span class="req">*</span>
        <input type="password" id="f_key" value="" autocomplete="new-password" placeholder="${ch.id ? '留空表示不修改' : 'sk-...'}">
      </label>
    </div><div class="form-help" id="formErr" style="color:#ffb4b9;margin-top:10px"></div>`;
  }

  function readChannelForm() {
    return {
      model: $('#f_model').value.trim(),
      base_url: $('#f_url').value.trim(),
      api_key: $('#f_key').value.trim()
    };
  }

  function initChannels() {
    let rows = [];
    let deleted = new Set();
    let savedSig = '';
    const sig = () => rows.filter((c) => !deleted.has(c.id)).map((c) => c.id).join(',')
      + '|' + [...deleted].sort((a, b) => a - b).join(',');
    const dirty = () => sig() !== savedSig;

    const paint = () => {
      const vis = rows.filter((c) => !deleted.has(c.id));
      const trs = vis.map((c, idx) => `<tr>
        <td class="sort">
          <button class="sortbtn" data-act="up" data-id="${c.id}" ${idx === 0 ? 'disabled' : ''} title="上移，提高优先级">▲</button>
          <button class="sortbtn" data-act="down" data-id="${c.id}" ${idx === vis.length - 1 ? 'disabled' : ''} title="下移，降低优先级">▼</button>
        </td>
        <td>${statusBadge(c)}</td>
        <td><a class="link" href="/channels/${c.id}">${esc(c.name)}</a>
          <div class="dim" style="font-size:11px;word-break:break-all">${esc(c.base_url)}</div></td>
        <td class="mono">${esc(c.upstream_model || c.model)}</td>
        <td class="num">${idx + 1}</td>
        <td class="num">${nfmt(c.attempts)}</td>
        <td class="num">${pct(c.successes, c.attempts)}</td>
        <td class="num">${compact(c.total_tokens)}</td>
        <td class="actions">
          ${c.status === 'active' ? '' : `<button class="btn sm" data-act="recover" data-id="${c.id}">恢复</button>`}
          <button class="btn sm" data-act="edit" data-id="${c.id}">编辑</button>
          <button class="btn sm" data-act="test" data-id="${c.id}">测试</button>
          ${c.status === 'active' ? `<button class="btn sm" data-act="disable" data-id="${c.id}">停用</button>` : ''}
          <button class="btn sm danger" data-act="del" data-id="${c.id}">删除</button>
        </td>
        <td class="last-err">
          ${c.last_error
            ? `<div class="dim" style="font-size:11px">${time(c.last_error_at, true)}</div>
               <div class="err-text" title="${esc(c.last_error)}">${esc(c.last_error)}</div>`
            : '<span class="dim">—</span>'}
        </td>
      </tr>`);
      $('#channelTable').innerHTML = tableHTML([
        { label: '排序' }, { label: '状态' }, { label: '提供商 / URL' }, { label: '模型 ID' },
        { label: '优先级', cls: 'num' }, { label: '请求', cls: 'num' }, { label: '成功率', cls: 'num' },
        { label: 'Token', cls: 'num' }, { label: '操作', cls: 'num' }, { label: '最后一次报错' }
      ], trs, '还没有提供商，点右上角「添加提供商」');
      $('#saveBtn').disabled = !dirty();
      $('#saveBtn').textContent = dirty() ? '保存更改' : '已保存';
      $('#delHint').textContent = deleted.size ? `已标记删除 ${deleted.size} 个` : '';
      $('#undoDel').style.display = deleted.size ? '' : 'none';
      $('#hint').textContent = dirty()
        ? '有未保存的更改：点右上角「保存更改」后生效，不影响正在进行的调用'
        : '拖动箭头调整顺序、删除渠道后，点右上角「保存更改」生效';
    };

    const load = async () => {
      try {
        const d = await api('/api/channels');
        rows = d.channels || [];
        deleted = new Set();
        savedSig = sig();
        paint();
      } catch (e) { toast(e.message, 'bad'); }
    };

    const edit = (ch) => {
      const m = openModal(ch ? '编辑提供商' : '添加提供商', channelForm(ch),
        `<button class="btn" id="modalCancel">取消</button><button class="btn primary" id="modalSave">保存</button>`);
      $('#modalCancel', m.box).onclick = m.close;
      $('#modalSave', m.box).onclick = async () => {
        const p = readChannelForm();
        const err = $('#formErr', m.box);
        if (!p.model || !p.base_url || (!ch && !p.api_key)) {
          err.textContent = '模型 ID、URL、Key 都不能为空';
          return;
        }
        try {
          if (ch) await api('/api/channels/' + ch.id, { method: 'PUT', body: p });
          else await api('/api/channels', { method: 'POST', body: p });
          m.close();
          toast(ch ? '已保存' : '已添加到最低优先级', 'ok');
          await load();
        } catch (e) { err.textContent = e.message; }
      };
    };

    $('#addBtn').onclick = () => edit(null);
    $('#undoDel').onclick = () => { deleted.clear(); paint(); };
    $('#saveBtn').onclick = async () => {
      try {
        const order = rows.filter((c) => !deleted.has(c.id)).map((c) => c.id);
        await api('/api/channels/apply', { method: 'POST', body: { order, deleted: [...deleted] } });
        toast('已保存，下一次调用生效', 'ok');
        await load();
      } catch (e) { toast(e.message, 'bad'); }
    };

    $('#channelTable').addEventListener('click', async (ev) => {
      const btn = ev.target.closest('button[data-act]');
      if (!btn) return;
      const id = btn.dataset.id;
      const ch = rows.find((x) => String(x.id) === String(id));
      const act = btn.dataset.act;
      try {
        if (act === 'edit') return edit(ch);
        if (act === 'del') {
          deleted.add(ch.id);
          paint();
          toast('已标记删除，点右上角保存后生效', 'ok');
          return;
        }
        if (act === 'up' || act === 'down') {
          const vis = rows.filter((x) => !deleted.has(x.id));
          const i = vis.findIndex((x) => String(x.id) === String(id));
          const j = i + (act === 'up' ? -1 : 1);
          if (i < 0 || j < 0 || j >= vis.length) return;
          [vis[i], vis[j]] = [vis[j], vis[i]];
          rows = vis.concat(rows.filter((x) => deleted.has(x.id)));
          paint();
          return;
        }
        if (act === 'test') {
          btn.disabled = true; btn.textContent = '测试中…';
          const r = await api('/api/channels/' + id + '/test', { method: 'POST', body: {} });
          btn.disabled = false; btn.textContent = '测试';
          if (r.ok) toast('连接正常 · ' + r.latency_ms + 'ms · 消耗 ' + (r.tokens || 0) + ' tokens', 'ok');
          else toast('连接失败：' + (r.error || ('HTTP ' + r.status)), 'bad');
          return;
        }
        if (act === 'recover') {
          btn.disabled = true; btn.textContent = '恢复中…';
          await api('/api/channels/' + id + '/recover', { method: 'POST', body: {} });
          toast('已恢复，下一次调用生效', 'ok');
          await load();
          return;
        }
        if (act === 'disable') {
          btn.disabled = true; btn.textContent = '停用中…';
          await api('/api/channels/' + id + '/disable', { method: 'POST', body: {} });
          toast('已停用，点「恢复」重新启用', 'ok');
          await load();
          return;
        }
      } catch (e) { toast(e.message, 'bad'); }
    });

    window.addEventListener('beforeunload', (e) => {
      if (dirty()) { e.preventDefault(); e.returnValue = ''; }
    });
    load();
  }

  // ================= channel detail =================
  function initChannelDetail() {
    const id = document.body.dataset.channelId;
    let range = '24h';
    let current = null;
    const load = async () => {
      try {
        const d = await api('/api/channels/' + id + '?range=' + range);
        current = d.channel;
        const c = d.channel, st = d.stat || {};
        $('#topActions').innerHTML = `
          <div class="seg" id="rangeSeg">
            <button data-range="1h">1 小时</button><button data-range="6h">6 小时</button>
            <button data-range="24h" class="on">24 小时</button><button data-range="7d">7 天</button><button data-range="30d">30 天</button>
          </div>`;
        $$('#rangeSeg button').forEach((b) => b.onclick = () => {
          $$('#rangeSeg button').forEach((x) => x.classList.remove('on'));
          b.classList.add('on'); range = b.dataset.range; load();
        });

        $('#detailHead').innerHTML = `
          <div class="row" style="flex-wrap:wrap">
            <a class="btn sm ghost" href="/channels">← 返回</a>
            <h2 style="margin:0 0 0 4px;font-size:19px">${esc(c.name)}</h2>
            ${statusBadge(c)}
            <span class="pill">上游模型 ${esc(c.upstream_model || c.model)}</span>
            <span class="pill">优先级 ${c.priority}</span>
            <span class="pill">权重 ${c.weight}</span>
            <div class="grow" style="flex:1"></div>
            <div class="row">
              <button class="btn sm" id="btnTest">测试连通</button>
              ${c.status !== 'active'
                ? '<button class="btn sm primary" id="btnRecover">恢复渠道</button>'
                : '<button class="btn sm" id="btnDisable">停用</button>'}
              <button class="btn sm" id="btnEdit">编辑</button>
              <button class="btn sm danger" id="btnDelete">删除</button>
            </div>
          </div>
          ${c.last_error ? `<div class="card" style="margin-top:12px;border-color:rgba(240,85,95,.28);background:rgba(240,85,95,.06)">
            <div class="row" style="gap:8px"><span class="badge r">最近错误</span><span class="dim" style="font-size:12px">${time(c.last_error_at, true)}</span></div>
            <div class="mono" style="margin-top:8px;font-size:12.5px;color:#ffc2c6;word-break:break-all">${esc(c.last_error)}</div>
          </div>` : ''}`;

        const attempts = st.attempts || 0, successes = st.successes || 0;
        $('#cards').innerHTML = [
          card('请求数', nfmt(attempts), '<span class="dot b"></span>', `失败 ${nfmt(attempts - successes)}`),
          card('成功率', attempts ? pct(successes, attempts) : '—', `<span class="dot ${successes === attempts ? 'g' : 'a'}"></span>`, `${nfmt(successes)} 成功 / ${nfmt(attempts)} 次`),
          card('Token 总量', compact(st.total_tokens), '<span class="dot b"></span>', '统计区间内'),
          card('平均延迟', attempts ? dur(st.avg_latency_ms) : '—', '<span class="dot b"></span>', `连续失败 ${c.consecutive_fails || 0} 次`),
        ].join('');

        drawChart($('#chart'), d.series);
        $('#chartHint').textContent = '请求数 · 成功数（虚线）';

        const rows = (d.logs || []).map((l) => `<tr>
          <td class="mono dim nowrap">${time(l.ts)}</td>
          <td class="mono">${esc(l.channel_model || l.req_model)}</td>
          <td class="num">${nfmt(l.prompt_tokens)}</td>
          <td class="num">${nfmt(l.completion_tokens)}</td>
          <td class="num">${dur(l.latency_ms)}</td>
          <td>${resultBadge(l.ok, l.status_code)}${l.final ? '' : '<span class="badge n" style="margin-left:4px">重试中</span>'}</td>
          <td class="err-cell" title="${esc(l.err)}">${esc(l.err || '—')}</td>
        </tr>`);
        $('#recentTable').innerHTML = tableHTML([
          { label: '时间' }, { label: '模型' }, { label: '入', cls: 'num' }, { label: '出', cls: 'num' },
          { label: '耗时', cls: 'num' }, { label: '结果' }, { label: '错误' }
        ], rows, '该渠道还没有调用记录');

        $('#configBox').innerHTML = `<div class="kv">
          <div class="k">Base URL</div><div class="v">${esc(c.base_url)}</div>
          <div class="k">API Key</div><div class="v"><span id="keyMask">••••••••••••</span>
            <button class="btn sm ghost" id="btnKey" style="margin-left:6px;height:22px">显示</button></div>
          <div class="k">上游模型 ID</div><div class="v">${esc(c.upstream_model || c.model)}</div>
          <div class="k">优先级 / 权重</div><div class="v">${c.priority} / ${c.weight}</div>
          <div class="k">备注</div><div class="v" style="font-family:inherit">${esc(c.note || '—')}</div>
          <div class="k">创建时间</div><div class="v">${time(c.created_at, true)}</div>
          <div class="k">状态</div><div class="v" style="font-family:inherit">${statusBadge(c)}</div>
        </div>`;
        $('#btnKey').onclick = () => {
          const el = $('#keyMask');
          if (el.dataset.shown) { el.textContent = '••••••••••••'; el.dataset.shown = ''; $('#btnKey').textContent = '显示'; }
          else { el.textContent = c.api_key; el.dataset.shown = '1'; $('#btnKey').textContent = '隐藏'; }
        };

        $('#btnTest').onclick = async (ev) => {
          const b = ev.target; b.disabled = true; b.textContent = '测试中…';
          const r = await api('/api/channels/' + id + '/test', { method: 'POST', body: {} });
          b.disabled = false; b.textContent = '测试连通';
          r.ok ? toast('连通正常 · ' + r.latency_ms + 'ms · 消耗 ' + (r.tokens || 0) + ' tokens', 'ok') : toast('连接失败：' + (r.error || ('HTTP ' + r.status)), 'bad');
        };
        const rec = $('#btnRecover'), dis = $('#btnDisable');
        if (rec) rec.onclick = async () => {
          await api('/api/channels/' + id + '/recover', { method: 'POST', body: {} });
          toast('渠道已恢复', 'ok'); load();
        };
        if (dis) dis.onclick = async () => {
          await api('/api/channels/' + id + '/disable', { method: 'POST', body: {} });
          toast('渠道已停用', 'ok'); load();
        };
        $('#btnEdit').onclick = () => {
          const m = openModal('编辑渠道', channelForm(c),
            `<button class="btn" id="modalCancel">取消</button><button class="btn primary" id="modalSave">保存</button>`);
          $('#modalSave', m.box).onclick = async () => {
            const p = readChannelForm();
            try { await api('/api/channels/' + id, { method: 'PUT', body: p }); m.close(); toast('已保存', 'ok'); load(); }
            catch (e) { $('#formErr', m.box).textContent = e.message; }
          };
        };
        $('#btnDelete').onclick = () => confirmModal('删除渠道', '删除后该渠道的配置将不可恢复（历史日志保留）。确定删除「' + c.name + '」？', '删除', async () => {
          await api('/api/channels/' + id, { method: 'DELETE' });
          location.href = '/channels';
        }, true);
      } catch (e) { toast(e.message, 'bad'); }
    };
    load();
  }

  // ================= logs =================
  function initLogs() {
    let pageNo = 1, pageSize = 50, total = 0;

    const fillMeta = async () => {
      try {
        const m = await api('/api/meta');
        const ch = $('#fChannel'), md = $('#fModel'), kf = $('#fKey');
        (m.channels || []).forEach((c) => ch.insertAdjacentHTML('beforeend', `<option value="${c.id}">${esc(c.name)}</option>`));
        (m.models || []).forEach((x) => md.insertAdjacentHTML('beforeend', `<option value="${esc(x)}">${esc(x)}</option>`));
        (m.keys || []).forEach((x) => kf.insertAdjacentHTML('beforeend', `<option value="${esc(x)}">${esc(x)}</option>`));
      } catch (e) { /* ignore */ }
    };

    const params = () => {
      const p = new URLSearchParams();
      if ($('#fChannel').value) p.set('channel_id', $('#fChannel').value);
      if ($('#fModel').value) p.set('model', $('#fModel').value);
      if ($('#fStatus').value) p.set('status', $('#fStatus').value);
      if ($('#fKey').value) p.set('key', $('#fKey').value);
      if ($('#fReqId').value.trim()) p.set('request_id', $('#fReqId').value.trim());
      if ($('#fFinal').checked) p.set('final', '1');
      const range = $('#fRange').value;
      if (range === 'custom') {
        const f = $('#fFrom').value, t = $('#fTo').value;
        if (f) p.set('from', Math.floor(new Date(f).getTime() / 1000));
        if (t) p.set('to', Math.floor(new Date(t).getTime() / 1000));
      } else if (range !== 'all') {
        p.set('range', range);
      }
      p.set('page', pageNo);
      p.set('page_size', pageSize);
      return p;
    };

    const load = async () => {
      try {
        const d = await api('/api/logs?' + params().toString());
        total = d.total || 0;
        const rows = (d.logs || []).map((l) => `<tr>
          <td class="mono dim nowrap">${time(l.ts, true)}</td>
          <td><a class="link" href="/channels/${l.channel_id}">${esc(l.channel_name || '—')}</a></td>
          <td class="mono dim nowrap">${esc(l.api_key_name || '—')}</td>
          <td class="mono" title="${esc(l.req_model)}">${esc(l.channel_model || l.req_model)}</td>
          <td class="mono dim">${esc(l.path.replace('/v1/', ''))}</td>
          <td class="num">${nfmt(l.prompt_tokens)}</td>
          <td class="num">${nfmt(l.completion_tokens)}</td>
          <td class="num">${dur(l.latency_ms)}${l.first_byte_ms ? `<span class="dim"> / ${l.first_byte_ms}ms</span>` : ''}</td>
          <td>${resultBadge(l.ok, l.status_code)}${l.final ? '' : '<span class="badge n" style="margin-left:4px">重试中</span>'}</td>
          <td class="mono dim nowrap">${esc(l.request_id)}</td>
          <td class="err-cell" title="${esc(l.err)}">${esc(l.err || '—')}</td>
        </tr>`);
        $('#logsTable').innerHTML = tableHTML([
          { label: '时间' }, { label: '渠道' }, { label: '密钥' }, { label: '模型' },
          { label: '接口', cls: 'opt' }, { label: '输入', cls: 'num' }, { label: '输出', cls: 'num' },
          { label: '耗时', cls: 'num' }, { label: '结果' }, { label: '请求 ID', cls: 'opt' }, { label: '错误' }
        ], rows, '调整筛选条件试试');

        const pages = Math.max(1, Math.ceil(total / pageSize));
        $('#pager').innerHTML = `<div>共 ${nfmt(total)} 条 · 第 ${pageNo} / ${pages} 页</div>
          <div class="pages">
            <button class="btn sm" id="prevPage" ${pageNo <= 1 ? 'disabled' : ''}>上一页</button>
            <button class="btn sm" id="nextPage" ${pageNo >= pages ? 'disabled' : ''}>下一页</button>
          </div>`;
        $('#prevPage').onclick = () => { if (pageNo > 1) { pageNo--; load(); } };
        $('#nextPage').onclick = () => { if (pageNo < pages) { pageNo++; load(); } };
      } catch (e) { toast(e.message, 'bad'); }
    };

    $('#fRange').onchange = () => {
      const custom = $('#fRange').value === 'custom';
      $('#customFromWrap').style.display = custom ? '' : 'none';
      $('#customToWrap').style.display = custom ? '' : 'none';
    };
    $('#applyBtn').onclick = () => { pageNo = 1; load(); };
    $('#fReqId').addEventListener('keydown', (e) => { if (e.key === 'Enter') { pageNo = 1; load(); } });
    $('#exportBtn').onclick = () => {
      const p = params(); p.delete('page'); p.delete('page_size');
      location.href = '/api/logs.csv?' + p.toString();
    };
    fillMeta().then(load);
  }

  // ================= keys =================
  function initKeys() {
    let rows = [];
    const maskOf = (k) => k.slice(0, 10) + '••••••' + k.slice(-4);
    const paint = () => {
      const trs = rows.map((k) => `<tr>
        <td>${esc(k.name)}</td>
        <td class="mono nowrap"><span data-kdisp="${k.id}">${esc(maskOf(k.key))}</span></td>
        <td>${k.enabled ? '<span class="badge g">启用</span>' : '<span class="badge n">停用</span>'}</td>
        <td class="dim nowrap">${time(k.created_at, true)}</td>
        <td class="dim nowrap">${k.last_used_at ? ago(k.last_used_at) : '从未'}</td>
        <td class="actions">
          <button class="btn sm ghost" data-kact="show" data-id="${k.id}">显示</button>
          <button class="btn sm" data-kact="copy" data-id="${k.id}">复制</button>
          <button class="btn sm ghost" data-kact="toggle" data-id="${k.id}">${k.enabled ? '停用' : '启用'}</button>
          <button class="btn sm danger" data-kact="del" data-id="${k.id}">删除</button>
        </td></tr>`);
      $('#keysBox').innerHTML = tableHTML([
        { label: '名称' }, { label: '密钥' }, { label: '状态' }, { label: '创建时间' },
        { label: '最近使用' }, { label: '操作', cls: 'num' }
      ], trs, '还没有密钥，点右上角「添加密钥」');
      const on = rows.filter((k) => k.enabled).length;
      $('#keyHint').textContent = rows.length
        ? `共 ${rows.length} 枚密钥，${on} 枚启用` : '密钥用于调用 /v1 接口，可添加多枚';
    };
    const load = async () => {
      const d = await api('/api/keys');
      rows = d.keys || [];
      paint();
    };
    const reveal = (k) => {
      const m = openModal('密钥已生成',
        `<p style="margin:0 0 10px;color:var(--muted);font-size:13px">完整密钥只显示这一次，请复制保存：</p><div class="keybox">${esc(k.key)}</div>`,
        `<button class="btn" id="copyNew">复制</button><button class="btn primary" id="okNew">我已保存</button>`);
      $('#copyNew', m.box).onclick = async () => {
        const ok = await copyText(k.key);
        toast(ok ? '已复制' : '复制失败，请手动选择', ok ? 'ok' : 'bad');
      };
      $('#okNew', m.box).onclick = m.close;
    };
    $('#addKeyBtn').onclick = () => {
      const m = openModal('添加密钥',
        `<div class="form-grid"><label class="field full">名称 / 备注
          <input type="text" id="newKeyName" placeholder="例如 客户端 A" autocomplete="off">
          <span class="form-help">只用于识别，可留空自动命名。</span>
        </label></div>`,
        `<button class="btn" id="modalCancel">取消</button><button class="btn primary" id="modalSave">生成</button>`);
      $('#modalSave', m.box).onclick = async () => {
        try {
          const d = await api('/api/keys', { method: 'POST', body: { name: $('#newKeyName', m.box).value.trim() } });
          m.close();
          await load();
          reveal(d.key);
        } catch (e) { toast(e.message, 'bad'); }
      };
    };
    $('#keysBox').addEventListener('click', async (ev) => {
      const b = ev.target.closest('button[data-kact]');
      if (!b) return;
      const k = rows.find((x) => String(x.id) === b.dataset.id);
      if (!k) return;
      try {
        if (b.dataset.kact === 'show') {
          const sp = $(`[data-kdisp="${k.id}"]`);
          const on = !b.dataset.on;
          sp.textContent = on ? k.key : maskOf(k.key);
          b.dataset.on = on ? '1' : '';
          b.textContent = on ? '隐藏' : '显示';
        } else if (b.dataset.kact === 'copy') {
          const ok = await copyText(k.key);
          toast(ok ? '已复制' : '复制失败，请手动选择', ok ? 'ok' : 'bad');
        } else if (b.dataset.kact === 'toggle') {
          await api('/api/keys/' + k.id + '/toggle', { method: 'POST', body: { enabled: !k.enabled } });
          await load();
        } else if (b.dataset.kact === 'del') {
          confirmModal('删除密钥', '删除后使用该密钥的客户端将无法调用。确定删除「' + k.name + '」？', '删除', async () => {
            await api('/api/keys/' + k.id, { method: 'DELETE' });
            await load();
          }, true);
        }
      } catch (e) { toast(e.message, 'bad'); }
    });
    const base = location.origin;
    $('#baseUrl').textContent = base + '/v1';
    $('#example').textContent = `curl ${base}/v1/chat/completions -H "Authorization: Bearer ***" -H "Content-Type: application/json" -d '{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}'`;
    load().catch((e) => toast(e.message, 'bad'));
  }

  // ================= settings =================
  function initSettings() {
    const loadSettings = async () => {
      const s = await api('/api/settings');
      $('#siteName').value = s.site_name || '';
      $('#publicModel').value = s.public_model || '';
      $('#failThreshold').value = s.fail_threshold;
      $('#recoverIdle').value = Math.max(1, Math.round((s.recover_idle_seconds || 900) / 60));
      $('#maxAttempts').value = s.max_attempts;
      $('#retention').value = s.log_retention_days;
      $('#reqTimeout').value = s.request_timeout_seconds;
      $('#streamTimeout').value = s.stream_timeout_seconds;
      $('#smtpHost').value = s.smtp_host || '';
      $('#smtpPort').value = s.smtp_port || 587;
      $('#smtpUser').value = s.smtp_username || '';
      $('#smtpFrom').value = s.smtp_from || '';
      $('#smtpTo').value = s.smtp_to || '';
      $('#smtpTls').value = s.smtp_tls ? '1' : '0';
      $('#alertEnabled').value = s.alert_enabled ? '1' : '0';
      $('#smtpPass').value = '';
      $('#smtpPass').placeholder = s.smtp_password_set ? '已设置，留空不修改' : '未设置';
    };

    const loadBase = () => {
      const base = location.origin;
      $('#baseUrl').textContent = base + '/v1';
      $('#example').textContent = `curl ${base}/v1/chat/completions -H "Authorization: Bearer ***" -H "Content-Type: application/json" -d '{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}'`;
    };

    const collectSettings = () => ({
      site_name: $('#siteName').value,
      public_model: $('#publicModel').value.trim(),
      fail_threshold: +$('#failThreshold').value,
      recover_idle_seconds: Math.round((+$('#recoverIdle').value || 15) * 60),
      max_attempts: +$('#maxAttempts').value,
      log_retention_days: +$('#retention').value,
      request_timeout_seconds: +$('#reqTimeout').value,
      stream_timeout_seconds: +$('#streamTimeout').value,
      smtp_host: $('#smtpHost').value.trim(),
      smtp_port: +$('#smtpPort').value,
      smtp_username: $('#smtpUser').value.trim(),
      smtp_password: $('#smtpPass').value,
      smtp_from: $('#smtpFrom').value.trim(),
      smtp_to: $('#smtpTo').value.trim(),
      smtp_tls: $('#smtpTls').value === '1',
      alert_enabled: $('#alertEnabled').value === '1'
    });

    const saveAll = async () => {
      await api('/api/settings', { method: 'PUT', body: collectSettings() });
      toast('已保存', 'ok');
    };

    $('#saveSite').onclick = () => { saveAll().catch((e) => toast(e.message, 'bad')); };
    $('#saveFailover').onclick = $('#saveSite').onclick;
    $('#saveMail').onclick = $('#saveSite').onclick;

    $('#testMail').onclick = async () => {
      const btn = $('#testMail');
      btn.disabled = true;
      try {
        await api('/api/settings', { method: 'PUT', body: collectSettings() });
        const r = await api('/api/settings/test-mail', { method: 'POST', body: {} });
        toast(r.ok ? '测试邮件已发送，请查收' : ('发送失败：' + (r.error || '未知错误')), r.ok ? 'ok' : 'bad');
      } catch (e) {
        toast(e.message, 'bad');
      } finally {
        btn.disabled = false;
      }
    };

    $('#savePwd').onclick = async () => {
      try {
        await api('/api/password', { method: 'PUT', body: { old_password: $('#oldPwd').value, new_password: $('#newPwd').value } });
        toast('密码已修改', 'ok');
        $('#oldPwd').value = ''; $('#newPwd').value = '';
      } catch (e) { toast(e.message, 'bad'); }
    };

    initAdminTokens();

    loadSettings().catch((e) => toast(e.message, 'bad'));
    loadBase();
  }

  function initAdminTokens() {
    let rows = [];
    const maskTok = (t) => t.slice(0, 12) + '••••••' + t.slice(-4);
    const paint = () => {
      const trs = rows.map((t) => `<tr>
        <td>${esc(t.name)}</td>
        <td class="mono nowrap"><span data-adisp="${t.id}">${esc(maskTok(t.token))}</span></td>
        <td>${t.enabled ? '<span class="badge g">启用</span>' : '<span class="badge n">停用</span>'}</td>
        <td class="dim nowrap">${time(t.created_at, true)}</td>
        <td class="dim nowrap">${t.last_used_at ? ago(t.last_used_at) : '从未'}</td>
        <td class="actions">
          <button class="btn sm ghost" data-aact="show" data-id="${t.id}">显示</button>
          <button class="btn sm" data-aact="copy" data-id="${t.id}">复制</button>
          <button class="btn sm ghost" data-aact="toggle" data-id="${t.id}">${t.enabled ? '停用' : '启用'}</button>
          <button class="btn sm danger" data-aact="del" data-id="${t.id}">删除</button>
        </td></tr>`);
      $('#adminTokensBox').innerHTML = tableHTML([
        { label: '名称' }, { label: 'Token' }, { label: '状态' }, { label: '创建时间' },
        { label: '最近使用' }, { label: '操作', cls: 'num' }
      ], trs, '还没有管理 Token，点右下角「生成管理 Token」用于接口自动化');
      const on = rows.filter((t) => t.enabled).length;
      $('#adminTokenHint').textContent = rows.length
        ? `共 ${rows.length} 个 Token，${on} 个启用` : '用于脚本 / 自动化调用控制台接口';
    };
    const load = async () => {
      const d = await api('/api/admin-tokens');
      rows = d.tokens || [];
      paint();
    };
    const reveal = (t) => {
      const m = openModal('管理 Token 已生成',
        `<p style="margin:0 0 10px;color:var(--muted);font-size:13px">完整 Token 只显示这一次，请复制保存。它可修改所有配置：</p><div class="keybox">${esc(t.token)}</div>`,
        `<button class="btn" id="copyNew">复制</button><button class="btn primary" id="okNew">我已保存</button>`);
      $('#copyNew', m.box).onclick = async () => {
        const ok = await copyText(t.token);
        toast(ok ? '已复制' : '复制失败，请手动选择', ok ? 'ok' : 'bad');
      };
      $('#okNew', m.box).onclick = m.close;
    };
    $('#addAdminTokenBtn').onclick = () => {
      const m = openModal('生成管理 Token',
        `<div class="form-grid"><label class="field full">名称 / 备注
          <input type="text" id="newTokenName" placeholder="例如 运维脚本" autocomplete="off">
          <span class="form-help">只用于识别，可留空自动命名。</span>
        </label></div>`,
        `<button class="btn" id="modalCancel">取消</button><button class="btn primary" id="modalSave">生成</button>`);
      $('#modalSave', m.box).onclick = async () => {
        try {
          const d = await api('/api/admin-tokens', { method: 'POST', body: { name: $('#newTokenName', m.box).value.trim() } });
          m.close();
          await load();
          reveal(d.token);
        } catch (e) { toast(e.message, 'bad'); }
      };
    };
    $('#adminTokensBox').addEventListener('click', async (ev) => {
      const b = ev.target.closest('button[data-aact]');
      if (!b) return;
      const t = rows.find((x) => String(x.id) === b.dataset.id);
      if (!t) return;
      try {
        if (b.dataset.aact === 'show') {
          const sp = $(`[data-adisp="${t.id}"]`);
          const on = !b.dataset.on;
          sp.textContent = on ? t.token : maskTok(t.token);
          b.dataset.on = on ? '1' : '';
          b.textContent = on ? '隐藏' : '显示';
        } else if (b.dataset.aact === 'copy') {
          const ok = await copyText(t.token);
          toast(ok ? '已复制' : '复制失败，请手动选择', ok ? 'ok' : 'bad');
        } else if (b.dataset.aact === 'toggle') {
          await api('/api/admin-tokens/' + t.id + '/toggle', { method: 'POST', body: { enabled: !t.enabled } });
          await load();
        } else if (b.dataset.aact === 'del') {
          confirmModal('删除管理 Token', '删除后使用该 Token 的脚本将无法调用控制台接口。确定删除「' + t.name + '」？', '删除', async () => {
            await api('/api/admin-tokens/' + t.id, { method: 'DELETE' });
            await load();
          }, true);
        }
      } catch (e) { toast(e.message, 'bad'); }
    });
    load().catch((e) => toast(e.message, 'bad'));
  }

  // ---------- boot ----------
  if (page === 'dashboard') initDashboard();
  else if (page === 'channels') initChannels();
  else if (page === 'keys') initKeys();
  else if (page === 'channel') initChannelDetail();
  else if (page === 'logs') initLogs();
  else if (page === 'settings') initSettings();
})();
