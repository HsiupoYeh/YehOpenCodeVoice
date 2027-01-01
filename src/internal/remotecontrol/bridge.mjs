// YehOpenCodeVoice remote-control bridge (runs inside `ego-browser nodejs`).
//
// The CLI launches this script as:
//   ego-browser nodejs -e "await import('file:///.../bridge.mjs')"
// The engine writes a per-session copy with the CFG line replaced by the
// session's loopback WebSocket URL, space id and page label. This script stays
// attached to that one Page until the engine sends "reclaim" or the engine
// connection ends, and always restores the desktop viewport and User-Agent
// before exiting.

const CFG = /*__CFG__*/ null;

const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));

function mobileUserAgent(original) {
  const m = /Chrome\/(\d+)/.exec(original || "");
  const major = m ? m[1] : "120";
  return "Mozilla/5.0 (Linux; Android 15; Pixel 9) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/" +
    major + ".0.0.0 Mobile Safari/537.36";
}

function errText(err) {
  return String(err && err.message ? err.message : err).slice(0, 240);
}

const KEY_DEFS = {
  Enter: { key: "Enter", code: "Enter", vk: 13, text: "\r" },
  Backspace: { key: "Backspace", code: "Backspace", vk: 8 },
  Tab: { key: "Tab", code: "Tab", vk: 9 },
  Escape: { key: "Escape", code: "Escape", vk: 27 },
  Delete: { key: "Delete", code: "Delete", vk: 46 },
  ArrowLeft: { key: "ArrowLeft", code: "ArrowLeft", vk: 37 },
  ArrowUp: { key: "ArrowUp", code: "ArrowUp", vk: 38 },
  ArrowRight: { key: "ArrowRight", code: "ArrowRight", vk: 39 },
  ArrowDown: { key: "ArrowDown", code: "ArrowDown", vk: 40 },
  Home: { key: "Home", code: "Home", vk: 36 },
  End: { key: "End", code: "End", vk: 35 },
};

async function main() {
  if (!CFG || !CFG.ws || !CFG.space || !CFG.page) {
    throw new Error("remote bridge: missing configuration");
  }
  const W = Number(CFG.width) || 390;
  const H = Number(CFG.height) || 844;
  const quality = Number(CFG.quality) || 55;
  const frameInterval = 1000 / (Number(CFG.maxFps) || 8);

  let ws = null;
  let wsOpen = false;
  let wsClosed = false;
  let closing = false;
  let cleaned = false;

  const sendJSON = (obj) => {
    if (!ws || !wsOpen) return;
    try { ws.send(JSON.stringify(obj)); } catch (_) {}
  };

  ws = new WebSocket(CFG.ws);
  ws.binaryType = "arraybuffer";
  const queue = [];
  ws.addEventListener("message", (ev) => {
    if (typeof ev.data !== "string") return;
    let msg = null;
    try { msg = JSON.parse(ev.data); } catch (_) { return; }
    if (msg && typeof msg === "object") queue.push(msg);
  });
  ws.addEventListener("close", () => { wsClosed = true; });

  const openPromise = new Promise((resolve, reject) => {
    ws.addEventListener("open", () => resolve(), { once: true });
    ws.addEventListener("error", () => reject(new Error("cannot reach YehOpenCodeVoice")), { once: true });
  });
  try {
    await openPromise;
  } catch (err) {
    throw err;
  }
  wsOpen = true;

  let task = null;
  let page = null;
  try {
    const spaceArg = /^\d+$/.test(String(CFG.space)) ? Number(CFG.space) : String(CFG.space);
    task = await useTaskSpace(spaceArg);
    const tabs = await task.tabs();
    if (!tabs.some((t) => t.label === CFG.page)) {
      throw new Error("page " + CFG.page + " was not found in the space");
    }
    page = task.page(CFG.page);
  } catch (err) {
    sendJSON({ type: "failed", error: errText(err) });
    await sleep(150);
    try { ws.close(); } catch (_) {}
    return;
  }

  let originalUA = "";
  try {
    const r = await page.cdp("Runtime.evaluate", { expression: "navigator.userAgent", returnByValue: true });
    originalUA = (r && r.result && typeof r.result.value === "string") ? r.result.value : "";
  } catch (_) {}

  let streamOn = false;

  async function cleanup() {
    if (cleaned || !page) return;
    cleaned = true;
    try { if (streamOn) { streamOn = false; await page.cdp("Page.stopScreencast"); } } catch (_) {}
    try { await page.cdp("Emulation.clearDeviceMetricsOverride"); } catch (_) {}
    try { await page.cdp("Emulation.setTouchEmulationEnabled", { enabled: false }); } catch (_) {}
    try { await page.cdp("Emulation.setUserAgentOverride", { userAgent: originalUA || "" }); } catch (_) {}
    // Reload so the restored desktop User-Agent and viewport define the page
    // the AI resumes with; the AI re-observes the page after reclaiming.
    try { await page.cdp("Page.reload", {}); } catch (_) {}
  }

  // Read the current URL and history position so the viewer can show an
  // address bar with working back / forward buttons.
  async function navigationInfo() {
    try {
      const r = await page.cdp("Page.getNavigationHistory", {});
      const res = (r && r.result) ? r.result : r;
      const entries = (res && Array.isArray(res.entries)) ? res.entries : [];
      const idx = (res && typeof res.currentIndex === "number") ? res.currentIndex : -1;
      const cur = (idx >= 0 && idx < entries.length) ? entries[idx] : null;
      const url = (cur && typeof cur.url === "string") ? cur.url : "";
      return { url, canBack: idx > 0, canForward: idx >= 0 && idx < entries.length - 1 };
    } catch (_) {
      return null;
    }
  }

  async function performNav(action, url) {
    if (action === "back" || action === "forward") {
      const r = await page.cdp("Page.getNavigationHistory", {});
      const res = (r && r.result) ? r.result : r;
      const entries = (res && Array.isArray(res.entries)) ? res.entries : [];
      const idx = (res && typeof res.currentIndex === "number") ? res.currentIndex : -1;
      const target = action === "back" ? idx - 1 : idx + 1;
      if (idx >= 0 && target >= 0 && target < entries.length) {
        await page.cdp("Page.navigateToHistoryEntry", { entryId: entries[target].id });
      }
    } else if (action === "reload") {
      await page.cdp("Page.reload", {});
    } else if (action === "goto") {
      if (/^https?:\/\//i.test(url)) {
        await page.cdp("Page.navigate", { url });
      }
    }
  }

  async function dispatchKey(name) {
    const d = KEY_DEFS[name];
    if (!d) return;
    const base = {
      key: d.key,
      code: d.code,
      windowsVirtualKeyCode: d.vk,
      nativeVirtualKeyCode: d.vk,
    };
    if (d.text) {
      await page.cdp("Input.dispatchKeyEvent", Object.assign({ type: "keyDown", text: d.text, unmodifiedText: d.text }, base));
      await page.cdp("Input.dispatchKeyEvent", Object.assign({ type: "keyUp" }, base));
    } else {
      await page.cdp("Input.dispatchKeyEvent", Object.assign({ type: "rawKeyDown" }, base));
      await page.cdp("Input.dispatchKeyEvent", Object.assign({ type: "keyUp" }, base));
    }
  }

  async function dispatchInput(m) {
    const x = Number(m.x) || 0;
    const y = Number(m.y) || 0;
    switch (m.kind) {
      case "touchStart":
        await page.cdp("Input.dispatchTouchEvent", {
          type: "touchStart",
          touchPoints: [{ x, y, id: 1, radiusX: 1, radiusY: 1, force: 1 }],
        });
        break;
      case "touchMove":
        await page.cdp("Input.dispatchTouchEvent", {
          type: "touchMove",
          touchPoints: [{ x, y, id: 1, radiusX: 1, radiusY: 1, force: 1 }],
        });
        break;
      case "touchEnd":
        await page.cdp("Input.dispatchTouchEvent", { type: "touchEnd", touchPoints: [] });
        break;
      case "scroll":
        await page.cdp("Input.dispatchMouseEvent", {
          type: "mouseWheel",
          x,
          y,
          deltaX: Number(m.deltaX) || 0,
          deltaY: Number(m.deltaY) || 0,
        });
        break;
      case "insertText":
        if (typeof m.text === "string" && m.text) {
          await page.cdp("Input.insertText", { text: m.text.slice(0, 4000) });
        }
        break;
      case "key":
        await dispatchKey(String(m.key || ""));
        break;
      default:
        break;
    }
  }

  try {
    await page.cdp("Page.enable");
    await page.cdp("Emulation.setDeviceMetricsOverride", {
      width: W,
      height: H,
      deviceScaleFactor: 1,
      mobile: true,
      screenWidth: W,
      screenHeight: H,
      screenOrientation: { type: "portraitPrimary", angle: 0 },
    });
    await page.cdp("Emulation.setTouchEmulationEnabled", { enabled: true, maxTouchPoints: 1 });
    await page.cdp("Emulation.setUserAgentOverride", {
      userAgent: mobileUserAgent(originalUA),
      acceptLanguage: "zh-TW,zh;q=0.9,en;q=0.8",
      platform: "Linux armv8l",
    });
  } catch (err) {
    sendJSON({ type: "failed", error: errText(err) });
    await sleep(150);
    try { ws.close(); } catch (_) {}
    return;
  }

  // Reload so the mobile User-Agent reaches the server and the page is served
  // and laid out in its mobile form before the user opens the remote view.
  try { await page.cdp("Page.reload", {}); } catch (_) {}

  let currentTitle = "";
  try { currentTitle = await page.title(); } catch (_) {}
  const firstNav = (await navigationInfo()) || { url: "", canBack: false, canForward: false };
  let navState = { url: firstNav.url, title: currentTitle, canBack: !!firstNav.canBack, canForward: !!firstNav.canForward };
  sendJSON({ type: "ready", title: currentTitle, url: navState.url, canBack: navState.canBack, canForward: navState.canForward });

  let lastFrameAt = 0;
  let lastAliveAt = Date.now();
  let lastNavAt = 0;
  let navDirty = false;
  let pageGone = false;
  const MAX_BUFFERED = 1 << 20;

  try {
    while (!closing && !wsClosed) {
      while (queue.length) {
        const msg = queue.shift();
        if (!msg) continue;
        if (msg.type === "start") {
          if (!streamOn) {
            try { await page.events(); } catch (_) {}
            try {
              await page.cdp("Page.startScreencast", {
                format: "jpeg",
                quality,
                maxWidth: W,
                maxHeight: H,
                everyNthFrame: 1,
              });
              streamOn = true;
              lastFrameAt = 0;
            } catch (_) {}
          }
        } else if (msg.type === "stop") {
          if (streamOn) {
            streamOn = false;
            try { await page.cdp("Page.stopScreencast"); } catch (_) {}
          }
        } else if (msg.type === "input") {
          try { await dispatchInput(msg); } catch (_) {}
        } else if (msg.type === "nav") {
          try { await performNav(String(msg.action || ""), String(msg.url || "")); } catch (_) {}
          navDirty = true;
          lastNavAt = 0;
        } else if (msg.type === "reclaim") {
          closing = true;
          break;
        }
      }
      if (closing) break;

      let evs = [];
      try { evs = (await page.events()) || []; } catch (_) { evs = []; }
      for (const ev of evs) {
        if (!ev || ev.method !== "Page.screencastFrame") continue;
        const p = ev.params || {};
        if (p.sessionId != null) {
          try { await page.cdp("Page.screencastFrameAck", { sessionId: p.sessionId }); } catch (_) {}
        }
        if (!streamOn) continue;
        const now = Date.now();
        // Hard cap at maxFps and drop frames when the engine link is behind:
        // the user only needs a recent, rough image, not every frame.
        if (now - lastFrameAt < frameInterval) continue;
        if (ws.bufferedAmount > MAX_BUFFERED) continue;
        let buf = null;
        try { buf = Buffer.from(String(p.data || ""), "base64"); } catch (_) { buf = null; }
        if (!buf || !buf.length) continue;
        lastFrameAt = now;
        try { ws.send(buf); } catch (_) {}
      }

      const now = Date.now();
      if (now - lastNavAt >= 1000) {
        lastNavAt = now;
        try {
          const ni = await navigationInfo();
          let nt = currentTitle;
          try {
            const t = await page.title();
            if (typeof t === "string") nt = t;
          } catch (_) {}
          const url = ni ? ni.url : navState.url;
          const canBack = ni ? !!ni.canBack : navState.canBack;
          const canForward = ni ? !!ni.canForward : navState.canForward;
          if (navDirty || url !== navState.url || nt !== navState.title || canBack !== navState.canBack || canForward !== navState.canForward) {
            navDirty = false;
            navState = { url, title: nt, canBack, canForward };
            currentTitle = nt;
            sendJSON({ type: "nav", url, title: nt, canBack, canForward });
          }
        } catch (_) {}
      }
      if (now - lastAliveAt >= 3000) {
        lastAliveAt = now;
        try {
          const tabs = await task.tabs();
          if (!tabs.some((t) => t.label === CFG.page)) throw new Error("page closed");
        } catch (err) {
          sendJSON({ type: "closed", error: errText(err) });
          pageGone = true;
          break;
        }
      }
      await sleep(streamOn ? 25 : 100);
    }
  } finally {
    await cleanup();
    if (closing && !pageGone) {
      sendJSON({ type: "reclaimed" });
      await sleep(200);
    }
    try { ws.close(); } catch (_) {}
    await sleep(100);
  }
}

await main();
