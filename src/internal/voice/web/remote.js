/*
 * YehOpenCodeVoice - remote web control viewer.
 *
 * Injected by the local gateway into OpenCode HTML next to voice.js. It never
 * opens by itself: the voice settings panel shows a "開始遠端控制" button when
 * the AI has submitted a page through the remote-control CLI, and only a tap
 * on that button opens the full-screen opaque overlay below. The overlay shows
 * the submitted ego lite Page as a 390x844 phone screen streamed over the
 * gateway's WebSocket and forwards touches, scrolling and typed text back.
 */
(function () {
  'use strict';
  if (window.__yehRemoteLoaded) return;
  window.__yehRemoteLoaded = true;

  const W = 390;
  const H = 844;
  const POLL_MS = 2000;
  const KEY_NAMES = {
    Enter: 'Enter', Backspace: 'Backspace', Tab: 'Tab', Escape: 'Escape', Delete: 'Delete',
    ArrowLeft: 'ArrowLeft', ArrowUp: 'ArrowUp', ArrowRight: 'ArrowRight', ArrowDown: 'ArrowDown',
    Home: 'Home', End: 'End',
  };

  // Same OpenCode Web auth as voice.js: cookie sessions or the stored token
  // sent as HTTP Basic "opencode:<token>" by OpenCode 2.6.x.
  function opencodeStoredToken() {
    const origin = location.origin;
    const keys = [origin, origin + '/', origin + location.pathname.replace(/\/+$/, '')];
    const pick = (store, storageKey) => {
      try {
        const raw = store.getItem(storageKey);
        if (!raw) return '';
        const obj = JSON.parse(raw);
        if (!obj || typeof obj !== 'object') return '';
        for (let i = 0; i < keys.length; i++) {
          const v = obj[keys[i]];
          if (typeof v === 'string' && v.trim()) return v.trim();
        }
        for (const k of Object.keys(obj)) {
          const v = obj[k];
          if (typeof v === 'string' && v.trim()) return v.trim();
        }
      } catch (_) {}
      return '';
    };
    return pick(sessionStorage, 'opencode-rune.session-token') || pick(localStorage, 'opencode-rune.signin');
  }

  function authHeaders() {
    const token = opencodeStoredToken();
    if (!token) return {};
    try {
      const bytes = new TextEncoder().encode('opencode:' + token);
      let bin = '';
      for (let i = 0; i < bytes.length; i++) bin += String.fromCharCode(bytes[i]);
      return { Authorization: 'Basic ' + btoa(bin) };
    } catch (_) { return {}; }
  }

  function withAuth(options) {
    const opts = Object.assign({ cache: 'no-store', credentials: 'same-origin' }, options || {});
    const auth = authHeaders();
    if (Object.keys(auth).length) opts.headers = Object.assign({}, opts.headers || {}, auth);
    return opts;
  }

  // ---------- host + shadow DOM ----------
  const host = document.createElement('div');
  host.id = '__yer-root';
  host.style.cssText = 'position:fixed;inset:0;z-index:2147483600;pointer-events:none;display:none;';
  const shadow = host.attachShadow({ mode: 'open' });
  shadow.innerHTML = `
    <style>
      :host, * { box-sizing: border-box; }
      .yer-overlay {
        position: fixed; inset: 0; display: none; flex-direction: column;
        background: #070b14; color: #e8ecf4; pointer-events: auto; touch-action: none;
        font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", "Noto Sans TC", "PingFang TC", "Microsoft JhengHei", sans-serif;
        padding-top: env(safe-area-inset-top, 0px); padding-bottom: env(safe-area-inset-bottom, 0px);
        -webkit-tap-highlight-color: transparent;
      }
      .yer-overlay.open { display: flex; }
      .yer-bar {
        flex: 0 0 auto; display: flex; align-items: center; gap: 10px;
        height: 48px; padding: 0 10px 0 14px; background: #0f172a;
        border-bottom: 1px solid rgba(255,255,255,.08);
      }
      .yer-title {
        flex: 1 1 auto; min-width: 0; font-size: 14px; font-weight: 700; color: #f1f5f9;
        white-space: nowrap; overflow: hidden; text-overflow: ellipsis;
      }
      .yer-status { flex: 0 0 auto; display: inline-flex; align-items: center; gap: 5px; font-size: 12px; color: #94a3b8; white-space: nowrap; }
      .yer-dot { width: 8px; height: 8px; border-radius: 50%; background: #f59e0b; display: inline-block; }
      .yer-status.online .yer-dot { background: #22c55e; }
      .yer-status.offline .yer-dot { background: #ef4444; }
      .yer-done {
        flex: 0 0 auto; height: 32px; padding: 0 14px; border-radius: 8px; border: 1px solid rgba(255,255,255,.18);
        background: #1f2937; color: #f8fafc; font-size: 13px; font-weight: 700; cursor: pointer;
      }
      .yer-done:active { background: #374151; }
      .yer-nav {
        flex: 0 0 auto; display: flex; align-items: center; gap: 6px;
        padding: 6px 8px; background: #0b1324; border-bottom: 1px solid rgba(255,255,255,.08);
      }
      .yer-navbtn {
        flex: 0 0 auto; width: 34px; height: 34px; border-radius: 8px; padding: 0;
        border: 1px solid rgba(255,255,255,.14); background: #1e293b; color: #e2e8f0;
        font-size: 18px; line-height: 1; cursor: pointer; display: inline-flex; align-items: center; justify-content: center;
        -webkit-tap-highlight-color: transparent;
      }
      .yer-navbtn:active:not(:disabled) { background: #334155; }
      .yer-navbtn:disabled { opacity: .35; cursor: default; }
      .yer-urlform { flex: 1 1 auto; min-width: 0; display: flex; margin: 0; }
      .yer-url {
        width: 100%; min-width: 0; height: 34px; border-radius: 8px; padding: 0 10px;
        border: 1px solid rgba(255,255,255,.14); background: #0f172a; color: #e2e8f0;
        font-size: 13px; outline: 0; -webkit-appearance: none; appearance: none;
      }
      .yer-url:focus { border-color: #38bdf8; }
      .yer-url::placeholder { color: #64748b; }
      .yer-body {
        position: relative; flex: 1 1 auto; min-height: 0; display: flex; align-items: center; justify-content: center;
        overflow: hidden; padding: 4px; touch-action: none;
        background: radial-gradient(circle at 50% 35%, #111c33 0%, #070b14 70%);
      }
      .yer-body.tight { align-items: flex-start; justify-content: flex-start; }
      .yer-phone {
        position: relative; flex: 0 0 auto; padding: 10px 6px 8px; border-radius: 32px;
        background: linear-gradient(160deg, #1e293b, #0b1220); border: 1px solid #334155;
        box-shadow: 0 18px 50px rgba(0,0,0,.6);
      }
      .yer-phone::before {
        content: ""; position: absolute; top: 3px; left: 50%; transform: translateX(-50%);
        width: 34%; height: 4px; border-radius: 999px; background: #334155;
      }
      .yer-screen {
        position: relative; overflow: hidden; border-radius: 20px; background: #ffffff;
        width: 390px; height: 844px; touch-action: none;
      }
      .yer-stage {
        position: absolute; left: 0; top: 0; width: 390px; height: 844px;
        transform-origin: 0 0; touch-action: none; user-select: none; -webkit-user-select: none;
        background: #f8fafc; cursor: default;
      }
      .yer-stage img {
        position: absolute; inset: 0; width: 390px; height: 844px; display: block;
        pointer-events: none; user-select: none; -webkit-user-drag: none; -webkit-touch-callout: none;
        background: #ffffff;
      }
      .yer-screen-msg {
        position: absolute; inset: 0; display: flex; align-items: center; justify-content: center;
        padding: 24px; text-align: center; font-size: 15px; line-height: 1.6; color: #334155;
        background: rgba(248,250,252,.96); pointer-events: none;
      }
      .yer-screen-msg.hide { display: none; }
      .yer-screen-msg.err { color: #b91c1c; }
      .yer-input {
        position: fixed; left: 0; top: 0; width: 16px; height: 16px; padding: 0; margin: 0;
        border: 0; outline: 0; opacity: 0; resize: none; font-size: 16px; pointer-events: none;
        background: transparent; color: transparent; caret-color: transparent;
      }
    </style>
    <div class="yer-overlay" role="dialog" aria-modal="true" aria-label="遠端網頁控制">
      <div class="yer-bar">
        <div class="yer-title">遠端網頁控制</div>
        <div class="yer-status"><i class="yer-dot" aria-hidden="true"></i><span class="yer-status-text">尚未連線</span></div>
        <button class="yer-done" type="button">完成</button>
      </div>
      <div class="yer-nav" role="group" aria-label="瀏覽器控制">
        <button class="yer-navbtn yer-back" type="button" aria-label="上一頁" title="上一頁" disabled>‹</button>
        <button class="yer-navbtn yer-fwd" type="button" aria-label="下一頁" title="下一頁" disabled>›</button>
        <button class="yer-navbtn yer-reload" type="button" aria-label="重新整理" title="重新整理" disabled>⟳</button>
        <form class="yer-urlform" autocomplete="off">
          <input class="yer-url" type="text" inputmode="url" enterkeyhint="go" autocomplete="off" autocapitalize="off" autocorrect="off" spellcheck="false" placeholder="輸入網址後按 Enter" aria-label="網址">
        </form>
      </div>
      <div class="yer-body">
        <div class="yer-phone">
          <div class="yer-screen">
            <div class="yer-stage" aria-label="遠端手機畫面">
              <img class="yer-img" alt="" draggable="false" decoding="async">
              <div class="yer-screen-msg">正在準備遠端畫面…</div>
            </div>
          </div>
          <textarea class="yer-input" aria-label="遠端輸入" autocomplete="off" autocapitalize="off" autocorrect="off" spellcheck="false" tabindex="-1"></textarea>
        </div>
      </div>
    </div>
  `;

  const $ = (sel) => shadow.querySelector(sel);
  const overlay = $('.yer-overlay');
  const barEl = $('.yer-bar');
  const titleEl = $('.yer-title');
  const statusEl = $('.yer-status');
  const statusTextEl = $('.yer-status-text');
  const doneBtn = $('.yer-done');
  const navEl = $('.yer-nav');
  const backBtn = $('.yer-back');
  const fwdBtn = $('.yer-fwd');
  const reloadBtn = $('.yer-reload');
  const urlForm = $('.yer-urlform');
  const urlInput = $('.yer-url');
  const bodyEl = $('.yer-body');
  const phoneEl = $('.yer-phone');
  const screenEl = $('.yer-screen');
  const stageEl = $('.yer-stage');
  const imgEl = $('.yer-img');
  const msgEl = $('.yer-screen-msg');
  const inputEl = $('.yer-input');

  const state = {
    ready: false,
    title: '',
    error: '',
    open: false,
    connected: false,
    ended: '',
    resetting: false,
    egoInstalled: null,
    egoVersion: '',
    url: '',
    canBack: false,
    canForward: false,
  };

  let ws = null;
  let wsIntentional = false;
  let openSeq = 0;
  let frameUrl = '';
  let scrollSave = null;
  let scale = 1;
  let activePointer = null;
  let composing = false;
  let keyboardOpen = false;
  let settleTimers = [];
  let lastLayout = {
    scale: 1, sw: 0, sh: 0, left: 0, top: 0, width: 0, height: 0,
    keyboard: false, keyboardInset: 0, inputLeft: 0, inputTop: 0,
    bodyWidth: 0, bodyHeight: 0, tight: false,
  };

  function dispatch(name, detail) {
    try { window.dispatchEvent(new CustomEvent(name, { detail: detail || null })); } catch (_) {}
  }

  function stateCopy() {
    return {
      ready: state.ready, title: state.title, error: state.error,
      open: state.open, connected: state.connected, resetting: state.resetting,
      egoInstalled: state.egoInstalled, egoVersion: state.egoVersion,
      url: state.url, canBack: state.canBack, canForward: state.canForward,
    };
  }

  // ---------- layout & scrolling ----------
  function clamp(v, lo, hi) { return v < lo ? lo : (v > hi ? hi : v); }

  // The visible area on mobile is the visual viewport, not the layout
  // viewport: when the soft keyboard opens, visualViewport.height shrinks (and
  // offsetTop may shift) while the layout viewport stays full-screen.
  function viewportBox() {
    const docEl = document.documentElement;
    const layoutW = (docEl && docEl.clientWidth) || window.innerWidth || W;
    const layoutH = window.innerHeight || (docEl && docEl.clientHeight) || H;
    let width = layoutW;
    let height = layoutH;
    let left = 0;
    let top = 0;
    const vv = window.visualViewport;
    if (vv) {
      if (vv.width > 0) width = vv.width;
      if (vv.height > 0) height = vv.height;
      left = vv.offsetLeft || 0;
      top = vv.offsetTop || 0;
      if (vv.clientWidth > 0 && vv.clientWidth < width) width = vv.clientWidth;
    }
    return { width, height, left, top, layoutW, layoutH };
  }

  // Pin the hidden input inside the visible area (just above the keyboard when
  // it is open) so the browser never scrolls the overlay to reveal it.
  function applyInputPosition(box) {
    const bottomPad = keyboardOpen ? 18 : 24;
    const left = Math.max(0, Math.round(box.left + box.width / 2 - 8));
    const top = Math.max(0, Math.round(box.top + box.height - bottomPad));
    inputEl.style.left = left + 'px';
    inputEl.style.top = top + 'px';
    return { left, top };
  }

  function layout() {
    if (!state.open) return;
    const box = viewportBox();
    const keyboardInset = Math.max(0, box.layoutH - box.height - box.top);
    keyboardOpen = keyboardInset > 80;
    // Make the overlay match the visual viewport so the phone bar and frame
    // stay inside the area above the soft keyboard.
    overlay.style.left = Math.round(box.left) + 'px';
    overlay.style.top = Math.round(box.top) + 'px';
    overlay.style.width = Math.round(box.width) + 'px';
    overlay.style.height = Math.round(box.height) + 'px';
    overlay.style.right = 'auto';
    overlay.style.bottom = 'auto';
    const barH = (barEl && barEl.offsetHeight) || 48;
    const bodyW = bodyEl.clientWidth || box.width;
    const bodyH = bodyEl.clientHeight || Math.max(0, box.height - barH);
    const availW = Math.max(0, bodyW - 8);
    const availH = Math.max(0, bodyH - 8);
    // Frame adds 12px horizontal (6px each side) and 18px vertical (10+8).
    scale = clamp(Math.min((availW - 12) / W, (availH - 18) / H), 0.25, 1.5);
    const sw = Math.round(W * scale);
    const sh = Math.round(H * scale);
    const phoneW = sw + 12;
    const phoneH = sh + 18;
    phoneEl.style.width = phoneW + 'px';
    phoneEl.style.height = phoneH + 'px';
    screenEl.style.width = sw + 'px';
    screenEl.style.height = sh + 'px';
    stageEl.style.transform = 'scale(' + scale + ')';
    const tight = phoneH > bodyH + 0.5 || phoneW > bodyW + 0.5;
    bodyEl.classList.toggle('tight', tight);
    const inputPos = applyInputPosition(box);
    lastLayout = {
      scale, sw, sh,
      left: Math.round(box.left), top: Math.round(box.top),
      width: Math.round(box.width), height: Math.round(box.height),
      keyboard: keyboardOpen, keyboardInset: Math.round(keyboardInset),
      inputLeft: inputPos.left, inputTop: inputPos.top,
      bodyWidth: Math.round(bodyW), bodyHeight: Math.round(bodyH), tight,
    };
  }

  // Re-run layout immediately and again after the keyboard animation settles.
  function scheduleLayout(delays) {
    layout();
    for (let i = 0; i < settleTimers.length; i++) clearTimeout(settleTimers[i]);
    settleTimers = (delays || [80, 240, 520]).map((ms) => setTimeout(layout, ms));
  }

  function resetOverlayGeometry() {
    overlay.style.left = '';
    overlay.style.top = '';
    overlay.style.width = '';
    overlay.style.height = '';
    overlay.style.right = '';
    overlay.style.bottom = '';
    bodyEl.classList.remove('tight');
    keyboardOpen = false;
  }

  function lockScroll() {
    if (scrollSave) return;
    scrollSave = {
      html: document.documentElement.style.overflow,
      body: document.body ? document.body.style.overflow : '',
    };
    document.documentElement.style.overflow = 'hidden';
    if (document.body) document.body.style.overflow = 'hidden';
  }

  function unlockScroll() {
    if (!scrollSave) return;
    document.documentElement.style.overflow = scrollSave.html;
    if (document.body) document.body.style.overflow = scrollSave.body;
    scrollSave = null;
  }

  function setStatus(text, cls) {
    statusTextEl.textContent = text;
    statusEl.className = 'yer-status' + (cls ? ' ' + cls : '');
  }

  function showMsg(text, isErr) {
    msgEl.textContent = text || '';
    msgEl.classList.toggle('hide', !text);
    msgEl.classList.toggle('err', !!isErr);
  }

  function setTitle(title) {
    const t = (title || '').trim();
    titleEl.textContent = t ? ('遠端：' + t) : '遠端網頁控制';
    titleEl.title = t;
  }

  // Turn whatever the user typed in the custom address bar into an http(s)
  // URL. Bare hosts get https:// (localhost / loopback get http://); risky
  // schemes such as javascript: or file: are rejected.
  function normalizeAddress(raw) {
    let s = String(raw == null ? '' : raw).trim();
    if (!s) return '';
    if (/\s/.test(s)) return '';
    if (/^https?:\/\//i.test(s)) return s;
    if (/^(javascript|data|file|about|chrome|edge|view-source|blob):/i.test(s)) return '';
    if (/^(localhost|127\.0\.0\.1|\[::1\])(:\d+)?(\/|$)/i.test(s)) return 'http://' + s;
    // Strip any other scheme-looking prefix by treating it as a host only if
    // it does not start with a known scheme; otherwise reject.
    if (/^[a-z][a-z0-9+.-]*:\/\//i.test(s)) return '';
    return 'https://' + s;
  }

  function updateNavUi() {
    const connected = !!(state.open && state.connected);
    backBtn.disabled = !connected || !state.canBack;
    fwdBtn.disabled = !connected || !state.canForward;
    reloadBtn.disabled = !connected;
    urlInput.disabled = !state.open;
    if (shadow.activeElement !== urlInput) {
      const want = state.open ? (state.url || '') : '';
      if (urlInput.value !== want) urlInput.value = want;
    }
  }

  function applyNavInfo(msg) {
    if (!msg || typeof msg !== 'object') return;
    if (typeof msg.title === 'string') {
      state.title = msg.title;
      setTitle(msg.title);
    }
    if (typeof msg.url === 'string') state.url = msg.url;
    if (typeof msg.canBack === 'boolean') state.canBack = msg.canBack;
    if (typeof msg.canForward === 'boolean') state.canForward = msg.canForward;
    updateNavUi();
  }

  function sendNav(action, rawUrl) {
    if (!state.open || !ws || ws.readyState !== 1) return false;
    const msg = { type: 'nav', action };
    if (action === 'goto') {
      const u = normalizeAddress(rawUrl);
      if (!u) return false;
      msg.url = u;
      state.url = u;
      updateNavUi();
    }
    wsSend(msg);
    return true;
  }

  function revokeFrame() {
    if (frameUrl) {
      const old = frameUrl;
      frameUrl = '';
      try { URL.revokeObjectURL(old); } catch (_) {}
    }
  }

  // ---------- WebSocket ----------
  function wsSend(obj) {
    if (!ws || ws.readyState !== 1) return;
    try { ws.send(JSON.stringify(obj)); } catch (_) {}
  }

  function closeSocket() {
    const old = ws;
    ws = null;
    wsIntentional = true;
    if (old) {
      try { old.onopen = old.onmessage = old.onclose = old.onerror = null; } catch (_) {}
      try { old.close(); } catch (_) {}
    }
    state.connected = false;
  }

  function finishViewing(reason, message) {
    const wasOpen = state.open;
    openSeq++;
    closeSocket();
    revokeFrame();
    activePointer = null;
    if (wasOpen) hideOverlay();
    if (message) {
      state.ended = message;
      dispatch('yeh-remote-ended', { reason: reason || '', message });
    }
    refresh();
  }

  function hideOverlay() {
    overlay.classList.remove('open');
    host.style.display = 'none';
    state.open = false;
    state.connected = false;
    state.url = '';
    state.canBack = false;
    state.canForward = false;
    inputEl.blur();
    try { urlInput.blur(); } catch (_) {}
    updateNavUi();
    for (let i = 0; i < settleTimers.length; i++) clearTimeout(settleTimers[i]);
    settleTimers = [];
    resetOverlayGeometry();
    unlockScroll();
    dispatch('yeh-remote-close', null);
  }

  function handleEnded(msg) {
    const reason = msg && typeof msg.reason === 'string' ? msg.reason : 'closed';
    const text = msg && typeof msg.message === 'string' && msg.message
      ? msg.message
      : '遠端控制已結束。';
    finishViewing(reason, text);
  }

  async function open() {
    if (state.open) return true;
    if (!state.ready || state.resetting || state.egoInstalled === false) return false;
    const seq = ++openSeq;
    state.open = true;
    state.connected = false;
    state.ended = '';
    state.url = '';
    state.canBack = false;
    state.canForward = false;
    overlay.classList.add('open');
    host.style.display = 'block';
    setTitle(state.title);
    setStatus('連線中…', '');
    showMsg('正在連線遠端畫面…', false);
    imgEl.removeAttribute('src');
    urlInput.value = '';
    updateNavUi();
    lockScroll();
    dispatch('yeh-remote-open', null);
    layout();

    let ticket = '';
    try {
      const resp = await fetch('/__voice/remote/ticket', withAuth({ method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{}' }));
      let data = null;
      try { data = await resp.json(); } catch (_) {}
      if (!resp.ok || !data || !data.ticket) {
        if (seq !== openSeq) return false;
        setStatus('無法連線', 'offline');
        showMsg((data && data.error) || '無法取得遠端控制連線票證，請回到對話請 AI 重新提交分頁。', true);
        refresh();
        return false;
      }
      ticket = data.ticket;
    } catch (_) {
      if (seq !== openSeq) return false;
      setStatus('無法連線', 'offline');
      showMsg('無法連線到本工具主機，請確認網路連線後再試一次。', true);
      return false;
    }
    if (seq !== openSeq || !state.open) return false;

    const proto = location.protocol === 'https:' ? 'wss:' : 'ws:';
    let sock = null;
    try {
      sock = new WebSocket(proto + '//' + location.host + '/__voice/remote/ws?ticket=' + encodeURIComponent(ticket));
    } catch (_) {
      setStatus('無法連線', 'offline');
      showMsg('無法建立遠端控制連線。', true);
      return false;
    }
    sock.binaryType = 'arraybuffer';
    ws = sock;
    wsIntentional = false;
    let gotFrame = false;

    sock.onopen = () => {
      if (seq !== openSeq || ws !== sock) return;
      state.connected = true;
      setStatus('已連線', 'online');
      updateNavUi();
      if (!gotFrame) showMsg('正在接收遠端畫面…', false);
    };
    sock.onmessage = (ev) => {
      if (seq !== openSeq || ws !== sock) return;
      if (typeof ev.data === 'string') {
        let msg = null;
        try { msg = JSON.parse(ev.data); } catch (_) { return; }
        if (!msg || typeof msg !== 'object') return;
        if (msg.type === 'state' || msg.type === 'nav') {
          applyNavInfo(msg);
        } else if (msg.type === 'ended') {
          handleEnded(msg);
        }
        return;
      }
      if (!(ev.data instanceof ArrayBuffer) || !ev.data.byteLength) return;
      gotFrame = true;
      const url = URL.createObjectURL(new Blob([ev.data], { type: 'image/jpeg' }));
      const old = frameUrl;
      frameUrl = url;
      imgEl.src = url;
      if (msgEl.classList.contains('hide') === false) msgEl.classList.add('hide');
      if (old) setTimeout(() => { try { URL.revokeObjectURL(old); } catch (_) {} }, 1000);
    };
    sock.onerror = () => {
      if (seq !== openSeq || ws !== sock) return;
    };
    sock.onclose = () => {
      if (seq !== openSeq || ws !== sock) return;
      ws = null;
      state.connected = false;
      updateNavUi();
      if (wsIntentional) return;
      setStatus('已中斷', 'offline');
      showMsg('遠端控制連線已中斷；可能已由 AI 收回或分頁已關閉。', true);
      refresh();
    };
    return true;
  }

  function close() {
    if (!state.open) return;
    finishViewing('', '');
  }

  // Ask the host to rebuild the currently submitted page without involving the
  // AI: the overlay closes at once, the host reclaims the old bridge, submits
  // the same Space/page again and relaunches the bridge. Resolves after the
  // page is ready (or has failed) and dispatches "yeh-remote-reset-done".
  const RESET_WAIT_MS = 45000;
  let resetBusy = false;

  async function reset() {
    const finish = (result) => {
      resetBusy = false;
      dispatch('yeh-remote-reset-done', result);
      return result;
    };
    if (resetBusy || state.resetting) {
      return { ok: false, error: '正在重新調整遠端畫面，請稍候。' };
    }
    if (!state.open && !state.ready) {
      return finish({ ok: false, error: '目前沒有已提交的分頁，請先請 AI 提交分頁。' });
    }
    resetBusy = true;
    if (state.open) {
      finishViewing('resetting', '正在重新調整遠端畫面…');
    } else {
      openSeq++;
      closeSocket();
      revokeFrame();
      activePointer = null;
    }
    state.resetting = true;
    state.error = '';
    dispatch('yeh-remote-state', stateCopy());

    let resp = null;
    try {
      resp = await fetch('/__voice/remote/reset', withAuth({ method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{}' }));
    } catch (_) {
      const err = '無法連線到本工具主機，請確認網路連線後再試一次。';
      state.resetting = false;
      state.error = err;
      dispatch('yeh-remote-state', stateCopy());
      return finish({ ok: false, error: err });
    }
    let data = null;
    try { data = await resp.json(); } catch (_) {}
    if (!resp.ok || !data || data.ok !== true) {
      const err = (data && data.error) || ('無法重新調整畫面（HTTP ' + resp.status + '）');
      state.resetting = false;
      state.error = err;
      dispatch('yeh-remote-state', stateCopy());
      return finish({ ok: false, error: err });
    }

    const deadline = Date.now() + RESET_WAIT_MS;
    let sawResetting = false;
    let readyConfirm = 0;
    while (Date.now() < deadline) {
      await refresh();
      if (state.resetting) {
        sawResetting = true;
        readyConfirm = 0;
      } else if (state.error) {
        break;
      } else if (state.ready) {
        readyConfirm++;
        if (sawResetting || readyConfirm >= 2) {
          state.resetting = false;
          state.error = '';
          dispatch('yeh-remote-state', stateCopy());
          return finish({ ok: true });
        }
      } else {
        readyConfirm = 0;
      }
      await new Promise((resolve) => setTimeout(resolve, 600));
    }
    const err = state.error || '重新調整畫面逾時，請回到對話請 AI 重新提交分頁。';
    state.resetting = false;
    state.error = err;
    dispatch('yeh-remote-state', stateCopy());
    return finish({ ok: false, error: err });
  }

  // ---------- input forwarding ----------
  function mapPoint(clientX, clientY) {
    const r = stageEl.getBoundingClientRect();
    const w = r.width || (W * scale);
    const h = r.height || (H * scale);
    const x = clamp(((clientX - r.left) / w) * W, 0, W);
    const y = clamp(((clientY - r.top) / h) * H, 0, H);
    return { x: Math.round(x * 10) / 10, y: Math.round(y * 10) / 10 };
  }

  function focusInput() {
    try {
      if (document.activeElement !== inputEl) inputEl.focus({ preventScroll: true });
    } catch (_) {
      try { inputEl.focus(); } catch (__) {}
    }
  }

  stageEl.addEventListener('pointerdown', (ev) => {
    if (!state.open) return;
    if (ev.pointerType === 'mouse' && ev.button !== 0) return;
    ev.preventDefault();
    focusInput();
    if (!ws || ws.readyState !== 1 || activePointer !== null) return;
    activePointer = ev.pointerId;
    try { stageEl.setPointerCapture(ev.pointerId); } catch (_) {}
    const p = mapPoint(ev.clientX, ev.clientY);
    wsSend({ type: 'input', kind: 'touchStart', x: p.x, y: p.y });
  });

  stageEl.addEventListener('pointermove', (ev) => {
    if (activePointer === null || ev.pointerId !== activePointer) return;
    ev.preventDefault();
    const p = mapPoint(ev.clientX, ev.clientY);
    wsSend({ type: 'input', kind: 'touchMove', x: p.x, y: p.y });
  });

  function endPointer(ev) {
    if (activePointer === null || ev.pointerId !== activePointer) return;
    activePointer = null;
    try { stageEl.releasePointerCapture(ev.pointerId); } catch (_) {}
    wsSend({ type: 'input', kind: 'touchEnd', x: 0, y: 0 });
  }
  stageEl.addEventListener('pointerup', endPointer);
  stageEl.addEventListener('pointercancel', endPointer);
  stageEl.addEventListener('lostpointercapture', (ev) => {
    if (activePointer !== null && ev.pointerId === activePointer) {
      activePointer = null;
      wsSend({ type: 'input', kind: 'touchEnd', x: 0, y: 0 });
    }
  });

  stageEl.addEventListener('wheel', (ev) => {
    if (!state.open) return;
    ev.preventDefault();
    if (!ws || ws.readyState !== 1) return;
    const p = mapPoint(ev.clientX, ev.clientY);
    wsSend({ type: 'input', kind: 'scroll', x: p.x, y: p.y, deltaX: ev.deltaX, deltaY: ev.deltaY });
  }, { passive: false });

  stageEl.addEventListener('contextmenu', (ev) => { if (state.open) ev.preventDefault(); });

  function sendText(text) {
    if (!text || !ws || ws.readyState !== 1) return;
    let rest = String(text);
    while (rest.length > 0) {
      const chunk = rest.slice(0, 1000);
      rest = rest.slice(chunk.length);
      wsSend({ type: 'input', kind: 'insertText', text: chunk });
    }
  }

  inputEl.addEventListener('keydown', (ev) => {
    ev.stopPropagation();
    const key = KEY_NAMES[ev.key] || (ev.key === 'Del' ? 'Delete' : '');
    if (!key) return;
    if (ev.isComposing || composing) return;
    if (ev.ctrlKey || ev.metaKey || ev.altKey) return;
    ev.preventDefault();
    if (!ws || ws.readyState !== 1) return;
    wsSend({ type: 'input', kind: 'key', key });
  });

  inputEl.addEventListener('compositionstart', () => { composing = true; });
  inputEl.addEventListener('compositionend', (ev) => {
    composing = false;
    const data = ev && typeof ev.data === 'string' ? ev.data : '';
    if (data) sendText(data);
    inputEl.value = '';
  });

  inputEl.addEventListener('input', (ev) => {
    ev.stopPropagation();
    if (composing) return;
    const type = ev.inputType || '';
    if (type === 'insertLineBreak' || type === 'insertParagraph') {
      wsSend({ type: 'input', kind: 'key', key: 'Enter' });
    } else if (type === 'deleteContentBackward') {
      wsSend({ type: 'input', kind: 'key', key: 'Backspace' });
    } else if (type === 'deleteContentForward') {
      wsSend({ type: 'input', kind: 'key', key: 'Delete' });
    } else if (typeof ev.data === 'string' && ev.data) {
      sendText(ev.data);
    }
    inputEl.value = '';
  });

  inputEl.addEventListener('blur', () => {
    // Keep the hidden input from stealing focus visually; nothing to do.
  });

  doneBtn.addEventListener('click', () => { close(); });

  // Custom browser controls: back / forward / reload and an editable address bar.
  backBtn.addEventListener('click', () => { sendNav('back'); });
  fwdBtn.addEventListener('click', () => { sendNav('forward'); });
  reloadBtn.addEventListener('click', () => { sendNav('reload'); });
  urlForm.addEventListener('submit', (ev) => {
    ev.preventDefault();
    if (sendNav('goto', urlInput.value)) {
      try { urlInput.blur(); } catch (_) {}
    }
  });
  urlInput.addEventListener('keydown', (ev) => {
    ev.stopPropagation();
    if (ev.key === 'Escape') {
      ev.preventDefault();
      urlInput.value = state.url || '';
      try { urlInput.blur(); } catch (_) {}
    }
  });
  urlInput.addEventListener('focus', () => scheduleLayout([60, 180, 400, 700]));
  urlInput.addEventListener('blur', () => {
    setTimeout(() => { if (shadow.activeElement !== urlInput) updateNavUi(); }, 0);
    scheduleLayout([60, 180, 400, 700]);
  });

  // ---------- status polling ----------
  let pollTimer = 0;
  let pollBusy = false;
  let pollStopped = false;

  function samePublicState(a, b) {
    return a.ready === b.ready && a.title === b.title && a.error === b.error && a.resetting === b.resetting
      && a.egoInstalled === b.egoInstalled && a.egoVersion === b.egoVersion;
  }

  async function refresh() {
    if (pollStopped) return stateCopy();
    if (document.hidden) return stateCopy();
    if (pollBusy) return stateCopy();
    pollBusy = true;
    const prev = { ready: state.ready, title: state.title, error: state.error, resetting: state.resetting, egoInstalled: state.egoInstalled, egoVersion: state.egoVersion };
    try {
      const resp = await fetch('/__voice/remote/status', withAuth({ method: 'GET' }));
      if (resp.ok) {
        const data = await resp.json();
        state.ready = !!(data && data.ready);
        state.title = (data && typeof data.title === 'string') ? data.title : '';
        state.resetting = !!(data && data.resetting);
        state.egoInstalled = !(data && data.egoInstalled === false);
        state.egoVersion = (data && typeof data.egoVersion === 'string') ? data.egoVersion : '';
        state.error = (data && typeof data.error === 'string' && !state.ready && !state.resetting) ? data.error : '';
      } else if (resp.status === 401) {
        state.ready = false;
        state.title = '';
        state.error = '';
        state.resetting = false;
      }
    } catch (_) {
      // Keep the last known state on transient network errors.
    } finally {
      pollBusy = false;
    }
    if (state.open) {
      if (state.ready && state.title) setTitle(state.title);
      if (!state.ready && !state.connected && !state.resetting) refreshMaybeEnded();
    }
    if (!samePublicState(prev, state) || prev.ready !== state.ready) {
      dispatch('yeh-remote-state', stateCopy());
    }
    return stateCopy();
  }

  let endedProbe = 0;
  function refreshMaybeEnded() {
    // The status endpoint reports ready=false once the session ended. Give the
    // WebSocket "ended" message a moment to arrive first; if it does not, close
    // the overlay with an explanation instead of leaving a dead screen.
    if (endedProbe) return;
    endedProbe = setTimeout(() => {
      endedProbe = 0;
      if (state.open && !state.ready && !state.connected) {
        finishViewing('closed', '遠端控制已結束，待接管的分頁已不存在。');
      }
    }, 1500);
  }

  function schedulePoll() {
    if (pollStopped) return;
    clearTimeout(pollTimer);
    pollTimer = setTimeout(async () => {
      await refresh();
      schedulePoll();
    }, POLL_MS);
  }

  document.addEventListener('visibilitychange', () => {
    if (!document.hidden) refresh();
  });

  // ---------- mount & expose ----------
  function mount() {
    (document.body || document.documentElement).appendChild(host);
    window.addEventListener('resize', () => scheduleLayout([80, 240, 520]));
    window.addEventListener('orientationchange', () => scheduleLayout([120, 350, 700, 1100]));
    if (window.visualViewport) {
      window.visualViewport.addEventListener('resize', () => scheduleLayout([80, 240, 520]));
      window.visualViewport.addEventListener('scroll', () => scheduleLayout([40, 160, 400]));
    }
    // Tapping the stage focuses the hidden input, which raises the soft
    // keyboard; these events re-fit the phone while the keyboard animates.
    inputEl.addEventListener('focus', () => scheduleLayout([60, 180, 400, 700]));
    inputEl.addEventListener('focusout', () => scheduleLayout([60, 180, 400, 700]));
    if (typeof ResizeObserver === 'function') {
      try { new ResizeObserver(() => layout()).observe(bodyEl); } catch (_) {}
    }
  }

  window.__yehRemote = {
    refresh,
    open,
    close,
    reset,
    back: () => sendNav('back'),
    forward: () => sendNav('forward'),
    reload: () => sendNav('reload'),
    goto: (u) => sendNav('goto', u),
    normalizeAddress,
    state: stateCopy,
    layout,
    layoutState: () => Object.assign({}, lastLayout),
    width: W,
    height: H,
  };

  if (document.body) {
    mount();
    refresh().then(() => schedulePoll());
  } else {
    document.addEventListener('DOMContentLoaded', () => {
      mount();
      refresh().then(() => schedulePoll());
    }, { once: true });
  }
})();
