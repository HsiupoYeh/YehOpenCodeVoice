/*
 * YehOpenCodeVoice - injected browser voice input for OpenCode Web.
 *
 * Injected by the local YehOpenCodeVoice gateway into OpenCode's HTML. Adds a
 * floating microphone button; speech is recognized fully on-device in a Web
 * Worker (sherpa-onnx WASM: Silero VAD + SenseVoice int8), live partial text
 * appears while speaking, and finalized text is inserted into OpenCode's
 * prompt box on natural pauses.
 */
(function () {
  'use strict';
  if (window.__yehVoiceLoaded) return;
  window.__yehVoiceLoaded = true;

  // Content revision injected on the script tag by the gateway. Compared with
  // /__voice/version to notice a rebuilt front-end without bumping versions.
  const LOADED_REV = (() => {
    try {
      const s = document.currentScript;
      return (s && s.dataset && s.dataset.rev) || '';
    } catch (_) { return ''; }
  })();
  const UPDATE_RELOAD_KEY = 'yeh-opencode-voice-reload-rev';
  const UPDATE_CHECK_MS = 5 * 60 * 1000;

  const WORKER_URL = '/__voice/sherpa-worker.js';
  const OPENCC_URL = '/__voice/opencc-cn2t.js';
  const CACHE_NAME = 'yeh-opencode-voice-sherpa-v1';
  const CORE_FILES = [
    'sherpa-onnx-wasm-main-vad-asr.js',
    'sherpa-onnx-wasm-main-vad-asr.wasm',
    'sherpa-onnx-wasm-main-vad-asr.data',
  ];
  const ALL_FILES = [
    ...CORE_FILES,
    'sherpa-onnx-online-stream.js',
    'sherpa-onnx-asr.js',
    'sherpa-onnx-vad.js',
  ];
  const TARGET_RATE = 16000;
  const SETTINGS_KEY = 'yeh-opencode-voice-settings';
  const LANG_LABELS = [
    ['auto', '自動（中／英／日／韓／粵）'],
    ['zh', '中文'],
    ['en', 'English'],
    ['ja', '日本語'],
    ['ko', '한국어'],
    ['yue', '粵語'],
  ];
  // OpenCC conversion of SenseVoice's Simplified Chinese output.
  const SCRIPT_LABELS = [
    ['twp', '繁體中文（台灣用語，預設）'],
    ['tw', '繁體中文（台灣字形）'],
    ['hk', '繁體中文（香港）'],
    ['off', '不轉換（保留原文）'],
  ];
  const FILE_LABELS = {
    'sherpa-onnx-wasm-main-vad-asr.js': '執行腳本 (.js)',
    'sherpa-onnx-wasm-main-vad-asr.wasm': 'WASM 引擎 (.wasm)',
    'sherpa-onnx-wasm-main-vad-asr.data': 'SenseVoice + Silero 模型包 (.data)',
  };
  const COLLAPSED_KEY = 'yeh-opencode-voice-collapsed';
  const ACTIONS_OPEN_KEY = 'yeh-opencode-voice-actions-open';
  const HOLD_MS = 600;
  const DRAG_THRESHOLD = 12;
  // User-facing browser push limits. The HTTPS / trusted-certificate
  // requirement is an implementation precondition documented in README.md
  // (always satisfied through the tunnel's public HTTPS URL), not repeated
  // to end users here.
  const PUSH_LIMIT_TEXT = 'iPhone 建議 iOS 18.4 以上；iOS 16.4～18.3 可用但不穩定；低於 iOS 16.4 收不到通知。必須在「加入主畫面」模式（PWA）下運作。其他瀏覽器未完整測試，不保證可用。';
  // Filled into OpenCode's prompt box by the 遠端控制提示詞 button; never auto-sent.
  const REMOTE_PROMPT_TEXT = '請使用 YehOpenCodeVoice 內建的遠端網頁控制功能，將目前的瀏覽器分頁提交控制權給我。使用前必須已安裝 ego lite（ego-browser；僅支援安裝在預設安裝位置，不接受可攜版或其他自訂路徑；目前已測試版本：ego lite 0.6.6.32），否則無法使用。可用「YehOpenCodeVoice.exe remote-control check」檢查 ego 是否已安裝。操作方式請先閱讀 AI 專用說明檔：C:\\\\YehOpenCodeVoice\\\\doc\\\\AI-REMOTE-CONTROL.md。';

  const settings = Object.assign({ language: 'auto', script: 'twp', partial: true, panelOpen: false }, loadSettings());
  delete settings.source;
  delete settings.speeds;
  delete settings.dictateCommands;
  // A reload always starts fresh: never restore the collapsed line or an open
  // settings panel from a previous page load. Persistent preferences (language,
  // script, floating edit buttons) are still remembered.
  let collapsed = false;
  settings.panelOpen = false;
  try {
    localStorage.removeItem(COLLAPSED_KEY);
    const raw = localStorage.getItem(SETTINGS_KEY);
    if (raw) {
      const saved = JSON.parse(raw);
      if (saved && typeof saved === 'object' && 'panelOpen' in saved) {
        delete saved.panelOpen;
        localStorage.setItem(SETTINGS_KEY, JSON.stringify(saved));
      }
    }
  } catch (_) {}

  function loadSettings() {
    try {
      const raw = localStorage.getItem(SETTINGS_KEY);
      if (raw) return JSON.parse(raw) || {};
    } catch (_) {}
    return {};
  }
  function saveSettings() {
    try { localStorage.setItem(SETTINGS_KEY, JSON.stringify(settings)); } catch (_) {}
  }

  // ---------- state ----------
  let worker = null;
  let state = 'idle'; // idle | probing | cached | downloading | initializing | ready | error
  let listening = false;
  let pendingStart = false;
  let currentPartial = '';
  let lastStatusText = '';
  let lastErrorText = '';
  let progress = null; // {file, loaded, total, cached, label}
  let pendingInsert = '';
  let exporting = false;
  let exportWaiters = [];
  let wakeLock = null;
  let retryTimer = null;
  let audioCtx = null, mediaStream = null, sourceNode = null, procNode = null, sinkNode = null;
  // The newest start/stop intent owns the microphone. Each new intent bumps this
  // token so results from an older, slower start are discarded and released.
  let listenToken = 0;
  let pendingStartCleanup = null;
  const workerLogs = [];
  let updateCheckAt = 0;
  let updateCheckBusy = false;
  let pendingUpdateRev = '';
  // Remote web control viewer state (overlay lives in remote.js; voice.js only
  // shows the panel entries and hides the voice UI while it is open).
  let remoteOpen = false;
  const remoteStatus = { ready: false, title: '', error: '', open: false, resetting: false, adjusted: false, egoInstalled: true, egoVersion: '' };
  const REMOTE_EGO_MISSING_TEXT = '未偵測到 ego lite（ego-browser）：電腦尚未安裝，或未安裝在官方預設安裝位置（不接受可攜版或其他自訂路徑）。遠端網頁控制目前無法使用，其餘語音與推播功能不受影響。請先安裝官方 ego lite（已測試版本 0.6.6.32），重新整理頁面後再試；可用「YehOpenCodeVoice.exe remote-control check」檢查。';

  // ---------- listening mode, caption capsule & edit history ----------
  const CAPTION_FLASH_MS = 1200;
  const TOAST_MS = 3600;
  const HISTORY_MAX = 60;
  let listenMode = 'dictate'; // 'dictate' (讀寫模式) | 'command' (指令模式)
  // Floating edit buttons preference: remembered in localStorage until the user
  // explicitly closes them with another long press. While not listening (or
  // collapsed) the buttons stay hidden; the next listening start shows them
  // again automatically when this preference is on.
  let actionsOpen = false;
  try { actionsOpen = localStorage.getItem(ACTIONS_OPEN_KEY) === '1'; } catch (_) {}
  function saveActionsOpen() {
    try {
      if (actionsOpen) localStorage.setItem(ACTIONS_OPEN_KEY, '1');
      else localStorage.removeItem(ACTIONS_OPEN_KEY);
    } catch (_) {}
  }
  let capFlash = null;        // { text, cls } briefly shown inside the caption
  let capFlashTimer = 0;
  let history = [];           // snapshot history of the prompt editor
  let historyIndex = -1;
  let voiceStack = [];        // spans inserted by voice dictation (for 刪除上一句)

  // ---------- DOM (shadow root) ----------
  const host = document.createElement('div');
  host.id = '__yev-root';
  host.style.cssText = 'position:fixed;inset:0;z-index:2147483000;pointer-events:none;';
  const shadow = host.attachShadow({ mode: 'open' });
  shadow.innerHTML = `
    <style>
      :host, * { box-sizing: border-box; }
      .yev-ui { font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", "Noto Sans TC", "PingFang TC", "Microsoft JhengHei", sans-serif; color: #e8ecf4; }
      .yev-launcher {
        position: fixed; right: 18px; bottom: calc(96px + env(safe-area-inset-bottom, 0px) + var(--yev-vv-gap, 0px));
        width: 54px; height: 54px; border-radius: 50%; border: 1px solid rgba(255,255,255,.16);
        background: linear-gradient(160deg, #1f2937, #111827); color: #fff; pointer-events: auto;
        display: flex; align-items: center; justify-content: center; cursor: pointer;
        box-shadow: 0 8px 24px rgba(0,0,0,.38); transition: transform .15s, background .2s, box-shadow .2s, opacity .2s;
        -webkit-tap-highlight-color: transparent; touch-action: none; padding: 0;
        -webkit-touch-callout: none; -webkit-user-select: none; user-select: none; -webkit-user-drag: none;
      }
      .yev-launcher, .yev-launcher * {
        -webkit-touch-callout: none; -webkit-user-select: none; user-select: none;
        -webkit-tap-highlight-color: transparent; -webkit-user-drag: none;
      }
      .yev-launcher:active { transform: scale(.94); }
      .yev-launcher.holding { transform: scale(.96); }
      .yev-launcher svg { width: 26px; height: 26px; display: block; pointer-events: none; -webkit-user-drag: none; }
      .yev-launcher .dot { pointer-events: none; }
      .yev-launcher::after {
        content: ""; position: absolute; inset: -5px; border-radius: 50%; pointer-events: none; opacity: 0;
        background: conic-gradient(#60a5fa var(--yev-hold-deg, 0deg), rgba(255,255,255,.16) 0);
        -webkit-mask: radial-gradient(farthest-side, transparent calc(100% - 3px), #000 calc(100% - 3px));
        mask: radial-gradient(farthest-side, transparent calc(100% - 3px), #000 calc(100% - 3px));
        transition: opacity .12s;
      }
      .yev-launcher.holding::after { opacity: 1; }
      /* Not ready yet (idle / probing / cached / downloading / initializing):
         the same round ball in a quiet grey, with only the microphone picking
         up its own status colour. Ready / listening / speaking / error keep the
         familiar dark, red, orange and dark looks. */
      .yev-launcher.soft { background: linear-gradient(160deg, #cbd5e1, #94a3b8); color: #334155; border-color: rgba(255,255,255,.38); }
      .yev-launcher.soft.mic-muted { color: #334155; }
      .yev-launcher.soft.mic-blue { color: #1d4ed8; }
      .yev-launcher.soft.mic-green { color: #166534; }
      .yev-launcher.listening { background: linear-gradient(160deg, #ef4444, #b91c1c); color: #fff; box-shadow: 0 0 0 0 rgba(239,68,68,.55); animation: yev-pulse 1.6s infinite; }
      .yev-launcher.speaking { background: linear-gradient(160deg, #f97316, #c2410c); color: #fff; }
      /* Top-right dot only shows push subscription state:
         green = subscribed, grey = not subscribed, orange = auto-disabled,
         red = notification permission blocked, hollow grey = unknown. */
      .yev-launcher .dot {
        position: absolute; top: 3px; right: 3px; width: 12px; height: 12px; border-radius: 50%;
        border: 2px solid #0f172a; background: #9ca3af; box-shadow: 0 0 0 1px rgba(255,255,255,.35);
        pointer-events: none;
      }
      .yev-launcher.push-green .dot { background: #22c55e; }
      .yev-launcher.push-gray .dot { background: #9ca3af; }
      .yev-launcher.push-orange .dot { background: #f59e0b; }
      .yev-launcher.push-red .dot { background: #ef4444; }
      .yev-launcher.push-unknown .dot { background: transparent; border-color: #e5e7eb; box-shadow: 0 0 0 1px rgba(15,23,42,.65); }
      @keyframes yev-pulse { 0% { box-shadow: 0 0 0 0 rgba(239,68,68,.55); } 70% { box-shadow: 0 0 0 16px rgba(239,68,68,0); } 100% { box-shadow: 0 0 0 0 rgba(239,68,68,0); } }
      .yev-launcher.dragging { transition: none; transform: scale(1.08); opacity: .88; cursor: grabbing; z-index: 1; }

      /* Collapsed state: a minimal, text-free status-coloured line at the right edge.
         Grey = not ready (or error), near-black = ready, red = listening,
         orange = speaking. No icon, no dot, no label. */
      .yev-launcher.collapsed {
        right: 2px; bottom: calc(99px + env(safe-area-inset-bottom, 0px) + var(--yev-vv-gap, 0px));
        width: 4px; height: 48px; border-radius: 999px; border: 0; padding: 0;
        background: #94a3b8; color: transparent; box-shadow: 0 2px 10px rgba(0,0,0,.35);
        opacity: .85; cursor: pointer; animation: none; transform: none;
      }
      .yev-launcher.collapsed::before { content: ""; position: absolute; inset: 0 -14px; border-radius: 12px; }
      .yev-launcher.collapsed::after { display: none; }
      .yev-launcher.collapsed svg, .yev-launcher.collapsed .dot { display: none; }
      .yev-launcher.collapsed:active { transform: none; }
      .yev-launcher.collapsed.ready { background: #111827; box-shadow: 0 0 0 1px rgba(255,255,255,.18), 0 2px 12px rgba(0,0,0,.45); }
      .yev-launcher.collapsed.listening { background: #ef4444; animation: none; box-shadow: 0 0 0 2px rgba(239,68,68,.22); }
      .yev-launcher.collapsed.speaking { background: #f97316; box-shadow: 0 0 0 2px rgba(249,115,22,.22); }

      .yev-panel {
        position: fixed; right: 16px; bottom: calc(162px + env(safe-area-inset-bottom, 0px) + var(--yev-vv-gap, 0px));
        width: min(360px, calc(100vw - 24px));
        max-height: min(70vh, 560px, calc(var(--yev-vv-h, 100dvh) - 174px - env(safe-area-inset-top, 0px) - env(safe-area-inset-bottom, 0px)));
        overflow: hidden;
        background: rgba(17, 24, 39, .97); border: 1px solid rgba(255,255,255,.14); border-radius: 16px;
        box-shadow: 0 16px 48px rgba(0,0,0,.5); padding: 0; pointer-events: auto;
        display: none; flex-direction: column; gap: 0;
      }
      .yev-panel.open { display: flex; }
      /* The header (title + X) is pinned at the top of the panel while only the
         settings below it scroll, so the close button is always reachable. */
      .yev-head {
        flex: 0 0 auto; display: flex; align-items: center; justify-content: space-between; gap: 8px;
        padding: 14px 14px 10px; border-bottom: 1px solid rgba(255,255,255,.08);
      }
      .yev-body {
        flex: 1 1 auto; min-height: 0; overflow-y: auto; -webkit-overflow-scrolling: touch;
        display: flex; flex-direction: column; gap: 10px; padding: 12px 14px 14px;
      }
      .yev-title { font-size: 15px; font-weight: 700; letter-spacing: .2px; display: flex; align-items: center; gap: 8px; }
      .yev-title .badge { font-size: 10px; font-weight: 600; padding: 2px 6px; border-radius: 999px; background: rgba(59,130,246,.25); color: #93c5fd; }
      .yev-x { background: transparent; border: 1px solid rgba(255,255,255,.14); color: #cbd5e1; width: 30px; height: 30px; border-radius: 8px; cursor: pointer; font-size: 16px; line-height: 1; padding: 0; }
      .yev-status { font-size: 13px; color: #cbd5e1; line-height: 1.5; min-height: 20px; word-break: break-word; }
      .yev-status.err { color: #fca5a5; }
      .yev-status.ok { color: #86efac; }
      .yev-preview {
        min-height: 56px; max-height: 130px; overflow: auto; padding: 10px 12px; border-radius: 10px;
        background: rgba(255,255,255,.05); border: 1px solid rgba(255,255,255,.08);
        font-size: 15px; line-height: 1.6; color: #f1f5f9; white-space: pre-wrap; word-break: break-word;
      }
      .yev-preview .ph { color: #64748b; }
      .yev-preview .live { color: #93c5fd; }
      .yev-preview .live::after { content: "▍"; color: #60a5fa; margin-left: 1px; animation: yev-blink 1s steps(1) infinite; }
      @keyframes yev-blink { 50% { opacity: 0; } }
      .yev-progress { display: none; flex-direction: column; gap: 6px; }
      .yev-progress.show { display: flex; }
      .yev-bar { height: 8px; border-radius: 999px; background: rgba(255,255,255,.1); overflow: hidden; }
      .yev-bar > i { display: block; height: 100%; width: 0%; border-radius: 999px; background: linear-gradient(90deg, #3b82f6, #22d3ee); transition: width .18s; }
      .yev-bar.indeterminate > i { width: 35% !important; animation: yev-indet 1.2s ease-in-out infinite; }
      @keyframes yev-indet { 0% { margin-left: -35%; } 100% { margin-left: 100%; } }
      .yev-progress small { font-size: 12px; color: #94a3b8; }
      .yev-row { display: flex; gap: 8px; flex-wrap: wrap; align-items: center; }
      .yev-btn {
        appearance: none; border: 1px solid rgba(255,255,255,.16); background: rgba(255,255,255,.07); color: #e2e8f0;
        padding: 8px 12px; border-radius: 10px; font-size: 13px; font-weight: 600; cursor: pointer; line-height: 1.2;
        -webkit-tap-highlight-color: transparent; touch-action: manipulation; min-height: 38px;
      }
      .yev-btn:hover { background: rgba(255,255,255,.12); }
      .yev-btn:disabled { opacity: .45; cursor: default; }
      .yev-btn.primary { background: linear-gradient(160deg, #2563eb, #1d4ed8); border-color: rgba(96,165,250,.5); color: #fff; }
      .yev-btn.red { background: linear-gradient(160deg, #dc2626, #b91c1c); border-color: rgba(248,113,113,.5); color: #fff; }
      .yev-btn.grow { flex: 1 1 auto; }
      .yev-select {
        flex: 1 1 150px; min-height: 38px; border-radius: 10px; border: 1px solid rgba(255,255,255,.16);
        background: #0f172a; color: #e2e8f0; padding: 6px 8px; font-size: 13px;
      }
      .yev-check { display: flex; align-items: center; gap: 6px; font-size: 13px; color: #cbd5e1; user-select: none; }
      .yev-check input { width: 16px; height: 16px; accent-color: #3b82f6; }
      .yev-check.wrap { align-items: flex-start; line-height: 1.45; }
      .yev-check.wrap input { margin-top: 2px; flex: 0 0 auto; }
      .yev-note { font-size: 11px; color: #64748b; line-height: 1.5; }
      /* Caption capsule + floating edit buttons sit above the launcher and share
         its right edge. The dock never catches pointer events; only the caption
         capsule and the opened action buttons do. */
      .yev-dock {
        position: fixed; right: 18px; bottom: calc(160px + env(safe-area-inset-bottom, 0px) + var(--yev-vv-gap, 0px));
        display: flex; flex-direction: column; align-items: flex-end; gap: 8px;
        max-width: min(94vw, 560px); pointer-events: none;
      }
      .yev-actions {
        display: none; grid-template-columns: repeat(3, auto); justify-content: end; align-items: center;
        gap: 6px; max-width: 100%; pointer-events: auto;
      }
      .yev-actions.show { display: grid; }
      .yev-action {
        appearance: none; border: 1px solid rgba(255,255,255,.16);
        background: rgba(15,23,42,.72); color: #e2e8f0; padding: 5px 10px; border-radius: 999px;
        font: inherit; font-size: 12px; font-weight: 600; line-height: 1.3; white-space: nowrap;
        cursor: pointer; box-shadow: 0 4px 14px rgba(0,0,0,.28);
        -webkit-backdrop-filter: blur(10px); backdrop-filter: blur(10px);
        -webkit-tap-highlight-color: transparent; touch-action: manipulation;
        transition: transform .12s, background .15s, border-color .15s, color .15s;
        -webkit-user-select: none; user-select: none;
      }
      .yev-action:hover { background: rgba(30,41,59,.9); border-color: rgba(255,255,255,.3); color: #fff; }
      .yev-action:active { transform: scale(.94); }
      .yev-action:focus-visible { outline: 2px solid rgba(125,211,252,.7); outline-offset: 1px; }
      .yev-caption {
        display: none; align-items: center; gap: 8px; max-width: min(100%, 460px); min-height: 36px;
        padding: 7px 13px; border-radius: 18px; pointer-events: auto; cursor: pointer;
        background: rgba(15,23,42,.68); border: 1px solid rgba(255,255,255,.16); color: #7dd3fc;
        -webkit-backdrop-filter: blur(12px) saturate(1.2); backdrop-filter: blur(12px) saturate(1.2);
        font-size: 14px; line-height: 1.45; box-shadow: 0 8px 24px rgba(0,0,0,.35), inset 0 1px 0 rgba(255,255,255,.06);
        -webkit-tap-highlight-color: transparent; touch-action: manipulation;
        -webkit-user-select: none; user-select: none; position: relative; overflow: hidden;
        transition: transform .12s, background .15s, border-color .15s, box-shadow .15s;
      }
      .yev-caption.show { display: inline-flex; }
      .yev-caption:hover { background: rgba(15,23,42,.8); border-color: rgba(255,255,255,.26); }
      .yev-caption.pressed { transform: scale(.97); }
      .yev-caption.holding { transform: scale(.98); }
      .yev-caption::after {
        content: ""; position: absolute; left: 0; bottom: 0; height: 2px; width: 100%;
        transform-origin: left center; transform: scaleX(var(--yev-cap-progress, 0));
        background: currentColor; opacity: 0; pointer-events: none; transition: opacity .12s;
      }
      .yev-caption.holding::after { opacity: .85; }
      .yev-caption.mode-dictate { border-color: rgba(125,211,252,.34); color: #7dd3fc; }
      .yev-caption.mode-dictate:hover { border-color: rgba(125,211,252,.55); }
      .yev-caption.mode-command { border-color: rgba(196,181,253,.42); background: rgba(24,18,46,.7); color: #c4b5fd; }
      .yev-caption.mode-command:hover { background: rgba(30,22,58,.82); border-color: rgba(196,181,253,.62); }
      .yev-wave { display: inline-flex; align-items: center; gap: 2px; height: 14px; flex: 0 0 auto; pointer-events: none; }
      .yev-wave i { display: block; width: 2.5px; height: 100%; border-radius: 2px; background: currentColor; transform-origin: center center; animation: yev-wave 1s ease-in-out infinite; }
      .yev-wave i:nth-child(1) { animation-delay: -.2s; }
      .yev-wave i:nth-child(2) { animation-delay: -.55s; }
      .yev-wave i:nth-child(3) { animation-delay: -.85s; }
      .yev-wave i:nth-child(4) { animation-delay: -.35s; }
      @keyframes yev-wave { 0%, 100% { transform: scaleY(.35); opacity: .7; } 50% { transform: scaleY(1); opacity: 1; } }
      .yev-cap-label { flex: 0 0 auto; font-size: 12px; font-weight: 700; letter-spacing: .3px; color: currentColor; pointer-events: none; white-space: nowrap; }
      .yev-cap-text {
        min-width: 0; color: #e2e8f0; font-size: 14px; line-height: 1.45; pointer-events: none;
        overflow-wrap: anywhere; word-break: break-word; display: -webkit-box;
        -webkit-line-clamp: 3; -webkit-box-orient: vertical; overflow: hidden;
      }
      .yev-cap-text.hint { color: #94a3b8; }
      .yev-cap-text.feedback { color: #86efac; font-weight: 600; }
      .yev-cap-text.warn { color: #fca5a5; font-weight: 600; }
      .yev-toast {
        position: fixed; right: 18px; bottom: calc(160px + env(safe-area-inset-bottom, 0px) + var(--yev-vv-gap, 0px));
        display: none; max-width: min(92vw, 360px);
        padding: 8px 12px; border-radius: 14px; pointer-events: none; z-index: 1;
        background: rgba(15,23,42,.82); border: 1px solid rgba(252,165,165,.42); color: #fca5a5;
        -webkit-backdrop-filter: blur(12px) saturate(1.2); backdrop-filter: blur(12px) saturate(1.2);
        font-size: 13px; font-weight: 600; line-height: 1.45;
        box-shadow: 0 8px 24px rgba(0,0,0,.35), inset 0 1px 0 rgba(255,255,255,.06);
      }
      .yev-toast.show { display: block; }
      @media (prefers-reduced-motion: reduce) {
        .yev-wave i { animation: none; transform: scaleY(.6); }
        .yev-caption, .yev-action { transition: none; }
      }
      .yev-push-box { border-top: 1px solid rgba(255,255,255,.1); padding-top: 10px; display: flex; flex-direction: column; gap: 8px; }
      .yev-push-title { font-size: 13px; font-weight: 700; color: #e2e8f0; }
      .yev-push-status { font-size: 12px; color: #94a3b8; line-height: 1.5; word-break: break-word; }
      .yev-push-count { font-size: 12px; color: #cbd5e1; line-height: 1.5; word-break: break-word; }
      .yev-push-status.ok { color: #86efac; }
      .yev-push-status.err { color: #fca5a5; }
      .yev-push-limit { font-size: 11px; color: #94a3b8; line-height: 1.5; word-break: break-word; }
      .yev-remote-box { border-top: 1px solid rgba(255,255,255,.1); padding-top: 10px; display: flex; flex-direction: column; gap: 8px; }
      .yev-remote-status { font-size: 12px; color: #94a3b8; line-height: 1.5; word-break: break-word; }
      .yev-remote-status.ok { color: #86efac; }
      .yev-remote-status.err { color: #fca5a5; }
      .yev-remote-ego { font-size: 12px; line-height: 1.5; word-break: break-word; color: #fca5a5; background: rgba(127,29,29,.35); border: 1px solid rgba(252,165,165,.45); border-radius: 10px; padding: 8px 10px; font-weight: 600; }
      .yev-remote-ego[hidden] { display: none; }
      .yev-btn.primary:disabled { background: #334155; border-color: rgba(255,255,255,.12); color: #94a3b8; opacity: .75; }
      .yev-btn.remote-prompt { background: rgba(8,145,178,.18); border-color: rgba(34,211,238,.35); color: #a5f3fc; }
      .yev-btn.remote-prompt:hover { background: rgba(8,145,178,.28); }
      .yev-btn.remote-reset { background: rgba(217,119,6,.18); border-color: rgba(251,191,36,.38); color: #fde68a; }
      .yev-btn.remote-reset:hover { background: rgba(217,119,6,.28); }
      /* 不能按時三個遠端按鈕一律同一個灰色，不保留各自的色調。 */
      .yev-remote-box .yev-btn:disabled { background: #334155; border-color: rgba(255,255,255,.12); color: #94a3b8; opacity: .75; }
      .yev-push-dialog {
        position: fixed; inset: 0; z-index: 20; display: none; align-items: center; justify-content: center;
        padding: 16px; background: rgba(2,6,23,.58); pointer-events: auto;
      }
      .yev-push-dialog.show { display: flex; }
      .yev-push-dialog-card {
        width: min(320px, 100%); display: flex; flex-direction: column; gap: 10px; padding: 14px;
        background: rgba(15,23,42,.88); border: 1px solid rgba(255,255,255,.16); border-radius: 16px;
        -webkit-backdrop-filter: blur(18px) saturate(1.2); backdrop-filter: blur(18px) saturate(1.2);
        box-shadow: 0 20px 60px rgba(0,0,0,.6);
      }
      .yev-push-dialog-title { font-size: 14px; font-weight: 700; color: #e2e8f0; line-height: 1.45; }
      .yev-push-dialog-note { font-size: 12px; color: #94a3b8; line-height: 1.5; }
      .yev-push-dialog .yev-btn { width: 100%; }
      .yev-push-dialog .yev-push-off-cancel { background: rgba(255,255,255,.05); }
      .yev-recover-box {
        display: none; align-items: center; gap: 8px; padding: 8px 10px; border-radius: 10px;
        border: 1px solid rgba(252,165,165,.35); background: rgba(127,29,29,.2);
      }
      .yev-recover-box.show { display: flex; }
      .yev-recover-label { font-size: 12px; font-weight: 600; color: #fca5a5; line-height: 1.5; }
      .yev-recover-btn {
        flex: 0 0 auto; width: 24px; height: 24px; padding: 0; display: inline-flex; align-items: center; justify-content: center;
        border-radius: 50%; border: 0; background: transparent; color: #fca5a5; cursor: pointer;
      }
      .yev-recover-btn:hover { background: rgba(252,165,165,.14); }
      .yev-recover-btn svg { width: 22px; height: 22px; display: block; }
      .yev-recover-dialog {
        position: fixed; inset: 0; z-index: 21; display: none; align-items: center; justify-content: center;
        padding: 16px; background: rgba(2,6,23,.62); pointer-events: auto;
      }
      .yev-recover-dialog.show { display: flex; }
      .yev-recover-card {
        width: min(334px, 100%); max-height: calc(100dvh - 32px); overflow-y: auto; box-sizing: border-box;
        display: flex; flex-direction: column; gap: 6px; padding: 12px;
        background: rgba(15,23,42,.9); border: 1px solid rgba(255,255,255,.16); border-radius: 16px;
        -webkit-backdrop-filter: blur(18px) saturate(1.2); backdrop-filter: blur(18px) saturate(1.2);
        box-shadow: 0 20px 60px rgba(0,0,0,.6);
      }
      .yev-recover-title { font-size: 14px; font-weight: 700; color: #e2e8f0; line-height: 1.4; }
      .yev-recover-note { font-size: 12px; color: #94a3b8; line-height: 1.45; }
      .yev-recover-step { display: flex; flex-direction: column; gap: 6px; }
      .yev-recover-step[hidden] { display: none; }
      .yev-recover-verify-frame {
        box-sizing: border-box; margin: 0 -1px; padding: 10px; border: 1px solid rgba(255,255,255,.14);
        border-radius: 10px; background: rgba(15,23,42,.55); display: flex; flex-direction: column; gap: 8px;
      }
      .yev-recover-ad {
        position: relative; width: 100%; aspect-ratio: 16 / 9; overflow: hidden; border-radius: 6px;
        background: rgba(30,41,59,.8);
      }
      .yev-recover-ad[hidden] { display: none; }
      .yev-recover-ad-img {
        display: block; width: 100%; height: 100%; object-fit: contain;
        user-select: none; -webkit-user-select: none; -webkit-user-drag: none; pointer-events: none;
      }
      .yev-recover-ad-img[hidden] { display: none; }
      .yev-recover-txt {
        display: flex; flex-direction: column; gap: 2px; box-sizing: border-box;
        padding: 8px 10px 9px; border-left: 2px solid rgba(56,189,248,.6); border-radius: 4px;
        background: rgba(2,6,23,.55); color: #94a3b8;
        font-family: ui-monospace, "Cascadia Mono", Consolas, "Microsoft JhengHei", monospace;
        font-size: 13px; line-height: 1.65; letter-spacing: .02em;
      }
      .yev-recover-txt[hidden] { display: none; }
      .yev-recover-txt-line { white-space: nowrap; }
      .yev-recover-txt-brand { color: #e2e8f0; font-weight: 700; }
      .yev-recover-slider { display: flex; flex-direction: column; gap: 4px; }
      .yev-recover-track {
        position: relative; height: 38px; border-radius: 19px; box-sizing: border-box;
        background-color: rgba(15,23,42,.85);
        background-image: repeating-linear-gradient(90deg, rgba(148,163,184,.28) 0 1px, transparent 1px 12px);
        background-position: center; background-size: 100% 14px; background-repeat: no-repeat;
        border: 1px solid rgba(148,163,184,.28); overflow: hidden; touch-action: none; user-select: none; -webkit-user-select: none;
      }
      .yev-recover-track:focus-visible { outline: 2px solid #60a5fa; outline-offset: 1px; }
      .yev-recover-track-fill {
        position: absolute; left: 0; top: 0; bottom: 0; width: 22px; border-radius: 19px 0 0 19px;
        background: linear-gradient(90deg, rgba(96,165,250,.35), rgba(96,165,250,.12)); pointer-events: none;
      }
      .yev-recover-slider[data-state="ok"] .yev-recover-track-fill { background: linear-gradient(90deg, rgba(74,222,128,.4), rgba(74,222,128,.16)); }
      .yev-recover-track-hint {
        position: absolute; inset: 0; display: flex; align-items: center; justify-content: center;
        font-size: 12px; color: #94a3b8; pointer-events: none; white-space: nowrap; padding: 0 44px;
      }
      .yev-recover-target {
        position: absolute; top: 50%; left: 0; width: 6px; height: 22px; margin-top: -11px; border-radius: 3px;
        background: #fbbf24; box-shadow: 0 0 0 2px rgba(251,191,36,.22), 0 0 10px rgba(251,191,36,.55);
        pointer-events: none; transform: translateX(-50%);
      }
      .yev-recover-target::after {
        content: ''; position: absolute; left: 50%; top: -6px; width: 1px; height: 34px; margin-left: -.5px;
        background: linear-gradient(180deg, transparent, rgba(251,191,36,.75), transparent);
      }
      .yev-recover-thumb {
        position: absolute; top: 3px; left: 0; width: 44px; height: 30px; box-sizing: border-box; border-radius: 15px;
        display: flex; align-items: center; justify-content: center; color: #0f172a; cursor: grab;
        background: linear-gradient(180deg, #f8fafc, #cbd5e1); box-shadow: 0 2px 8px rgba(0,0,0,.45), inset 0 1px 0 rgba(255,255,255,.7);
        touch-action: none; will-change: transform;
      }
      .yev-recover-thumb:active { cursor: grabbing; }
      .yev-recover-thumb svg { width: 18px; height: 18px; display: block; pointer-events: none; }
      .yev-recover-thumb .yev-recover-check { display: none; }
      .yev-recover-slider[data-state="ok"] .yev-recover-thumb { background: linear-gradient(180deg, #bbf7d0, #4ade80); color: #052e16; }
      .yev-recover-slider[data-state="ok"] .yev-recover-thumb .yev-recover-arrow { display: none; }
      .yev-recover-slider[data-state="ok"] .yev-recover-thumb .yev-recover-check { display: block; }
      .yev-recover-slider[data-state="ok"] .yev-recover-track { cursor: default; }
      .yev-recover-slider[data-state="ok"] .yev-recover-thumb { cursor: default; }
      .yev-recover-slider[data-state="busy"] .yev-recover-thumb { cursor: progress; }
      .yev-recover-slider[data-state="bad"] .yev-recover-target { background: #f87171; box-shadow: 0 0 0 2px rgba(248,113,113,.22); }
      .yev-recover-slider[data-state="bad"] .yev-recover-target::after { background: linear-gradient(180deg, transparent, rgba(248,113,113,.75), transparent); }
      .yev-recover-slider[data-state="ok"] .yev-recover-target { background: #4ade80; box-shadow: 0 0 0 2px rgba(74,222,128,.22), 0 0 10px rgba(74,222,128,.55); }
      .yev-recover-slider[data-state="ok"] .yev-recover-target::after { background: linear-gradient(180deg, transparent, rgba(74,222,128,.75), transparent); }
      .yev-recover-slider-status {
        min-height: 17px; display: flex; align-items: center; justify-content: center; gap: 4px;
        font-size: 12px; line-height: 1.4; color: #94a3b8; text-align: center;
      }
      .yev-recover-slider-status.ok { color: #86efac; font-weight: 700; }
      .yev-recover-slider-status.bad { color: #fca5a5; }
      .yev-recover-slider-status svg { width: 15px; height: 15px; display: block; flex: 0 0 auto; }
      .yev-recover-send { width: 100%; box-sizing: border-box; }
      .yev-recover-send:disabled { opacity: .45; cursor: not-allowed; }
      .yev-recover-input {
        width: 100%; box-sizing: border-box; padding: 8px 10px; border-radius: 8px; font-size: 14px;
        border: 1px solid rgba(255,255,255,.18); background: rgba(15,23,42,.85); color: #e2e8f0; outline: none;
      }
      .yev-recover-input:focus { border-color: #60a5fa; }
      .yev-recover-qr {
        display: block; width: 168px; height: 168px; margin: 2px auto 0; padding: 6px; box-sizing: border-box;
        border-radius: 10px; background: #fff; object-fit: contain; image-rendering: pixelated;
      }
      .yev-recover-qr[hidden] { display: none; }
      .yev-recover-qr-download {
        display: block; width: 100%; box-sizing: border-box; text-align: center; text-decoration: none;
      }
      .yev-recover-qr-download[hidden] { display: none; }
      .yev-recover-linkbox {
        width: 100%; box-sizing: border-box; padding: 8px 10px; border-radius: 8px; font-size: 12px; line-height: 1.5;
        border: 1px solid rgba(255,255,255,.14); background: rgba(15,23,42,.7); color: #bfdbfe;
        word-break: break-all; user-select: all; -webkit-user-select: all;
      }
      .yev-recover-msg { display: none; font-size: 12px; color: #fca5a5; line-height: 1.45; word-break: break-word; }
      .yev-recover-msg.show { display: block; }
      .yev-recover-msg.ok { color: #86efac; }
      .yev-recover-close { width: 100%; box-sizing: border-box; }
      /* Compact icon/colour legend at the bottom of the panel (11px, wraps, no horizontal scroll). */
      .yev-legend { border-top: 1px solid rgba(255,255,255,.1); padding-top: 10px; display: flex; flex-direction: column; gap: 6px; font-size: 11px; line-height: 1.45; color: #94a3b8; }
      .yev-legend-title { font-size: 11px; font-weight: 700; color: #cbd5e1; }
      .yev-legend-row { display: flex; flex-wrap: wrap; align-items: center; gap: 4px 10px; min-width: 0; }
      .yev-legend-key { color: #cbd5e1; font-weight: 600; white-space: nowrap; }
      .yev-legend-item { display: inline-flex; align-items: center; gap: 4px; white-space: nowrap; }
      .yev-lg-ball { width: 13px; height: 13px; border-radius: 50%; display: inline-flex; align-items: center; justify-content: center; flex: 0 0 auto; box-shadow: inset 0 0 0 1px rgba(255,255,255,.18); }
      .yev-lg-gray { background: linear-gradient(160deg, #cbd5e1, #94a3b8); }
      .yev-lg-dark { background: linear-gradient(160deg, #1f2937, #111827); }
      .yev-lg-red { background: linear-gradient(160deg, #ef4444, #b91c1c); }
      .yev-lg-orange { background: linear-gradient(160deg, #f97316, #c2410c); }
      .yev-lg-mic { width: 3px; height: 6px; border-radius: 2px; display: block; }
      .yev-lg-muted { background: #334155; }
      .yev-lg-blue { background: #1d4ed8; }
      .yev-lg-green { background: #166534; }
      .yev-lg-white { background: #fff; }
      .yev-lg-line { width: 4px; height: 14px; border-radius: 999px; display: inline-block; flex: 0 0 auto; }
      .yev-lg-gray-line { background: #94a3b8; }
      .yev-lg-dark-line { background: #111827; box-shadow: 0 0 0 1px rgba(255,255,255,.22); }
      .yev-lg-red-line { background: #ef4444; }
      .yev-lg-orange-line { background: #f97316; }
      .yev-lg-dot { width: 9px; height: 9px; border-radius: 50%; display: inline-block; flex: 0 0 auto; border: 1.5px solid #0f172a; box-shadow: 0 0 0 1px rgba(255,255,255,.28); }
      .yev-lg-green-dot { background: #22c55e; }
      .yev-lg-gray-dot { background: #9ca3af; }
      .yev-lg-orange-dot { background: #f59e0b; }
      .yev-lg-red-dot { background: #ef4444; }
      .yev-lg-hollow-dot { background: transparent; border-color: #e5e7eb; box-shadow: 0 0 0 1px rgba(15,23,42,.65); }
      @media (max-width: 640px) {
        .yev-launcher { right: 12px; bottom: calc(104px + env(safe-area-inset-bottom, 0px) + var(--yev-vv-gap, 0px)); width: 52px; height: 52px; }
        .yev-launcher.collapsed { right: 2px; bottom: calc(106px + env(safe-area-inset-bottom, 0px) + var(--yev-vv-gap, 0px)); width: 4px; height: 48px; }
        .yev-panel { right: 8px; bottom: calc(166px + env(safe-area-inset-bottom, 0px) + var(--yev-vv-gap, 0px)); width: calc(100vw - 16px); max-height: min(62vh, calc(var(--yev-vv-h, 100dvh) - 178px - env(safe-area-inset-top, 0px) - env(safe-area-inset-bottom, 0px))); }
        .yev-dock { right: 12px; bottom: calc(164px + env(safe-area-inset-bottom, 0px) + var(--yev-vv-gap, 0px)); max-width: calc(100vw - 24px); }
        .yev-action { padding: 5px 9px; }
      }
      /* Short viewports (phones in landscape): use the full height instead of
         anchoring above the launcher, so the panel never runs off the top edge. */
      @media (max-height: 520px) {
        .yev-panel {
          right: 8px; bottom: calc(8px + env(safe-area-inset-bottom, 0px) + var(--yev-vv-gap, 0px));
          width: min(360px, calc(100vw - 16px));
          max-height: calc(var(--yev-vv-h, 100dvh) - 16px - env(safe-area-inset-top, 0px) - env(safe-area-inset-bottom, 0px));
        }
      }
    </style>
    <div class="yev-ui">
      <button class="yev-launcher" type="button" aria-label="語音輸入" title="語音輸入（Alt+V；長按 0.6 秒開設定）"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true" draggable="false"><rect x="9" y="2.5" width="6" height="11" rx="3"></rect><path d="M5.5 11a6.5 6.5 0 0 0 13 0"></path><path d="M12 17.5V21"></path><path d="M8.5 21h7"></path></svg><span class="dot" role="img" aria-label="推播狀態"></span></button>
      <div class="yev-toast" role="status" aria-live="polite"></div>
      <div class="yev-dock">
        <div class="yev-actions" role="toolbar" aria-label="語音編輯功能" aria-hidden="true">
          <button class="yev-action" type="button" data-action="undo">恢復</button>
          <button class="yev-action" type="button" data-action="redo">取消恢復</button>
          <button class="yev-action" type="button" data-action="select-all">選取全部</button>
          <button class="yev-action" type="button" data-action="delete">刪除</button>
          <button class="yev-action" type="button" data-action="newline">換下一行</button>
          <button class="yev-action" type="button" data-action="copy">複製文字</button>
        </div>
        <div class="yev-caption mode-dictate" role="button" tabindex="0" aria-label="讀寫模式：短按切換讀寫模式與指令模式，長按 0.6 秒顯示或收起編輯按鈕" title="短按切換讀寫／指令模式；長按 0.6 秒顯示或收起編輯按鈕"><span class="yev-wave" aria-hidden="true"><i></i><i></i><i></i><i></i></span><span class="yev-cap-label">讀寫模式</span><span class="yev-cap-text hint" aria-live="polite">請開始說話…</span></div>
      </div>
      <div class="yev-panel" role="dialog" aria-label="語音輸入設定">
        <div class="yev-head">
          <div class="yev-title">語音輸入 <span class="badge">on-device</span></div>
          <button class="yev-x" type="button" aria-label="關閉">✕</button>
        </div>
        <div class="yev-body">
        <div class="yev-status">尚未啟用語音模型。</div>
        <div class="yev-preview"><span class="ph">按麥克風開始說話；停頓後文字會自動插入 OpenCode 提示詞框。</span></div>
        <div class="yev-progress">
          <div class="yev-bar"><i></i></div>
          <small class="yev-progress-text"></small>
        </div>
        <div class="yev-row yev-download-row">
          <button class="yev-btn primary grow yev-download-btn" type="button">下載語音模型（約 256 MB，只下載一次）</button>
        </div>
        <div class="yev-row yev-cancel-row">
          <button class="yev-btn red grow yev-cancel-btn" type="button">取消下載</button>
        </div>
        <div class="yev-row">
          <button class="yev-btn grow yev-import-btn" type="button">匯入模型檔（.zip）</button>
          <button class="yev-btn grow yev-export-btn" type="button">匯出模型（.zip）</button>
          <input class="yev-file" type="file" accept=".zip,application/zip" hidden>
        </div>
        <div class="yev-row">
          <select class="yev-select yev-lang" aria-label="語言"></select>
          <label class="yev-check"><input type="checkbox" class="yev-partial"> 即時預覽</label>
        </div>
        <div class="yev-row">
          <select class="yev-select yev-script" aria-label="繁體轉換"></select>
        </div>
        <div class="yev-row">
          <button class="yev-btn primary grow yev-main-btn" type="button">開始聆聽</button>
          <button class="yev-btn yev-send-btn" type="button">送出 ↵</button>
        </div>
        <div class="yev-row">
          <button class="yev-btn grow yev-update-btn" type="button">檢查語音前端更新</button>
        </div>
        <div class="yev-recover-box">
          <span class="yev-recover-label">尚未配對</span>
          <button class="yev-recover-btn" type="button" aria-label="開啟驗證碼配對" title="驗證碼配對"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" aria-hidden="true"><circle cx="12" cy="12" r="9.5"></circle><path d="M12 7.2v6.1"></path><circle cx="12" cy="17" r="1.2" fill="currentColor" stroke="none"></circle></svg></button>
        </div>
        <div class="yev-push-box">
          <div class="yev-push-title">完成通知（iPhone／瀏覽器推播）</div>
          <div class="yev-push-status">尚未檢查推播狀態。</div>
          <div class="yev-push-count" aria-live="polite">主機訂閱台數：確認中…</div>
          <div class="yev-push-limit">瀏覽器推播限制：${PUSH_LIMIT_TEXT}</div>
          <div class="yev-row">
            <button class="yev-btn primary grow yev-push-enable" type="button">訂閱推播</button>
            <button class="yev-btn yev-push-test" type="button">測試通知</button>
            <button class="yev-btn yev-push-local" type="button">本機通知測試</button>
            <button class="yev-btn red yev-push-disable" type="button">停用</button>
          </div>
        </div>
        <div class="yev-remote-box">
          <div class="yev-push-title">遠端網頁控制</div>
          <div class="yev-push-limit">使用需求：電腦必須先安裝 ego lite（ego-browser），且僅支援官方安裝程式的預設安裝位置，不接受可攜版或其他自訂路徑（已測試版本：ego lite 0.6.6.32）。可用「YehOpenCodeVoice.exe remote-control check」檢查是否已安裝。ego lite 由 Citro Labs 提供，本工具未隨附也未散布；其授權與是否可商用依 Citro Labs 官方條款為準，請自行參閱。</div>
          <div class="yev-remote-ego" hidden role="status"></div>
          <div class="yev-remote-status">尚未有 AI 提交的分頁。</div>
          <div class="yev-row">
            <button class="yev-btn remote-prompt yev-remote-prompt" type="button" title="把遠端控制提示詞填入 OpenCode 提示詞框（不會自動送出，按鈕本身不消耗 Token；使用前電腦必須先安裝 ego lite，僅支援預設安裝位置）" aria-label="填入遠端控制提示詞（請 AI 交出分頁，不會自動送出；需先安裝 ego lite）">遠端控制提示詞</button>
            <button class="yev-btn remote-reset yev-remote-reset" type="button" disabled title="AI 尚未提交分頁，無法重新調整">重新調整畫面</button>
          </div>
          <div class="yev-row">
            <button class="yev-btn primary grow yev-remote-start" type="button" disabled title="需先由 AI 提交 ego lite 分頁並準備就緒">開始遠端控制</button>
          </div>
        </div>
        <div class="yev-note">
          語音在手機／瀏覽器端以 WASM 辨識（SenseVoice int8 + Silero VAD），音訊不會上傳。<br>
          中文預設以內建 OpenCC 轉成繁體（台灣用語），可在此切換字形或保留原文。<br>
          下載模型由本工具主機提供，進度列會顯示目前下載速度與預估剩餘時間；下載中可隨時取消。下載與匯入的檔案都會以 SHA-256 驗證，版本不符或損毀會被拒絕。<br>
          模型就緒後可按「匯出模型」存成 .zip（約 256 MB）；日後清除快取或換裝置時，用「匯入模型檔」選這個 .zip 即可還原，不必重新下載。<br>
          推播：OpenCode 完成工作、執行失敗或需要你回答問題（提問／權限詢問）時，由本工具主機以 Web Push 通知已訂閱的裝置。面板會一直顯示主機目前共有幾台裝置已訂閱（不論本機是否訂閱）；iPhone 請先按分享「加入主畫面」並從主畫面開啟，再按「訂閱推播」並允許通知；若「測試通知」後手機沒顯示，先按「本機通知測試」：看得到本機通知代表手機允許顯示，問題在推播送達；看不到請到 iPhone「設定 → 通知」找到此網頁 App 開啟允許並關閉專注模式。「停用」可選擇只停用本裝置，或停用所有裝置的訂閱（含已失效的訂閱）；被停用的其他裝置下次重新整理頁面後，再按「訂閱推播」就能重新訂閱。<br>
          電腦快捷鍵：Alt+V 開始／停止聆聽、Alt+M 開啟面板。麥克風按鈕短按永遠是開始／停止聆聽（就緒時直接開始／停止；灰球且模型已在快取時會先從快取載入，變成黑色就緒後再按一次才開始聆聽；尚未下載或載入錯誤時只在畫面提示，不會開啟面板）。開啟或關閉設定面板一律長按 0.6 秒（聆聽中也行，不會停止收音）；按住後移動會跟著手指，放開後收合到畫面右側成為細線，點一下細線可展開回麥克風。收合時只顯示狀態色細線，不顯示字幕與文字，快捷鍵與長按也無效。第一次使用需長按麥克風開啟面板下載模型一次，之後存在瀏覽器快取。<br>
          聆聽時的字幕膠囊：短按切換「讀寫模式」與「指令模式」（不中斷收音，切換時清掉當下正在聽的那句）；長按 0.6 秒在膠囊上方顯示或收起六顆編輯按鈕（固定三欄兩排：上排「恢復、取消恢復、選取全部」，下排「刪除、換下一行、複製文字」）。停止聆聽或收合細線時按鈕先隱藏；只要沒有再長按收起，重新按麥克風開始聆聽時會自動再顯示（記憶存在瀏覽器，重新整理頁面也有效）。讀寫模式只把語音當文字插入，不會執行指令；指令模式只比對指令、不插入文字，聽不懂會顯示「沒有這個指令」。指令清單與別名見 README／使用說明。
        </div>
        <div class="yev-legend" role="group" aria-label="圖示與顏色圖例">
          <div class="yev-legend-title">圖示與顏色</div>
          <div class="yev-legend-row" role="group" aria-label="大圓球與麥克風顏色">
            <span class="yev-legend-key">大圓球＋麥克風</span>
            <span class="yev-legend-item" aria-label="灰球配深灰藍麥克風：尚未下載模型或檢查中"><span class="yev-lg-ball yev-lg-gray" aria-hidden="true"><span class="yev-lg-mic yev-lg-muted"></span></span>未下載／檢查中</span>
            <span class="yev-legend-item" aria-label="灰球配藍麥克風：模型下載中"><span class="yev-lg-ball yev-lg-gray" aria-hidden="true"><span class="yev-lg-mic yev-lg-blue"></span></span>下載中</span>
            <span class="yev-legend-item" aria-label="灰球配綠麥克風：模型初始化中"><span class="yev-lg-ball yev-lg-gray" aria-hidden="true"><span class="yev-lg-mic yev-lg-green"></span></span>初始化中</span>
            <span class="yev-legend-item" aria-label="深色球配白麥克風：就緒"><span class="yev-lg-ball yev-lg-dark" aria-hidden="true"><span class="yev-lg-mic yev-lg-white"></span></span>就緒</span>
            <span class="yev-legend-item" aria-label="紅球配白麥克風：聆聽中"><span class="yev-lg-ball yev-lg-red" aria-hidden="true"><span class="yev-lg-mic yev-lg-white"></span></span>聆聽中</span>
            <span class="yev-legend-item" aria-label="橘球配白麥克風：說話中"><span class="yev-lg-ball yev-lg-orange" aria-hidden="true"><span class="yev-lg-mic yev-lg-white"></span></span>說話中</span>
          </div>
          <div class="yev-legend-row" role="group" aria-label="收合細線顏色">
            <span class="yev-legend-key">收合細線</span>
            <span class="yev-legend-item" aria-label="灰色細線：尚未就緒"><span class="yev-lg-line yev-lg-gray-line" aria-hidden="true"></span>未就緒</span>
            <span class="yev-legend-item" aria-label="深色近黑細線：就緒"><span class="yev-lg-line yev-lg-dark-line" aria-hidden="true"></span>就緒</span>
            <span class="yev-legend-item" aria-label="紅色細線：聆聽中"><span class="yev-lg-line yev-lg-red-line" aria-hidden="true"></span>聆聽中</span>
            <span class="yev-legend-item" aria-label="橘色細線：說話中"><span class="yev-lg-line yev-lg-orange-line" aria-hidden="true"></span>說話中</span>
          </div>
          <div class="yev-legend-row" role="group" aria-label="右上圓點顏色（推播訂閱）">
            <span class="yev-legend-key">右上圓點</span>
            <span class="yev-legend-item" aria-label="綠色圓點：已訂閱"><span class="yev-lg-dot yev-lg-green-dot" aria-hidden="true"></span>已訂閱</span>
            <span class="yev-legend-item" aria-label="灰色圓點：未訂閱"><span class="yev-lg-dot yev-lg-gray-dot" aria-hidden="true"></span>未訂閱</span>
            <span class="yev-legend-item" aria-label="橘色圓點：已自動停用"><span class="yev-lg-dot yev-lg-orange-dot" aria-hidden="true"></span>已自動停用</span>
            <span class="yev-legend-item" aria-label="紅色圓點：通知權限被封鎖"><span class="yev-lg-dot yev-lg-red-dot" aria-hidden="true"></span>通知權限被封鎖</span>
            <span class="yev-legend-item" aria-label="灰色空心圓點：狀態無法確認"><span class="yev-lg-dot yev-lg-hollow-dot" aria-hidden="true"></span>狀態未知</span>
          </div>
        </div>
        </div>
      </div>
      <div class="yev-push-dialog" role="dialog" aria-modal="true" aria-label="停用推播訂閱">
        <div class="yev-push-dialog-card">
          <div class="yev-push-dialog-title">要停用哪些裝置的推播訂閱？</div>
          <div class="yev-push-dialog-note">停用後這些裝置就不再收到完成通知，需要時再按「訂閱推播」重新訂閱。</div>
          <button class="yev-btn red yev-push-off-device" type="button">停用本裝置訂閱</button>
          <button class="yev-btn red yev-push-off-all" type="button">停用所有裝置訂閱</button>
          <button class="yev-btn yev-push-off-cancel" type="button">返回</button>
        </div>
      </div>
      <div class="yev-recover-dialog" role="dialog" aria-modal="true" aria-label="驗證碼配對">
        <div class="yev-recover-card">
          <div class="yev-recover-title">驗證碼配對</div>
          <div class="yev-recover-step" data-step="verify">
            <div class="yev-recover-note">完成下方滑桿驗證後，才可發送 6 位數驗證碼到私人 Discord 頻道。</div>
            <div class="yev-recover-verify-frame">
              <div class="yev-recover-ad" hidden>
                <img class="yev-recover-ad-img" alt="廣告" draggable="false" decoding="async" hidden>
              </div>
              <div class="yev-recover-txt" hidden>
                <div class="yev-recover-txt-line yev-recover-txt-brand">&gt; YehOpenCodeVoice</div>
                <div class="yev-recover-txt-line">&gt; 作者：HsiupoYeh</div>
              </div>
              <div class="yev-recover-slider" data-state="idle">
                <div class="yev-recover-track" role="slider" tabindex="0" aria-label="拖曳滑桿完成驗證" aria-valuemin="0" aria-valuemax="1000" aria-valuenow="0">
                  <div class="yev-recover-track-fill"></div>
                  <div class="yev-recover-target"></div>
                  <div class="yev-recover-track-hint">拖曳滑桿完成驗證</div>
                  <div class="yev-recover-thumb">
                    <svg class="yev-recover-arrow" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.4" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M9 6l6 6-6 6"></path></svg>
                    <svg class="yev-recover-check" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M5 12.5l4.5 4.5L19 7.5"></path></svg>
                  </div>
                </div>
                <div class="yev-recover-slider-status" role="status" aria-live="polite"></div>
              </div>
            </div>
            <button class="yev-btn primary yev-recover-send" type="button" disabled>發送驗證碼</button>
          </div>
          <div class="yev-recover-step" data-step="code" hidden>
            <div class="yev-recover-note">驗證碼已寄出到 Discord，請查看私人頻道（5 分鐘內有效），再輸入 6 位數驗證碼：</div>
            <input class="yev-recover-input yev-recover-code" type="text" inputmode="numeric" maxlength="6" autocomplete="one-time-code" placeholder="6 位數驗證碼">
            <button class="yev-btn primary yev-recover-verify" type="button">驗證並取得配對連結</button>
          </div>
          <div class="yev-recover-step" data-step="link" hidden>
            <div class="yev-recover-note">配對連結與 QR Code（約 5 分鐘內有效、限用一次）：</div>
            <img class="yev-recover-qr" alt="配對連結 QR Code" width="168" height="168" hidden>
            <div class="yev-recover-linkbox"></div>
            <div class="yev-row">
              <button class="yev-btn primary grow yev-recover-copy" type="button">複製連結</button>
              <button class="yev-btn grow yev-recover-open" type="button">開啟連結</button>
            </div>
            <a class="yev-btn yev-recover-qr-download" download="YehOpenCodeVoice-配對QR.png" hidden>下載 QR Code 原圖（PNG）</a>
          </div>
          <div class="yev-recover-msg" role="status" aria-live="polite"></div>
          <button class="yev-btn yev-recover-close" type="button">關閉</button>
        </div>
      </div>
    </div>
  `;

  const $ = (sel) => shadow.querySelector(sel);
  const launcher = $('.yev-launcher');
  const launcherDot = $('.yev-launcher .dot');
  const toast = $('.yev-toast');
  const panel = $('.yev-panel');
  const dock = $('.yev-dock');
  const caption = $('.yev-caption');
  const capLabel = $('.yev-cap-label');
  const capText = $('.yev-cap-text');
  const actionsEl = $('.yev-actions');
  const actionBtns = [...shadow.querySelectorAll('.yev-action')];
  const statusEl = $('.yev-status');
  const previewEl = $('.yev-preview');
  const progressBox = $('.yev-progress');
  const progressBar = $('.yev-bar');
  const progressFill = $('.yev-bar > i');
  const progressText = $('.yev-progress-text');
  const downloadRow = $('.yev-download-row');
  const downloadBtn = $('.yev-download-btn');
  const cancelRow = $('.yev-cancel-row');
  const cancelBtn = $('.yev-cancel-btn');
  const importBtn = $('.yev-import-btn');
  const exportBtn = $('.yev-export-btn');
  const fileInput = $('.yev-file');
  const langSel = $('.yev-lang');
  const scriptSel = $('.yev-script');
  const partialChk = $('.yev-partial');
  const mainBtn = $('.yev-main-btn');
  const sendBtn = $('.yev-send-btn');
  const updateBtn = $('.yev-update-btn');
  const closeBtn = $('.yev-x');
  const pushStatusEl = $('.yev-push-status');
  const pushCountEl = $('.yev-push-count');
  const pushEnableBtn = $('.yev-push-enable');
  const pushTestBtn = $('.yev-push-test');
  const pushLocalBtn = $('.yev-push-local');
  const pushDisableBtn = $('.yev-push-disable');
  const remoteStatusEl = $('.yev-remote-status');
  const remoteEgoEl = $('.yev-remote-ego');
  const remotePromptBtn = $('.yev-remote-prompt');
  const remoteResetBtn = $('.yev-remote-reset');
  const remoteStartBtn = $('.yev-remote-start');
  const pushDialog = $('.yev-push-dialog');
  const pushOffDeviceBtn = $('.yev-push-off-device');
  const pushOffAllBtn = $('.yev-push-off-all');
  const pushOffCancelBtn = $('.yev-push-off-cancel');
  const recoverBox = $('.yev-recover-box');
  const recoverOpenBtn = $('.yev-recover-btn');
  const recoverDialog = $('.yev-recover-dialog');
  const recoverSteps = [...shadow.querySelectorAll('.yev-recover-step')];
  const recoverAd = $('.yev-recover-ad');
  const recoverAdImg = $('.yev-recover-ad-img');
  const recoverTxt = $('.yev-recover-txt');
  const recoverSlider = $('.yev-recover-slider');
  const recoverTrack = $('.yev-recover-track');
  const recoverTrackFill = $('.yev-recover-track-fill');
  const recoverTarget = $('.yev-recover-target');
  const recoverThumb = $('.yev-recover-thumb');
  const recoverSliderStatus = $('.yev-recover-slider-status');
  const recoverSendBtn = $('.yev-recover-send');
  const recoverCode = $('.yev-recover-code');
  const recoverVerifyBtn = $('.yev-recover-verify');
  const recoverLinkBox = $('.yev-recover-linkbox');
  const recoverQR = $('.yev-recover-qr');
  const recoverQRDownload = $('.yev-recover-qr-download');
  const recoverCopyBtn = $('.yev-recover-copy');
  const recoverLinkOpenBtn = $('.yev-recover-open');
  const recoverMsg = $('.yev-recover-msg');
  const recoverCloseBtn = $('.yev-recover-close');

  function openPushDisableDialog() {
    if (!pushDialog || pushBusy) return;
    pushDialog.classList.add('show');
    try { pushOffCancelBtn.focus({ preventScroll: true }); } catch (_) {}
  }
  function closePushDisableDialog() {
    if (!pushDialog) return;
    pushDialog.classList.remove('show');
  }

  for (const [value, label] of LANG_LABELS) {
    const opt = document.createElement('option');
    opt.value = value;
    opt.textContent = label;
    langSel.appendChild(opt);
  }
  for (const [value, label] of SCRIPT_LABELS) {
    const opt = document.createElement('option');
    opt.value = value;
    opt.textContent = label;
    scriptSel.appendChild(opt);
  }
  langSel.value = settings.language;
  if (!SCRIPT_LABELS.some(([value]) => value === settings.script)) settings.script = 'twp';
  scriptSel.value = settings.script;
  partialChk.checked = !!settings.partial;

  // ---------- OpenCC (Simplified -> Traditional) ----------
  // opencc-js is embedded and served from /__voice/ so conversion works
  // offline after the first page load; no external CDN or server round-trip.
  let openccPromise = null;
  let openccConverter = null;
  let openccMode = '';

  function ensureOpenCC() {
    if (window.OpenCC && typeof window.OpenCC.Converter === 'function') return Promise.resolve(window.OpenCC);
    if (openccPromise) return openccPromise;
    openccPromise = new Promise((resolve, reject) => {
      const s = document.createElement('script');
      s.src = OPENCC_URL;
      s.async = true;
      s.onload = () => {
        if (window.OpenCC && typeof window.OpenCC.Converter === 'function') resolve(window.OpenCC);
        else { openccPromise = null; reject(new Error('OpenCC 初始化失敗')); }
      };
      s.onerror = () => { openccPromise = null; workerLogs.push('OpenCC 載入失敗：' + OPENCC_URL); reject(new Error('OpenCC 載入失敗')); };
      (document.head || document.documentElement).appendChild(s);
    });
    return openccPromise;
  }

  function convertText(text) {
    const s = text || '';
    const mode = settings.script || 'twp';
    if (!s || mode === 'off') return s;
    const O = window.OpenCC;
    if (!O || typeof O.Converter !== 'function') return s;
    if (!openccConverter || openccMode !== mode) {
      try {
        openccConverter = O.Converter({ from: 'cn', to: mode });
        openccMode = mode;
      } catch (err) {
        workerLogs.push('OpenCC 轉換器建立失敗：' + (err && err.message ? err.message : err));
        return s;
      }
    }
    try { return openccConverter(s); } catch (err) { return s; }
  }

  function mount() {
    if (!document.body) { setTimeout(mount, 100); return; }
    document.body.appendChild(host);
  }

  // ---------- OpenCode prompt integration ----------
  // OpenCode 2.4.x web uses a contenteditable composer
  // (<div data-component="composer-editor" role="textbox">). Older builds
  // used a textarea[aria-multiline="true"]; support both.
  function isTextControl(el) {
    return !!el && (el.tagName === 'TEXTAREA' || el.tagName === 'INPUT');
  }

  // OpenCode 2.6.x renders the whole UI into a Rune WASM canvas. Its
  // accessibility layer ([data-rune-a11y]) mirrors the composer as a plain
  // role="textbox" div, and clicking that spot makes the app focus a hidden
  // body-level <textarea> that acts as the real prompt editor: its value and
  // selection mirror the composer, and input events typed into it are
  // forwarded to the app. Once focused it behaves exactly like a normal
  // textarea, so all textarea code paths below keep working.
  function runeA11yRoot() {
    return document.querySelector('[data-rune-a11y]');
  }
  function runeComposerBox() {
    const root = runeA11yRoot();
    if (!root) return null;
    return root.querySelector('#composer [role="textbox"]')
      || root.querySelector('[role="textbox"][aria-multiline="true"]');
  }
  function runeComposerLabel() {
    const box = runeComposerBox();
    if (box) return box.getAttribute('aria-label') || '';
    const form = document.querySelector('[data-rune-a11y] #composer[role="form"]');
    return form ? (form.getAttribute('aria-label') || '') : '';
  }
  function runePromptMirror() {
    if (!runeA11yRoot()) return null;
    const ae = document.activeElement;
    if (!ae || ae.tagName !== 'TEXTAREA' || ae.hasAttribute('inert')) return null;
    const label = ae.getAttribute('aria-label') || '';
    const composerLabel = runeComposerLabel();
    return composerLabel && label === composerLabel ? ae : null;
  }
  // Dispatch a mouse/pointer click on the canvas point that draws the Rune
  // composer. The Rune host reads offsetX/offsetY from the event, so define
  // them explicitly (synthetic events would otherwise report 0,0) and use
  // pointerId 1 like a real primary mouse press.
  function clickRuneComposer() {
    const box = runeComposerBox();
    if (!box) return null;
    const r = box.getBoundingClientRect();
    if (!r.width || !r.height) return null;
    const y = Math.max(1, Math.min(window.innerHeight - 1, r.top + r.height / 2));
    const xs = [
      r.left + r.width / 2,
      r.left + r.width * 0.25,
      r.left + r.width * 0.75,
      r.left + Math.min(24, r.width / 2),
    ];
    let hit = null, x = 0;
    for (const cx of xs) {
      const px = Math.max(1, Math.min(window.innerWidth - 1, cx));
      const el = document.elementFromPoint(px, y);
      if (!el || el.closest('#__yev-root') || host.contains(el)) continue;
      hit = el; x = px; break;
    }
    if (!hit) return null;
    const pointer = (type, buttons) => {
      const e = new PointerEvent(type, {
        bubbles: true, cancelable: true, composed: true,
        clientX: x, clientY: y, screenX: x, screenY: y,
        button: 0, buttons, pointerId: 1, pointerType: 'mouse', isPrimary: true,
        width: 1, height: 1, pressure: buttons ? 0.5 : 0,
      });
      try {
        Object.defineProperty(e, 'offsetX', { value: x });
        Object.defineProperty(e, 'offsetY', { value: y });
        Object.defineProperty(e, 'pageX', { value: x });
        Object.defineProperty(e, 'pageY', { value: y });
      } catch (_) {}
      return e;
    };
    const mouse = (type, buttons, detail) => new MouseEvent(type, {
      bubbles: true, cancelable: true, composed: true,
      clientX: x, clientY: y, screenX: x, screenY: y,
      button: 0, buttons, detail: detail || 0,
    });
    try {
      hit.dispatchEvent(pointer('pointerdown', 1));
      hit.dispatchEvent(mouse('mousedown', 1));
      hit.dispatchEvent(pointer('pointerup', 0));
      hit.dispatchEvent(mouse('mouseup', 0));
      hit.dispatchEvent(mouse('click', 0, 1));
    } catch (_) {}
    return runePromptMirror();
  }

  function promptTarget() {
    return document.querySelector('[data-component="composer-editor"][contenteditable="true"]')
      || document.querySelector('[contenteditable="true"][role="textbox"][aria-multiline="true"]')
      || document.querySelector('textarea[aria-multiline="true"]')
      || runePromptMirror();
  }

  function isRuneA11yBox(el) {
    return !!el && el.nodeType === 1 && !!el.closest && !!el.closest('[data-rune-a11y]') && el.getAttribute('role') === 'textbox';
  }

  function editorText(el) {
    if (!el) return '';
    if (isTextControl(el)) return el.value || '';
    // Rune's accessibility textbox exposes the prompt text as plain text
    // while the composer is not focused (the hidden textarea is parked).
    if (isRuneA11yBox(el)) return el.textContent || '';
    const tc = el.textContent || '';
    if (!tc) return '';
    try {
      let t = buildEditorModel(el).text;
      // A trailing empty block (e.g. <div><br></div> left by insertText('\n'))
      // is the caret's placeholder line, not an extra paragraph.
      const last = el.lastElementChild;
      if (last && isBlockNode(last) && !(last.textContent || '') && t.endsWith('\n')) {
        t = t.slice(0, -1);
      }
      return t;
    } catch (_) {
      return (typeof el.innerText === 'string' ? el.innerText : tc) || '';
    }
  }

  function ensurePrompt() {
    let target = promptTarget();
    if (target) return target;
    // OpenCode 2.6.x Rune canvas: click the composer spot so the app focuses
    // its hidden textarea (synchronous in practice), then continue with the
    // normal textarea paths. Never fall through to the legacy mirror click on
    // this app: its hidden textarea sits at 0,0 rather than over the composer.
    if (runeA11yRoot()) return clickRuneComposer();
    // Legacy OpenCode web (textarea mirror over a canvas): click the canvas at
    // the mirror's location to activate the real textarea.
    const mirrors = [...document.querySelectorAll('body > textarea, textarea[tabindex="-1"]')];
    const mirror = mirrors.find((t) => t.getAttribute('aria-label') !== 'Password input');
    if (!mirror) return null;
    const r = mirror.getBoundingClientRect();
    if (!r.width && !r.height) return null;
    const x = Math.max(1, Math.min(window.innerWidth - 1, r.left + Math.max(4, r.width / 2)));
    const y = Math.max(1, Math.min(window.innerHeight - 1, r.top + r.height / 2));
    const hit = document.elementFromPoint(x, y);
    if (!hit || hit.closest('#__yev-root') || host.contains(hit)) return null;
    const base = {
      bubbles: true, cancelable: true, composed: true,
      clientX: x, clientY: y, screenX: x, screenY: y,
      button: 0, buttons: 1, pointerId: 1, pointerType: 'mouse', isPrimary: true,
    };
    try {
      hit.dispatchEvent(new PointerEvent('pointerdown', base));
      hit.dispatchEvent(new MouseEvent('mousedown', base));
      hit.dispatchEvent(new PointerEvent('pointerup', Object.assign({}, base, { buttons: 0 })));
      hit.dispatchEvent(new MouseEvent('mouseup', Object.assign({}, base, { buttons: 0 })));
      hit.dispatchEvent(new MouseEvent('click', Object.assign({}, base, { buttons: 0, detail: 1 })));
    } catch (_) {}
    return promptTarget();
  }

  function caretInside(el) {
    const sel = window.getSelection && window.getSelection();
    if (!sel || !sel.rangeCount) return false;
    const r = sel.getRangeAt(0);
    return !!r && el.contains(r.startContainer) && el.contains(r.endContainer);
  }

  function placeCaretAtEnd(el) {
    try {
      const sel = window.getSelection && window.getSelection();
      if (!sel) return;
      const range = document.createRange();
      range.selectNodeContents(el);
      range.collapse(false);
      sel.removeAllRanges();
      sel.addRange(range);
    } catch (_) {}
  }

  // ---------- iPhone soft-keyboard viewport handling ----------
  // On iOS (including home-screen PWAs) the software keyboard shrinks the
  // visual viewport but not the layout viewport, so our fixed floating
  // controls would stay at the bottom behind the keyboard. Only those
  // controls are lifted above the keyboard through CSS variables; the
  // OpenCode page and composer are never moved from JS — the browser's
  // native focus scrolling brings the composer into view.
  function viewportMetrics() {
    const vv = window.visualViewport;
    const ih = window.innerHeight || document.documentElement.clientHeight || 0;
    const vh = vv ? vv.height : ih;
    const top = vv ? (vv.offsetTop || 0) : 0;
    return {
      ih, vh, top,
      bottom: top + vh,
      gap: Math.max(0, ih - vh - top),
      occlusion: Math.max(0, ih - vh),
    };
  }

  function syncKeyboardViewport() {
    const m = viewportMetrics();
    try {
      host.style.setProperty('--yev-vv-gap', Math.round(m.gap) + 'px');
      host.style.setProperty('--yev-vv-h', Math.round(m.vh) + 'px');
    } catch (_) {}
  }

  function focusEditor(el) {
    const wasActive = document.activeElement === el;
    if (!wasActive) {
      // Plain focus without preventScroll: let the native keyboard bring the
      // composer into view by itself; never push the OpenCode page from JS.
      try { el.focus(); } catch (_) { try { el.focus({ preventScroll: true }); } catch (__) {} }
    }
    if (!isTextControl(el) && (!wasActive || !caretInside(el))) placeCaretAtEnd(el);
  }

  function textBeforeCaret(el) {
    if (isTextControl(el)) {
      const before = el.value || '';
      const pos = typeof el.selectionStart === 'number' ? el.selectionStart : before.length;
      return before.slice(0, Math.max(0, Math.min(before.length, pos)));
    }
    try {
      const sel = window.getSelection && window.getSelection();
      if (sel && sel.rangeCount) {
        const r = sel.getRangeAt(0);
        if (r.collapsed && el.contains(r.startContainer)) {
          const pre = r.cloneRange();
          pre.selectNodeContents(el);
          pre.setEnd(r.endContainer, r.endOffset);
          return pre.toString();
        }
      }
    } catch (_) {}
    return editorText(el);
  }

  function insertIntoTextControl(el, text, before) {
    let start = typeof el.selectionStart === 'number' ? el.selectionStart : before.length;
    let end = typeof el.selectionEnd === 'number' ? el.selectionEnd : start;
    if (start < 0 || start > before.length) start = before.length;
    if (end < start || end > before.length) end = start;
    if (start === end && start > 0 && /[A-Za-z0-9]$/.test(before[start - 1]) && /^[A-Za-z0-9]/.test(text)) {
      text = ' ' + text;
    }
    try { el.setSelectionRange(start, end); } catch (_) {}
    let ok = false;
    try { ok = document.execCommand('insertText', false, text); } catch (_) { ok = false; }
    if (!ok || el.value === before) {
      try {
        const setter = Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, 'value').set;
        setter.call(el, before.slice(0, start) + text + before.slice(end));
        el.dispatchEvent(new InputEvent('input', { bubbles: true, cancelable: false, inputType: 'insertText', data: text }));
        try { el.setSelectionRange(start + text.length, start + text.length); } catch (_) {}
        ok = el.value !== before;
      } catch (_) { ok = false; }
    }
    return ok && el.value !== before;
  }

  function insertIntoContentEditable(el, text, before) {
    const sel = window.getSelection && window.getSelection();
    let collapsedAtCaret = false;
    try {
      if (sel && sel.rangeCount) {
        const r = sel.getRangeAt(0);
        collapsedAtCaret = r.collapsed && el.contains(r.startContainer);
      }
    } catch (_) {}
    const prefix = textBeforeCaret(el);
    if (collapsedAtCaret && prefix && /[A-Za-z0-9]$/.test(prefix) && /^[A-Za-z0-9]/.test(text)) {
      text = ' ' + text;
    }
    let ok = false;
    try { ok = document.execCommand('insertText', false, text); } catch (_) { ok = false; }
    if (ok && editorText(el) !== before) return true;

    // Fallback: insert a text node at the caret and notify listeners.
    try {
      let range = null;
      if (sel && sel.rangeCount) {
        const r = sel.getRangeAt(0);
        if (el.contains(r.startContainer) && el.contains(r.endContainer)) range = r;
      }
      if (!range) {
        range = document.createRange();
        range.selectNodeContents(el);
        range.collapse(false);
      }
      range.deleteContents();
      const node = document.createTextNode(text);
      range.insertNode(node);
      const afterRange = document.createRange();
      afterRange.setStartAfter(node);
      afterRange.collapse(true);
      if (sel) { sel.removeAllRanges(); sel.addRange(afterRange); }
      el.dispatchEvent(new InputEvent('input', { bubbles: true, composed: true, inputType: 'insertText', data: text }));
      if (editorText(el) !== before) return true;
    } catch (_) {}

    // Last resort: append raw text so dictation is never silently lost.
    try {
      el.appendChild(document.createTextNode(text));
      el.dispatchEvent(new InputEvent('input', { bubbles: true, composed: true, inputType: 'insertText', data: text }));
    } catch (_) {}
    return editorText(el) !== before;
  }

  function insertIntoPrompt(text) {
    if (!text) return true;
    const el = ensurePrompt();
    if (!el) return false;
    focusEditor(el);
    const before = editorText(el);
    if (isTextControl(el)) return insertIntoTextControl(el, text, before);
    return insertIntoContentEditable(el, text, before);
  }

  // ---------- prompt editor: selection, snapshots & edit history ----------
  // Editing actions (voice commands, floating buttons) share a snapshot history
  // of the prompt editor's text and selection so every change can be undone
  // and redone (恢復／取消恢復).
  function selectAllEditor(el) {
    if (isTextControl(el)) {
      focusEditor(el);
      try { el.select(); } catch (_) {}
      if (typeof el.setSelectionRange === 'function') {
        try { el.setSelectionRange(0, (el.value || '').length); } catch (_) {}
      }
      return;
    }
    focusEditor(el);
    const sel = window.getSelection && window.getSelection();
    if (!sel) return;
    try {
      const range = document.createRange();
      range.selectNodeContents(el);
      sel.removeAllRanges();
      sel.addRange(range);
    } catch (_) {}
  }

  // Text model for contenteditable: converts between DOM boundary points and
  // offsets in the editor's rendered text (editorText / innerText), so
  // selections and snapshot carets survive hard line breaks (<div>/<br>).
  const BLOCK_TAGS = { DIV: 1, P: 1, LI: 1, UL: 1, OL: 1, PRE: 1, BLOCKQUOTE: 1, SECTION: 1, ARTICLE: 1, HEADER: 1, FOOTER: 1, TABLE: 1, TR: 1, H1: 1, H2: 1, H3: 1, H4: 1, H5: 1, H6: 1 };
  function isBlockNode(n) { return !!n && n.nodeType === 1 && !!BLOCK_TAGS[n.tagName]; }
  function buildEditorModel(root) {
    const parts = [];
    const tokens = [];
    const tokenByNode = new Map();
    const boundsByEl = new Map();
    const startByNode = new Map();
    let len = 0;
    let lastChar = '';
    function append(s) {
      if (!s) return;
      parts.push(s);
      len += s.length;
      lastChar = s[s.length - 1];
    }
    function walk(node, isRoot) {
      if (node.nodeType === 3) {
        const v = node.nodeValue || '';
        if (!v) return;
        const tok = { node, start: len, end: len + v.length };
        tokens.push(tok);
        tokenByNode.set(node, tok);
        append(v);
        return;
      }
      if (node.nodeType !== 1) return;
      if (node.tagName === 'BR') {
        const tok = { br: node, start: len, end: len + 1 };
        tokens.push(tok);
        tokenByNode.set(node, tok);
        append('\n');
        return;
      }
      const block = !isRoot && isBlockNode(node);
      if (block && len > 0 && lastChar !== '\n') append('\n');
      startByNode.set(node, len);
      const kids = node.childNodes;
      const bounds = new Array(kids.length + 1);
      for (let i = 0; i < kids.length; i++) {
        const k = kids[i];
        const before = len;
        walk(k, false);
        if (k.nodeType === 1 && startByNode.has(k)) bounds[i] = startByNode.get(k);
        else bounds[i] = before;
        if (isBlockNode(k) && i < kids.length - 1 && lastChar !== '\n') append('\n');
      }
      bounds[kids.length] = len;
      boundsByEl.set(node, bounds);
    }
    walk(root, true);
    return { text: parts.join(''), tokens, tokenByNode, boundsByEl };
  }
  function modelPointToOffset(model, node, offset) {
    if (!node) return null;
    if (node.nodeType === 3) {
      const tok = model.tokenByNode.get(node);
      if (tok) return tok.start + Math.max(0, Math.min(node.nodeValue.length, offset));
      return null;
    }
    if (node.nodeType === 1) {
      if (node.tagName === 'BR') {
        const tok = model.tokenByNode.get(node);
        if (tok) return offset > 0 ? tok.end : tok.start;
      }
      const bounds = model.boundsByEl.get(node);
      if (bounds) {
        const i = Math.max(0, Math.min(bounds.length - 1, offset));
        return bounds[i];
      }
    }
    return null;
  }
  function modelOffsetToPoint(model, root, offset) {
    const total = model.text.length;
    const off = Math.max(0, Math.min(total, offset));
    for (const tok of model.tokens) {
      if (tok.node) {
        if (off >= tok.start && off <= tok.end) return { node: tok.node, offset: off - tok.start };
      } else if (tok.br) {
        const parent = tok.br.parentNode || root;
        let idx = 0;
        try { idx = Array.prototype.indexOf.call(parent.childNodes, tok.br); } catch (_) { idx = 0; }
        if (off === tok.start) return { node: parent, offset: idx };
        if (off === tok.end) return { node: parent, offset: idx + 1 };
      }
    }
    const last = model.tokens.length ? model.tokens[model.tokens.length - 1] : null;
    if (last) {
      if (last.node) return { node: last.node, offset: last.node.nodeValue.length };
      const parent = last.br.parentNode || root;
      const idx = Array.prototype.indexOf.call(parent.childNodes, last.br);
      return { node: parent, offset: idx + 1 };
    }
    return { node: root, offset: 0 };
  }

  function readSelection(el) {
    if (!el) return { start: null, end: null, text: '' };
    if (isTextControl(el)) {
      const v = el.value || '';
      const rawStart = typeof el.selectionStart === 'number' ? el.selectionStart : v.length;
      const rawEnd = typeof el.selectionEnd === 'number' ? el.selectionEnd : rawStart;
      const start = Math.max(0, Math.min(v.length, rawStart));
      const end = Math.max(start, Math.min(v.length, rawEnd));
      return { start, end, text: v.slice(start, end) };
    }
    const sel = window.getSelection && window.getSelection();
    if (sel && sel.rangeCount) {
      const r = sel.getRangeAt(0);
      if (el.contains(r.startContainer) && el.contains(r.endContainer)) {
        try {
          const model = buildEditorModel(el);
          let start = modelPointToOffset(model, r.startContainer, r.startOffset);
          let end = modelPointToOffset(model, r.endContainer, r.endOffset);
          const text = editorText(el);
          if (start === null || end === null) {
            // Fallback: legacy Range-based offset (ignores block line breaks).
            const pre = document.createRange();
            pre.selectNodeContents(el);
            pre.setEnd(r.startContainer, r.startOffset);
            start = Math.min(text.length, pre.toString().length);
            end = Math.min(text.length, Math.max(start, start + r.toString().length));
          }
          if (end < start) { const t = start; start = end; end = t; }
          start = Math.max(0, Math.min(text.length, start));
          end = Math.max(start, Math.min(text.length, end));
          return { start, end, text: text.slice(start, end) };
        } catch (_) { return { start: null, end: null, text: '' }; }
      }
    }
    return { start: null, end: null, text: '' };
  }

  function snapshotNow(el) {
    el = el || promptTarget();
    if (!el) return null;
    const sel = readSelection(el);
    return { text: editorText(el), selStart: sel.start, selEnd: sel.end, kind: '' };
  }
  function cloneSnap(s) {
    return s ? { text: s.text, selStart: s.selStart, selEnd: s.selEnd } : null;
  }
  function sameSnapshot(a, b) {
    return !!a && !!b && a.text === b.text && a.selStart === b.selStart && a.selEnd === b.selEnd;
  }
  function resetHistory() {
    history = [];
    historyIndex = -1;
    voiceStack = [];
  }
  function pushHistory(snap, kind) {
    if (!snap) return null;
    if (historyIndex < history.length - 1) history = history.slice(0, historyIndex + 1);
    snap.kind = kind || '';
    snap.voices = voiceStack.slice();
    history.push(snap);
    if (history.length > HISTORY_MAX) history.splice(0, history.length - HISTORY_MAX);
    historyIndex = history.length - 1;
    return snap;
  }
  function restoreVoicesFromHistory() {
    const snap = history[historyIndex];
    voiceStack = snap && snap.voices ? snap.voices.slice() : [];
  }
  function syncHistoryBase() {
    const snap = snapshotNow();
    if (!snap) return null;
    if (historyIndex < 0 || !sameSnapshot(history[historyIndex], snap)) pushHistory(snap, 'base');
    return snap;
  }
  function commitHistory(kind) {
    const snap = snapshotNow();
    if (!snap) return null;
    if (historyIndex >= 0 && sameSnapshot(history[historyIndex], snap)) return history[historyIndex];
    return pushHistory(snap, kind);
  }
  function diffInsertedSpan(beforeText, afterText) {
    const a = beforeText || '', b = afterText || '';
    if (a === b) return null;
    let p = 0;
    const maxP = Math.min(a.length, b.length);
    while (p < maxP && a.charCodeAt(p) === b.charCodeAt(p)) p++;
    let s = 0;
    const maxS = Math.min(a.length - p, b.length - p);
    while (s < maxS && a.charCodeAt(a.length - 1 - s) === b.charCodeAt(b.length - 1 - s)) s++;
    const text = b.slice(p, b.length - s);
    if (!text) return null;
    return { start: p, len: text.length, text };
  }
  function recordVoiceSpan(beforeSnap, afterSnap) {
    if (!beforeSnap || !afterSnap) return;
    const span = diffInsertedSpan(beforeSnap.text, afterSnap.text);
    if (!span) return;
    voiceStack.push({ span, before: cloneSnap(beforeSnap), after: cloneSnap(afterSnap) });
    if (voiceStack.length > HISTORY_MAX) voiceStack.shift();
    if (afterSnap) afterSnap.voices = voiceStack.slice();
  }

  function setTextControlSelection(el, start, end) {
    try { el.setSelectionRange(start, end); } catch (_) {}
  }
  function setContentEditableSelection(el, start, end) {
    const sel = window.getSelection && window.getSelection();
    if (!sel) return false;
    try {
      const model = buildEditorModel(el);
      const sp = modelOffsetToPoint(model, el, start);
      const ep = modelOffsetToPoint(model, el, end);
      const range = document.createRange();
      range.setStart(sp.node, sp.offset);
      range.setEnd(ep.node, ep.offset);
      sel.removeAllRanges();
      sel.addRange(range);
      return true;
    } catch (_) { return false; }
  }
  function setEditorSelectionByOffsets(el, start, end) {
    if (!el || typeof start !== 'number') return false;
    const len = editorText(el).length;
    const s = Math.max(0, Math.min(len, start));
    const e = typeof end === 'number' ? Math.max(s, Math.min(len, end)) : s;
    if (isTextControl(el)) { setTextControlSelection(el, s, e); return true; }
    return setContentEditableSelection(el, s, e);
  }

  function setEditorFullText(el, text, start, end) {
    if (!el) return false;
    const want = text == null ? '' : String(text);
    const current = editorText(el);
    if (current !== want) {
      try {
        selectAllEditor(el);
        if (!want) document.execCommand('delete', false);
        else document.execCommand('insertText', false, want);
      } catch (_) {}
      if (editorText(el) !== want) {
        if (isTextControl(el)) {
          try {
            const proto = el.tagName === 'INPUT' ? HTMLInputElement.prototype : HTMLTextAreaElement.prototype;
            const setter = Object.getOwnPropertyDescriptor(proto, 'value').set;
            setter.call(el, want);
            el.dispatchEvent(new InputEvent('input', { bubbles: true, cancelable: false, inputType: 'insertText', data: want }));
          } catch (_) { try { el.value = want; } catch (__) {} }
        } else {
          try {
            el.textContent = want;
            el.dispatchEvent(new InputEvent('input', { bubbles: true, composed: true, inputType: 'insertText', data: want }));
          } catch (_) {}
        }
      }
    }
    if (editorText(el) !== want) return false;
    try { focusEditor(el); } catch (_) {}
    if (typeof start === 'number') {
      const s = Math.max(0, Math.min(want.length, start));
      const e = typeof end === 'number' ? Math.max(s, Math.min(want.length, end)) : s;
      if (isTextControl(el)) setTextControlSelection(el, s, e);
      else setContentEditableSelection(el, s, e);
    }
    return true;
  }

  function deleteEditorSelection(el) {
    if (!el) return false;
    if (isTextControl(el)) {
      const v = el.value || '';
      const s = typeof el.selectionStart === 'number' ? el.selectionStart : v.length;
      const e = typeof el.selectionEnd === 'number' ? el.selectionEnd : s;
      if (e <= s) return false;
      focusEditor(el);
      try { el.setSelectionRange(s, e); } catch (_) {}
      try { document.execCommand('delete', false); } catch (_) {}
      if ((el.value || '').length === v.length) {
        try {
          el.setRangeText('', s, e, 'end');
          el.dispatchEvent(new InputEvent('input', { bubbles: true, cancelable: false, inputType: 'deleteContentBackward' }));
        } catch (_) {}
      }
      return (el.value || '').length < v.length;
    }
    const sel = window.getSelection && window.getSelection();
    if (!sel || !sel.rangeCount) return false;
    const saved = sel.getRangeAt(0).cloneRange();
    if (saved.collapsed || !el.contains(saved.startContainer) || !el.contains(saved.endContainer)) return false;
    const before = editorText(el);
    try {
      if (document.activeElement !== el) {
        focusEditor(el);
        try { sel.removeAllRanges(); sel.addRange(saved); } catch (_) {}
      }
      try { document.execCommand('delete', false); } catch (_) {}
      if (editorText(el) === before) {
        try {
          const rr = sel.getRangeAt(0);
          rr.deleteContents();
          el.dispatchEvent(new InputEvent('input', { bubbles: true, composed: true, inputType: 'deleteContentBackward' }));
        } catch (_) {}
      }
    } catch (_) {}
    return editorText(el) !== before;
  }

  function insertAtCaret(el, str) {
    if (!el || !str) return false;
    focusEditor(el);
    const before = editorText(el);
    try { document.execCommand('insertText', false, str); } catch (_) {}
    if (editorText(el) !== before) return true;
    const sel = readSelection(el);
    let start = typeof sel.start === 'number' ? sel.start : before.length;
    let end = typeof sel.end === 'number' ? sel.end : start;
    start = Math.max(0, Math.min(before.length, start));
    end = Math.max(start, Math.min(before.length, end));
    return setEditorFullText(el, before.slice(0, start) + str + before.slice(end), start + str.length, start + str.length);
  }

  function insertEditorNewline(el) {
    if (!el) return false;
    focusEditor(el);
    const before = editorText(el);
    if (isTextControl(el)) {
      try { document.execCommand('insertText', false, '\n'); } catch (_) {}
      if ((el.value || '') === before) {
        const s = typeof el.selectionStart === 'number' ? el.selectionStart : before.length;
        const e = typeof el.selectionEnd === 'number' ? el.selectionEnd : s;
        try {
          el.setRangeText('\n', s, e, 'end');
          el.dispatchEvent(new InputEvent('input', { bubbles: true, cancelable: false, inputType: 'insertLineBreak', data: '\n' }));
        } catch (_) {}
      }
      return (el.value || '') !== before;
    }
    // In Chromium/WebKit, insertLineBreak inserts a paragraph split often
    // producing two newlines; insertText('\n') inserts exactly one soft\hard
    // break (a single new line) in the composer editor.
    try { document.execCommand('insertText', false, '\n'); } catch (_) {}
    if (editorText(el) === before) {
      try { document.execCommand('insertLineBreak', false, null); } catch (_) {}
    }
    if (editorText(el) === before) {
      try {
        const sel = window.getSelection && window.getSelection();
        let range = null;
        if (sel && sel.rangeCount) {
          const r = sel.getRangeAt(0);
          if (el.contains(r.startContainer)) range = r;
        }
        if (!range) { range = document.createRange(); range.selectNodeContents(el); range.collapse(false); }
        range.deleteContents();
        const br = document.createElement('br');
        range.insertNode(br);
        const after = document.createRange();
        after.setStartAfter(br);
        after.collapse(true);
        if (sel) { sel.removeAllRanges(); sel.addRange(after); }
        el.dispatchEvent(new InputEvent('input', { bubbles: true, composed: true, inputType: 'insertLineBreak', data: '\n' }));
      } catch (_) {}
    }
    return editorText(el) !== before;
  }

  function insertTextAsDictation(text) {
    const el = ensurePrompt();
    if (!el) return false;
    const before = syncHistoryBase();
    if (!insertIntoPrompt(text)) return false;
    const after = commitHistory('dictate');
    recordVoiceSpan(before, after);
    return true;
  }

  function commitFinal(chunk) {
    let piece = (chunk || '').trim();
    if (!piece) return;
    const candidate = pendingInsert + piece;
    if (insertTextAsDictation(candidate)) {
      pendingInsert = '';
      stopRetry();
      setStatus('已插入文字。', 'ok');
    } else {
      pendingInsert = candidate;
      setStatus('找不到提示詞框：請先點一下 OpenCode 的提示詞框，文字會自動補上。', 'err');
      startRetry();
    }
  }

  function startRetry() {
    if (retryTimer) return;
    retryTimer = setInterval(() => {
      if (!pendingInsert) { stopRetry(); return; }
      if (insertTextAsDictation(pendingInsert)) {
        pendingInsert = '';
        stopRetry();
        setStatus('已補上文字。', 'ok');
      }
    }, 900);
  }
  function stopRetry() {
    if (retryTimer) { clearInterval(retryTimer); retryTimer = null; }
  }

  // ---------- caption feedback & edit actions ----------
  function clearCaptionFlash() {
    if (capFlashTimer) { clearTimeout(capFlashTimer); capFlashTimer = 0; }
    capFlash = null;
  }
  function showCaptionFlash(text, cls) {
    if (!text) return;
    if (capFlashTimer) { clearTimeout(capFlashTimer); capFlashTimer = 0; }
    capFlash = { text: String(text), cls: cls || 'feedback' };
    renderCaption();
    capFlashTimer = setTimeout(() => {
      capFlashTimer = 0;
      capFlash = null;
      renderCaption();
    }, CAPTION_FLASH_MS);
  }

  // Brief warning toast above the launcher (does not open the panel; e.g.
  // short-pressing the grey ball when the models are missing or failed).
  let toastTimer = 0;
  function clearToast() {
    if (toastTimer) { clearTimeout(toastTimer); toastTimer = 0; }
    toast.classList.remove('show');
    toast.textContent = '';
  }
  function showToast(text) {
    if (!text) return;
    if (toastTimer) { clearTimeout(toastTimer); toastTimer = 0; }
    toast.textContent = String(text);
    toast.classList.add('show');
    toastTimer = setTimeout(() => {
      toastTimer = 0;
      toast.textContent = '';
      toast.classList.remove('show');
    }, TOAST_MS);
  }
  const MODEL_MISSING_TOAST = '模型尚未下載或載入錯誤，請長按麥克風開啟設定面板。';

  function actionUndo() {
    if (historyIndex <= 0 || !history.length) {
      showCaptionFlash('沒有可恢復的動作', 'warn');
      setStatus('沒有可恢復的動作。', '');
      return false;
    }
    const el = ensurePrompt();
    if (!el) { showCaptionFlash('找不到提示詞框', 'warn'); return false; }
    const target = history[historyIndex - 1];
    if (!setEditorFullText(el, target.text, target.selStart, target.selEnd)) {
      showCaptionFlash('無法恢復', 'warn');
      return false;
    }
    historyIndex--;
    restoreVoicesFromHistory();
    showCaptionFlash('已恢復', 'feedback');
    setStatus('已恢復上一個動作。', 'ok');
    return true;
  }

  function actionRedo() {
    if (historyIndex >= history.length - 1) {
      showCaptionFlash('沒有可取消恢復的動作', 'warn');
      setStatus('沒有可取消恢復的動作。', '');
      return false;
    }
    const el = ensurePrompt();
    if (!el) { showCaptionFlash('找不到提示詞框', 'warn'); return false; }
    const target = history[historyIndex + 1];
    if (!setEditorFullText(el, target.text, target.selStart, target.selEnd)) {
      showCaptionFlash('無法取消恢復', 'warn');
      return false;
    }
    historyIndex++;
    restoreVoicesFromHistory();
    showCaptionFlash('已取消恢復', 'feedback');
    setStatus('已取消恢復（重做上一個動作）。', 'ok');
    return true;
  }

  function deleteLastVoiceCore() {
    const el = ensurePrompt();
    if (!el) return 'no-editor';
    const current = editorText(el);
    let hit = null;
    for (let i = voiceStack.length - 1; i >= 0; i--) {
      const rec = voiceStack[i];
      if (!rec || !rec.span || !rec.span.text) continue;
      if (rec.after && current === rec.after.text) {
        hit = { index: i, rec, start: rec.span.start, len: rec.span.len, text: rec.span.text };
        break;
      }
      const t = rec.span.text;
      let idx = -1;
      if (typeof rec.span.start === 'number' && current.slice(rec.span.start, rec.span.start + t.length) === t) idx = rec.span.start;
      if (idx < 0 && current.indexOf(t) >= 0) idx = current.lastIndexOf(t);
      if (idx >= 0) { hit = { index: i, rec, start: idx, len: t.length, text: t }; break; }
    }
    if (!hit) return 'none';
    syncHistoryBase();
    let ok = false;
    if (hit.rec.after && current === hit.rec.after.text && hit.rec.before) {
      ok = setEditorFullText(el, hit.rec.before.text, hit.rec.before.selStart, hit.rec.before.selEnd);
    }
    if (!ok) {
      const newText = current.slice(0, hit.start) + current.slice(hit.start + hit.len);
      ok = setEditorFullText(el, newText, hit.start, hit.start);
    }
    if (!ok) return 'failed';
    // The removed spoken sentence is no longer a deletion candidate; undo
    // restores the voice list from the previous snapshot.
    voiceStack.splice(hit.index, 1);
    commitHistory('deleteLast');
    return 'ok';
  }

  function actionDeleteLastVoice() {
    const res = deleteLastVoiceCore();
    if (res === 'ok') {
      showCaptionFlash('已刪除上一句', 'feedback');
      setStatus('已刪除上一句。', 'ok');
      return true;
    }
    if (res === 'none') {
      showCaptionFlash('沒有可刪除的上一句', 'warn');
      setStatus('沒有可刪除的語音上一句。', '');
    } else if (res === 'no-editor') {
      showCaptionFlash('找不到提示詞框', 'warn');
      setStatus('找不到提示詞框，請先點一下 OpenCode 的提示詞框。', 'err');
    } else {
      showCaptionFlash('無法刪除上一句', 'warn');
    }
    return false;
  }

  function actionDelete() {
    const el = ensurePrompt();
    if (!el) {
      showCaptionFlash('找不到提示詞框', 'warn');
      setStatus('找不到提示詞框，請先點一下 OpenCode 的提示詞框。', 'err');
      return false;
    }
    const sel = readSelection(el);
    if (sel.text) {
      syncHistoryBase();
      if (!deleteEditorSelection(el)) { showCaptionFlash('無法刪除選取範圍', 'warn'); return false; }
      commitHistory('deleteSelection');
      showCaptionFlash('已刪除選取的文字', 'feedback');
      setStatus('已刪除選取的文字。', 'ok');
      return true;
    }
    return actionDeleteLastVoice();
  }

  function actionNewline() {
    const el = ensurePrompt();
    if (!el) { showCaptionFlash('找不到提示詞框', 'warn'); return false; }
    syncHistoryBase();
    if (!insertEditorNewline(el)) { showCaptionFlash('無法換行', 'warn'); return false; }
    commitHistory('newline');
    showCaptionFlash('已換下一行', 'feedback');
    setStatus('已換下一行。', 'ok');
    return true;
  }

  function actionSelectAll() {
    const el = ensurePrompt();
    if (!el) { showCaptionFlash('找不到提示詞框', 'warn'); return false; }
    syncHistoryBase();
    selectAllEditor(el);
    commitHistory('selectAll');
    showCaptionFlash('已選取全部文字', 'feedback');
    setStatus('已選取全部文字。', 'ok');
    return true;
  }

  function copyToClipboard(text) {
    if (!text) return Promise.resolve(false);
    if (navigator.clipboard && typeof navigator.clipboard.writeText === 'function') {
      try {
        return navigator.clipboard.writeText(text).then(() => true, () => copyToClipboardFallback(text));
      } catch (_) {}
    }
    return Promise.resolve(copyToClipboardFallback(text));
  }
  function copyToClipboardFallback(text) {
    let ok = false;
    let ta = null;
    const prev = document.activeElement;
    try {
      ta = document.createElement('textarea');
      ta.value = text;
      ta.setAttribute('readonly', '');
      ta.style.cssText = 'position:fixed;left:-9999px;top:0;width:1px;height:1px;opacity:0;pointer-events:none;';
      (document.body || document.documentElement).appendChild(ta);
      try { ta.focus({ preventScroll: true }); } catch (_) {}
      ta.select();
      try { ta.setSelectionRange(0, ta.value.length); } catch (_) {}
      ok = !!document.execCommand('copy');
    } catch (_) { ok = false; }
    try { if (ta && ta.parentNode) ta.parentNode.removeChild(ta); } catch (_) {}
    try { if (prev && typeof prev.focus === 'function') prev.focus({ preventScroll: true }); } catch (_) {}
    return ok;
  }

  function actionCopy() {
    const el = ensurePrompt();
    if (!el) { showCaptionFlash('找不到提示詞框', 'warn'); return false; }
    const sel = readSelection(el);
    const text = sel.text || editorText(el);
    if (!text) {
      showCaptionFlash('沒有可複製的文字', 'warn');
      setStatus('沒有可複製的文字。', '');
      return false;
    }
    const count = Array.from(text).length;
    const savedStart = sel.start, savedEnd = sel.end;
    const p = copyToClipboard(text);
    Promise.resolve(p).then((ok) => {
      if (ok) {
        showCaptionFlash('已複製 ' + count + ' 個字', 'feedback');
        setStatus('已複製 ' + count + ' 個字到剪貼簿。', 'ok');
        // The execCommand fallback moves focus; put the caret/selection back.
        try { focusEditor(el); if (savedStart !== null) setEditorSelectionByOffsets(el, savedStart, savedEnd); } catch (_) {}
      } else {
        try { selectAllEditor(el); } catch (_) {}
        showCaptionFlash('無法自動複製，已選取文字，請手動複製', 'warn');
        setStatus('無法自動複製到剪貼簿，已選取文字，請手動複製。', 'err');
      }
    });
    return true;
  }

  function actionClearAll() {
    const el = ensurePrompt();
    if (!el) { showCaptionFlash('找不到提示詞框', 'warn'); return false; }
    if (!editorText(el)) { showCaptionFlash('提示詞框已經是空的', 'warn'); return false; }
    syncHistoryBase();
    if (!setEditorFullText(el, '', 0, 0)) { showCaptionFlash('無法清空', 'warn'); return false; }
    pendingInsert = '';
    stopRetry();
    commitHistory('clearAll');
    showCaptionFlash('已全部清空', 'feedback');
    setStatus('已全部清空提示詞框。', 'ok');
    return true;
  }

  function actionDeleteLastChar() {
    const el = ensurePrompt();
    if (!el) { showCaptionFlash('找不到提示詞框', 'warn'); return false; }
    const cur = editorText(el);
    if (!cur) { showCaptionFlash('提示詞框是空的', 'warn'); return false; }
    const sel = readSelection(el);
    let start, end;
    if (sel.text) {
      start = sel.start; end = sel.end;
    } else {
      const caret = typeof sel.start === 'number' ? sel.start : cur.length;
      if (caret <= 0) { showCaptionFlash('沒有可刪除的字', 'warn'); return false; }
      start = caret - 1;
      const code = cur.charCodeAt(start);
      if (code >= 0xDC00 && code <= 0xDFFF && start > 0) start--;
      end = caret;
    }
    syncHistoryBase();
    if (!setEditorFullText(el, cur.slice(0, start) + cur.slice(end), start, start)) {
      showCaptionFlash('無法刪除字元', 'warn');
      return false;
    }
    commitHistory('deleteChar');
    showCaptionFlash('已刪除最後一個字', 'feedback');
    setStatus('已刪除最後一個字。', 'ok');
    return true;
  }

  function actionPunctuation(mark, label) {
    const el = ensurePrompt();
    if (!el) { showCaptionFlash('找不到提示詞框', 'warn'); return false; }
    syncHistoryBase();
    if (!insertAtCaret(el, mark)) { showCaptionFlash('無法加入標點', 'warn'); return false; }
    commitHistory('punct');
    showCaptionFlash(label, 'feedback');
    setStatus(label + '。', 'ok');
    return true;
  }

  function actionMoveCaret(toEnd) {
    const el = ensurePrompt();
    if (!el) { showCaptionFlash('找不到提示詞框', 'warn'); return false; }
    focusEditor(el);
    if (isTextControl(el)) {
      const n = (el.value || '').length;
      try { el.setSelectionRange(toEnd ? n : 0, toEnd ? n : 0); } catch (_) {}
    } else {
      try {
        const sel = window.getSelection && window.getSelection();
        const range = document.createRange();
        range.selectNodeContents(el);
        range.collapse(!toEnd);
        if (sel) { sel.removeAllRanges(); sel.addRange(range); }
      } catch (_) {}
    }
    const msg = toEnd ? '已移到最後' : '已移到最前面';
    showCaptionFlash(msg, 'feedback');
    setStatus((toEnd ? '已把游標移到最後。' : '已把游標移到最前面。'), 'ok');
    return true;
  }

  function actionReplace(find, repl) {
    const el = ensurePrompt();
    if (!el) { showCaptionFlash('找不到提示詞框', 'warn'); return false; }
    const cur = editorText(el);
    if (!find) { showCaptionFlash('沒有指定要改的文字', 'warn'); return false; }
    const idx = cur.indexOf(find);
    if (idx < 0) {
      showCaptionFlash('找不到「' + find.slice(0, 16) + '」', 'warn');
      setStatus('提示詞框裡找不到「' + find + '」。', 'err');
      return false;
    }
    syncHistoryBase();
    const newText = cur.split(find).join(repl);
    const caret = Math.min(newText.length, idx + repl.length);
    if (!setEditorFullText(el, newText, caret, caret)) { showCaptionFlash('無法取代文字', 'warn'); return false; }
    commitHistory('replace');
    showCaptionFlash('已把「' + find.slice(0, 12) + '」改成「' + repl.slice(0, 12) + '」', 'feedback');
    setStatus('已把「' + find + '」改成「' + repl + '」。', 'ok');
    return true;
  }

  function actionToggleScript() {
    const wasOff = settings.script === 'off';
    if (wasOff) {
      const prev = (settings.lastScript && settings.lastScript !== 'off') ? settings.lastScript : 'twp';
      settings.script = prev;
    } else {
      settings.lastScript = settings.script;
      settings.script = 'off';
    }
    scriptSel.value = settings.script;
    openccConverter = null;
    openccMode = '';
    saveSettings();
    ensureOpenCC().catch(() => null);
    showCaptionFlash(wasOff ? '已切換為繁體轉換' : '已關閉繁體轉換（保留原文）', 'feedback');
    setStatus(wasOff ? '已切換為繁體轉換。' : '已關閉繁體轉換（保留原文）。', 'ok');
    return true;
  }

  // ---------- voice commands ----------
  // Only a full-sentence match counts: text is converted to Traditional
  // Chinese, stripped of punctuation/whitespace and leading/trailing spoken
  // fillers before comparing with the aliases below. In command mode every
  // utterance is matched and unmatched speech is discarded; dictate mode is
  // pure dictation and never runs commands.
  const EDIT_COMMAND_ALIASES = [
    ['undo', ['恢復', '復原']],
    ['redo', ['取消恢復', '取消復原', '回到復原前']],
    ['delete', ['刪除', '刪掉']],
    ['newline', ['換下一行', '換行', '下一行']],
    ['selectAll', ['選取全部', '選擇全部', '全選']],
    ['copy', ['複製文字', '複製內容', '複製']],
    ['clearAll', ['全部清空', '清空全部', '全部清除']],
    ['deleteLastChar', ['刪掉最後一個字', '刪除最後一個字', '刪掉最後一字', '刪除最後一字']],
    ['period', ['加句號', '加上句號', '句號']],
    ['comma', ['加逗號', '加上逗號', '逗號']],
    ['question', ['加問號', '加上問號', '問號']],
    ['exclaim', ['加驚嘆號', '加上驚嘆號', '加感嘆號', '加上感嘆號', '驚嘆號', '感嘆號']],
    ['colon', ['加冒號', '加上冒號', '冒號']],
    ['moveEnd', ['移到最後', '移到最後面', '移到末尾', '移到結尾']],
    ['moveStart', ['移到最前面', '移到最前', '移到開頭']],
  ];
  const MODE_ONLY_COMMAND_ALIASES = [
    ['send', ['送出提示詞', '送出訊息', '送出文字', '送出']],
    ['stop', ['停止聆聽', '停止收音', '結束聆聽']],
    ['openPanel', ['開啟設定', '打開設定', '開設定']],
    ['closePanel', ['關閉設定', '關掉設定', '關閉面板', '收起設定']],
    ['toggleScript', ['切換簡繁', '切換繁體', '切換簡體字形']],
  ];
  const EDIT_ALIAS_MAP = {};
  for (const [id, aliases] of EDIT_COMMAND_ALIASES) for (const a of aliases) EDIT_ALIAS_MAP[a] = id;
  const MODE_ONLY_ALIAS_MAP = {};
  for (const [id, aliases] of MODE_ONLY_COMMAND_ALIASES) for (const a of aliases) MODE_ONLY_ALIAS_MAP[a] = id;

  let matchConverter = null;
  function convertForMatch(text) {
    const O = window.OpenCC;
    if (!O || typeof O.Converter !== 'function') return String(text || '');
    if (!matchConverter) {
      try { matchConverter = O.Converter({ from: 'cn', to: 'twp' }); } catch (_) { matchConverter = null; return String(text || ''); }
    }
    try { return matchConverter(String(text || '')); } catch (_) { return String(text || ''); }
  }
  function normalizeCommandInput(text) {
    let s = convertForMatch(text);
    try { if (s.normalize) s = s.normalize('NFKC'); } catch (_) {}
    s = s.replace(/[\s\u3000]+/g, '');
    s = s.replace(/[，。、！？；：,.!?;:"'“”‘’「」『』（）()《》〈〉【】\[\]{}…—–\-~～·・]/g, '');
    let prev;
    do {
      prev = s;
      s = s.replace(/^(?:請幫我一下|請幫我|請你|請您|請|幫我一下|幫我|麻煩你|麻煩|我要|我想|可以麻煩你|可以|能不能|那就|現在|先)/, '');
    } while (s !== prev);
    do {
      prev = s;
      s = s.replace(/(?:一下|吧|好嗎|可以嗎|謝謝)$/, '');
    } while (s !== prev);
    return s;
  }
  function matchCommand(rawText) {
    const norm = normalizeCommandInput(rawText);
    if (!norm) return null;
    const rep = norm.match(/^把(.+?)(?:改成|改為|換成|換為)(.+)$/);
    if (rep) return { id: 'replace', edit: true, args: { find: rep[1], replace: rep[2] } };
    if (Object.prototype.hasOwnProperty.call(EDIT_ALIAS_MAP, norm)) return { id: EDIT_ALIAS_MAP[norm], edit: true };
    if (Object.prototype.hasOwnProperty.call(MODE_ONLY_ALIAS_MAP, norm)) return { id: MODE_ONLY_ALIAS_MAP[norm], edit: false };
    return null;
  }

  function runCommand(hit) {
    if (!hit || !hit.id) return false;
    switch (hit.id) {
      case 'undo': return actionUndo();
      case 'redo': return actionRedo();
      case 'delete': return actionDelete();
      case 'newline': return actionNewline();
      case 'selectAll': return actionSelectAll();
      case 'copy': return actionCopy();
      case 'clearAll': return actionClearAll();
      case 'deleteLastChar': return actionDeleteLastChar();
      case 'period': return actionPunctuation('。', '已加上句號');
      case 'comma': return actionPunctuation('，', '已加上逗號');
      case 'question': return actionPunctuation('？', '已加上問號');
      case 'exclaim': return actionPunctuation('！', '已加上驚嘆號');
      case 'colon': return actionPunctuation('：', '已加上冒號');
      case 'moveEnd': return actionMoveCaret(true);
      case 'moveStart': return actionMoveCaret(false);
      case 'replace': return actionReplace(hit.args && hit.args.find, hit.args && hit.args.replace);
      case 'send': {
        const ok = sendPrompt();
        if (ok) {
          resetHistory();
          showCaptionFlash('已送出提示詞', 'feedback');
        } else showCaptionFlash(lastStatusText || '無法送出提示詞', 'warn');
        return ok;
      }
      case 'stop': stopListening(); return true;
      case 'openPanel': openPanel(); showCaptionFlash('已開啟設定', 'feedback'); return true;
      case 'closePanel': closePanel(); showCaptionFlash('已關閉設定', 'feedback'); return true;
      case 'toggleScript': return actionToggleScript();
      default: return false;
    }
  }

  // Dictate mode is pure dictation: every final utterance is inserted as text,
  // even when it happens to equal an edit command. Command mode only matches
  // commands and never inserts text.
  function handleFinalUtterance(text) {
    const raw = (text || '').trim();
    if (!raw) return;
    if (listenMode === 'command') {
      const hit = matchCommand(raw);
      if (!hit) {
        setStatus('指令模式：沒有這個指令（' + raw.slice(0, 40) + '）。', 'err');
        showCaptionFlash('沒有這個指令', 'warn');
        return;
      }
      runCommand(hit);
      return;
    }
    commitFinal(raw);
  }

  function setListenMode(mode) {
    const next = mode === 'command' ? 'command' : 'dictate';
    if (listenMode === next) return listenMode;
    listenMode = next;
    currentPartial = '';
    if (listening && worker) { try { worker.postMessage({ type: 'discard' }); } catch (_) {} }
    clearCaptionFlash();
    if (listening) {
      setStatus(next === 'command'
        ? '指令模式：說完指令後停頓，只比對指令、不插入文字；短按字幕膠囊切回讀寫模式。'
        : '讀寫模式：說話後停頓，文字會自動插入提示詞框；不會執行指令，要說指令請短按字幕膠囊切到指令模式。', 'ok');
    }
    renderPreview();
    renderCaption();
    launcher.classList.remove('speaking');
    return listenMode;
  }
  function toggleListenMode() { return setListenMode(listenMode === 'command' ? 'dictate' : 'command'); }

  function sendPrompt() {
    const el = ensurePrompt();
    if (!el) {
      setStatus('找不到提示詞框，請先點一下 OpenCode 的提示詞框。', 'err');
      return false;
    }
    if (!editorText(el).trim()) {
      setStatus('提示詞框是空的，先說點什麼吧。', '');
      return false;
    }
    const form = el.closest('form[data-component="composer"]') || el.closest('form') || document.querySelector('form[data-component="composer"]');
    const submit = form && (form.querySelector('[data-action="composer-submit"]') || form.querySelector('button[type="submit"]'));
    if (submit && typeof submit.click === 'function') {
      if (submit.disabled) {
        setStatus('OpenCode 還沒準備好送出，請稍等一下。', '');
        return false;
      }
      submit.click();
      setStatus('已送出提示詞。', 'ok');
      return true;
    }
    // Fallback for older builds: Enter in the textarea/editor.
    const down = new KeyboardEvent('keydown', { key: 'Enter', code: 'Enter', keyCode: 13, which: 13, bubbles: true, cancelable: true });
    const up = new KeyboardEvent('keyup', { key: 'Enter', code: 'Enter', keyCode: 13, which: 13, bubbles: true, cancelable: true });
    el.dispatchEvent(down);
    el.dispatchEvent(up);
    return true;
  }

  // ---------- UI rendering ----------
  function setStatus(text, cls) {
    lastStatusText = text || '';
    if (statusEl) {
      statusEl.textContent = lastStatusText;
      statusEl.className = 'yev-status' + (cls ? ' ' + cls : '');
    }
  }

  function renderPreview() {
    previewEl.textContent = '';
    if (!currentPartial) {
      const ph = document.createElement('span');
      ph.className = 'ph';
      if (listening) {
        ph.textContent = listenMode === 'command'
          ? '指令模式：請說指令（停頓後只比對指令、不插入文字）'
          : '聆聽中…請開始說話（停頓後自動定稿並插入提示詞框）';
      } else if (state === 'ready') {
        ph.textContent = '按麥克風或「開始聆聽」說話；停頓後文字會自動插入 OpenCode 提示詞框。';
      } else if (state === 'downloading' || state === 'initializing' || state === 'cached' || state === 'probing') {
        ph.textContent = '正在準備語音模型…';
      } else {
        ph.textContent = '首次使用請先下載語音模型（約 256 MB，只下載一次），或匯入本機模型檔。';
      }
      previewEl.appendChild(ph);
      return;
    }
    const live = document.createElement('span');
    live.className = 'live';
    live.textContent = currentPartial;
    previewEl.appendChild(live);
  }

  function renderCaption() {
    if (collapsed || (!listening && !currentPartial)) {
      caption.classList.remove('show', 'holding', 'pressed', 'mode-dictate', 'mode-command');
      capLabel.textContent = '';
      capText.textContent = '';
      capText.className = 'yev-cap-text';
      actionsEl.classList.remove('show');
      actionsEl.setAttribute('aria-hidden', 'true');
      caption.setAttribute('aria-expanded', 'false');
      return;
    }
    const isCommand = listenMode === 'command';
    caption.classList.toggle('mode-command', isCommand);
    caption.classList.toggle('mode-dictate', !isCommand);
    const modeLabel = isCommand ? '指令模式' : '讀寫模式';
    capLabel.textContent = modeLabel;
    caption.setAttribute('aria-label', modeLabel + '：短按切換讀寫模式與指令模式，長按 0.6 秒顯示或收起編輯按鈕');
    let text = '';
    let cls = '';
    if (capFlash) {
      text = capFlash.text;
      cls = capFlash.cls || 'feedback';
    } else if (currentPartial) {
      text = currentPartial;
    } else {
      text = isCommand ? '請說指令…' : '請開始說話…';
      cls = 'hint';
    }
    capText.textContent = text;
    capText.className = 'yev-cap-text' + (cls ? ' ' + cls : '');
    caption.classList.add('show');
    // Floating edit buttons: shown only while listening; the remembered
    // preference survives stop/collapse so the next listening start shows them
    // again unless the user explicitly closed them with a long press.
    const showActions = !!(listening && actionsOpen && !collapsed);
    actionsEl.classList.toggle('show', showActions);
    actionsEl.setAttribute('aria-hidden', showActions ? 'false' : 'true');
    caption.setAttribute('aria-expanded', showActions ? 'true' : 'false');
  }

  function formatSpeed(bytesPerSec) {
    const bps = Number(bytesPerSec) || 0;
    if (!(bps > 0)) return '';
    const mb = bps / 1048576;
    if (mb < 0.01) return '< 0.01 MB/s';
    return mb.toFixed(2) + ' MB/s';
  }

  function formatEta(seconds) {
    const s = Number(seconds);
    if (!(s > 0) || !isFinite(s)) return '';
    if (s < 1) return '不到 1 秒';
    if (s < 60) return Math.round(s) + ' 秒';
    if (s < 3600) {
      const total = Math.round(s);
      const m = Math.floor(total / 60), sec = total % 60;
      return sec > 0 ? m + ' 分 ' + sec + ' 秒' : m + ' 分';
    }
    const totalMin = Math.round(s / 60);
    return Math.floor(totalMin / 60) + ' 小時 ' + (totalMin % 60) + ' 分';
  }

  function renderProgress() {
    if (!progress) { progressBox.classList.remove('show'); return; }
    progressBox.classList.add('show');
    if (progress.file) {
      const name = progress.file;
      const nice = name.endsWith('.data') ? '模型包 SenseVoice + Silero（約 240 MB）'
        : name.endsWith('.wasm') ? 'WASM 引擎（約 15 MB）'
        : '執行腳本 ' + name;
      if (progress.total && progress.total > 0) {
        const pct = Math.min(100, Math.round((progress.loaded / progress.total) * 100));
        progressBar.classList.remove('indeterminate');
        progressFill.style.width = pct + '%';
        const mb = (progress.loaded / 1048576).toFixed(1);
        const totalMb = (progress.total / 1048576).toFixed(1);
        const src = progress.via ? ('下載中（' + progress.via + '）：') : '下載中：';
        let line = (progress.cached ? '讀取快取：' : src) + nice + '  ' + mb + ' / ' + totalMb + ' MB（' + pct + '%）';
        if (!progress.cached) {
          const spd = formatSpeed(progress.speed);
          if (spd) {
            line += ' · 速度 ' + spd;
            const remain = progress.total - progress.loaded;
            if (remain > 0) {
              const eta = formatEta(remain / progress.speed);
              if (eta) line += ' · 預估剩餘 ' + eta;
            }
          } else {
            line += ' · 估算速度中…';
          }
        }
        progressText.textContent = line;
      } else {
        progressBar.classList.add('indeterminate');
        const src = progress.via ? ('下載中（' + progress.via + '）：') : '下載中：';
        progressText.textContent = (progress.cached ? '讀取快取：' : src) + nice + '…';
      }
    } else {
      progressBar.classList.add('indeterminate');
      progressText.textContent = progress.text || '處理中…';
    }
  }

  // ---------- remote web control panel entries ----------
  function refreshRemoteUi() {
    const api = window.__yehRemote;
    if (api && typeof api.refresh === 'function') {
      try { api.refresh(); } catch (_) {}
    }
  }

  function renderRemote() {
    if (!remoteStartBtn || !remoteStatusEl) return;
    const active = remoteOpen || !!remoteStatus.open;
    const resetting = !!remoteStatus.resetting;
    const egoMissing = remoteStatus.egoInstalled === false;
    if (remoteEgoEl) {
      remoteEgoEl.hidden = !egoMissing;
      remoteEgoEl.textContent = egoMissing ? REMOTE_EGO_MISSING_TEXT : '';
    }
    if (remotePromptBtn) {
      remotePromptBtn.disabled = egoMissing;
      remotePromptBtn.title = egoMissing
        ? '未偵測到 ego lite（ego-browser），遠端網頁控制目前無法使用'
        : '把遠端控制提示詞填入 OpenCode 提示詞框（不會自動送出，按鈕本身不消耗 Token；使用前電腦必須先安裝 ego lite，僅支援預設安裝位置）';
    }
    if (remoteResetBtn) {
      remoteResetBtn.disabled = egoMissing || resetting || !remoteStatus.ready || active;
      remoteResetBtn.textContent = resetting ? '重新調整中…' : '重新調整畫面';
      remoteResetBtn.title = egoMissing
        ? '未偵測到 ego lite（ego-browser），遠端網頁控制目前無法使用'
        : (resetting
          ? '正在重新調整遠端畫面，請稍候'
          : (!remoteStatus.ready
            ? 'AI 尚未提交分頁，無法重新調整'
            : '直接重置目前已提交的分頁（不經過 AI、不花 Token）'));
    }
    remoteStartBtn.disabled = egoMissing || !remoteStatus.ready || listening || active || resetting;
    remoteStartBtn.title = egoMissing
      ? '未偵測到 ego lite（ego-browser），遠端網頁控制目前無法使用'
      : (active
        ? '遠端控制進行中'
        : (resetting
          ? '正在重新調整遠端畫面'
          : (listening ? '請先停止聆聽，再開始遠端控制' : (!remoteStatus.ready ? 'AI 尚未提交分頁' : ''))));
    if (resetting && !egoMissing) {
      remoteStatusEl.textContent = '正在重新調整遠端畫面…完成後請再按「開始遠端控制」。';
      remoteStatusEl.className = 'yev-remote-status';
    } else if (egoMissing) {
      remoteStatusEl.textContent = '遠端網頁控制目前無法使用：未偵測到 ego lite（尚未安裝或不在預設安裝位置）。';
      remoteStatusEl.className = 'yev-remote-status err';
    } else if (active) {
      remoteStatusEl.textContent = '遠端控制進行中…';
      remoteStatusEl.className = 'yev-remote-status ok';
    } else if (listening) {
      remoteStatusEl.textContent = remoteStatus.ready
        ? 'AI 已提交分頁；請先停止聆聽，才能開始遠端控制。'
        : '聆聽中；停止聆聽後才能使用遠端控制。';
      remoteStatusEl.className = 'yev-remote-status';
    } else if (remoteStatus.ready) {
      const title = remoteStatus.title ? '：' + remoteStatus.title : '';
      remoteStatusEl.textContent = remoteStatus.adjusted
        ? '畫面已重新調整完成' + title + '。請再按「開始遠端控制」。'
        : 'AI 已提交分頁' + title + '。按「開始遠端控制」接管。';
      remoteStatusEl.className = 'yev-remote-status ok';
    } else if (remoteStatus.error) {
      remoteStatusEl.textContent = remoteStatus.error;
      remoteStatusEl.className = 'yev-remote-status err';
    } else {
      remoteStatusEl.textContent = '尚未有 AI 提交的分頁。';
      remoteStatusEl.className = 'yev-remote-status';
    }
  }

  function fillRemotePrompt() {
    if (remoteStatus.egoInstalled === false) {
      closePanel();
      showToast('未偵測到 ego lite（ego-browser），無法使用遠端網頁控制。');
      return false;
    }
    const ok = insertIntoPrompt(REMOTE_PROMPT_TEXT);
    if (!ok) {
      setStatus('找不到提示詞框，請先點一下 OpenCode 的提示詞框再試一次。', 'err');
      showToast('找不到提示詞框，請先點一下 OpenCode 的提示詞框。');
      return false;
    }
    closePanel();
    showToast('已填入遠端控制提示詞，請自行送出。');
    return true;
  }

  function startRemoteControl() {
    if (remoteOpen || listening || remoteStatus.resetting || remoteStatus.egoInstalled === false) return false;
    const api = window.__yehRemote;
    if (!api || typeof api.open !== 'function' || !remoteStatus.ready) return false;
    try { api.open(); } catch (_) {}
    return true;
  }

  function resetRemoteControl() {
    if (remoteStatus.resetting || remoteStatus.egoInstalled === false) return false;
    const api = window.__yehRemote;
    if (!api || typeof api.reset !== 'function' || !remoteStatus.ready) return false;
    remoteStatus.resetting = true;
    remoteStatus.adjusted = false;
    remoteStatus.error = '';
    renderRemote();
    try {
      Promise.resolve(api.reset()).then((res) => {
        if (res && res.ok === false) {
          remoteStatus.resetting = false;
          remoteStatus.error = res.error || '重新調整畫面失敗，請回到對話請 AI 重新提交分頁。';
          renderRemote();
        }
      }).catch(() => {
        remoteStatus.resetting = false;
        remoteStatus.error = '重新調整畫面失敗，請回到對話請 AI 重新提交分頁。';
        renderRemote();
      });
    } catch (_) {
      remoteStatus.resetting = false;
      renderRemote();
      return false;
    }
    return true;
  }

  window.addEventListener('yeh-remote-open', () => {
    remoteOpen = true;
    remoteStatus.open = true;
    remoteStatus.adjusted = false;
    if (listening) stopListening();
    closePanel();
    host.style.display = 'none';
    renderRemote();
  });
  window.addEventListener('yeh-remote-close', () => {
    remoteOpen = false;
    remoteStatus.open = false;
    host.style.display = '';
    render();
    renderRemote();
    refreshRemoteUi();
  });
  window.addEventListener('yeh-remote-state', (ev) => {
    const d = (ev && ev.detail) || {};
    const prevTitle = remoteStatus.title;
    remoteStatus.ready = !!d.ready;
    remoteStatus.title = typeof d.title === 'string' ? d.title : '';
    remoteStatus.error = typeof d.error === 'string' ? d.error : '';
    remoteStatus.resetting = !!d.resetting;
    remoteStatus.egoInstalled = d.egoInstalled !== false;
    remoteStatus.egoVersion = typeof d.egoVersion === 'string' ? d.egoVersion : '';
    if (!remoteStatus.ready) {
      remoteStatus.adjusted = false;
    } else if (remoteStatus.adjusted && prevTitle && remoteStatus.title && prevTitle !== remoteStatus.title) {
      // A different page was submitted (or replaced) after the last reset.
      remoteStatus.adjusted = false;
    }
    renderRemote();
  });
  window.addEventListener('yeh-remote-ended', (ev) => {
    const d = (ev && ev.detail) || {};
    if (d.message) showToast(d.message);
  });
  window.addEventListener('yeh-remote-reset-done', (ev) => {
    const d = (ev && ev.detail) || {};
    remoteStatus.resetting = false;
    if (d.ok) {
      remoteStatus.adjusted = true;
      remoteStatus.error = '';
      showToast('畫面已重新調整完成，請再按「開始遠端控制」。');
    } else {
      remoteStatus.adjusted = false;
      if (d.error) {
        remoteStatus.error = d.error;
        showToast(d.error);
      }
    }
    renderRemote();
  });

  function render() {
    const ready = state === 'ready';
    const busy = state === 'downloading' || state === 'initializing' || state === 'probing' || state === 'cached';
    // idle / probing / cached / downloading / initializing share the quiet
    // grey ball; only the microphone icon carries the status colour.
    const soft = !listening && !ready && (state === 'idle' || busy);
    launcher.classList.toggle('listening', listening);
    launcher.classList.toggle('speaking', listening && !!currentPartial);
    launcher.classList.toggle('ready', ready && !listening);
    launcher.classList.remove('busy');
    launcher.classList.toggle('soft', soft);
    launcher.classList.toggle('mic-muted', soft && (state === 'idle' || state === 'probing' || state === 'cached'));
    launcher.classList.toggle('mic-blue', soft && state === 'downloading');
    launcher.classList.toggle('mic-green', soft && state === 'initializing');
    launcher.classList.toggle('collapsed', collapsed);
    if (collapsed) {
      launcher.setAttribute('aria-label', listening ? '聆聽中（點一下展開麥克風）' : '展開麥克風');
      launcher.title = listening ? '聆聽中，點一下展開麥克風' : '點一下展開麥克風';
    } else {
      launcher.setAttribute('aria-label', listening ? '停止語音輸入' : '語音輸入');
      launcher.title = listening
        ? '停止語音輸入（Alt+V；長按開設定）'
        : '語音輸入（Alt+V；長按 0.6 秒開設定）';
    }

    panel.classList.toggle('open', !!settings.panelOpen && !collapsed);
    renderPreview();
    renderCaption();
    renderProgress();

    const showDownload = state === 'idle' || (state === 'error') || (state === 'probing' && false);
    downloadRow.style.display = (state === 'idle' || state === 'error') ? 'flex' : 'none';
    downloadBtn.disabled = busy || exporting;
    downloadBtn.textContent = state === 'error' ? '重新下載／重試模型' : '下載語音模型（約 256 MB，只下載一次）';
    cancelRow.style.display = (state === 'downloading' || state === 'cached' || state === 'initializing') ? 'flex' : 'none';
    cancelBtn.disabled = false;
    importBtn.disabled = busy || exporting;
    exportBtn.disabled = !(state === 'ready') || exporting;
    exportBtn.textContent = exporting ? '匯出中…' : '匯出模型（.zip）';
    langSel.disabled = !(state === 'ready' || state === 'cached' || state === 'idle');
    mainBtn.disabled = !ready && !listening;
    mainBtn.textContent = listening ? '停止聆聽' : '開始聆聽';
    mainBtn.classList.toggle('red', listening);
    mainBtn.classList.toggle('primary', !listening);
    sendBtn.disabled = false;
    if (state === 'ready' && !listening && pendingInsert) {
      setStatus('找不到提示詞框：請先點一下 OpenCode 的提示詞框，文字會自動補上。', 'err');
    }
    if (state === 'ready' && !listening && !pendingInsert && lastStatusText && lastStatusText.indexOf('找不到') >= 0) {
      setStatus('模型就緒。', 'ok');
    }
    renderPush();
    renderRemote();
  }

  // ---------- Worker ----------
  function cacheUrl(name) {
    return new URL('/__voice/sherpa/' + name, location.origin).href;
  }

  let probePromise = null;
  async function probeCache() {
    if (probePromise) return probePromise;
    probePromise = (async () => {
      const before = state;
      if (state === 'idle') {
        state = 'probing';
        render();
      }
      let all = false;
      try {
        if (typeof caches !== 'undefined') {
          const cache = await caches.open(CACHE_NAME);
          all = true;
          for (const name of CORE_FILES) {
            const hit = await cache.match(cacheUrl(name));
            if (!hit) { all = false; break; }
          }
        }
      } catch (_) {
        all = false;
      }
      if (state === 'probing' || (state === 'idle' && before === 'idle')) {
        state = all ? 'cached' : 'idle';
      }
      render();
      return state;
    })();
    try { return await probePromise; } finally { probePromise = null; }
  }

  function ensureWorker() {
    if (worker) return worker;
    worker = new Worker(WORKER_URL);
    worker.onmessage = onWorkerMessage;
    worker.onerror = (ev) => {
      const msg = (ev && ev.message) ? ev.message : 'Worker 載入失敗';
      fail('語音 Worker 錯誤：' + msg);
    };
    return worker;
  }

  function startInit() {
    if (state === 'downloading' || state === 'initializing' || state === 'ready') return;
    clearToast();
    state = 'downloading';
    lastErrorText = '';
    progress = { text: '準備中…' };
    setStatus('正在準備語音模型…', '');
    render();
    ensureWorker().postMessage({ type: 'init', language: settings.language });
  }

  function fail(message) {
    if (listening) stopListening();
    lastErrorText = message || '發生未知錯誤';
    state = 'error';
    progress = null;
    setStatus(lastErrorText, 'err');
    render();
  }

  function onWorkerMessage(ev) {
    const msg = ev.data || {};
    switch (msg.type) {
      case 'progress':
        if (state === 'ready') break;
        state = 'downloading';
        progress = { file: msg.file, loaded: msg.loaded || 0, total: msg.total || 0, cached: !!msg.cached, via: msg.via || '', speed: Number(msg.speed) || 0 };
        setStatus(msg.cached ? '讀取瀏覽器快取中的語音模型…' : ('正在下載語音模型（來源：' + (msg.via || '本工具主機') + '；只需一次，之後從快取載入）…'), '');
        render();
        break;
      case 'status':
        if (state !== 'ready') {
          if ((msg.text || '').indexOf('初始化') >= 0) state = 'initializing';
          if (msg.text) setStatus(msg.text, '');
          if (!progress) progress = { text: msg.text || '處理中…' };
          render();
        }
        break;
      case 'ready':
        if (listening) stopListening();
        state = 'ready';
        progress = null;
        clearToast();
        setStatus('模型就緒：按麥克風開始說話。', 'ok');
        render();
        if (pendingStart) {
          pendingStart = false;
          startListening();
        }
        break;
      case 'error':
        fail(msg.message || '語音模型發生錯誤');
        break;
      case 'warning':
        workerLogs.push(msg.message);
        break;
      case 'partial':
        if (!settings.partial) break;
        if (typeof msg.text === 'string' && msg.text.trim()) {
          if (capFlash) clearCaptionFlash();
          currentPartial = convertText(msg.text.trim());
          renderPreview();
          renderCaption();
          launcher.classList.add('speaking');
        }
        break;
      case 'final':
        currentPartial = '';
        renderPreview();
        renderCaption();
        launcher.classList.remove('speaking');
        if (msg.text && msg.text.trim()) {
          handleFinalUtterance(convertText(msg.text));
        }
        break;
      case 'speech':
        if (!msg.active && !currentPartial) {
          lastStatusText = '';
        }
        break;
      case 'started':
        // started is reported locally; nothing extra to do
        break;
      case 'stopped':
        break;
      case 'import-progress':
        if (msg.text) {
          progress = { text: msg.text };
          setStatus(msg.text, '');
          render();
        }
        break;
      case 'imported':
        handleImported(msg.names || [], msg.failed || []);
        break;
      case 'export-progress':
        if (exporting && msg.text) {
          progress = { text: msg.text };
          setStatus(msg.text, '');
          render();
        }
        break;
      case 'export-done':
        finishExport(null, msg);
        break;
      case 'export-error':
        finishExport(msg.message || '匯出模型失敗');
        break;
      case 'cache-info':
        break;
      case 'log':
        workerLogs.push(msg.text);
        if (workerLogs.length > 60) workerLogs.shift();
        break;
      default:
        break;
    }
  }

  // ---------- model download / import ----------
  downloadBtn.addEventListener('click', () => {
    if (state === 'downloading' || state === 'initializing' || exporting) return;
    // If the worker exists in a broken state, recreate it for a clean retry.
    if (state === 'error' && worker) {
      try { worker.terminate(); } catch (_) {}
      worker = null;
    }
    progress = { text: '檢查模型…' };
    startInit();
  });

  function cancelDownload() {
    if (!(state === 'downloading' || state === 'cached' || state === 'initializing')) return;
    if (worker) { try { worker.terminate(); } catch (_) {} worker = null; }
    if (listening) stopListening();
    pendingStart = false;
    currentPartial = '';
    progress = null;
    state = 'idle';
    setStatus('已取消下載。已下載完成的檔案會留在快取，下次可接續。', '');
    render();
    probeCache().then(() => render());
  }
  cancelBtn.addEventListener('click', cancelDownload);

  function downloadBlob(blob, filename) {
    const url = URL.createObjectURL(blob);
    const a = document.createElement('a');
    a.href = url;
    a.download = filename;
    a.rel = 'noopener';
    a.style.display = 'none';
    document.body.appendChild(a);
    try { a.click(); } catch (_) {}
    setTimeout(() => {
      try { a.remove(); } catch (_) {}
      try { URL.revokeObjectURL(url); } catch (_) {}
    }, 180000);
  }

  function finishExport(errMsg, msg) {
    exporting = false;
    progress = null;
    const waiters = exportWaiters;
    exportWaiters = [];
    if (errMsg) {
      setStatus('匯出模型失敗：' + errMsg, 'err');
      render();
      for (const w of waiters) w.reject(new Error(errMsg));
      return;
    }
    const blob = msg && msg.blob;
    const filename = (msg && msg.filename) || 'YehOpenCodeVoice-sherpa-v2.0.4.zip';
    if (!blob) { finishExport('沒有取得模型檔'); return; }
    downloadBlob(blob, filename);
    setStatus('已匯出模型檔 ' + filename + '（' + (blob.size / 1048576).toFixed(1) + ' MB）。請保存到「檔案」；日後用「匯入模型檔」選這個 .zip 即可還原，不必重新下載。', 'ok');
    render();
    for (const w of waiters) w.resolve({ blob, filename });
  }

  function startExport() {
    if (exporting) return Promise.reject(new Error('正在匯出中'));
    if (state !== 'ready') return Promise.reject(new Error('模型尚未就緒'));
    exporting = true;
    progress = { text: '準備匯出模型（約 256 MB）…' };
    setStatus('正在匯出模型為 .zip（約 256 MB），請保持此頁面開啟…', '');
    render();
    const p = new Promise((resolve, reject) => { exportWaiters.push({ resolve, reject }); });
    try {
      ensureWorker().postMessage({ type: 'export-files' });
    } catch (err) {
      finishExport((err && err.message) ? err.message : String(err));
    }
    return p;
  }
  exportBtn.addEventListener('click', () => {
    startExport().catch(() => {});
  });

  importBtn.addEventListener('click', () => fileInput.click());

  fileInput.addEventListener('change', async () => {
    const files = [...(fileInput.files || [])];
    fileInput.value = '';
    if (!files.length) return;
    if (state === 'downloading' || state === 'initializing' || exporting) return;
    if (files.length !== 1) {
      setStatus('匯入模型檔一次只能選擇一個 .zip。', 'err');
      return;
    }
    if (!/\.zip$/i.test(files[0].name)) {
      setStatus('匯入模型檔只接受單一 .zip，不可選擇原始模型檔。', 'err');
      return;
    }
    const picked = [];
    for (const f of files) {
      try { picked.push({ name: f.name, data: await f.arrayBuffer() }); } catch (_) {}
    }
    if (!picked.length) {
      setStatus('讀取檔案失敗，請再試一次。', 'err');
      return;
    }
    setStatus('正在驗證模型檔（SHA-256）並寫入瀏覽器快取…', '');
    if (state === 'error' && worker) {
      try { worker.terminate(); } catch (_) {}
      worker = null;
    }
    progress = { text: '驗證模型檔（SHA-256）…' };
    render();
    try {
      ensureWorker().postMessage({ type: 'import-files', files: picked }, picked.map((p) => p.data));
    } catch (err) {
      progress = null;
      setStatus('匯入模型失敗：' + (err && err.message ? err.message : String(err)), 'err');
      render();
    }
  });

  async function handleImported(names, failed) {
    failed = failed || [];
    progress = null;
    const failText = failed.map((f) => f.name + '（' + f.reason + '）').join('；');
    if (!names.length) {
      if (state !== 'ready') state = 'idle';
      setStatus('匯入失敗：模型檔驗證未通過 — ' + (failText || '沒有可匯入的檔案'), 'err');
      render();
      return;
    }
    let msg = '已通過 SHA-256 驗證並匯入 ' + names.length + ' 個模型檔';
    if (failed.length) msg += '；未通過驗證（已略過）：' + failText;
    if (state === 'ready') {
      setStatus(msg + '。', failed.length ? 'err' : 'ok');
      render();
      return;
    }
    // Check whether all six files are now in the cache.
    let all = true;
    try {
      const cache = await caches.open(CACHE_NAME);
      for (const name of ALL_FILES) {
        if (!(await cache.match(cacheUrl(name)))) { all = false; break; }
      }
    } catch (_) { all = false; }
    if (all) {
      state = 'idle';
      setStatus(msg + '；正在載入模型…', failed.length ? 'err' : '');
      render();
      startInit();
    } else {
      state = 'idle';
      setStatus(msg + '；尚缺的檔案之後會向主機下載。', failed.length ? 'err' : '');
      render();
    }
  }

  // ---------- microphone capture ----------
  function resampleLinear(input, inRate, outRate) {
    const ratio = inRate / outRate;
    const outLen = Math.max(1, Math.round(input.length / ratio));
    const out = new Float32Array(outLen);
    for (let i = 0; i < outLen; i++) {
      const pos = i * ratio;
      const i0 = Math.floor(pos);
      const frac = pos - i0;
      const a = input[Math.min(i0, input.length - 1)];
      const b = input[Math.min(i0 + 1, input.length - 1)];
      out[i] = a + (b - a) * frac;
    }
    return out;
  }

  async function startMicCapture(token) {
    if (!navigator.mediaDevices || !navigator.mediaDevices.getUserMedia) {
      throw new Error('這個瀏覽器不支援麥克風擷取（需要 HTTPS 與 getUserMedia）。');
    }
    let stream = null, ctx = null, source = null, proc = null, sink = null;
    const abort = () => {
      if (proc) { try { proc.onaudioprocess = null; proc.disconnect(); } catch (_) {} }
      if (source) { try { source.disconnect(); } catch (_) {} }
      if (sink) { try { sink.disconnect(); } catch (_) {} }
      if (stream) { try { stream.getTracks().forEach((t) => { try { t.stop(); } catch (_) {} }); } catch (_) {} }
      if (ctx) { try { if (ctx.state !== 'closed') ctx.close().catch(() => {}); } catch (_) {} }
      stream = ctx = source = proc = sink = null;
    };
    try {
      stream = await navigator.mediaDevices.getUserMedia({
        audio: { channelCount: 1, echoCancellation: true, noiseSuppression: true, autoGainControl: true },
        video: false,
      });
      if (token !== listenToken || !listening) { abort(); return false; }
      // Registered so a stop during AudioContext resume can release the mic
      // immediately instead of waiting for the slow mobile audio stack.
      pendingStartCleanup = abort;
      const AC = window.AudioContext || window.webkitAudioContext;
      try { ctx = new AC({ sampleRate: TARGET_RATE }); } catch (_) {}
      if (!ctx) ctx = new AC();
      try { if (ctx.state === 'suspended') await ctx.resume(); } catch (_) {}
      if (token !== listenToken || !listening) { abort(); return false; }
      source = ctx.createMediaStreamSource(stream);
      proc = ctx.createScriptProcessor(2048, 1, 1);
      const ctxSampleRate = ctx.sampleRate;
      proc.onaudioprocess = (ev) => {
        if (token !== listenToken || !listening || !worker) return;
        const data = ev.inputBuffer.getChannelData(0);
        let samples;
        if (Math.abs(ctxSampleRate - TARGET_RATE) < 1) {
          samples = new Float32Array(data);
        } else {
          samples = resampleLinear(data, ctxSampleRate, TARGET_RATE);
        }
        if (samples.length) {
          worker.postMessage({ type: 'audio', samples, sampleRate: TARGET_RATE }, [samples.buffer]);
        }
      };
      sink = ctx.createGain();
      sink.gain.value = 0;
      source.connect(proc);
      proc.connect(sink);
      sink.connect(ctx.destination);
      if (token !== listenToken || !listening) { abort(); return false; }
      if (pendingStartCleanup === abort) pendingStartCleanup = null;
      // Transfer ownership to the globals only once this attempt is still current.
      audioCtx = ctx; mediaStream = stream; sourceNode = source; procNode = proc; sinkNode = sink;
      stream = ctx = source = proc = sink = null;
      return true;
    } catch (err) {
      abort();
      if (pendingStartCleanup === abort) pendingStartCleanup = null;
      throw err;
    }
  }

  function cancelPendingStart() {
    const cleanup = pendingStartCleanup;
    pendingStartCleanup = null;
    if (cleanup) { try { cleanup(); } catch (_) {} }
  }

  function releaseMicCapture() {
    try { if (procNode) { procNode.onaudioprocess = null; procNode.disconnect(); } } catch (_) {}
    try { if (sourceNode) sourceNode.disconnect(); } catch (_) {}
    try { if (sinkNode) sinkNode.disconnect(); } catch (_) {}
    try { if (mediaStream) mediaStream.getTracks().forEach((t) => { try { t.stop(); } catch (_) {} }); } catch (_) {}
    try { if (audioCtx && audioCtx.state !== 'closed') audioCtx.close().catch(() => {}); } catch (_) {}
    procNode = sourceNode = sinkNode = mediaStream = audioCtx = null;
  }

  async function requestWakeLock() {
    try {
      if ('wakeLock' in navigator && navigator.wakeLock && navigator.wakeLock.request) {
        wakeLock = await navigator.wakeLock.request('screen');
      }
    } catch (_) { wakeLock = null; }
  }
  function releaseWakeLock() {
    try { if (wakeLock) wakeLock.release(); } catch (_) {}
    wakeLock = null;
  }

  // Short press on the grey/not-ready mic: load models already in the cache
  // (becomes ready, does NOT start listening). Never opens or closes the
  // settings panel; missing models or load errors only show a brief toast
  // telling the user to long-press the mic. A second press when ready starts
  // listening.
  function loadModelsFromCache() {
    if (state === 'ready') return true;
    if (state === 'downloading' || state === 'initializing' || state === 'probing') return false;
    if (state === 'cached') { startInit(); return false; }
    if (state === 'idle') {
      probeCache().then((s) => {
        if (s === 'cached') startInit();
        else if (s === 'idle') showToast(MODEL_MISSING_TOAST);
        render();
      });
      return false;
    }
    if (state === 'error') showToast(MODEL_MISSING_TOAST);
    return false;
  }

  async function startListening() {
    if (collapsed || listening || remoteOpen) return;
    if (state !== 'ready') {
      loadModelsFromCache();
      return;
    }
    const token = ++listenToken;
    listening = true;
    currentPartial = '';
    listenMode = 'dictate';
    cancelCaptionGesture();
    clearCaptionFlash();
    resetHistory();
    setStatus('正在啟動麥克風…', '');
    render();
    // Preload OpenCC in parallel with mic startup so the first result is
    // already converted; never block listening for more than a few seconds.
    const openccReady = Promise.race([
      ensureOpenCC().catch(() => null),
      new Promise((resolve) => setTimeout(resolve, 4000)),
    ]);
    let captured = false;
    try {
      captured = await startMicCapture(token);
    } catch (err) {
      if (token !== listenToken || !listening) return;
      listening = false;
      const m = (err && err.message) ? err.message : String(err);
      const hint = /NotAllowed|Permission|denied/i.test(m) ? '麥克風權限被拒絕：請在瀏覽器網址列的網站設定允許麥克風，再試一次。' : m;
      setStatus('無法使用麥克風：' + hint, 'err');
      render();
      return;
    }
    if (!captured || token !== listenToken || !listening) return;
    await openccReady;
    if (token !== listenToken || !listening) return;
    if (worker) worker.postMessage({ type: 'start', language: settings.language });
    requestWakeLock();
    setStatus('聆聽中…說話後停頓，文字會自動定稿插入提示詞框。', 'ok');
    render();
  }

  function stopListening() {
    if (!listening) return;
    listenToken++;
    listening = false;
    cancelPendingStart();
    cancelCaptionGesture();
    clearCaptionFlash();
    releaseMicCapture();
    releaseWakeLock();
    currentPartial = '';
    if (worker) worker.postMessage({ type: 'stop' });
    setStatus('已停止聆聽。', '');
    render();
    if (pendingUpdateRev) setTimeout(() => { if (!listening) checkVoiceUpdate(true); }, 500);
  }

  function toggleListening() {
    if (collapsed || remoteOpen) return;
    if (listening) stopListening();
    else startListening();
  }

  // ---------- panel actions ----------
  function openPanel() {
    if (collapsed) return;
    settings.panelOpen = true;
    saveSettings();
    render();
    refreshPushUi();
    refreshRecoveryUi(true);
    refreshRemoteUi();
    pushHeartbeatNow();
    if (state === 'cached') {
      startInit();
    } else if (state === 'idle' && !listening) {
      probeCache().then((s) => { if (s === 'cached') startInit(); });
    }
  }
  function closePanel() {
    settings.panelOpen = false;
    saveSettings();
    render();
  }

  // ---------- caption capsule gestures & floating edit buttons ----------
  // Short tap on the caption: switch 讀寫模式 ↔ 指令模式 without stopping the
  // microphone (and drop the utterance that is still being heard).
  // Hold still 0.6s: show/hide the six edit buttons right above the caption.
  let captionGesture = null;
  let suppressCaptionClickUntil = 0;
  const CAPTION_CLICK_SUPPRESS_MS = 450;

  function setCaptionHoldProgress(p) {
    caption.style.setProperty('--yev-cap-progress', String(Math.max(0, Math.min(1, p))));
  }
  function cancelCaptionHold(g) {
    if (g) {
      if (g.holdRaf) cancelAnimationFrame(g.holdRaf);
      if (g.holdTimer) clearTimeout(g.holdTimer);
      g.holdRaf = 0;
      g.holdTimer = 0;
    }
    caption.classList.remove('holding');
    setCaptionHoldProgress(0);
  }
  function cancelCaptionGesture() {
    const g = captionGesture;
    if (!g) {
      caption.classList.remove('holding', 'pressed');
      setCaptionHoldProgress(0);
      return;
    }
    captionGesture = null;
    cancelCaptionHold(g);
    caption.classList.remove('pressed');
    try { caption.releasePointerCapture(g.id); } catch (_) {}
  }
  function toggleEditActions() {
    if (!listening) return actionsOpen;
    actionsOpen = !actionsOpen;
    saveActionsOpen();
    renderCaption();
    return actionsOpen;
  }

  caption.addEventListener('pointerdown', (ev) => {
    if (ev.pointerType === 'mouse' && ev.button !== 0) return;
    if (!listening && !currentPartial) return;
    if (captionGesture) return;
    if (ev.cancelable) ev.preventDefault();
    try { caption.setPointerCapture(ev.pointerId); } catch (_) {}
    const g = {
      id: ev.pointerId, startX: ev.clientX, startY: ev.clientY,
      startTime: performance.now(), longFired: false, moved: false,
      holdTimer: 0, holdRaf: 0,
    };
    captionGesture = g;
    caption.classList.add('holding', 'pressed');
    setCaptionHoldProgress(0);
    const tick = () => {
      if (captionGesture !== g || g.moved || g.longFired) return;
      const p = Math.min(1, (performance.now() - g.startTime) / HOLD_MS);
      setCaptionHoldProgress(p);
      if (p < 1) g.holdRaf = requestAnimationFrame(tick);
    };
    g.holdRaf = requestAnimationFrame(tick);
    g.holdTimer = setTimeout(() => {
      if (captionGesture !== g || g.moved || g.longFired) return;
      g.longFired = true;
      cancelCaptionHold(g);
      caption.classList.remove('pressed');
      toggleEditActions();
    }, HOLD_MS);
  });
  caption.addEventListener('pointermove', (ev) => {
    const g = captionGesture;
    if (!g || g.id !== ev.pointerId || g.longFired) return;
    if (Math.hypot(ev.clientX - g.startX, ev.clientY - g.startY) > DRAG_THRESHOLD) {
      g.moved = true;
      cancelCaptionHold(g);
      caption.classList.remove('pressed');
    }
  });
  function endCaptionPointer(ev, canceled) {
    const g = captionGesture;
    if (!g || g.id !== ev.pointerId) return;
    captionGesture = null;
    try { caption.releasePointerCapture(ev.pointerId); } catch (_) {}
    suppressCaptionClickUntil = Date.now() + CAPTION_CLICK_SUPPRESS_MS;
    const wasLong = g.longFired;
    const moved = g.moved;
    cancelCaptionHold(g);
    caption.classList.remove('pressed');
    if (canceled || wasLong || moved) return;
    toggleListenMode();
  }
  caption.addEventListener('pointerup', (ev) => endCaptionPointer(ev, false));
  caption.addEventListener('pointercancel', (ev) => endCaptionPointer(ev, true));
  caption.addEventListener('click', (ev) => {
    ev.preventDefault();
    ev.stopPropagation();
    if (ev.detail !== 0 && Date.now() < suppressCaptionClickUntil) return;
    if (ev.detail === 0) toggleListenMode();
  });
  caption.addEventListener('mousedown', (ev) => ev.preventDefault());
  caption.addEventListener('contextmenu', (ev) => ev.preventDefault());
  caption.addEventListener('selectstart', (ev) => ev.preventDefault());
  caption.addEventListener('dragstart', (ev) => ev.preventDefault());
  caption.addEventListener('keydown', (ev) => {
    if (ev.key !== 'Enter' && ev.key !== ' ') return;
    ev.preventDefault();
    ev.stopPropagation();
    toggleListenMode();
  });

  // Buttons and caption presses must not steal focus / collapse the text
  // selection in OpenCode's composer. preventDefault on mousedown keeps the
  // editor focused while the button's click still fires normally.
  actionsEl.addEventListener('mousedown', (ev) => ev.preventDefault());
  actionsEl.addEventListener('contextmenu', (ev) => ev.preventDefault());
  const BUTTON_COMMANDS = {
    undo: 'undo', redo: 'redo', 'delete': 'delete',
    newline: 'newline', 'select-all': 'selectAll', copy: 'copy',
  };
  actionsEl.addEventListener('click', (ev) => {
    const btn = ev.target && ev.target.closest ? ev.target.closest('.yev-action') : null;
    if (!btn) return;
    ev.preventDefault();
    ev.stopPropagation();
    const id = BUTTON_COMMANDS[btn.getAttribute('data-action') || ''];
    if (!id) return;
    runCommand({ id, edit: true });
  });

  // ---------- floating launcher gestures ----------
  // Tap: open the panel (not ready) or toggle listening (ready).
  // Hold still 0.6s: toggle the settings panel without touching the
  // microphone (works while listening).
  // Hold and move: the circle follows the pointer; releasing always collapses
  // it into a thin line at the right edge (position is never persisted).
  // While collapsed the line only expands back on a short tap; long press,
  // drag, context menu and Alt+M / Alt+V are ignored. If it was listening,
  // capture keeps running in the background until the line is expanded and
  // the circle is pressed to stop.
  let launcherGesture = null;
  let suppressLauncherClickUntil = 0;
  const LAUNCHER_TAP_MAX_MS = 500;
  const LAUNCHER_CLICK_SUPPRESS_MS = 450;
  const LAUNCHER_INLINE_PROPS = ['left', 'top', 'right', 'bottom', 'width', 'height', 'transition'];

  function clearLauncherInline() {
    for (const prop of LAUNCHER_INLINE_PROPS) launcher.style.removeProperty(prop);
  }
  function cancelHoldVisual(g) {
    if (g) {
      if (g.holdRaf) cancelAnimationFrame(g.holdRaf);
      if (g.holdTimer) clearTimeout(g.holdTimer);
      g.holdRaf = 0;
      g.holdTimer = 0;
    }
    launcher.classList.remove('holding');
    launcher.style.removeProperty('--yev-hold-deg');
  }
  function launcherBox() {
    const r = launcher.getBoundingClientRect();
    const w = launcher.offsetWidth || r.width;
    const h = launcher.offsetHeight || r.height;
    return { left: r.left + (r.width - w) / 2, top: r.top + (r.height - h) / 2, width: w, height: h };
  }
  function collapseFromDrag(from) {
    collapsed = true;
    cancelCaptionGesture();
    clearToast();
    if (settings.panelOpen) {
      settings.panelOpen = false;
      saveSettings();
    }
    launcher.classList.remove('holding', 'dragging');
    clearLauncherInline();
    render();
    const target = launcher.getBoundingClientRect();
    if (!from || typeof launcher.animate !== 'function' || !(target.width > 0)) return;
    const tw = launcher.offsetWidth || target.width;
    const th = launcher.offsetHeight || target.height;
    const tLeft = target.left + (target.width - tw) / 2;
    const tTop = target.top + (target.height - th) / 2;
    if (Math.abs(from.left - tLeft) < 1 && Math.abs(from.top - tTop) < 1 && Math.abs(from.width - tw) < 1 && Math.abs(from.height - th) < 1) return;
    launcher.style.left = from.left + 'px';
    launcher.style.top = from.top + 'px';
    launcher.style.width = from.width + 'px';
    launcher.style.height = from.height + 'px';
    launcher.style.right = 'auto';
    launcher.style.bottom = 'auto';
    launcher.style.transition = 'none';
    let anim = null;
    try {
      anim = launcher.animate([
        { left: from.left + 'px', top: from.top + 'px', width: from.width + 'px', height: from.height + 'px', borderRadius: '50%', opacity: 0.88 },
        { left: tLeft + 'px', top: tTop + 'px', width: tw + 'px', height: th + 'px', borderRadius: '999px', opacity: 0.85 },
      ], { duration: 280, easing: 'cubic-bezier(.2,.8,.2,1)' });
    } catch (_) {
      clearLauncherInline();
      return;
    }
    if (anim) {
      const done = () => { clearLauncherInline(); };
      anim.onfinish = done;
      anim.oncancel = done;
    }
  }
  function expandLauncher() {
    if (!collapsed) return;
    collapsed = false;
    clearLauncherInline();
    launcher.classList.remove('holding', 'dragging');
    render();
  }
  function launcherShortPress() {
    if (collapsed) return;
    if (listening) { stopListening(); return; }
    if (state === 'ready') { startListening(); return; }
    loadModelsFromCache();
  }

  launcher.addEventListener('pointerdown', (ev) => {
    if (ev.pointerType === 'mouse' && ev.button !== 0) return;
    if (launcherGesture) return;
    try { launcher.setPointerCapture(ev.pointerId); } catch (_) {}
    if (collapsed) {
      launcherGesture = {
        mode: 'collapsed', id: ev.pointerId, startX: ev.clientX, startY: ev.clientY,
        startTime: performance.now(),
      };
      return;
    }
    const box = launcherBox();
    const g = {
      mode: 'expanded', id: ev.pointerId, startX: ev.clientX, startY: ev.clientY,
      startTime: performance.now(), dragging: false, longFired: false,
      holdTimer: 0, holdRaf: 0, offsetX: ev.clientX - box.left, offsetY: ev.clientY - box.top,
      width: box.width, height: box.height, left: box.left, top: box.top,
    };
    launcherGesture = g;
    launcher.classList.add('holding');
    launcher.style.setProperty('--yev-hold-deg', '0deg');
    const tick = () => {
      if (launcherGesture !== g || g.dragging || g.longFired) return;
      const p = Math.min(1, (performance.now() - g.startTime) / HOLD_MS);
      launcher.style.setProperty('--yev-hold-deg', (p * 360).toFixed(1) + 'deg');
      if (p < 1) g.holdRaf = requestAnimationFrame(tick);
    };
    g.holdRaf = requestAnimationFrame(tick);
    g.holdTimer = setTimeout(() => {
      if (launcherGesture !== g || g.dragging || g.longFired) return;
      g.longFired = true;
      cancelHoldVisual(g);
      if (settings.panelOpen) closePanel();
      else openPanel();
    }, HOLD_MS);
  });

  launcher.addEventListener('pointermove', (ev) => {
    const g = launcherGesture;
    if (!g || g.id !== ev.pointerId || g.mode !== 'expanded' || g.longFired) return;
    const dx = ev.clientX - g.startX;
    const dy = ev.clientY - g.startY;
    if (!g.dragging) {
      if (Math.hypot(dx, dy) < DRAG_THRESHOLD) return;
      g.dragging = true;
      cancelHoldVisual(g);
      launcher.classList.add('dragging');
    }
    if (ev.cancelable) ev.preventDefault();
    const margin = 4;
    const maxLeft = Math.max(margin, window.innerWidth - g.width - margin);
    const maxTop = Math.max(margin, window.innerHeight - g.height - margin);
    g.left = Math.min(maxLeft, Math.max(margin, ev.clientX - g.offsetX));
    g.top = Math.min(maxTop, Math.max(margin, ev.clientY - g.offsetY));
    launcher.style.left = g.left + 'px';
    launcher.style.top = g.top + 'px';
    launcher.style.right = 'auto';
    launcher.style.bottom = 'auto';
  });

  function endLauncherPointer(ev, canceled) {
    const g = launcherGesture;
    if (!g || g.id !== ev.pointerId) return;
    launcherGesture = null;
    try { launcher.releasePointerCapture(ev.pointerId); } catch (_) {}
    suppressLauncherClickUntil = Date.now() + LAUNCHER_CLICK_SUPPRESS_MS;
    if (g.mode === 'collapsed') {
      if (canceled) return;
      const held = performance.now() - g.startTime;
      const dist = Math.hypot(ev.clientX - g.startX, ev.clientY - g.startY);
      if (held < LAUNCHER_TAP_MAX_MS && dist < DRAG_THRESHOLD) expandLauncher();
      return;
    }
    cancelHoldVisual(g);
    launcher.classList.remove('holding');
    if (canceled) {
      launcher.classList.remove('dragging');
      clearLauncherInline();
      render();
      return;
    }
    if (g.dragging) {
      launcher.classList.remove('dragging');
      collapseFromDrag({ left: g.left, top: g.top, width: g.width, height: g.height });
      return;
    }
    if (g.longFired) return;
    launcherShortPress();
  }
  launcher.addEventListener('pointerup', (ev) => endLauncherPointer(ev, false));
  launcher.addEventListener('pointercancel', (ev) => endLauncherPointer(ev, true));

  // Suppress synthetic click after pointer gestures and stop iOS long-press
  // callout/selection/drag. Keyboard activation (detail 0) still works.
  launcher.addEventListener('click', (ev) => {
    ev.preventDefault();
    if (ev.detail !== 0 && Date.now() < suppressLauncherClickUntil) return;
    if (collapsed) { expandLauncher(); return; }
    launcherShortPress();
  });
  launcher.addEventListener('contextmenu', (ev) => ev.preventDefault());
  launcher.addEventListener('selectstart', (ev) => ev.preventDefault());
  launcher.addEventListener('dragstart', (ev) => ev.preventDefault());

  closeBtn.addEventListener('click', closePanel);
  mainBtn.addEventListener('click', toggleListening);
  sendBtn.addEventListener('click', () => { sendPrompt(); });

  langSel.addEventListener('change', () => {
    settings.language = langSel.value;
    saveSettings();
    if (worker && state === 'ready') {
      worker.postMessage({ type: 'set-language', language: settings.language });
    }
  });
  scriptSel.addEventListener('change', () => {
    settings.script = scriptSel.value;
    openccConverter = null;
    openccMode = '';
    saveSettings();
    ensureOpenCC().catch(() => null);
  });
  partialChk.addEventListener('change', () => {
    settings.partial = partialChk.checked;
    saveSettings();
    if (!settings.partial) {
      currentPartial = '';
      render();
    }
  });

  // Stop listening when the tab goes to background (mobile browsers may suspend audio anyway).
  // Push state is re-checked and the page-online heartbeat is reported right away
  // when the page returns to the foreground; while hidden the heartbeat interval
  // stretches to 5 minutes to save battery.
  document.addEventListener('visibilitychange', () => {
    if (document.hidden) {
      if (listening) stopListening();
      // Tell the host this device is no longer looking at the page so
      // automatic completion notifications are delivered again. The 5-minute
      // background heartbeat keeps the subscription alive afterwards.
      pushHeartbeatNow(false);
      schedulePushHeartbeat(PUSH_HEARTBEAT_BG_MS);
    } else {
      onPushForeground();
      checkVoiceUpdate(false);
    }
  });
  window.addEventListener('pagehide', () => { pushHeartbeatNow(false); });
  window.addEventListener('focus', () => { onPushForeground(); });
  window.addEventListener('online', () => {
    pushHeartbeatNow();
    if (!pushStatus.loaded) refreshPushUi();
    checkVoiceUpdate(false);
  });

  // Keep only our floating controls anchored above the visual viewport
  // (iPhone keyboard / browser toolbars). The OpenCode page itself is never
  // moved or scrolled from JS; native focus handles bringing the composer up.
  syncKeyboardViewport();
  if (window.visualViewport) {
    window.visualViewport.addEventListener('resize', syncKeyboardViewport);
    window.visualViewport.addEventListener('scroll', syncKeyboardViewport);
  }
  window.addEventListener('resize', syncKeyboardViewport);
  window.addEventListener('orientationchange', () => { setTimeout(syncKeyboardViewport, 350); });
  document.addEventListener('focusout', () => { setTimeout(syncKeyboardViewport, 180); }, true);

  // Keyboard shortcuts on desktop. Ignored entirely while the launcher is
  // collapsed (the line only expands on a tap).
  window.addEventListener('keydown', (ev) => {
    if (remoteOpen) return;
    if (!ev.altKey || ev.ctrlKey || ev.metaKey) return;
    if (collapsed) return;
    const k = (ev.key || '').toLowerCase();
    if (k === 'v') {
      ev.preventDefault();
      toggleListening();
    } else if (k === 'm') {
      ev.preventDefault();
      if (settings.panelOpen) closePanel();
      else openPanel();
    }
  }, true);

  // ---------- Push notifications (OpenCode finished -> iPhone PWA) ----------
  // Web Push (VAPID + aes128gcm) handled by the Go gateway; the service
  // worker displays notifications. Subscription is tied to this browser's
  // /__voice/ service worker registration.
  //
  // Quota model (host side): each device may receive N automatic completion /
  // failure notifications. Opening this page (page-online heartbeat) or tapping
  // any notification refills the full quota. If the quota stays used up for 12
  // hours without either, the host removes the subscription and remembers the
  // endpoint only as a hash (auto-disabled). This page never subscribes on its
  // own: only an explicit tap on "訂閱推播" creates/registers a subscription.
  const PUSH_HEARTBEAT_FG_MS = 60000;
  const PUSH_HEARTBEAT_BG_MS = 300000;
  const PUSH_DOT_LABELS = {
    green: '推播狀態：已訂閱',
    gray: '推播狀態：未訂閱',
    orange: '推播狀態：已自動停用（額度用完後 12 小時內未開啟頁面或點開通知）',
    red: '推播狀態：通知權限已被瀏覽器封鎖',
    unknown: '推播狀態無法確認（主機未連線或尚未登入）',
  };
  const PUSH_AUTO_DISABLED_TEXT = '此裝置的推播已因「額度用完後 12 小時內未開啟頁面或點開通知」自動停用。要恢復請按「訂閱推播」。';
  let pushStatus = {
    supported: false, permission: 'default', loaded: false,
    subscribed: false, deviceState: 'none',
    autoDisabled: false, disabledReason: '', disabledAt: '',
    endpoint: '',
    quota: 0, used: 0, remaining: 0, exhausted: false, exhaustedAt: '',
    serverSubs: 0, watching: false, keyMismatch: false, error: '',
    lastNotifyAt: '', lastNotifyTitle: '', lastReceiptAt: '', lastReceiptOk: false,
    lastReceiptTag: '', lastReceiptError: '', receiptCount: 0,
  };
  let pushBusy = false;
  let pushRefreshing = false;
  let swRegPromise = null;
  let pushHeartbeatTimer = 0;
  let pushHeartbeatInFlight = false;
  let pushHeartbeatQueued = false;
  let pushHeartbeatQueuedForeground = null;

  function pushSupported() {
    return ('serviceWorker' in navigator) && ('PushManager' in window) && ('Notification' in window);
  }
  function b64urlToU8(value) {
    let s = String(value || '').replace(/-/g, '+').replace(/_/g, '/');
    while (s.length % 4) s += '=';
    const bin = atob(s);
    const out = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
    return out;
  }
  function u8Equal(a, b) {
    if (!a || !b || a.length !== b.length) return false;
    for (let i = 0; i < a.length; i++) if (a[i] !== b[i]) return false;
    return true;
  }
  async function getSwRegistration() {
    if (!('serviceWorker' in navigator)) return null;
    if (swRegPromise) { try { return await swRegPromise; } catch (_) { swRegPromise = null; } }
    try {
      const reg = await navigator.serviceWorker.getRegistration('/__voice/');
      if (reg) return reg;
    } catch (_) {}
    try {
      swRegPromise = navigator.serviceWorker.register('/__voice/sw.js', { scope: '/__voice/' });
      const reg = await swRegPromise;
      swRegPromise = null;
      return reg;
    } catch (_) { swRegPromise = null; return null; }
  }
  async function waitForActiveWorker(reg) {
    if (!reg) return null;
    if (reg.active) return reg;
    const w = reg.installing || reg.waiting;
    if (!w) return reg;
    await new Promise((resolve) => {
      let done = false;
      const fin = () => { if (!done) { done = true; resolve(); } };
      w.addEventListener('statechange', () => { if (w.state === 'activated' || w.state === 'redundant') fin(); });
      setTimeout(fin, 8000);
    });
    return reg;
  }
  function subscriptionPayload(sub) {
    try {
      if (typeof sub.toJSON === 'function') {
        const j = sub.toJSON();
        if (j && j.endpoint && j.keys) return j;
      }
    } catch (_) {}
    try {
      const p256 = sub.getKey('p256dh');
      const auth = sub.getKey('auth');
      if (!p256 || !auth) return null;
      const enc = (buf) => {
        const u8 = new Uint8Array(buf);
        let s = '';
        for (let i = 0; i < u8.length; i++) s += String.fromCharCode(u8[i]);
        return btoa(s).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '');
      };
      return { endpoint: sub.endpoint, expirationTime: sub.expirationTime, keys: { p256dh: enc(p256), auth: enc(auth) } };
    } catch (_) { return null; }
  }
  // OpenCode 2.6.x no longer issues a session cookie to the browser: after
  // pairing it stores the server token in browser storage and sends HTTP Basic
  // auth ("opencode:<token>") on its own API requests. mirror that header on
  // this tool's authenticated endpoints. On 2.4.x no token exists, so no
  // Authorization header is added and the cookie session keeps working.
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

  function opencodeAuthHeaders() {
    const token = opencodeStoredToken();
    if (!token) return {};
    try {
      const bytes = new TextEncoder().encode('opencode:' + token);
      let bin = '';
      for (let i = 0; i < bytes.length; i++) bin += String.fromCharCode(bytes[i]);
      return { Authorization: 'Basic ' + btoa(bin) };
    } catch (_) { return {}; }
  }

  function withOpencodeAuth(options) {
    const opts = Object.assign({}, options || {});
    const auth = opencodeAuthHeaders();
    if (Object.keys(auth).length) {
      opts.headers = Object.assign({}, opts.headers || {}, auth);
    }
    return opts;
  }

  async function pushApi(path, options) {
    let resp;
    try {
      resp = await fetch('/__voice/push/' + path, withOpencodeAuth(Object.assign({ cache: 'no-store' }, options || {})));
    } catch (err) {
      throw new Error('無法連線本工具主機：' + (err && err.message ? err.message : err));
    }
    let data = null;
    try { data = await resp.json(); } catch (_) {}
    if (!resp.ok) throw new Error((data && data.error) || ('本工具主機回應 HTTP ' + resp.status));
    return data || {};
  }

  // deviceState: 'active' (host has this endpoint and sends to it),
  // 'disabled' (host auto-disabled it after 12h of an exhausted quota) or
  // 'none' (host does not know this endpoint). Never creates a subscription.
  function applyPushDevice(reply) {
    if (!reply || typeof reply !== 'object') return;
    const quota = typeof reply.quota === 'number' ? reply.quota : pushStatus.quota;
    const stateName = reply.state === 'active' || reply.state === 'disabled' ? reply.state : 'none';
    const used = typeof reply.used === 'number' ? reply.used : 0;
    const remaining = typeof reply.remaining === 'number' ? reply.remaining : Math.max(0, quota - used);
    pushStatus.quota = quota;
    pushStatus.used = used;
    pushStatus.remaining = Math.max(0, remaining);
    pushStatus.exhausted = !!reply.exhausted;
    pushStatus.exhaustedAt = reply.exhaustedAt || '';
    pushStatus.deviceState = stateName;
    if (stateName === 'active') {
      pushStatus.subscribed = true;
      pushStatus.autoDisabled = false;
      pushStatus.disabledReason = '';
      pushStatus.disabledAt = '';
    } else if (stateName === 'disabled') {
      pushStatus.subscribed = false;
      pushStatus.autoDisabled = true;
      pushStatus.disabledReason = reply.disabledReason || 'quota_expired';
      pushStatus.disabledAt = reply.disabledAt || '';
      pushStatus.remaining = 0;
    } else {
      pushStatus.subscribed = false;
      pushStatus.autoDisabled = false;
      pushStatus.disabledReason = '';
      pushStatus.disabledAt = '';
      pushStatus.used = 0;
      pushStatus.remaining = Math.max(0, quota);
      pushStatus.exhausted = false;
      pushStatus.exhaustedAt = '';
    }
  }

  async function dropBrowserSubscription() {
    try {
      const reg = await navigator.serviceWorker.getRegistration('/__voice/');
      const sub = reg ? await reg.pushManager.getSubscription() : null;
      if (sub && typeof sub.unsubscribe === 'function') await sub.unsubscribe();
    } catch (_) {}
  }

  // Page-online heartbeat: refills THIS browser's active subscription on the
  // host (never creates one) and reports whether the page is currently visible
  // so the host can skip automatic notifications while the user is already
  // looking at OpenCode. Runs every 60s in the foreground, every 5 minutes
  // while hidden, and immediately on load / hidden / foreground / focus /
  // openPanel / online. The next run is always scheduled only after the
  // previous one finished, so requests never pile up.
  function pushCanHeartbeat() {
    const p = pushStatus;
    return !!(p.supported && p.subscribed && p.deviceState === 'active' && p.endpoint);
  }
  function pushHeartbeatDelay() {
    return document.hidden ? PUSH_HEARTBEAT_BG_MS : PUSH_HEARTBEAT_FG_MS;
  }
  function schedulePushHeartbeat(delay) {
    if (pushHeartbeatTimer) { clearTimeout(pushHeartbeatTimer); pushHeartbeatTimer = 0; }
    if (!pushCanHeartbeat()) return;
    const wait = typeof delay === 'number' ? delay : pushHeartbeatDelay();
    pushHeartbeatTimer = setTimeout(() => {
      pushHeartbeatTimer = 0;
      pushHeartbeatNow();
    }, Math.max(1000, wait));
  }
  async function pushHeartbeatNow(foregroundOverride) {
    if (!pushCanHeartbeat()) { schedulePushHeartbeat(); return; }
    const foreground = typeof foregroundOverride === 'boolean' ? foregroundOverride : !document.hidden;
    if (pushHeartbeatInFlight) {
      pushHeartbeatQueued = true;
      pushHeartbeatQueuedForeground = foreground;
      return;
    }
    pushHeartbeatInFlight = true;
    const endpoint = pushStatus.endpoint;
    try {
      const res = await pushApi('heartbeat', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        keepalive: true,
        body: JSON.stringify({ endpoint, foreground }),
      });
      if (res && res.ok && pushStatus.endpoint === endpoint) {
        applyPushDevice(res);
        if (pushStatus.deviceState === 'disabled') await dropBrowserSubscription();
        renderPush();
      }
    } catch (_) {
      // Heartbeat failures stay silent: keep the current state as-is.
    } finally {
      pushHeartbeatInFlight = false;
      const again = pushHeartbeatQueued;
      const nextForeground = pushHeartbeatQueuedForeground;
      pushHeartbeatQueued = false;
      pushHeartbeatQueuedForeground = null;
      if (pushHeartbeatTimer) { clearTimeout(pushHeartbeatTimer); pushHeartbeatTimer = 0; }
      if (again && pushCanHeartbeat()) {
        pushHeartbeatNow(nextForeground);
      } else {
        schedulePushHeartbeat();
      }
    }
  }
  function onPushForeground() {
    if (document.hidden) return;
    refreshPushUi().then(() => pushHeartbeatNow());
    refreshRecoveryUi(true);
  }

  // Top-right dot: green = subscribed, grey = not subscribed (never enabled or
  // manually disabled), orange = auto-disabled after 12h, red = notification
  // permission blocked, hollow grey = host unreachable / unknown.
  function pushDotMode() {
    const p = pushStatus;
    if (!p.supported) return 'gray';
    if (p.permission === 'denied') return 'red';
    if (!p.loaded) return 'unknown';
    if (p.deviceState === 'disabled' || p.autoDisabled) return 'orange';
    if (p.subscribed && p.deviceState === 'active') return 'green';
    return 'gray';
  }
  function renderPushDot() {
    const mode = pushDotMode();
    for (const c of ['push-green', 'push-gray', 'push-orange', 'push-red', 'push-unknown']) launcher.classList.remove(c);
    launcher.classList.add('push-' + mode);
    const label = PUSH_DOT_LABELS[mode] || PUSH_DOT_LABELS.unknown;
    if (launcherDot) {
      launcherDot.setAttribute('aria-label', label);
      launcherDot.title = label;
    }
  }

  function renderPush() {
    const p = pushStatus;
    pushEnableBtn.disabled = pushBusy || !p.supported || p.subscribed || p.permission === 'denied';
    pushEnableBtn.textContent = pushBusy ? '處理中…' : (p.subscribed ? '已完成訂閱' : '訂閱推播');
    pushTestBtn.disabled = pushBusy;
    pushLocalBtn.disabled = pushBusy || !p.supported || p.permission !== 'granted';
    // 「停用」also opens the dialog when this device is not subscribed but the
    // host still has subscriptions (for example stale zombie entries).
    pushDisableBtn.disabled = pushBusy || (!p.subscribed && !(typeof p.serverSubs === 'number' && p.serverSubs > 0));
    let text = '';
    let cls = '';
    if (!p.supported) {
      text = '此瀏覽器不支援推播通知。' + PUSH_LIMIT_TEXT;
      cls = 'err';
    } else if (p.error) {
      text = p.error;
      cls = 'err';
    } else if (p.permission === 'denied') {
      text = '通知權限已被拒絕。請到瀏覽器或 iPhone「設定 → 通知 → YehOpenCodeVoice」改為允許後，重新整理再按「訂閱推播」。';
      cls = 'err';
    } else if (p.keyMismatch) {
      text = '主機的推播金鑰已更新，請按「訂閱推播」重新訂閱。';
      cls = 'err';
    } else if (!p.loaded) {
      text = '目前無法確認推播狀態（主機未連線或尚未登入 OpenCode）。請確認本工具主機已啟動並重新整理頁面。';
      cls = 'err';
    } else if (p.deviceState === 'disabled' || p.autoDisabled) {
      text = PUSH_AUTO_DISABLED_TEXT;
    } else if (p.subscribed) {
      const quota = typeof p.quota === 'number' && p.quota > 0 ? p.quota : 0;
      const remaining = typeof p.remaining === 'number' ? Math.max(0, p.remaining) : 0;
      text = '已啟用：OpenCode 完成工作、執行失敗或需要你回答問題時，會推播通知到此裝置。';
      if (quota > 0) {
        text += '\n此裝置推播額度：剩餘 ' + remaining + '／' + quota + ' 次。開啟此頁面或點開任一則推播通知就會補滿；額度用完後會停止通知，12 小時內仍未開啟頁面或點開通知，就會自動停用此裝置的推播。';
      }
      if (!p.watching) text += '\n（OpenCode 事件監聽尚未連線，請稍候）';
      if (p.lastReceiptAt) {
        text += p.lastReceiptOk
          ? '\n上次手機回報：已收到並顯示通知。'
          : '\n上次手機回報：已收到推播，但手機顯示通知失敗' + (p.lastReceiptError ? '（' + p.lastReceiptError + '）' : '') + '；請檢查 iPhone「設定 → 通知」與專注模式。';
      } else if (p.lastNotifyAt) {
        text += '\n主機已送出通知；若手機沒看到，請先按「本機通知測試」確認手機允許顯示通知，再按「測試通知」。';
      }
      cls = 'ok';
    } else if (p.permission === 'granted') {
      text = '瀏覽器已允許通知，但此裝置尚未完成推播訂閱；請按「訂閱推播」。';
    } else {
      text = '尚未啟用。iPhone 請先「加入主畫面」並從主畫面開啟此頁；按「訂閱推播」後在彈出的視窗按「允許」。';
    }
    pushStatusEl.textContent = text;
    pushStatusEl.className = 'yev-push-status' + (cls ? ' ' + cls : '');
    // Always show how many devices the host currently has subscribed, even
    // when this browser itself is not subscribed (e.g. other devices or
    // stale host entries are still present).
    const count = typeof p.serverSubs === 'number' && p.serverSubs > 0 ? Math.floor(p.serverSubs) : 0;
    pushCountEl.textContent = !p.loaded
      ? '主機訂閱台數：無法確認（主機未連線或尚未登入）。'
      : (count > 0 ? '主機目前共 ' + count + ' 台裝置已訂閱。' : '主機目前沒有裝置訂閱。');
    renderPushDot();
  }

  // Read-only status refresh (page load, foreground/focus, open panel, SW
  // changes, after enable/disable/test). It NEVER subscribes on its own; the
  // only thing that creates/registers a subscription is the explicit
  // "訂閱推播" button below.
  async function refreshPushUi() {
    if (pushRefreshing || pushBusy) return;
    pushRefreshing = true;
    try {
      const supported = pushSupported();
      const permission = supported ? Notification.permission : 'unsupported';
      let sub = null;
      if (supported) {
        try {
          const reg = await navigator.serviceWorker.getRegistration('/__voice/');
          sub = reg ? await reg.pushManager.getSubscription() : null;
        } catch (_) { sub = null; }
      }
      let info = null;
      try { info = await pushApi('status', { method: 'GET' }); } catch (_) { info = null; }
      const loaded = !!(info && info.ok);
      const endpoint = (sub && typeof sub.endpoint === 'string') ? sub.endpoint : '';
      let keyMismatch = false;
      if (loaded && sub && info.vapidPublicKey) {
        const oldKey = (sub.options && sub.options.applicationServerKey) ? new Uint8Array(sub.options.applicationServerKey) : null;
        if (oldKey && oldKey.length) keyMismatch = !u8Equal(oldKey, b64urlToU8(info.vapidPublicKey));
      }
      let dev = null;
      if (loaded && sub && !keyMismatch) {
        try {
          dev = await pushApi('state', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ endpoint: sub.endpoint }),
          });
        } catch (_) { dev = null; }
      }
      // Keep an in-session auto-disable visible even after the browser
      // subscription was dropped (the host only keeps a hash, so the page
      // cannot look it up again without the endpoint).
      const keepAutoDisabled = !sub && pushStatus.autoDisabled && loaded && !keyMismatch;
      pushStatus = Object.assign({}, pushStatus, {
        supported,
        permission,
        loaded,
        serverSubs: loaded && typeof info.subscriptions === 'number' ? info.subscriptions : pushStatus.serverSubs,
        watching: !!(loaded && info.watching),
        quota: (loaded && typeof info.pushQuota === 'number' && info.pushQuota > 0) ? info.pushQuota : pushStatus.quota,
        lastNotifyAt: (info && info.lastNotifyAt) || '',
        lastNotifyTitle: (info && info.lastNotifyTitle) || '',
        lastReceiptAt: (info && info.lastReceiptAt) || '',
        lastReceiptOk: !!(info && info.lastReceiptOk),
        lastReceiptTag: (info && info.lastReceiptTag) || '',
        lastReceiptError: (info && info.lastReceiptError) || '',
        receiptCount: (info && typeof info.receiptCount === 'number') ? info.receiptCount : 0,
        keyMismatch,
        error: '',
        endpoint: endpoint || (keepAutoDisabled || pushStatus.autoDisabled ? pushStatus.endpoint : ''),
      });
      if (!loaded) {
        // Host unreachable or not paired: the dot shows "unknown".
        pushStatus.subscribed = false;
      } else if (keyMismatch) {
        pushStatus.subscribed = false;
        pushStatus.deviceState = 'none';
        pushStatus.autoDisabled = false;
      } else if (sub && dev && dev.ok) {
        applyPushDevice(dev);
        if (pushStatus.deviceState === 'disabled') await dropBrowserSubscription();
      } else if (sub && !dev) {
        // The host status answered but this device's state did not; keep the
        // previous view so a transient error never looks like "unsubscribed".
      } else if (!sub) {
        if (keepAutoDisabled) {
          pushStatus.subscribed = false;
          pushStatus.deviceState = 'disabled';
          pushStatus.autoDisabled = true;
          pushStatus.remaining = 0;
        } else {
          applyPushDevice({ state: 'none', quota: pushStatus.quota });
        }
      }
    } finally {
      pushRefreshing = false;
      renderPush();
      schedulePushHeartbeat();
    }
  }

  async function enablePushWithPermission(permPromise) {
    if (pushBusy) return;
    pushBusy = true;
    pushStatus.error = '';
    renderPush();
    try {
      const perm = await permPromise;
      if (perm !== 'granted') {
        pushStatus.permission = perm;
        throw new Error(perm === 'denied'
          ? '通知權限已被拒絕，請到瀏覽器或 iPhone「設定 → 通知 → YehOpenCodeVoice」開啟允許後再試。'
          : '沒有允許通知（需要在彈出的視窗按「允許」才能接收推播）。');
      }
      let reg = await getSwRegistration();
      if (!reg) throw new Error('Service Worker 尚未就緒；請稍候再按一次，或重新整理頁面。');
      reg = await waitForActiveWorker(reg);
      const info = await pushApi('status', { method: 'GET' });
      if (!info || !info.ok || !info.vapidPublicKey) throw new Error('主機尚未準備好推播設定（請確認已配對並連上本工具主機）。');
      if (!reg.pushManager) throw new Error('此瀏覽器不支援 Web Push（PushManager）。');
      const keyBytes = b64urlToU8(info.vapidPublicKey);
      let sub = null;
      try { sub = await reg.pushManager.getSubscription(); } catch (_) { sub = null; }
      const oldKey = (sub && sub.options && sub.options.applicationServerKey) ? new Uint8Array(sub.options.applicationServerKey) : null;
      if (sub && oldKey && oldKey.length && !u8Equal(oldKey, keyBytes)) {
        try { await sub.unsubscribe(); } catch (_) {}
        sub = null;
      }
      if (!sub) {
        sub = await reg.pushManager.subscribe({ userVisibleOnly: true, applicationServerKey: keyBytes });
      }
      const payload = subscriptionPayload(sub);
      if (!payload) throw new Error('無法讀取瀏覽器產生的推播訂閱資料。');
      const res = await pushApi('subscribe', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(payload) });
      if (!res || !res.ok) throw new Error((res && res.error) || '主機無法儲存推播訂閱。');
      const quota = typeof res.quota === 'number' ? res.quota : ((typeof info.pushQuota === 'number' && info.pushQuota > 0) ? info.pushQuota : pushStatus.quota);
      pushStatus = Object.assign({}, pushStatus, {
        supported: true,
        permission: 'granted',
        loaded: true,
        subscribed: true,
        deviceState: 'active',
        autoDisabled: false,
        disabledReason: '',
        disabledAt: '',
        endpoint: sub.endpoint,
        quota: quota,
        used: 0,
        remaining: typeof res.remaining === 'number' ? res.remaining : quota,
        exhausted: false,
        exhaustedAt: '',
        serverSubs: typeof res.count === 'number' ? res.count : 1,
        watching: !!info.watching,
        keyMismatch: false,
        error: '',
      });
      setStatus('已訂閱推播！OpenCode 完成工作、執行失敗或需要你回答問題時會推播到這台裝置（請按「測試通知」確認）。', 'ok');
    } catch (err) {
      const text = (err && err.name === 'NotAllowedError')
        ? '未允許通知（iPhone 需先「加入主畫面」並從主畫面開啟；按「訂閱推播」後在彈出的視窗按「允許」，或到「設定 → 通知」檢查）。'
        : (err && err.message ? err.message : String(err));
      pushStatus.error = text;
    } finally {
      pushBusy = false;
      renderPush();
      // Report the freshly subscribed device as visible right away so the
      // host suppresses automatic notifications while this page stays open.
      pushHeartbeatNow();
    }
  }

  pushEnableBtn.addEventListener('click', () => {
    if (pushBusy) return;
    if (!pushSupported()) {
      pushStatus = Object.assign({}, pushStatus, { supported: false, error: '此瀏覽器不支援推播通知。' + PUSH_LIMIT_TEXT });
      renderPush();
      return;
    }
    // Request permission synchronously in the click handler so iOS treats it
    // as a user gesture; then subscribe.
    let permPromise;
    try { permPromise = Notification.requestPermission(); } catch (_) { permPromise = Promise.resolve(Notification.permission); }
    enablePushWithPermission(permPromise);
  });

  pushTestBtn.addEventListener('click', async () => {
    if (pushBusy) return;
    pushBusy = true;
    pushStatus.error = '';
    renderPush();
    try {
      const res = await pushApi('test', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{}' });
      if (!res || !res.ok) throw new Error((res && res.error) || '測試通知沒有送出。');
      let msg = '已送出測試通知（成功 ' + (res.sent || 0) + ' 台';
      if (res.failed) msg += '、失敗 ' + res.failed;
      if (res.gone) msg += '、失效 ' + res.gone;
      msg += '）。若手機沒顯示，請確認 iPhone「設定 → 通知 → YehOpenCodeVoice」已允許通知。';
      setStatus(msg, res.failed || res.gone ? 'err' : 'ok');
      if (typeof res.count === 'number') pushStatus.serverSubs = res.count;
      // The service worker posts its display receipt asynchronously right
      // after showing the notification; refresh (read-only) so the panel can
      // report it. Test notifications never consume or refill the quota.
      setTimeout(() => { refreshPushUi(); }, 2500);
      setTimeout(() => { refreshPushUi(); }, 6000);
    } catch (err) {
      pushStatus.error = err && err.message ? err.message : String(err);
    } finally {
      pushBusy = false;
      renderPush();
    }
  });

  pushLocalBtn.addEventListener('click', async () => {
    if (pushBusy) return;
    pushBusy = true;
    pushStatus.error = '';
    renderPush();
    try {
      let reg = await getSwRegistration();
      if (reg) reg = await waitForActiveWorker(reg);
      if (!reg) throw new Error('Service Worker 尚未就緒，請稍候再按一次。');
      await reg.showNotification('OpenCode', {
        body: '本機通知測試',
        icon: '/__voice/icon.svg',
        tag: 'yev-local-test-' + Date.now(),
        data: { url: '/', kind: 'local-test', timestamp: Date.now() },
      });
      setStatus('已送出本機通知測試：畫面有出現通知代表手機允許顯示，問題在推播送達；若沒出現，請檢查 iPhone「設定 → 通知 → 這個 Web App」與專注模式。', 'ok');
    } catch (err) {
      pushStatus.error = '本機通知測試失敗：' + (err && err.message ? err.message : String(err));
    } finally {
      pushBusy = false;
      renderPush();
    }
  });

  async function performPushDisable(allDevices) {
    if (pushBusy) return;
    closePushDisableDialog();
    pushBusy = true;
    pushStatus.error = '';
    renderPush();
    try {
      let reg = null;
      try { reg = await navigator.serviceWorker.getRegistration('/__voice/'); } catch (_) {}
      let sub = null;
      try { sub = reg ? await reg.pushManager.getSubscription() : null; } catch (_) {}
      const endpoint = (sub && typeof sub.endpoint === 'string' && sub.endpoint) ? sub.endpoint : pushStatus.endpoint;
      let res = null;
      if (allDevices) {
        res = await pushApi('unsubscribe-all', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{}' });
      } else if (endpoint) {
        try {
          res = await pushApi('unsubscribe', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ endpoint }) });
        } catch (_) {}
      }
      if (sub) { try { await sub.unsubscribe(); } catch (_) {} }
      pushStatus = Object.assign({}, pushStatus, {
        subscribed: false,
        deviceState: 'none',
        autoDisabled: false,
        disabledReason: '',
        disabledAt: '',
        endpoint: '',
        used: 0,
        exhausted: false,
        exhaustedAt: '',
        remaining: typeof pushStatus.quota === 'number' ? pushStatus.quota : 0,
      });
      if (res && typeof res.count === 'number') pushStatus.serverSubs = res.count;
      else if (allDevices) pushStatus.serverSubs = 0;
      if (allDevices) {
        const removed = res && typeof res.removed === 'number' ? res.removed : 0;
        setStatus(removed > 0 ? '已停用所有裝置的推播訂閱（移除 ' + removed + ' 台）。' : '主機上沒有任何推播訂閱。', 'ok');
      } else {
        setStatus('已停用本裝置的推播通知。', 'ok');
      }
    } catch (err) {
      pushStatus.error = err && err.message ? err.message : String(err);
    } finally {
      pushBusy = false;
      renderPush();
      schedulePushHeartbeat();
      // Re-read the host view so the panel shows the authoritative state.
      refreshPushUi().catch(() => {});
    }
  }

  pushDisableBtn.addEventListener('click', () => { openPushDisableDialog(); });
  pushOffDeviceBtn.addEventListener('click', () => { performPushDisable(false); });
  pushOffAllBtn.addEventListener('click', () => { performPushDisable(true); });
  pushOffCancelBtn.addEventListener('click', () => { closePushDisableDialog(); });
  if (pushDialog) {
    pushDialog.addEventListener('click', (ev) => { if (ev.target === pushDialog) closePushDisableDialog(); });
  }
  document.addEventListener('keydown', (ev) => {
    if (ev.key === 'Escape' && pushDialog && pushDialog.classList.contains('show')) {
      ev.preventDefault();
      closePushDisableDialog();
    }
  }, true);

  // ---------- Verification-code pairing (lost PWA / lost session) ----------
  // Shown only when the host enabled the feature and this browser has no
  // valid OpenCode session. The dialog never auto-navigates: after the
  // Discord code is verified the host returns a one-time pairing link.
  let recoverEnabled = false;
  let recoverPaired = true;
  let recoverChecking = false;
  let recoverLastCheck = 0;
  let recoverBusy = false;
  let recoverSliderBusy = false;
  let recoverChallenge = '';
  let recoverToken = '';
  let recoverCodeChallenge = '';
  let recoverLink = '';
  let recoverTargetPos = 500;
  let recoverPos = 0;
  let recoverPassed = false;
  let recoverDragging = false;
  let recoverDragStartX = 0;
  let recoverDragStartPos = 0;
  let recoverLoadSeq = 0;
  let recoverChallengeTimer = 0;
  let recoverTokenTimer = 0;
  let recoverAds = [];
  let recoverAdFailed = new Set();

  const RECOVER_THUMB_W = 44;

  function setRecoverStep(name) {
    for (const el of recoverSteps) el.hidden = el.getAttribute('data-step') !== name;
  }
  function setRecoverMsg(text, ok) {
    recoverMsg.textContent = text || '';
    recoverMsg.className = 'yev-recover-msg' + (text ? ' show' : '') + (ok ? ' ok' : '');
  }
  function setRecoverSliderStatus(kind, text) {
    recoverSliderStatus.className = 'yev-recover-slider-status' + (kind ? ' ' + kind : '');
    recoverSliderStatus.textContent = '';
    if (!text) return;
    if (kind === 'ok') {
      const ns = 'http://www.w3.org/2000/svg';
      const svg = document.createElementNS(ns, 'svg');
      svg.setAttribute('viewBox', '0 0 24 24');
      svg.setAttribute('fill', 'none');
      svg.setAttribute('stroke', 'currentColor');
      svg.setAttribute('stroke-width', '2.8');
      svg.setAttribute('stroke-linecap', 'round');
      svg.setAttribute('stroke-linejoin', 'round');
      svg.setAttribute('aria-hidden', 'true');
      const path = document.createElementNS(ns, 'path');
      path.setAttribute('d', 'M5 12.5l4.5 4.5L19 7.5');
      svg.appendChild(path);
      recoverSliderStatus.appendChild(svg);
    }
    const span = document.createElement('span');
    span.textContent = text;
    recoverSliderStatus.appendChild(span);
  }
  function syncRecoverSliderVisual() {
    if (!recoverTrack || !recoverThumb) return;
    const width = recoverTrack.getBoundingClientRect().width;
    if (!width) return;
    const travel = Math.max(1, width - RECOVER_THUMB_W);
    const thumbX = recoverPos / 1000 * travel;
    const targetX = RECOVER_THUMB_W / 2 + recoverTargetPos / 1000 * travel;
    recoverThumb.style.transform = 'translateX(' + thumbX.toFixed(2) + 'px)';
    recoverTrackFill.style.width = (RECOVER_THUMB_W / 2 + thumbX).toFixed(2) + 'px';
    recoverTarget.style.left = targetX.toFixed(2) + 'px';
    recoverTrack.setAttribute('aria-valuenow', String(recoverPos));
    recoverTrack.setAttribute('aria-valuetext', recoverPassed ? '驗證成功' : '');
  }
  function setRecoverPos(pos) {
    recoverPos = Math.max(0, Math.min(1000, Math.round(pos)));
    syncRecoverSliderVisual();
  }
  function hideRecoverMedia() {
    recoverAd.hidden = true;
    recoverAdImg.hidden = true;
    recoverAdImg.removeAttribute('srcset');
    recoverAdImg.removeAttribute('src');
    recoverTxt.hidden = true;
  }
  function resolveRecoverAdSource() {
    const available = recoverAds.filter((a) => !recoverAdFailed.has(a.url));
    if (!available.length) {
      recoverAd.hidden = true;
      recoverAdImg.hidden = true;
      recoverAdImg.removeAttribute('srcset');
      recoverAdImg.removeAttribute('src');
      recoverTxt.hidden = false;
      return;
    }
    recoverTxt.hidden = true;
    recoverAd.hidden = false;
    recoverAdImg.hidden = false;
    recoverAdImg.sizes = '288px';
    recoverAdImg.srcset = available.map((a) => a.url + ' ' + Math.max(1, Math.round(Number(a.width) || 1)) + 'w').join(', ');
    recoverAdImg.src = available[0].url;
  }
  function resetRecoverMedia() {
    recoverAds = [];
    recoverAdFailed = new Set();
    hideRecoverMedia();
  }
  function applyRecoverAds(list) {
    recoverAds = Array.isArray(list) ? list.filter((a) => a && typeof a.url === 'string' && a.url && Number(a.width) > 0 && Number(a.height) > 0) : [];
    recoverAdFailed = new Set();
    resolveRecoverAdSource();
  }
  recoverAdImg.addEventListener('error', () => {
    if (recoverAdImg.hidden || !recoverAds.length) return;
    const cur = recoverAdImg.currentSrc || recoverAdImg.src || '';
    let failed = null;
    for (const a of recoverAds) {
      if (recoverAdFailed.has(a.url)) continue;
      let abs = a.url;
      try { abs = new URL(a.url, location.href).href; } catch (_) {}
      if (cur === abs || cur === a.url || (cur && cur.indexOf(a.url) >= 0)) { failed = a; break; }
    }
    if (!failed) {
      for (const a of recoverAds) {
        if (!recoverAdFailed.has(a.url)) { failed = a; break; }
      }
    }
    if (failed) recoverAdFailed.add(failed.url);
    resolveRecoverAdSource();
  });
  function resetRecoverSlider() {
    clearTimeout(recoverTokenTimer);
    recoverTokenTimer = 0;
    recoverPassed = false;
    recoverToken = '';
    recoverSliderBusy = false;
    recoverDragging = false;
    recoverPos = 0;
    recoverSlider.dataset.state = 'idle';
    recoverSendBtn.disabled = true;
    setRecoverSliderStatus('', '');
    syncRecoverSliderVisual();
  }
  async function loadRecoverChallenge() {
    const seq = ++recoverLoadSeq;
    resetRecoverSlider();
    resetRecoverMedia();
    clearTimeout(recoverChallengeTimer);
    recoverChallengeTimer = 0;
    recoverChallenge = '';
    recoverSlider.dataset.state = 'idle';
    try {
      const data = await recoveryApi('challenge');
      if (seq !== recoverLoadSeq) return;
      if (!data || typeof data.challengeId !== 'string' || !data.challengeId || typeof data.target !== 'number' || !isFinite(data.target)) {
        throw new Error('無法取得驗證資料，請稍後再試');
      }
      recoverChallenge = data.challengeId;
      recoverTargetPos = Math.max(0, Math.min(1000, Math.round(data.target)));
      recoverPos = 0;
      applyRecoverAds(data.ads);
      setRecoverSliderStatus('', '');
      syncRecoverSliderVisual();
      const ttl = Number(data.expiresIn) > 0 ? Number(data.expiresIn) : 120;
      recoverChallengeTimer = setTimeout(() => {
        if (seq !== recoverLoadSeq) return;
        if (!recoverDialog.classList.contains('show') || recoverPassed || !recoverChallenge) return;
        recoverChallenge = '';
        setRecoverMsg('驗證已逾時，請重新操作滑桿。');
        loadRecoverChallenge();
      }, ttl * 1000 + 200);
      if (recoverDialog.classList.contains('show')) {
        try { recoverTrack.focus({ preventScroll: true }); } catch (_) {}
      }
    } catch (err) {
      if (seq !== recoverLoadSeq) return;
      recoverChallenge = '';
      resetRecoverMedia();
      setRecoverSliderStatus('bad', '無法載入驗證，請關閉後再試');
      setRecoverMsg(err && err.message ? err.message : '無法取得驗證資料，請稍後再試');
    }
  }
  function resetRecoverDialog() {
    recoverLoadSeq++;
    clearTimeout(recoverChallengeTimer);
    clearTimeout(recoverTokenTimer);
    recoverChallengeTimer = 0;
    recoverTokenTimer = 0;
    recoverBusy = false;
    recoverSliderBusy = false;
    recoverDragging = false;
    recoverChallenge = '';
    recoverCodeChallenge = '';
    recoverLink = '';
    recoverCode.value = '';
    recoverLinkBox.textContent = '';
    recoverQR.removeAttribute('src');
    recoverQR.hidden = true;
    recoverQRDownload.removeAttribute('href');
    recoverQRDownload.hidden = true;
    recoverVerifyBtn.disabled = false;
    recoverSlider.dataset.state = 'idle';
    recoverTargetPos = 500;
    recoverPos = 0;
    recoverPassed = false;
    recoverToken = '';
    recoverSendBtn.disabled = true;
    setRecoverSliderStatus('', '');
    resetRecoverMedia();
    setRecoverStep('verify');
    setRecoverMsg('');
  }
  function openRecoverDialog() {
    resetRecoverDialog();
    recoverDialog.classList.add('show');
    syncRecoverSliderVisual();
    loadRecoverChallenge();
  }
  function closeRecoverDialog() {
    recoverDialog.classList.remove('show');
    resetRecoverDialog();
  }
  async function recoveryApi(path, options) {
    let resp;
    try {
      resp = await fetch('/__recovery/' + path, withOpencodeAuth(Object.assign({ cache: 'no-store', credentials: 'same-origin' }, options || {})));
    } catch (_) {
      throw new Error('無法連線本工具主機，請稍後再試');
    }
    let data = null;
    try { data = await resp.json(); } catch (_) {}
    if (!resp.ok) {
      const err = new Error((data && data.error) || ('本工具主機回應 HTTP ' + resp.status));
      err.status = resp.status;
      throw err;
    }
    return data || {};
  }
  async function refreshRecoveryUi(force) {
    if (recoverChecking) return;
    const now = Date.now();
    if (!force && now - recoverLastCheck < 2000) return;
    recoverChecking = true;
    try {
      const data = await recoveryApi('status');
      recoverEnabled = !!(data && data.enabled);
      recoverPaired = !!(data && data.paired);
    } catch (_) {
      recoverEnabled = false;
    } finally {
      recoverChecking = false;
      recoverLastCheck = Date.now();
    }
    if (recoverBox) recoverBox.classList.toggle('show', recoverEnabled && !recoverPaired);
  }
  async function submitRecoverSlider() {
    if (recoverSliderBusy || recoverPassed || !recoverChallenge || recoverBusy) return;
    const challenge = recoverChallenge;
    const position = recoverPos;
    const seq = recoverLoadSeq;
    recoverSliderBusy = true;
    recoverSlider.dataset.state = 'busy';
    try {
      const data = await recoveryApi('slider', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ challengeId: challenge, position }),
      });
      if (seq !== recoverLoadSeq || challenge !== recoverChallenge) return;
      if (data && data.passed === true && typeof data.token === 'string' && data.token) {
        recoverSliderBusy = false;
        recoverPassed = true;
        recoverToken = data.token;
        recoverChallenge = '';
        clearTimeout(recoverChallengeTimer);
        recoverChallengeTimer = 0;
        recoverTargetPos = position;
        recoverPos = position;
        recoverSlider.dataset.state = 'ok';
        setRecoverSliderStatus('ok', '驗證成功');
        syncRecoverSliderVisual();
        recoverSendBtn.disabled = false;
        const tokenTtl = Number(data.tokenExpiresIn) > 0 ? Number(data.tokenExpiresIn) : 120;
        clearTimeout(recoverTokenTimer);
        recoverTokenTimer = setTimeout(() => {
          if (seq !== recoverLoadSeq) return;
          if (!recoverDialog.classList.contains('show') || !recoverPassed || !recoverToken || recoverBusy) return;
          setRecoverMsg('驗證已逾時，請重新操作滑桿。');
          loadRecoverChallenge();
        }, tokenTtl * 1000 + 200);
        return;
      }
      recoverSliderBusy = false;
      if (data && typeof data.target === 'number' && isFinite(data.target)) {
        recoverTargetPos = Math.max(0, Math.min(1000, Math.round(data.target)));
      }
      recoverPos = 0;
      recoverSlider.dataset.state = 'bad';
      setRecoverSliderStatus('bad', '驗證未通過，請再試一次');
      syncRecoverSliderVisual();
    } catch (err) {
      if (seq !== recoverLoadSeq) return;
      recoverSliderBusy = false;
      recoverPos = 0;
      recoverSlider.dataset.state = 'idle';
      syncRecoverSliderVisual();
      const status = err && err.status;
      const msg = err && err.message ? err.message : '';
      if (status === 410 || /逾時|失效/.test(msg)) {
        recoverChallenge = '';
        setRecoverMsg(msg || '驗證已逾時，請重新操作滑桿。');
        loadRecoverChallenge();
      } else {
        setRecoverSliderStatus('bad', '驗證未通過，請再試一次');
      }
    }
  }
  function recoverSliderTravel() {
    const width = recoverTrack.getBoundingClientRect().width;
    return Math.max(1, width - RECOVER_THUMB_W);
  }
  recoverThumb.addEventListener('pointerdown', (ev) => {
    if (recoverPassed || recoverSliderBusy || recoverBusy || !recoverChallenge) return;
    if (ev.pointerType === 'mouse' && ev.button !== 0) return;
    ev.preventDefault();
    recoverDragging = true;
    recoverDragStartX = ev.clientX;
    recoverDragStartPos = recoverPos;
    recoverSlider.dataset.state = 'idle';
    try { recoverThumb.setPointerCapture(ev.pointerId); } catch (_) {}
    try { recoverTrack.focus({ preventScroll: true }); } catch (_) {}
  });
  recoverThumb.addEventListener('pointermove', (ev) => {
    if (!recoverDragging) return;
    const dx = ev.clientX - recoverDragStartX;
    setRecoverPos(recoverDragStartPos + dx / recoverSliderTravel() * 1000);
  });
  recoverThumb.addEventListener('pointerup', (ev) => {
    if (!recoverDragging) return;
    recoverDragging = false;
    try { recoverThumb.releasePointerCapture(ev.pointerId); } catch (_) {}
    submitRecoverSlider();
  });
  recoverThumb.addEventListener('pointercancel', () => {
    if (!recoverDragging) return;
    recoverDragging = false;
    recoverPos = 0;
    recoverSlider.dataset.state = 'idle';
    syncRecoverSliderVisual();
  });
  recoverTrack.addEventListener('keydown', (ev) => {
    if (recoverPassed || recoverSliderBusy || recoverBusy || !recoverChallenge) return;
    const step = ev.shiftKey ? 100 : 20;
    if (ev.key === 'ArrowRight' || ev.key === 'ArrowUp') {
      ev.preventDefault();
      recoverSlider.dataset.state = 'idle';
      setRecoverPos(recoverPos + step);
    } else if (ev.key === 'ArrowLeft' || ev.key === 'ArrowDown') {
      ev.preventDefault();
      recoverSlider.dataset.state = 'idle';
      setRecoverPos(recoverPos - step);
    } else if (ev.key === 'Enter' || ev.key === ' ') {
      ev.preventDefault();
      submitRecoverSlider();
    }
  });
  window.addEventListener('resize', () => {
    if (recoverDialog && recoverDialog.classList.contains('show')) syncRecoverSliderVisual();
  });
  async function recoverSendCode() {
    if (recoverBusy || !recoverPassed || !recoverToken) return;
    const token = recoverToken;
    const seq = recoverLoadSeq;
    recoverBusy = true;
    recoverSendBtn.disabled = true;
    recoverSlider.dataset.state = 'busy';
    setRecoverMsg('');
    try {
      const data = await recoveryApi('send', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ token }),
      });
      if (seq !== recoverLoadSeq) return;
      const challengeId = (data && typeof data.challengeId === 'string') ? data.challengeId : '';
      if (!challengeId) throw new Error('主機未回傳驗證碼資訊，請再試一次');
      recoverCodeChallenge = challengeId;
      recoverChallenge = '';
      recoverToken = '';
      recoverPassed = false;
      recoverSliderBusy = false;
      clearTimeout(recoverTokenTimer);
      recoverTokenTimer = 0;
      recoverCode.value = '';
      setRecoverStep('code');
      setRecoverMsg('已寄出到 Discord，請查看您的私人頻道（5 分鐘內有效）。', true);
      try { recoverCode.focus({ preventScroll: true }); } catch (_) {}
    } catch (err) {
      if (seq !== recoverLoadSeq) return;
      const status = err && err.status;
      const msg = err && err.message ? err.message : '發送驗證碼失敗，請稍後再試';
      setRecoverMsg(msg);
      if (status === 429 && recoverToken && recoverPassed) {
        // Cooldown: host keeps the token, so the same pass can retry later.
        recoverSlider.dataset.state = 'ok';
        recoverSendBtn.disabled = false;
      } else {
        // Token expired, was rejected, or a Discord failure consumed it and
        // started the host cooldown: the slider must be passed again.
        recoverChallenge = '';
        recoverBusy = false;
        await loadRecoverChallenge();
      }
    } finally {
      if (seq === recoverLoadSeq) recoverBusy = false;
    }
  }
  async function recoverVerifyCode() {
    if (recoverBusy) return;
    const code = recoverCode.value.replace(/\s+/g, '');
    if (!/^\d{6}$/.test(code)) {
      setRecoverMsg('請輸入 6 位數驗證碼');
      try { recoverCode.focus({ preventScroll: true }); } catch (_) {}
      return;
    }
    if (!recoverCodeChallenge) {
      setRecoverMsg('驗證碼已失效，請關閉後重新開始');
      return;
    }
    const seq = recoverLoadSeq;
    recoverBusy = true;
    recoverVerifyBtn.disabled = true;
    setRecoverMsg('');
    try {
      const data = await recoveryApi('verify', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ challengeId: recoverCodeChallenge, code }),
      });
      if (seq !== recoverLoadSeq) return;
      if (!data || typeof data.url !== 'string' || !data.url) throw new Error('主機未回傳配對連結，請再試一次');
      recoverLink = data.url;
      recoverLinkBox.textContent = recoverLink;
      if (typeof data.qr === 'string' && data.qr.indexOf('data:image/png;base64,') === 0) {
        recoverQR.src = data.qr;
        recoverQR.hidden = false;
        recoverQRDownload.href = data.qr;
        recoverQRDownload.hidden = false;
      } else {
        recoverQR.removeAttribute('src');
        recoverQR.hidden = true;
        recoverQRDownload.removeAttribute('href');
        recoverQRDownload.hidden = true;
      }
      setRecoverStep('link');
      setRecoverMsg('驗證碼正確，請在 5 分鐘內使用下方連結完成配對。', true);
    } catch (err) {
      if (seq !== recoverLoadSeq) return;
      const status = err && err.status;
      const msg = err && err.message ? err.message : '驗證失敗，請稍後再試';
      setRecoverMsg(msg);
      if ((status && (status === 410 || status === 429)) || (msg.indexOf('重新發送') >= 0)) {
        recoverCodeChallenge = '';
        recoverCode.value = '';
        recoverBusy = false;
        recoverVerifyBtn.disabled = false;
        setRecoverStep('verify');
        await loadRecoverChallenge();
      }
    } finally {
      if (seq === recoverLoadSeq) {
        recoverBusy = false;
        recoverVerifyBtn.disabled = false;
      }
    }
  }
  function recoverOpenLink() {
    if (!recoverLink) return;
    let win = null;
    try { win = window.open(recoverLink, '_blank'); } catch (_) { win = null; }
    if (win) {
      try { win.opener = null; } catch (_) {}
    } else {
      try { location.href = recoverLink; } catch (_) {}
    }
  }
  recoverOpenBtn.addEventListener('click', openRecoverDialog);
  recoverCloseBtn.addEventListener('click', closeRecoverDialog);
  recoverSendBtn.addEventListener('click', recoverSendCode);
  recoverVerifyBtn.addEventListener('click', recoverVerifyCode);
  recoverCode.addEventListener('input', () => {
    const clean = recoverCode.value.replace(/\D/g, '').slice(0, 6);
    if (recoverCode.value !== clean) recoverCode.value = clean;
  });
  recoverCode.addEventListener('keydown', (ev) => {
    if (ev.key === 'Enter') { ev.preventDefault(); recoverVerifyCode(); }
  });
  recoverCopyBtn.addEventListener('click', () => {
    if (!recoverLink) return;
    Promise.resolve(copyToClipboard(recoverLink)).then((ok) => {
      setRecoverMsg(ok ? '已複製配對連結。' : '複製失敗，請長按上方連結手動複製。', ok);
    });
  });
  recoverLinkOpenBtn.addEventListener('click', recoverOpenLink);
  document.addEventListener('keydown', (ev) => {
    if (ev.key === 'Escape' && recoverDialog && recoverDialog.classList.contains('show')) {
      ev.preventDefault();
      closeRecoverDialog();
    }
  }, true);
  if (recoverDialog) {
    recoverDialog.addEventListener('click', (ev) => { if (ev.target === recoverDialog) closeRecoverDialog(); });
  }

  // ---------- front-end cache update ----------
  function askServiceWorkerRefresh(rev) {
    return new Promise((resolve) => {
      let done = false;
      const finish = (ok) => { if (done) return; done = true; resolve(!!ok); };
      setTimeout(() => finish(false), 2500);
      try {
        if (!('serviceWorker' in navigator)) { finish(false); return; }
        // The page is outside /__voice/, so navigator.serviceWorker.ready
        // would not refer to our scope. Look up the /__voice/ registration.
        getSwRegistration().then((reg) => waitForActiveWorker(reg)).then((reg) => {
          const worker = reg && reg.active;
          if (!worker) { finish(false); return; }
          const channel = new MessageChannel();
          channel.port1.onmessage = (ev) => finish(ev.data && ev.data.ok);
          worker.postMessage({ type: 'refresh-shell', rev }, [channel.port2]);
        }).catch(() => finish(false));
      } catch (_) { finish(false); }
    });
  }

  function markReloadAttempt(rev) {
    try {
      if (sessionStorage.getItem(UPDATE_RELOAD_KEY) === rev) return false;
      sessionStorage.setItem(UPDATE_RELOAD_KEY, rev);
      return true;
    } catch (_) { return false; }
  }

  async function checkVoiceUpdate(manual) {
    if (!manual && !pendingUpdateRev && Date.now() - updateCheckAt < UPDATE_CHECK_MS) return 'skipped';
    if (updateCheckBusy) return 'busy';
    updateCheckAt = Date.now();
    updateCheckBusy = true;
    try {
      const res = await fetch('/__voice/version', { cache: 'no-store', credentials: 'same-origin' });
      if (!res.ok) throw new Error('HTTP ' + res.status);
      const info = await res.json();
      const rev = info && typeof info.rev === 'string' ? info.rev : '';
      if (!rev) throw new Error('missing rev');
      if (!LOADED_REV || rev === LOADED_REV) {
        pendingUpdateRev = '';
        try { sessionStorage.removeItem(UPDATE_RELOAD_KEY); } catch (_) {}
        if (manual) showToast('語音前端已是最新版本。');
        return 'latest';
      }
      if (listening || (!manual && document.hidden)) {
        pendingUpdateRev = rev;
        if (manual) showToast('發現新版，停止聆聽後會自動更新。');
        return 'deferred';
      }
      if (!markReloadAttempt(rev)) {
        if (manual) showToast('語音前端已更新，請手動重新整理頁面。');
        return 'blocked';
      }
      pendingUpdateRev = '';
      if (manual) showToast('發現新版，正在更新語音快取並重新載入…');
      await askServiceWorkerRefresh(rev);
      try { location.reload(); } catch (_) {}
      return 'reloading';
    } catch (_) {
      if (manual) showToast('目前無法檢查更新，請稍後再試。');
      return 'error';
    } finally {
      updateCheckBusy = false;
    }
  }

  // ---------- PWA ----------
  function registerPWA() {
    if ('serviceWorker' in navigator) {
      swRegPromise = navigator.serviceWorker.register('/__voice/sw.js', { scope: '/__voice/' });
      swRegPromise.catch((err) => {
        swRegPromise = null;
        workerLogs.push('SW register failed: ' + (err && err.message ? err.message : err));
      });
    }
    if (!document.querySelector('link[rel="manifest"]')) {
      const link = document.createElement('link');
      link.rel = 'manifest';
      link.href = '/__voice/manifest.webmanifest';
      document.head.appendChild(link);
    }
  }

  // ---------- boot ----------
  if (updateBtn) updateBtn.addEventListener('click', () => { checkVoiceUpdate(true); });
  if (remotePromptBtn) remotePromptBtn.addEventListener('click', () => { fillRemotePrompt(); });
  if (remoteResetBtn) remoteResetBtn.addEventListener('click', () => { resetRemoteControl(); });
  if (remoteStartBtn) remoteStartBtn.addEventListener('click', () => { startRemoteControl(); });
  mount();
  render();
  refreshRemoteUi();
  registerPWA();
  setTimeout(() => { checkVoiceUpdate(false); }, 1200);
  ensureOpenCC().catch(() => null);
  probeCache().then((s) => {
    if (s === 'cached' && settings.panelOpen) render();
  });
  // Show the push status early (read-only; never auto-subscribes) and report
  // the page-online heartbeat as soon as the state is known.
  refreshPushUi().then(() => pushHeartbeatNow());
  refreshRecoveryUi(true);
  if (swRegPromise) {
    swRegPromise.then((reg) => {
      if (navigator.serviceWorker && navigator.serviceWorker.addEventListener) {
        navigator.serviceWorker.addEventListener('controllerchange', () => { refreshPushUi(); });
      }
      try {
        const w = reg && (reg.installing || reg.waiting);
        if (w) w.addEventListener('statechange', () => { if (w.state === 'activated') refreshPushUi(); });
      } catch (_) {}
      if (settings.panelOpen) refreshPushUi();
    }).catch(() => {});
  }

  window.__yehVoice = {
    start: startListening,
    stop: stopListening,
    toggle: toggleListening,
    send: sendPrompt,
    insert: (text) => insertIntoPrompt(text),
    openPanel,
    closePanel,
    // simulation / inspection helpers for E2E tests of the new caption, mode
    // switch, edit buttons and voice commands (same code paths as the UI).
    mode: () => listenMode,
    setMode: setListenMode,
    toggleMode: toggleListenMode,
    actionsOpen: () => actionsOpen,
    toggleActions: toggleEditActions,
    utterance: (text) => {
      const raw = String(text == null ? '' : text).trim();
      if (raw) handleFinalUtterance(convertText(raw));
      return true;
    },
    matchCommand: (text) => {
      const hit = matchCommand(text);
      return hit ? { id: hit.id, edit: hit.edit, args: hit.args || null } : null;
    },
    feedback: () => (capFlash ? capFlash.text : ''),
    editorText: () => { const el = promptTarget() || runeComposerBox(); return el ? editorText(el) : null; },
    selection: () => { const el = promptTarget(); return el ? readSelection(el) : { start: null, end: null, text: '' }; },
    simulatePartial: (text) => {
      if (!listening) return '';
      currentPartial = convertText(String(text == null ? '' : text));
      if (capFlash) clearCaptionFlash();
      renderPreview();
      renderCaption();
      if (currentPartial) launcher.classList.add('speaking');
      return currentPartial;
    },
    history: () => ({
      index: historyIndex,
      len: history.length,
      snaps: history.map((s) => ({ text: s.text, kind: s.kind || '', selStart: s.selStart, selEnd: s.selEnd })),
    }),
    undo: actionUndo,
    redo: actionRedo,
    downloadModels: () => { progress = { text: '檢查模型…' }; startInit(); },
    exportModel: startExport,
    cancelDownload,
    refreshPush: refreshPushUi,
    pushStatus: () => Object.assign({}, pushStatus),
    pushDot: () => pushDotMode(),
    pushHeartbeat: () => pushHeartbeatNow(),
    enablePush: () => {
      if (pushBusy || !pushSupported()) return false;
      let permPromise;
      try { permPromise = Notification.requestPermission(); } catch (_) { permPromise = Promise.resolve(Notification.permission); }
      enablePushWithPermission(permPromise);
      return true;
    },
    testPush: () => pushApi('test', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{}' }),
    state: () => ({
      state, listening, partial: currentPartial, pendingInsert, exporting, logs: workerLogs.slice(), collapsed,
      mode: listenMode, actionsOpen, feedback: capFlash ? capFlash.text : '',
      historyIndex, historyLen: history.length,
      toast: toast.classList.contains('show') ? toast.textContent : '',
    }),
    settings: () => Object.assign({}, settings),
    checkUpdate: checkVoiceUpdate,
    revision: () => ({ loaded: LOADED_REV, pending: pendingUpdateRev }),
    collapsed: () => collapsed,
    stopListeningForTest: stopListening,
    viewport: () => viewportMetrics(),
    // remote web control panel entries (overlay itself: window.__yehRemote)
    remotePrompt: fillRemotePrompt,
    remoteReset: resetRemoteControl,
    remoteStart: startRemoteControl,
    remoteRefresh: refreshRemoteUi,
    remoteState: () => Object.assign({}, remoteStatus, { open: remoteOpen }),
  };
})();
