/* YehOpenCodeVoice service worker: caches the voice front-end shell and shows
 * Web Push completion notifications. The 256 MB sherpa model bundle is cached
 * separately by the voice worker in Cache Storage
 * ('yeh-opencode-voice-sherpa-v1') and never touched here.
 *
 * Shell files are keyed by pathname only (the ?v= query is ignored) and are
 * revalidated against the gateway's ETag / no-cache headers. Entry scripts use
 * network-first so a rebuilt voice.js is picked up on the next page load;
 * larger static files use stale-while-revalidate so opening the page stays
 * fast and still updates in the background. The SHELL name does not need to
 * change when an embedded JS file changes.
 */
const SHELL = 'yeh-opencode-voice-shell-v20270101a1';
const SHELL_FILES = [
  '/__voice/voice.js',
  '/__voice/remote.js',
  '/__voice/sherpa-worker.js',
  '/__voice/opencc-cn2t.js',
  '/__voice/manifest.webmanifest',
  '/__voice/icon.svg',
];
const NETWORK_FIRST = ['/__voice/voice.js', '/__voice/remote.js', '/__voice/sherpa-worker.js'];

function shellUrl(path) {
  return new URL(path, self.location.origin).href;
}

async function revalidate(path) {
  const key = shellUrl(path);
  const resp = await fetch(new Request(key, { cache: 'no-cache', credentials: 'same-origin' }));
  if (!resp || !resp.ok) throw new Error('shell fetch failed: ' + path + ' ' + (resp ? resp.status : ''));
  const cache = await caches.open(SHELL);
  await cache.put(key, resp.clone());
  return resp;
}

async function refreshShell() {
  let ok = true;
  await Promise.all(SHELL_FILES.map((p) => revalidate(p).catch(() => { ok = false; })));
  return ok;
}

async function networkFirst(path, key) {
  try {
    return await revalidate(path);
  } catch (_) {}
  const cache = await caches.open(SHELL);
  const hit = await cache.match(key);
  if (hit) return hit;
  return new Response('', { status: 504, statusText: 'Gateway Timeout' });
}

async function staleWhileRevalidate(event, path, key) {
  const cache = await caches.open(SHELL);
  const cached = await cache.match(key);
  const update = revalidate(path).catch(() => null);
  if (cached) {
    event.waitUntil(update);
    return cached;
  }
  const fresh = await update;
  if (fresh) return fresh;
  return new Response('', { status: 504, statusText: 'Gateway Timeout' });
}

self.addEventListener('install', (event) => {
  event.waitUntil((async () => {
    await refreshShell().catch(() => false);
    await self.skipWaiting();
  })());
});

self.addEventListener('activate', (event) => {
  event.waitUntil((async () => {
    try {
      const keys = await caches.keys();
      await Promise.all(keys.map((k) => {
        if (k.startsWith('yeh-opencode-voice-shell-') && k !== SHELL) return caches.delete(k);
        return Promise.resolve();
      }));
    } catch (_) {}
    await self.clients.claim();
  })());
});

self.addEventListener('message', (event) => {
  const data = event.data || {};
  if (data.type !== 'refresh-shell') return;
  event.waitUntil((async () => {
    const ok = await refreshShell();
    const msg = { type: 'shell-refreshed', ok, rev: data.rev || '' };
    if (event.ports && event.ports[0]) event.ports[0].postMessage(msg);
    else if (event.source) event.source.postMessage(msg);
  })());
});

self.addEventListener('fetch', (event) => {
  const req = event.request;
  if (req.method !== 'GET') return;
  let url;
  try { url = new URL(req.url); } catch (_) { return; }
  if (url.origin !== self.location.origin) return;
  if (!url.pathname.startsWith('/__voice/')) return;
  // Let the sherpa model worker manage its own large cache.
  if (url.pathname.startsWith('/__voice/sherpa/')) return;
  if (url.pathname === '/__voice/sw.js') return;
  // Push, health and version endpoints are always live (never cached).
  if (url.pathname.startsWith('/__voice/push/')) return;
  if (url.pathname === '/__voice/ping' || url.pathname === '/__voice/version') return;
  if (!SHELL_FILES.includes(url.pathname)) return;
  const key = shellUrl(url.pathname);
  if (NETWORK_FIRST.includes(url.pathname)) {
    event.respondWith(networkFirst(url.pathname, key));
  } else {
    event.respondWith(staleWhileRevalidate(event, url.pathname, key));
  }
});

// ---------- Web Push (OpenCode finished work / failed) ----------
// The host sends classic Notification JSON to Chrome/Firefox and, since
// iOS 18.4, Declarative Web Push JSON to Apple's push service:
//   { "web_push": 8030, "notification": { title, body, navigate, tag, data } }
// iOS 18.4+ displays the declarative message itself and does not run this
// handler. Older Safari (16.4-18.3) and other browsers hand the same JSON to
// 'push' as event.data, so unwrap it and show it here.
function pushNotificationFromData(data) {
  let payload = {};
  if (data && typeof data.json === 'function') {
    try { payload = data.json() || {}; } catch (_) { payload = {}; }
  }
  if (typeof data === 'string') {
    try { payload = JSON.parse(data) || {}; } catch (_) { payload = {}; }
  }
  if (!payload || typeof payload !== 'object') payload = {};
  let from = payload;
  if (payload.web_push === 8030 && payload.notification && typeof payload.notification === 'object') {
    from = payload.notification;
  }
  const d = (from.data && typeof from.data === 'object') ? from.data : {};
  const title = (typeof from.title === 'string' && from.title.trim())
    ? from.title.trim()
    : 'OpenCode';
  let body = (typeof from.body === 'string' && from.body.trim()) ? from.body.trim() : '';
  if (!body) body = '✅ 任務完成';
  const rawUrl = (typeof d.url === 'string' && d.url)
    ? d.url
    : ((typeof from.navigate === 'string' && from.navigate) ? from.navigate : '/');
  let url = '/';
  try {
    const u = new URL(rawUrl, self.location.origin);
    if (u.origin === self.location.origin && u.pathname.startsWith('/')) url = u.pathname + u.search + u.hash;
  } catch (_) { url = '/'; }
  const kind = (typeof d.kind === 'string' && d.kind) ? d.kind : ((typeof from.kind === 'string' && from.kind) ? from.kind : 'completed');
  const sessionId = (typeof d.sessionId === 'string' && d.sessionId)
    ? d.sessionId
    : ((typeof from.sessionId === 'string') ? from.sessionId : '');
  const ts = (typeof d.timestamp === 'number') ? d.timestamp
    : ((typeof from.timestamp === 'number') ? from.timestamp : Date.now());
  const rid = (typeof d.rid === 'string') ? d.rid : ((typeof from.rid === 'string') ? from.rid : '');
  return {
    title,
    body,
    url,
    tag: (typeof from.tag === 'string' && from.tag) ? from.tag.slice(0, 80) : ('yev-' + Date.now()),
    kind,
    sessionId,
    timestamp: ts,
    rid,
  };
}

self.addEventListener('push', (event) => {
  // A mutable Declarative Web Push arrives as event.notification with no
  // data; returning lets the system display the proposed notification.
  if (event.notification) return;
  const n = pushNotificationFromData(event.data);
  event.waitUntil((async () => {
    const data = { url: n.url, kind: n.kind, sessionId: n.sessionId, timestamp: n.timestamp, rid: n.rid };
    let shown = false;
    let errText = '';
    try {
      await self.registration.showNotification(n.title, {
        body: n.body,
        icon: '/__voice/icon.svg',
        badge: '/__voice/icon.svg',
        tag: n.tag,
        renotify: true,
        timestamp: n.timestamp,
        data,
      });
      shown = true;
    } catch (e1) {
      errText = String((e1 && e1.message) || e1);
      // Some platforms reject unsupported options (e.g. renotify/timestamp);
      // retry with the minimal set so the notification still shows.
      try {
        await self.registration.showNotification(n.title, {
          body: n.body,
          icon: '/__voice/icon.svg',
          tag: n.tag,
          data,
        });
        shown = true;
        errText = '';
      } catch (e2) {
        errText = String((e2 && e2.message) || e2);
      }
    }
    // Report back whether a visible notification was shown, so the host panel
    // and log can tell "sent" from "received and displayed on the device".
    try {
      let permission = '';
      try { permission = (typeof Notification !== 'undefined' && Notification.permission) || ''; } catch (_) {}
      await fetch('/__voice/push/receipt', {
        method: 'POST',
        credentials: 'same-origin',
        cache: 'no-store',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ rid: n.rid, tag: n.tag, kind: n.kind, ok: shown, error: errText.slice(0, 200), permission }),
      });
    } catch (_) {}
  })());
});

self.addEventListener('notificationclick', (event) => {
  const info = (event.notification && event.notification.data) || {};
  const target = (typeof info.url === 'string' && info.url) ? info.url : '/';
  let want;
  try { want = new URL(target, self.location.origin); } catch (_) { want = new URL('/', self.location.origin); }
  if (want.origin !== self.location.origin) want = new URL('/', self.location.origin);
  // Refill this device's push quota as soon as a notification is tapped. The
  // report carries the per-subscription ReceiptKey in the request body only;
  // it never goes into the opened URL and never blocks opening the window.
  const rid = (typeof info.rid === 'string') ? info.rid : '';
  const tag = (event.notification && typeof event.notification.tag === 'string') ? event.notification.tag : '';
  const reportClick = (async () => {
    if (!rid) return;
    try {
      await fetch('/__voice/push/click', {
        method: 'POST',
        credentials: 'same-origin',
        cache: 'no-store',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ rid, tag }),
      });
    } catch (_) {}
  })();
  const openWindow = (async () => {
    try {
      const wins = await self.clients.matchAll({ type: 'window', includeUncontrolled: true });
      for (const c of wins) {
        let cu;
        try { cu = new URL(c.url); } catch (_) { continue; }
        if (cu.origin !== want.origin) continue;
        if (cu.pathname !== want.pathname || cu.search !== want.search) {
          try { await c.navigate(want.href); } catch (_) {}
        }
        try { await c.focus(); } catch (_) {}
        return;
      }
      if (self.clients.openWindow) await self.clients.openWindow(want.href);
    } catch (_) {}
  })();
  event.notification.close();
  event.waitUntil(Promise.all([reportClick, openWindow]));
});

// Fired when the browser rotates the push subscription (e.g. on iOS after a
// period of inactivity). Ask the host to rotate only an existing active
// subscription (carrying its quota over); never creates or revives one.
self.addEventListener('pushsubscriptionchange', (event) => {
  const oldSub = event.oldSubscription || null;
  const oldEndpoint = (oldSub && typeof oldSub.endpoint === 'string') ? oldSub.endpoint : '';
  const keyOpt = oldSub && oldSub.options ? oldSub.options.applicationServerKey : null;
  event.waitUntil((async () => {
    let newSub = null;
    try {
      let appKey = keyOpt ? new Uint8Array(keyOpt) : null;
      if (!appKey) {
        const resp = await fetch('/__voice/push/status', { cache: 'no-store', credentials: 'same-origin' });
        const info = await resp.json();
        if (!info || !info.ok || !info.vapidPublicKey) return;
        appKey = b64urlToU8(info.vapidPublicKey);
      }
      const reg = self.registration;
      if (!reg || !reg.pushManager) return;
      newSub = (event.newSubscription && event.newSubscription.getKey)
        ? event.newSubscription
        : await reg.pushManager.subscribe({ userVisibleOnly: true, applicationServerKey: appKey });
      const payload = subToPayload(newSub);
      if (!payload) return;
      const res = await fetch('/__voice/push/rotate', {
        method: 'POST',
        credentials: 'same-origin',
        cache: 'no-store',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ oldEndpoint, subscription: payload }),
      });
      if (!res.ok) return;
      let out = null;
      try { out = await res.json(); } catch (_) {}
      // Only an active subscription stays registered. An auto-disabled old
      // endpoint stays disabled and an unknown one is not registered, so drop
      // the browser subscription so the page shows the right state and the
      // user has to explicitly enable notifications again.
      if (!out || out.state !== 'active') {
        try { if (newSub && typeof newSub.unsubscribe === 'function') await newSub.unsubscribe(); } catch (_) {}
      }
    } catch (_) {}
  })());
});

function b64urlToU8(value) {
  let s = String(value || '').replace(/-/g, '+').replace(/_/g, '/');
  while (s.length % 4) s += '=';
  const bin = atob(s);
  const out = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
  return out;
}

function subToPayload(sub) {
  try {
    if (typeof sub.toJSON === 'function') {
      const j = sub.toJSON();
      if (j && j.endpoint && j.keys) return j;
    }
  } catch (_) {}
  try {
    const p256 = sub.getKey ? sub.getKey('p256dh') : null;
    const auth = sub.getKey ? sub.getKey('auth') : null;
    if (!p256 || !auth) return null;
    const enc = (buf) => {
      const u8 = new Uint8Array(buf);
      let s = '';
      for (let i = 0; i < u8.length; i++) s += String.fromCharCode(u8[i]);
      return btoa(s).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '');
    };
    return { endpoint: sub.endpoint, expirationTime: (sub.expirationTime == null ? null : sub.expirationTime), keys: { p256dh: enc(p256), auth: enc(auth) } };
  } catch (_) { return null; }
}
