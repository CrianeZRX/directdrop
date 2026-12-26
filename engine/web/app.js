'use strict';
(function () {
  const bridge = window.webkit && window.webkit.messageHandlers && window.webkit.messageHandlers.dd;
  const native = !!bridge;
  const tell = (m) => bridge.postMessage(JSON.stringify(m));
  document.documentElement.classList.toggle('web', !native);

  const $ = (id) => document.getElementById(id);
  const svg = (d) => `<svg viewBox="0 0 24 24" aria-hidden="true">${d}</svg>`;
  const ICON = {
    laptop: svg('<rect x="4.5" y="5.5" width="15" height="10" rx="1.4"/><path d="M2.5 18.5h19"/>'),
    desktop: svg('<rect x="3.5" y="4.5" width="17" height="11.5" rx="1.4"/><path d="M9 20h6M12 16v4"/>'),
    up: svg('<path d="M12 19V5M6.5 10.5 12 5l5.5 5.5"/>'),
    down: svg('<path d="M12 5v14M6.5 13.5 12 19l5.5-5.5"/>'),
    check: svg('<path d="m5 12.5 4.5 4.5L19 7.5"/>'),
    alert: svg('<path d="M12 7v6M12 16.6v.1"/>'),
    cloud: svg('<path d="M7 18.5a4.2 4.2 0 0 1-.5-8.4 5.6 5.6 0 0 1 10.8 1.2 3.7 3.7 0 0 1-.4 7.2z"/>'),
    x: svg('<path d="M7 7l10 10M17 7 7 17"/>'),
    dots: svg('<path d="M6 12h.1M12 12h.1M18 12h.1"/>'),
  };

  const events = new EventSource('/api/events');
  let state = null;
  let held = null; // 有多台设备时，等用户决定发给谁的文件
  let readySent = false;
  let skipped = ''; // 用户点了“以后再说”的版本，下次打开应用再提示

  // ---- 小工具 ----
  function h(tag, props, ...kids) {
    const e = document.createElement(tag);
    for (const k in props || {}) {
      const v = props[k];
      if (k === 'class') e.className = v;
      else if (k === 'html') e.innerHTML = v; // 只用于上面的图标常量
      else if (k.slice(0, 2) === 'on') e.addEventListener(k.slice(2), v);
      else if (v !== false && v != null) e.setAttribute(k, v === true ? '' : v);
    }
    for (const kid of kids.flat()) if (kid != null && kid !== false) e.append(kid);
    return e;
  }
  function text(el, s) { if (el.textContent !== s) el.textContent = s; }
  function sync(parent, items, create, update) {
    const old = new Map();
    for (const c of Array.from(parent.children)) old.set(c.dataset.key, c);
    let prev = null;
    for (const it of items) {
      let node = old.get(it.id);
      if (node) old.delete(it.id);
      else { node = create(it); node.dataset.key = it.id; }
      update(node, it);
      const want = prev ? prev.nextSibling : parent.firstChild;
      if (node !== want) parent.insertBefore(node, want);
      prev = node;
    }
    for (const n of old.values()) n.remove();
  }

  function bytes(n) {
    const units = ['B', 'KB', 'MB', 'GB', 'TB'];
    let i = 0;
    while (n >= 1000 && i < 4) { n /= 1000; i++; }
    return (i < 2 || n >= 100 ? Math.round(n) : n.toFixed(1)) + ' ' + units[i];
  }
  function eta(sec) {
    if (!isFinite(sec) || sec <= 0) return '';
    if (sec < 50) return '不到 1 分钟';
    if (sec < 3570) return `约 ${Math.round(sec / 60)} 分钟`;
    const hr = Math.floor(sec / 3600), min = Math.round((sec % 3600) / 60);
    return `约 ${hr} 小时${min ? ` ${min} 分钟` : ''}`;
  }
  function when(ms) {
    const d = new Date(ms), now = new Date();
    const hm = `${d.getHours()}:${String(d.getMinutes()).padStart(2, '0')}`;
    const day = (x) => new Date(x.getFullYear(), x.getMonth(), x.getDate()).getTime();
    const ago = Math.round((day(now) - day(d)) / 864e5);
    if (ago === 0) return `今天 ${hm}`;
    if (ago === 1) return `昨天 ${hm}`;
    return `${d.getMonth() + 1}月${d.getDate()}日 ${hm}`;
  }
  function took(ms) {
    const s = Math.max(1, Math.round(ms / 1000));
    if (s < 60) return `${s} 秒`;
    if (s < 3600) return `${Math.floor(s / 60)} 分 ${s % 60} 秒`;
    return `${Math.floor(s / 3600)} 小时 ${Math.floor((s % 3600) / 60)} 分`;
  }

  let toastTimer;
  function toast(msg) {
    const t = $('toast');
    t.textContent = msg;
    t.hidden = false;
    clearTimeout(toastTimer);
    toastTimer = setTimeout(() => { t.hidden = true; }, 6000);
  }
  async function api(action, body) {
    let r, j = {};
    try {
      r = await fetch('/api/' + action, {
        method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body || {}),
      });
      j = await r.json().catch(() => ({}));
    } catch (e) {
      toast('DirectDrop 正在重新启动，请稍等几秒再试');
      return null;
    }
    if (!r.ok) { toast(j.error || '没有成功，请再试一次'); return null; }
    return j;
  }

  // ---- 发送 ----
  function send(peer, paths) {
    if (paths && paths.length) api('send', { peer, paths });
  }
  function pick(peer) {
    if (native) tell({ do: 'pick', peer });
    else api('pick', { peer });
  }
  function choose(paths) {
    held = paths;
    text($('choose-text'), `把这 ${paths.length} 项发给`);
    const list = $('choose-list');
    list.textContent = '';
    for (const p of state.peers) {
      list.append(h('button', { type: 'button', class: 'btn', onclick: () => { send(p.id, held); closeChoose(); } }, p.name));
    }
    $('choose').hidden = false;
    list.firstChild.focus();
  }
  function closeChoose() { held = null; $('choose').hidden = true; }
  $('choose-cancel').addEventListener('click', closeChoose);

  // 原生窗口把拖放事件转进来。坐标是 AppKit 的，原点在左下角。
  function peerAt(x, y) {
    if (x < 0) return null;
    const el = document.elementFromPoint(x, window.innerHeight - y);
    const node = el && el.closest('.peer');
    return node ? node.dataset.key : null;
  }
  let targeted = null;
  function target(id) {
    if (id === targeted) return;
    targeted = id;
    for (const n of document.querySelectorAll('.peer')) n.classList.toggle('target', n.dataset.key === id);
    if (state) render(state); // 提示文字跟着变
  }
  window.dd = {
    dragOver(x, y) {
      const peers = state ? state.peers : [];
      target(peers.length === 1 ? peers[0].id : peerAt(x, y));
    },
    dragEnd() { target(null); },
    drop(paths, x, y) {
      target(null);
      if (!paths || !paths.length) return;
      const peers = state ? state.peers : [];
      if (!peers.length) { toast('另一台 Mac 还没有出现。先在那台 Mac 上打开 DirectDrop。'); return; }
      const id = peers.length === 1 ? peers[0].id : peerAt(x, y);
      if (id) send(id, paths); else choose(paths);
    },
    send,
    setDest(path) { api('set-dest', { path }); },
    checkUpdate, // 菜单里的“检查更新…”
    openLink, // 菜单里的“用连接码连接…”
  };

  // ---- 另一台 Mac ----
  // 自己的名片同步到哪一步了，用一句话说明。
  function cloudText(me) {
    const c = me.cloud, waited = c.since ? Math.floor((Date.now() - c.since) / 60e3) : 0;
    if (c.state === 'uploaded') return '已经上传到你的 iCloud。';
    if (c.state === 'error') return `没能上传到 iCloud：${c.error}`;
    if (c.state === 'uploading') {
      return waited < 1 ? '正在上传到你的 iCloud…' : `还在等 iCloud 上传，已经 ${waited} 分钟了。iCloud 正在传其他文件时会排队。`;
    }
    return '已经放进 iCloud 云盘，由系统负责同步。';
  }
  const optionalTail = '也可以在两台 Mac 的“连接诊断”里允许使用 Tailscale。';
  const tailUnavailable = '暂未检测到 Tailscale。请单独打开 Tailscale 并连接，DirectDrop 仍会尝试直连。';
  function tailscaleHint(p) {
    const me = state.me;
    if (!me.allowTailscale) return '';
    if (!me.tailscale) return tailUnavailable;
    if (!p.tailscale) return '请在对方的“连接诊断”里也允许使用 Tailscale，并加入同一个 Tailscale 网络。仍未连上时，互换一次新连接码。';
    return '请确认两台 Mac 都在线，已加入同一个 Tailscale 网络，并打开了 DirectDrop。';
  }
  function describe(p) {
    if (p.online) {
      return {
        tone: 'on', status: `已连接 · ${p.path}`,
        title: `把文件或文件夹拖到这里`, body: `会直接出现在“${p.name}”的接收文件夹里`,
      };
    }
    const seen = p.lastSeen ? `上次连上是${when(p.lastSeen)}。` : '';
    const queue = '现在发送的文件会排队，连上后自动传过去。';
    if (p.hint === 'connecting') {
      return { tone: 'wait', status: '正在连接…', title: '正在连接这台 Mac', body: queue };
    }
    const hint = tailscaleHint(p);
    const stale = p.codeOnly && p.cardUpdated && Date.now() - p.cardUpdated > 15 * 60e3;
    const card = stale ? `上次更新地址是${when(p.cardUpdated)}。` : '';
    if (hint) {
      return {
        tone: 'off', status: '未连接', title: '正在重试跨网连接',
        body: (p.hint === 'silent' ? '请确认两边都粘贴了对方的连接码。' : card) + hint +
          (stale && p.tailscale ? '仍未连上时，互换一次新连接码。' : ''),
      };
    }
    if (stale) {
      return {
        tone: 'off', status: '未连接', title: '还在使用上次收到的地址',
        body: card + '如果换过网络，请在两台 Mac 上互换新连接码。' + optionalTail,
      };
    }
    switch (p.hint) {
      case 'silent':
        return {
          tone: 'bad', status: '还没收到那台 Mac 的回应',
          title: '还没连上，会一直自动重试',
          body: '那台 Mac 也要粘贴这台的连接码。两边都粘贴了还是这样，就是两个网络之间暂时打不通：等几分钟，或者关掉 VPN / 代理软件的“增强模式”再看。',
        };
      case 'nonet':
        return {
          tone: 'bad', status: '这台 Mac 探测不到公网地址',
          title: '这台 Mac 的网络挡住了直连',
          body: '请检查联网状态和 UDP 是否可用。恢复后如果仍未连上，请互换新连接码。' + optionalTail,
        };
      case 'peernonet':
        return {
          tone: 'bad', status: '那台 Mac 探测不到公网地址',
          title: '那台 Mac 的网络挡住了直连',
          body: `“${p.name}”给出的地址里没有公网地址，这台找不到它。请在那台 Mac 上看看是否联网、是否开着 VPN / 代理软件；用的是连接码的话，之后在那台上重新拷贝一次发过来。`,
        };
      case 'blocked':
        return {
          tone: 'bad', status: '两边的网络都不允许直连',
          title: '这两个网络之间无法直连',
          body: '可以让其中一台换个网络。' + optionalTail,
        };
      case 'unreachable':
        return {
          tone: 'bad', status: '对方在线，但还没连上',
          title: '还没连上，会一直自动重试',
          body: '常见原因：VPN 或代理软件开着“增强模式 / TUN 模式”，或者网络禁止了 UDP。暂时关掉它们试试。' + queue,
        };
      default:
        return { tone: 'off', status: '未连接', title: '请确认另一台 Mac 已唤醒并打开了 DirectDrop', body: seen + queue };
    }
  }

  function createPeer(p) {
    const menu = h('div', { class: 'menu', hidden: true },
      h('button', { type: 'button', class: 'btn', onclick: openLink }, '用连接码连接…'),
      h('button', { type: 'button', class: 'btn danger', onclick: () => api('remove-peer', { id: p.id }) }, '移除这台 Mac'));
    const more = h('div', { class: 'more', hidden: true },
      h('button', {
        type: 'button', class: 'btn quiet icon', html: ICON.dots, 'aria-label': '更多',
        onclick: (e) => { e.stopPropagation(); menu.hidden = !menu.hidden; },
      }), menu);
    return h('article', { class: 'peer' },
      h('div', { class: 'link-row' },
        h('span', { class: 'glyph me', 'data-part': 'my-glyph' }),
        h('div', { class: 'wire' }, h('span', { class: 'wire-label', 'data-part': 'wire' })),
        h('span', { class: 'glyph them', 'data-part': 'glyph' }),
        h('div', { class: 'who me' }, h('b', null, '这台 Mac'), h('span', { class: 'sub', 'data-part': 'my-name' })),
        h('div', { class: 'who them' },
          h('b', { 'data-part': 'name' }),
          h('span', { class: 'sub status' }, h('i', { class: 'dot' }), h('span', { 'data-part': 'status' })))),
      h('div', { class: 'well' },
        h('p', null, h('b', { 'data-part': 'title' }), h('span', { 'data-part': 'body' })),
        more,
        h('button', { type: 'button', class: 'btn primary', onclick: () => pick(p.id) }, '选择文件…')));
  }

  // ---- 连接码 ----
  const sheet = $('link');
  let linkTimer, linkPeer = null, linkError = '';
  async function refreshCode() {
    const r = await api('link-code');
    if (r) $('link-code').value = r.code;
    $('link-copy').disabled = !$('link-code').value;
  }
  function openLink() {
    if (sheet.open) return;
    linkPeer = null; linkError = '';
    $('link-paste').value = '';
    $('link-out').classList.remove('done');
    $('link-out').querySelector('.mark').textContent = '1';
    $('link-copy').classList.add('primary');
    text($('link-copy'), '拷贝连接码');
    renderLink();
    sheet.showModal();
    refreshCode();
    clearInterval(linkTimer);
    linkTimer = setInterval(refreshCode, 15e3); // 网络地址可能会变
  }
  function copied() {
    $('link-out').classList.add('done');
    $('link-out').querySelector('.mark').innerHTML = ICON.check;
    $('link-copy').classList.remove('primary');
  }
  function renderLink() {
    const p = linkPeer && state && state.peers.find((x) => x.id === linkPeer);
    const me = state && state.me;
    const local = me && !me.tailscale && me.public === false;
    const hint = p && tailscaleHint(p);
    $('link-out').classList.toggle('bad', local);
    text($('link-hint'), me && me.allowTailscale
      ? me.tailscale ? '已检测到 Tailscale。请在对方的“连接诊断”里也允许使用，并加入同一个 Tailscale 网络。' : tailUnavailable
      : local ? '暂时探测不到公网地址。可以在局域网连接。' + optionalTail
      : '可以直接粘贴到另一台 Mac，也可以通过“信息”或微信发过去。');
    const li = $('link-in');
    li.className = linkError ? 'bad' : !p ? '' : p.online ? 'done' : 'busy';
    const mark = li.querySelector('.mark');
    if (p && p.online) { mark.innerHTML = ICON.check; copied(); } else mark.textContent = '2';
    text($('link-state'), linkError || (!p ? '粘贴后会自动开始连接。'
      : p.online ? `已经连上“${p.name}” · ${p.path}`
      : hint ? `认出了“${p.name}”。${p.hint === 'silent' ? '另一台 Mac 也要粘贴这台的连接码。' : ''}${hint}`
      : p.hint === 'blocked' ? `认出了“${p.name}”，但两边的网络限制了直连。可以换个网络。${optionalTail}`
      : p.hint === 'nonet' ? `认出了“${p.name}”，但这台 Mac 探测不到公网地址，对方找不到它。先看看是否联网、是否开着 VPN / 代理软件。`
      : p.hint === 'peernonet' ? `认出了“${p.name}”，但这个连接码里没有公网地址。请在那台 Mac 上检查网络，然后重新拷贝一次。`
      : p.hint === 'unreachable' ? `认出了“${p.name}”，还没连上，正在继续尝试。`
      : p.hint === 'silent' ? `认出了“${p.name}”，还没收到它的回应。它也要粘贴这台 Mac 的连接码；两边都粘贴后最多等两三分钟。`
      : `认出了“${p.name}”，正在连接…`));
    $('link-paste').hidden = !!p;
    text($('link-close'), p && p.online ? '完成' : '关闭');
  }
  $('link-copy').addEventListener('click', () => {
    const t = $('link-code');
    t.select();
    document.execCommand('copy');
    window.getSelection().removeAllRanges();
    copied();
    text($('link-copy'), '已拷贝，再拷贝一次');
    if (!$('link-paste').hidden) $('link-paste').focus();
  });
  $('link-paste').addEventListener('input', async (e) => {
    const code = e.target.value.trim();
    if (!code) { linkError = ''; renderLink(); return; }
    const r = await fetch('/api/link', {
      method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ code }),
    }).catch(() => null);
    const j = r ? await r.json().catch(() => ({})) : {};
    if (r && r.ok) { linkPeer = j.id; linkError = ''; } else linkError = j.error || '没有成功，请再粘贴一次';
    renderLink();
  });
  sheet.addEventListener('close', () => clearInterval(linkTimer));
  $('link-close').addEventListener('click', () => sheet.close());
  for (const b of document.querySelectorAll('[data-link]')) b.addEventListener('click', openLink);

  function part(node, name) { return node.querySelector(`[data-part="${name}"]`); }
  function glyph(el, kind) {
    if (el.dataset.kind !== kind) { el.dataset.kind = kind; el.innerHTML = kind === 'laptop' ? ICON.laptop : ICON.desktop; }
  }
  function updatePeer(node, p) {
    const d = describe(p);
    let up = 0, down = 0, tx = false, rx = false;
    for (const t of state.transfers) {
      if (t.peer !== p.id || t.status !== 'active') continue;
      if (t.dir === 'out') { tx = true; up += t.speed; } else { rx = true; down += t.speed; }
    }
    node.className = `peer ${d.tone}${tx ? ' tx' : ''}${rx ? ' rx' : ''}${node.classList.contains('target') ? ' target' : ''}`;
    glyph(part(node, 'my-glyph'), state.me.kind);
    glyph(part(node, 'glyph'), p.kind);
    text(part(node, 'my-name'), state.me.name);
    text(part(node, 'name'), p.name);
    text(part(node, 'status'), d.status);
    node.title = state.peers.length > 1 && !p.online ? `${d.title}。${d.body}` : '';
    const target = node.classList.contains('target');
    text(part(node, 'title'), target ? `松开鼠标，发送到“${p.name}”` : d.title);
    text(part(node, 'body'), target ? '' : d.body);

    const wire = part(node, 'wire');
    let label = '';
    if (tx || rx) {
      label = (tx ? `<span>${ICON.up}${bytes(up)}/s</span>` : '') + (rx ? `<span>${ICON.down}${bytes(down)}/s</span>` : '');
    } else if (p.online) {
      label = `<span>${p.rtt < 1 ? '<1' : p.rtt} ms${p.lanes > 1 ? ` · ${p.lanes} 路并发` : ''}</span>`;
    }
    if (wire.dataset.html !== label) { wire.dataset.html = label; wire.innerHTML = label; } // 只含数字和图标
    node.querySelector('.more').hidden = p.online;
    if (p.online) node.querySelector('.menu').hidden = true;
  }
  document.addEventListener('click', () => {
    for (const m of document.querySelectorAll('.menu')) m.hidden = true;
  });

  // ---- 新版本 ----
  async function checkUpdate() {
    skipped = '';
    toast('正在检查更新…');
    const up = await api('update-check');
    if (!up) return;
    if (up.state) { $('toast').hidden = true; if (state) render(state); }
    else toast(`已经是最新版本（${state.me.version}）`);
  }
  function renderUpdate(up) {
    const box = $('update');
    box.hidden = !up.state || (up.state === 'available' && skipped === up.version);
    if (box.hidden) return;
    const failed = up.state === 'failed', idle = failed || up.state === 'available';
    box.classList.toggle('failed', failed);
    text($('up-title'), failed ? '没能完成更新' : `新版本 ${up.version}`);
    text($('up-text'), {
      available: up.canInstall ? '没传完的文件会在重新打开后接着传。' : '可以下载了。',
      downloading: `正在下载… ${up.percent}%`,
      installing: '正在安装…',
      restarting: '马上重新打开…',
      failed: up.error,
    }[up.state]);
    text($('up-go'), failed ? '再试一次' : up.canInstall ? '更新并重新打开' : '打开下载页');
    text($('up-notes'), failed ? '打开下载页' : '更新内容');
    $('up-go').hidden = $('up-notes').hidden = $('up-later').hidden = !idle;
    $('up-later').hidden = up.state !== 'available';
  }
  $('up-later').innerHTML = ICON.x;
  $('up-later').addEventListener('click', () => { skipped = state.me.update.version; $('update').hidden = true; });
  $('up-notes').addEventListener('click', () => api('update-page'));
  $('up-go').addEventListener('click', () => api(state.me.update.canInstall ? 'update' : 'update-page'));

  // ---- 传输 ----
  const ACTIONS = {
    cancel: ['取消', 'quiet'], retry: ['重试', ''], again: ['重新发送', ''], reveal: ['在访达中显示', 'link'],
  };
  function actionsFor(t) {
    switch (t.status) {
      case 'done': return t.dir === 'in' ? ['reveal', 'forget'] : ['forget'];
      case 'failed': return t.dir === 'out' ? ['retry', 'forget'] : ['forget'];
      case 'canceled': return t.dir === 'out' ? ['again', 'forget'] : ['forget'];
      case 'finishing': return [];
      default: return ['cancel'];
    }
  }
  function metaFor(t) {
    const many = state.peers.length > 1;
    const who = many ? (t.dir === 'out' ? `发往 ${t.peerName} · ` : `来自 ${t.peerName} · `) : '';
    const files = t.count > 1 ? ` · ${t.count} 个文件` : '';
    const peer = state.peers.find((p) => p.id === t.peer);
    switch (t.status) {
      case 'active': {
        const left = t.speed > 0 ? eta((t.size - t.done) / t.speed) : '';
        return `${who}${bytes(t.done)} / ${bytes(t.size)} · ${bytes(t.speed)}/s${left ? ` · 剩余${left}` : ''}`;
      }
      case 'prepare': return `${who}正在准备…`;
      case 'finishing': return `${who}正在保存…`;
      case 'waiting':
        if (t.dir === 'in') return `${who}连接中断，恢复后自动继续`;
        return peer && peer.online ? `${who}排队中，前面的传完就开始` : `等“${t.peerName}”连上后自动发送 · ${bytes(t.size)}`;
      case 'done':
        return `${who}${t.dir === 'out' ? '已送达' : '已收到'} · ${bytes(t.size)}${files}${t.elapsed >= 1000 ? ` · 用时 ${took(t.elapsed)}` : ''} · ${when(t.finished)}`;
      case 'failed': return `没有完成：${t.error || '未知原因'}`;
      case 'canceled': return `${who}${t.error || '已取消'} · ${when(t.finished)}`;
    }
    return '';
  }
  function createRow() {
    return h('li', { class: 'row' },
      h('span', { class: 'dir' }),
      h('div', { class: 'main' },
        h('div', { class: 'title' }), h('div', { class: 'meta' }), h('div', { class: 'bar' }, h('i'))),
      h('div', { class: 'acts' }));
  }
  function updateRow(node, t) {
    const look = t.status === 'canceled' ? 'canceled' : t.status;
    const key = `${look}/${t.dir}`;
    if (node.dataset.look !== key) {
      node.dataset.look = key;
      node.className = `row ${look}`;
      const icon = t.status === 'done' ? ICON.check : t.status === 'failed' ? ICON.alert : t.dir === 'out' ? ICON.up : ICON.down;
      const dir = node.querySelector('.dir');
      dir.innerHTML = icon;
      dir.setAttribute('aria-label', t.dir === 'out' ? '发送' : '接收');
      const acts = node.querySelector('.acts');
      acts.textContent = '';
      for (const a of actionsFor(t)) {
        if (a === 'forget') {
          acts.append(h('button', {
            type: 'button', class: 'btn quiet icon', html: ICON.x, 'aria-label': '从列表中移除', title: '从列表中移除',
            onclick: () => api('forget', { id: t.id }),
          }));
          continue;
        }
        const [label, kind] = ACTIONS[a];
        acts.append(h('button', {
          type: 'button', class: `btn ${kind}`,
          onclick: () => api(a === 'again' ? 'retry' : a, { id: t.id }),
        }, label));
      }
    }
    text(node.querySelector('.title'), t.name);
    text(node.querySelector('.meta'), metaFor(t));
    const pct = t.size > 0 ? Math.min(100, (t.done / t.size) * 100) : 0;
    node.querySelector('.bar i').style.width = pct.toFixed(1) + '%';
  }

  function summary(ts) {
    const live = ts.filter((t) => ['active', 'prepare', 'waiting', 'finishing'].includes(t.status));
    if (!live.length) return '';
    let size = 0, done = 0, speed = 0, moving = 0;
    for (const t of live) {
      size += t.size; done += t.done;
      if (t.status !== 'waiting') moving++;
      if (t.status === 'active') speed += t.speed;
    }
    if (!moving) return `${live.length} 项等待中 · 共 ${bytes(size)}`;
    const left = speed > 0 ? eta((size - done) / speed) : '';
    return `${live.length} 项进行中 · ${bytes(done)} / ${bytes(size)}${left ? ` · 剩余${left}` : ''}`;
  }

  // ---- 整体 ----
  function render(s) {
    state = s;
    const me = s.me, peers = s.peers;

    const banner = $('banner');
    banner.hidden = !me.cloudErr;
    if (me.cloudErr) { banner.textContent = ''; banner.append(h('b', null, '需要处理'), me.cloudErr); }

    renderUpdate(me.update);

    const acc = $('account');
    acc.hidden = !me.account;
    if (acc.dataset.id !== me.account) {
      acc.dataset.id = me.account;
      acc.innerHTML = ICON.cloud;
      acc.append(h('span', null, me.account));
      acc.title = `登录的 iCloud 账户：${me.account}`;
    }

    $('setup').hidden = peers.length > 0;
    if (!peers.length) {
      const step = $('step-me');
      const [b, span] = step.querySelectorAll('b, div > span');
      const mark = step.querySelector('.mark');
      if (me.cloudErr) {
        step.className = 'bad'; mark.innerHTML = ICON.alert;
        text(b, '这台 Mac 还用不了 iCloud 云盘'); text(span, '按上面的提示处理后，这里会自动继续。');
      } else if (me.published) {
        step.className = 'done'; mark.innerHTML = ICON.check;
        text(b, `这台 Mac 已就绪`);
        if (me.cloud.state === 'uploading' || me.cloud.state === 'error') {
          step.className = me.cloud.state === 'error' ? 'bad' : 'busy';
          mark.innerHTML = me.cloud.state === 'error' ? ICON.alert : '';
          text(b, me.cloud.state === 'error' ? '这台 Mac 的信息没能传到 iCloud' : '正在通过 iCloud 告诉另一台 Mac');
        }
        text(span, `“${me.name}”的信息${cloudText(me)}${me.account ? `账户是 ${me.account}。` : ''}`);
      } else {
        step.className = 'busy'; mark.innerHTML = '';
        text(b, '正在准备这台 Mac…'); text(span, '几秒钟就好。');
      }
      $('step-them').className = me.published ? 'busy' : '';
      $('see-account').hidden = !!me.account || !me.published;
      text($('wait-text'), me.cloud.pending ? '已经在 iCloud 里看到另一台 Mac 了，正在等 iCloud 把它的信息下载下来。'
        : me.allowTailscale && !me.tailscale ? tailUnavailable + '也可以互换连接码配对。'
        : me.tailscale ? '已检测到 Tailscale。两台 Mac 加入同一个 Tailscale 网络并允许使用后，如果没有自动出现，请互换连接码配对。'
        : `在那台 Mac 上打开 DirectDrop，并确认登录的${me.account ? `也是 ${me.account}` : '是同一个账户'}。跨网直连有困难时，${optionalTail}`);
    }
    if (sheet.open) renderLink();
    $('peers').classList.toggle('multi', peers.length > 1);
    sync($('peers'), peers, createPeer, updatePeer);
    if (held && !peers.length) closeChoose();

    sync($('list'), s.transfers, createRow, updateRow);
    text($('summary'), summary(s.transfers));
    $('clear').hidden = !s.transfers.some((t) => ['done', 'failed', 'canceled'].includes(t.status));
    const none = s.transfers.length === 0;
    document.querySelector('.transfers').style.visibility = none && !peers.length ? 'hidden' : '';
    $('list').hidden = none;
    $('empty').hidden = !none;
    text($('empty'), '还没有传输。一次可以拖进很多文件和文件夹，也可以接着再拖，它们会依次传完。');

    text($('dest'), me.destShort || me.dest);
    $('dest').title = me.dest;
    $('change-dest').hidden = !native;
    $('login-wrap').hidden = !me.canLogin;
    $('login').checked = me.login;
    renderTailscale(me);

    if (!readySent) { readySent = true; if (native) tell({ do: 'ready' }); }
  }

  // 原生窗口里不要出现网页的右键菜单（“重新载入”之类）。
  if (native) {
    document.addEventListener('contextmenu', (e) => { if (!e.target.closest('textarea')) e.preventDefault(); });
  }

  // 浏览器拿不到拖进来的文件在磁盘上的位置，只能用按钮选。
  if (!native) {
    window.addEventListener('dragover', (e) => e.preventDefault());
    window.addEventListener('drop', (e) => {
      e.preventDefault();
      toast('在浏览器里请用“选择文件…”按钮。可以一次选很多个，文件夹也可以。');
    });
  }

  $('quit').hidden = native;
  $('quit').addEventListener('click', async () => {
    if (!(await api('quit'))) return;
    events.close();
    document.body.textContent = '';
    document.body.append(h('p', { class: 'bye' }, 'DirectDrop 已退出，可以关掉这个页面了。'));
  });
  $('see-account').addEventListener('click', () => api('open-account'));
  $('clear').addEventListener('click', () => api('clear'));
  $('open-dest').addEventListener('click', () => api('open-dest'));
  $('change-dest').addEventListener('click', () => tell({ do: 'dest' }));
  $('login').addEventListener('change', (e) => api('login', { on: e.target.checked }));
  let savingTailscale = false;
  function renderTailscale(me) {
    if (savingTailscale) return;
    $('tailscale').disabled = false;
    $('tailscale').checked = !!me.allowTailscale;
    text($('tailscale-note'), !me.allowTailscale
      ? '可选，默认只用局域网和互联网直连。启用时请在两台 Mac 上都勾选，并加入同一个 Tailscale 网络。'
      : me.tailscale ? '已检测到 Tailscale。仍需通过 iCloud 或连接码配对，实际路径见上方连接状态。' : tailUnavailable);
  }
  $('tailscale').addEventListener('change', async (e) => {
    const on = e.target.checked;
    savingTailscale = e.target.disabled = true;
    text($('tailscale-note'), '正在保存…');
    const saved = await api('tailscale', { on });
    savingTailscale = false;
    renderTailscale(saved ? { ...state.me, allowTailscale: on } : state.me);
    if (saved && !$('diag').hidden) refreshDiag();
  });

  let diagRequest = 0;
  async function refreshDiag() {
    const id = ++diagRequest;
    $('diag-copy').disabled = true;
    $('diag-text').value = '正在读取诊断信息…';
    const info = await fetch('/api/diag').then(r => r.ok ? r.text() : null).catch(() => null);
    if (id !== diagRequest) return;
    $('diag-text').value = info || '暂时读不到诊断信息，请稍后再试。';
    $('diag-copy').disabled = !info;
  }
  $('diag-open').addEventListener('click', () => {
    const d = $('diag');
    if (!d.hidden) { d.hidden = true; return; }
    d.hidden = false; d.open = true;
    document.querySelector('.foot').scrollIntoView({ block: 'nearest' });
    refreshDiag();
  });
  $('diag-cloud').addEventListener('click', () => api('open-cloud'));
  $('diag-close').addEventListener('click', () => { $('diag').hidden = true; });
  $('diag-copy').addEventListener('click', () => {
    const t = $('diag-text');
    t.select();
    document.execCommand('copy');
    window.getSelection().removeAllRanges();
    toast('已拷贝');
  });
  document.addEventListener('keydown', (e) => { if (e.key === 'Escape') { closeChoose(); $('diag').hidden = true; } });

  events.onmessage = (e) => render(JSON.parse(e.data));
})();
