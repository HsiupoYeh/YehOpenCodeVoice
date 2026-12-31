/*
 * YehOpenCodeVoice - sherpa-onnx WASM worker
 *
 * Runs the official single-threaded sherpa-onnx v2.0.4 VAD+ASR build
 * (SenseVoice int8 + Silero VAD) inside a Web Worker. No SharedArrayBuffer,
 * no cross-origin isolation needed.
 *
 * Assets are fetched once from /__voice/sherpa/ (through OpenTunnel), stored
 * in Cache Storage, and reused on later visits. Only local inference happens
 * here; audio never leaves the device.
 */
'use strict';

const ASSET_BASE = new URL('./sherpa/', self.location.href).href;
const CACHE_NAME = 'yeh-opencode-voice-sherpa-v1';
const ASSETS = {
  js: [
    'sherpa-onnx-online-stream.js',
    'sherpa-onnx-asr.js',
    'sherpa-onnx-vad.js',
    'sherpa-onnx-wasm-main-vad-asr.js',
  ],
  wasm: 'sherpa-onnx-wasm-main-vad-asr.wasm',
  data: 'sherpa-onnx-wasm-main-vad-asr.data',
};
const ALL_FILES = [...ASSETS.js, ASSETS.wasm, ASSETS.data];
// Official sherpa-onnx v2.0.4 WASM bundle (vad-asr, SenseVoice int8 + Silero VAD).
// Every download and every imported file is verified against these sizes and
// SHA-256 digests before it is accepted into the browser cache or the runtime.
const FILE_META = {
  'sherpa-onnx-online-stream.js': { size: 2748, sha256: '2f219beb16223593d38935695fdc1a16afcdc82a1dae3985c62666f413d9848f' },
  'sherpa-onnx-asr.js': { size: 56075, sha256: 'b95d619a9f857e412c964c1c3184d341f926a6d2afa1879f0bd627dcbd6f62bc' },
  'sherpa-onnx-vad.js': { size: 13541, sha256: '9d10fe4987bddfb04b6f00f1205c1fbb6ba3df00bea94b48bfcf20e55b19878a' },
  'sherpa-onnx-wasm-main-vad-asr.js': { size: 87074, sha256: '05f9786551eadcb5437f483c2e1b23f1de0a34a2522b04024eb10d639608643a' },
  'sherpa-onnx-wasm-main-vad-asr.wasm': { size: 15051560, sha256: 'bcdb4f39353785f1848cd8cf4a5cd6ada6cb017ed6a142b442f34d16fe0b32ad' },
  'sherpa-onnx-wasm-main-vad-asr.data': { size: 240193589, sha256: '4c063aa4af215b02b6c127f3b7be8ae8405ff1285a18117e746f4abe53e5b3be' },
};
// Small runtime files, the WASM engine and the model package are all served
// by this tool's host (/__voice/sherpa/). No external download source is used.

let ModuleRef = null;
let vad = null;
let vadStream = null;
let vadSampleRate = 16000;
let recognizer = null;
let ready = false;
let initializing = false;
let language = 'auto';

let listening = false;
let finalTextSink = null; // unused placeholder for clarity

// Per-listening-session buffers.
let liveChunks = [];
let liveLen = 0;
let lastPartialAt = 0;
let partialIntervalMs = 1400;
let lastDecodeMs = 0;
let hadSpeech = false;
let speechPosted = false;

function post(msg, transfer) {
  if (transfer && transfer.length) self.postMessage(msg, transfer);
  else self.postMessage(msg);
}

function log() {
  const text = Array.prototype.join.call(arguments, ' ');
  post({ type: 'log', text });
}

function contentTypeFor(name) {
  if (name.endsWith('.wasm')) return 'application/wasm';
  if (name.endsWith('.js')) return 'text/javascript; charset=utf-8';
  return 'application/octet-stream';
}

function openCache() {
  try {
    if (typeof caches === 'undefined') return Promise.resolve(null);
    return caches.open(CACHE_NAME).catch(() => null);
  } catch (_) {
    return Promise.resolve(null);
  }
}

async function cacheGet(name) {
  const cache = await openCache();
  if (!cache) return null;
  try {
    const hit = await cache.match(ASSET_BASE + name);
    return hit || null;
  } catch (_) {
    return null;
  }
}

async function cachePutBuffer(name, buffer) {
  const cache = await openCache();
  if (!cache) return false;
  try {
    await cache.put(
      ASSET_BASE + name,
      new Response(buffer, { headers: { 'Content-Type': contentTypeFor(name) } })
    );
    return true;
  } catch (err) {
    post({ type: 'warning', message: '無法寫入模型快取（' + name + '）：' + (err && err.message ? err.message : err) });
    return false;
  }
}

function concatUint8(chunks, total) {
  const out = new Uint8Array(total);
  let off = 0;
  for (const c of chunks) {
    out.set(c, off);
    off += c.length;
  }
  return out.buffer;
}

function markerUrl(name) {
  const meta = FILE_META[name];
  return ASSET_BASE + name + '?sha256=' + (meta ? meta.sha256 : 'none');
}

async function isVerified(name) {
  const cache = await openCache();
  if (!cache || !FILE_META[name]) return false;
  try { return !!(await cache.match(markerUrl(name))); } catch (_) { return false; }
}

async function markVerified(name) {
  const cache = await openCache();
  if (!cache || !FILE_META[name]) return;
  try {
    await cache.put(markerUrl(name), new Response('ok', { headers: { 'Content-Type': 'text/plain' } }));
  } catch (_) {}
}

async function dropCacheEntry(name) {
  const cache = await openCache();
  if (!cache) return;
  try { await cache.delete(ASSET_BASE + name); } catch (_) {}
  try { await cache.delete(markerUrl(name)); } catch (_) {}
}

function toHex(buffer) {
  const u8 = new Uint8Array(buffer);
  let out = '';
  for (let i = 0; i < u8.length; i++) out += u8[i].toString(16).padStart(2, '0');
  return out;
}

// Verify size and SHA-256 of a model file against the official bundle.
async function verifyModelBuffer(name, buffer) {
  const meta = FILE_META[name];
  if (!meta) return { ok: false, reason: '不是語音模型檔' };
  if (!buffer) return { ok: false, reason: '檔案是空的或無法讀取' };
  if (buffer.byteLength !== meta.size) {
    return { ok: false, reason: '檔案大小不符（預期 ' + meta.size + ' bytes，實際 ' + buffer.byteLength + ' bytes）' };
  }
  if (!(self.crypto && self.crypto.subtle && typeof self.crypto.subtle.digest === 'function')) {
    return { ok: false, reason: '此環境無法使用 SHA-256 驗證（需要 HTTPS）' };
  }
  let digest;
  try { digest = await self.crypto.subtle.digest('SHA-256', buffer); }
  catch (err) { return { ok: false, reason: 'SHA-256 計算失敗：' + (err && err.message ? err.message : err) }; }
  if (toHex(digest) !== meta.sha256) return { ok: false, reason: 'SHA-256 不符（檔案損毀或版本不符）' };
  return { ok: true };
}

async function fetchAssetBuffer(name, url, via) {
  const startedAt = Date.now();
  let resp;
  try {
    resp = await fetch(url, { cache: 'no-store' });
  } catch (err) {
    throw new Error('無法連線（' + via + '）：' + (err && err.message ? err.message : err));
  }
  if (!resp.ok) {
    const hint = (resp.status === 404 && via === '本工具主機')
      ? '主機的 models\\sherpa 目錄缺少此檔，請重新安裝本程式。'
      : '';
    throw new Error('下載失敗（' + via + '）：HTTP ' + resp.status + '。' + hint);
  }
  const meta = FILE_META[name] || {};
  const total = Number(resp.headers.get('Content-Length') || 0) || meta.size || 0;
  // Sliding 5-second throughput window (bytes/s) so the panel can show the
  // live download speed and an estimated time remaining.
  let speed = 0;
  const samples = [{ t: startedAt, loaded: 0 }];
  function measure(loaded, now) {
    samples.push({ t: now, loaded });
    // Keep the newest sample just before the 5 s window so the rate spans
    // the whole window rather than shrinking to a single tick.
    while (samples.length > 2 && now - samples[1].t > 5000) samples.shift();
    const first = samples[0];
    const dt = (now - first.t) / 1000;
    if (dt >= 0.25) {
      const bps = (loaded - first.loaded) / dt;
      if (bps > 0) speed = bps;
    }
    return Math.round(speed);
  }
  let buffer;
  if (resp.body && typeof resp.body.getReader === 'function') {
    const reader = resp.body.getReader();
    const chunks = [];
    let loaded = 0;
    let lastPost = 0;
    for (;;) {
      const { done, value } = await reader.read();
      if (done) break;
      chunks.push(value);
      loaded += value.length;
      const now = Date.now();
      if (now - lastPost > 120 || (total && loaded >= total)) {
        lastPost = now;
        post({ type: 'progress', file: name, loaded, total, cached: false, label: name, via, speed: measure(loaded, now), elapsedMs: now - startedAt });
      }
    }
    buffer = concatUint8(chunks, loaded);
    const now = Date.now();
    post({ type: 'progress', file: name, loaded: buffer.byteLength, total: total || buffer.byteLength, cached: false, label: name, via, speed: measure(loaded, now), elapsedMs: now - startedAt });
  } else {
    buffer = await resp.arrayBuffer();
    const now = Date.now();
    const secs = Math.max(0.001, (now - startedAt) / 1000);
    post({ type: 'progress', file: name, loaded: buffer.byteLength, total: total || buffer.byteLength, cached: false, label: name, via, speed: Math.round(buffer.byteLength / secs), elapsedMs: now - startedAt });
  }
  return buffer;
}

async function loadAssetBuffer(name, label) {
  const cached = await cacheGet(name);
  if (cached) {
    const buf = await cached.arrayBuffer();
    let ok = await isVerified(name);
    if (!ok) {
      const v = await verifyModelBuffer(name, buf);
      ok = v.ok;
      if (ok) await markVerified(name);
    }
    if (ok) {
      post({ type: 'progress', file: name, loaded: buf.byteLength, total: buf.byteLength, cached: true, label });
      return buf;
    }
    await dropCacheEntry(name);
    post({ type: 'warning', message: '快取中的模型檔 ' + name + ' 驗證失敗，已重新下載。' });
  }
  const url = ASSET_BASE + name;
  let buf;
  try {
    buf = await fetchAssetBuffer(name, url, '本工具主機');
  } catch (err) {
    throw new Error('下載模型檔失敗（' + name + '）：' + (err && err.message ? err.message : String(err)));
  }
  const v = await verifyModelBuffer(name, buf);
  if (!v.ok) {
    throw new Error('模型檔驗證失敗（' + name + '，來源：本工具主機）：' + v.reason + '。');
  }
  if (!(await cachePutBuffer(name, buf))) {
    post({ type: 'warning', message: '模型檔 ' + name + ' 已驗證，但無法寫入瀏覽器快取（可能是空間不足）。' });
  } else {
    await markVerified(name);
  }
  return buf;
}

function importText(text, name) {
  if (typeof Blob !== 'undefined' && typeof URL !== 'undefined' && typeof URL.createObjectURL === 'function') {
    const url = URL.createObjectURL(new Blob([text], { type: 'text/javascript' }));
    try {
      importScripts(url);
    } finally {
      setTimeout(function () { try { URL.revokeObjectURL(url); } catch (_) {} }, 15000);
    }
  } else {
    // Fallback: classic indirect eval still installs the wrappers' globalThis exports.
    (0, eval)(text + '\n//# sourceURL=' + name);
  }
}

function decodePCM(samples) {
  if (!recognizer) return '';
  const stream = recognizer.createStream();
  try {
    stream.acceptWaveform(vadSampleRate, samples);
    recognizer.decode(stream);
    const res = recognizer.getResult(stream);
    let text = (res && res.text) || '';
    text = String(text).replace(/<\|[^|]*\|>/g, '').trim();
    return text;
  } finally {
    try { stream.free(); } catch (_) {}
  }
}

function buildRecognizer(lang) {
  if (recognizer) {
    try { recognizer.free(); } catch (_) {}
    recognizer = null;
  }
  const Ctor = globalThis[Symbol.for('sherpaOnnx.OfflineRecognizer')];
  const cfg = {
    featConfig: { sampleRate: 16000, featureDim: 80 },
    modelConfig: {
      debug: 0,
      provider: 'cpu',
      numThreads: 1,
      tokens: './tokens.txt',
      senseVoice: {
        model: './sense-voice.onnx',
        language: lang || 'auto',
        useInverseTextNormalization: 1,
      },
    },
    decodingMethod: 'greedy_search',
  };
  recognizer = new Ctor(cfg, ModuleRef);
}

function resetLive() {
  liveChunks = [];
  liveLen = 0;
  lastPartialAt = 0;
  hadSpeech = false;
  speechPosted = false;
}

function liveSamples(maxLen) {
  let total = liveLen;
  let skip = 0;
  if (maxLen && total > maxLen) skip = total - maxLen;
  const out = new Float32Array(total - skip);
  let off = 0;
  let toSkip = skip;
  for (const c of liveChunks) {
    if (toSkip >= c.length) { toSkip -= c.length; continue; }
    const part = toSkip > 0 ? c.subarray(toSkip) : c;
    out.set(part, off);
    off += part.length;
    toSkip = 0;
  }
  return out;
}

function pushLive(samples) {
  if (!samples.length) return;
  liveChunks.push(samples.slice());
  liveLen += samples.length;
  // Cap the live preview buffer at 12 seconds.
  const maxLen = 12 * vadSampleRate;
  while (liveLen > maxLen && liveChunks.length > 1) {
    liveLen -= liveChunks[0].length;
    liveChunks.shift();
  }
}

function trimLiveTo(maxLen) {
  let total = liveLen;
  while (total > maxLen && liveChunks.length > 1) {
    total -= liveChunks[0].length;
    liveChunks.shift();
  }
  liveLen = total;
}

function handleFinalSegment(samples) {
  const durationMs = Math.round((samples.length / vadSampleRate) * 1000);
  const t0 = performance.now();
  let text = '';
  try {
    text = decodePCM(samples);
  } catch (err) {
    post({ type: 'error', message: '辨識失敗：' + (err && err.message ? err.message : err) });
    return;
  }
  lastDecodeMs = performance.now() - t0;
  resetLive();
  post({ type: 'final', text, durationMs, decodeMs: Math.round(lastDecodeMs) });
}

function handleAudio(samples, sampleRate) {
  if (!ready || !listening) return;
  if (sampleRate !== vadSampleRate) {
    // Worker expects 16 kHz from the page; if something else arrives, drop it.
    return;
  }
  try {
    vadStream.acceptWaveform(vadSampleRate, samples);
    while (vad.isReady(vadStream)) {
      vad.process(vadStream);
      while (!vad.isEmpty(vadStream)) {
        const segment = vad.front(vadStream);
        vad.pop(vadStream);
        if (segment && segment.samples && segment.samples.length > 0) {
          handleFinalSegment(segment.samples);
        }
      }
    }
  } catch (err) {
    post({ type: 'error', message: 'VAD 處理失敗：' + (err && err.message ? err.message : err) });
    return;
  }

  const detected = !!vad.isDetected(vadStream);
  if (detected) {
    if (!speechPosted) {
      speechPosted = true;
      post({ type: 'speech', active: true });
    }
    hadSpeech = true;
    const now = Date.now();
    if (now - lastPartialAt >= partialIntervalMs) {
      let pcm = null;
      try {
        // The in-progress speech segment held by VAD itself (includes the
        // speech onset frames) is the best input for live partial decoding.
        const cur = vad.currentSegment(vadStream);
        pcm = cur && cur.samples;
      } catch (_) {
        pcm = null;
      }
      if (pcm && pcm.length >= Math.round(0.55 * vadSampleRate)) {
        lastPartialAt = now;
        if (pcm.length > 9 * vadSampleRate) {
          pcm = pcm.subarray(pcm.length - 9 * vadSampleRate);
        }
        const t0 = performance.now();
        let text = '';
        try {
          text = decodePCM(pcm);
        } catch (err) {
          log('partial decode failed:', err && err.message ? err.message : err);
        }
        lastDecodeMs = performance.now() - t0;
        if (lastDecodeMs > 260) {
          // Slow phone: decode less often so final results stay responsive.
          partialIntervalMs = Math.max(1500, Math.min(4500, lastDecodeMs * 2.4));
        }
        if (text) post({ type: 'partial', text });
      }
    }
  } else if (speechPosted) {
    speechPosted = false;
    post({ type: 'speech', active: false });
  }
}

function onRuntimeReady() {
  try {
    const createVad = globalThis[Symbol.for('sherpaOnnx.createVad')];
    if (typeof createVad !== 'function') throw new Error('找不到 sherpa-onnx VAD 建立函式');
    vad = createVad(ModuleRef, {
      sileroVad: { model: './silero_vad.onnx', threshold: 0.5, minSilenceDuration: 0.35, minSpeechDuration: 0.2, maxSpeechDuration: 30 },
      tenVad: { model: '' },
      fireRedVad: { model: '' },
      numThreads: 1,
      provider: 'cpu',
      debug: 0,
      bufferSizeInSeconds: 30,
    });
    vadStream = vad.createStream();
    vadSampleRate = vad.getSampleRate() || 16000;
    buildRecognizer(language);
    ready = true;
    initializing = false;
    post({ type: 'status', text: '模型已就緒' });
    post({ type: 'ready', vadSampleRate });
  } catch (err) {
    initializing = false;
    post({ type: 'error', message: '初始化語音模型失敗：' + (err && err.message ? err.message : err) });
  }
}

async function initRuntime(msg) {
  if (ready) {
    if (msg && msg.language && msg.language !== language) {
      language = msg.language;
      buildRecognizer(language);
    }
    post({ type: 'ready', vadSampleRate });
    return;
  }
  if (initializing) return;
  initializing = true;
  language = (msg && msg.language) || language || 'auto';
  try {
    post({ type: 'status', text: '檢查語音模型…' });
    // Load wrapper scripts first (tiny), then the main bundle and model files.
    const jsTexts = {};
    for (const name of ASSETS.js) {
      post({ type: 'status', text: '載入執行檔 ' + name + '…' });
      const buf = await loadAssetBuffer(name, 'js');
      jsTexts[name] = new TextDecoder('utf-8').decode(buf);
    }
    post({ type: 'status', text: '下載 Voice WASM 引擎（約 15 MB）…' });
    const wasmBuf = await loadAssetBuffer(ASSETS.wasm, 'wasm');
    post({ type: 'status', text: '下載 SenseVoice int8 + Silero VAD 模型（約 240 MB，只需一次）…' });
    const dataBuf = await loadAssetBuffer(ASSETS.data, 'data');

    // Install the wrapper classes first.
    for (const name of ASSETS.js.slice(0, 3)) {
      importText(jsTexts[name], name);
    }

    const mainName = ASSETS.js[3];
    const mainCode = jsTexts[mainName];
    let preloadedData = dataBuf;
    const mod = {
      locateFile: function (path) { return ASSET_BASE + path; },
      getPreloadedPackage: function (name) {
        if (String(name).slice(-5) === '.data' && preloadedData) return preloadedData;
        return null;
      },
      wasmBinary: wasmBuf,
      print: function (t) { post({ type: 'log', text: String(t) }); },
      printErr: function (t) { post({ type: 'log', text: String(t) }); },
      setStatus: function () {},
      onRuntimeInitialized: function () {
        preloadedData = null;
        onRuntimeReady();
      },
    };
    self.Module = mod;
    ModuleRef = mod;
    post({ type: 'status', text: '初始化 WASM 與模型（約需數秒）…' });
    importText(mainCode, mainName);
  } catch (err) {
    initializing = false;
    post({ type: 'error', message: (err && err.message) ? err.message : String(err) });
  }
}

function startListening() {
  if (!ready) {
    post({ type: 'error', message: '模型尚未就緒，請先下載或匯入模型。' });
    return;
  }
  try {
    if (vadStream) { vad.reset(vadStream); }
  } catch (_) {
    try { vad.reset(); } catch (__) {}
  }
  resetLive();
  listening = true;
  post({ type: 'started' });
}

// Drop the utterance currently being heard (used when the user switches
// between 讀寫模式 and 指令模式 without stopping the microphone).
function discardCurrentUtterance() {
  try {
    if (vad && vadStream) vad.reset(vadStream);
    else if (vad) vad.reset();
  } catch (_) {}
  resetLive();
  speechPosted = false;
  hadSpeech = false;
  lastPartialAt = 0;
  if (listening) post({ type: 'speech', active: false });
}

function stopListening() {
  if (!listening) return;
  listening = false;
  // Flush any speech that VAD has not finalized yet.
  if (ready && hadSpeech) {
    let pcm = null;
    try {
      const cur = vad.currentSegment(vadStream);
      pcm = cur && cur.samples;
    } catch (_) {}
    if (pcm && pcm.length >= Math.round(0.35 * vadSampleRate)) {
      try {
        const text = decodePCM(pcm);
        const durationMs = Math.round((pcm.length / vadSampleRate) * 1000);
        resetLive();
        if (text) post({ type: 'final', text, durationMs, decodeMs: 0, flushed: true });
      } catch (_) {}
    }
  }
  try {
    if (vadStream) vad.reset(vadStream);
  } catch (_) {}
  resetLive();
  post({ type: 'stopped' });
}

// ---------- ZIP export / import (single-file model backup) ----------
const ZIP_DOS_TIME = 0x6000; // 12:00:00
const ZIP_DOS_DATE = ((2026 - 1980) << 9) | (12 << 5) | 26; // 2026-12-26
const EXPORT_FILENAME = 'YehOpenCodeVoice-sherpa-v2.0.4.zip';
const textEncoder = new TextEncoder();

let crcTable = null;
function getCrcTable() {
  if (crcTable) return crcTable;
  const t = new Uint32Array(256);
  for (let n = 0; n < 256; n++) {
    let c = n;
    for (let k = 0; k < 8; k++) c = (c & 1) ? (0xEDB88320 ^ (c >>> 1)) : (c >>> 1);
    t[n] = c >>> 0;
  }
  crcTable = t;
  return t;
}
function crc32(u8) {
  const t = getCrcTable();
  let c = 0xFFFFFFFF;
  for (let i = 0; i < u8.length; i++) c = t[(c ^ u8[i]) & 0xFF] ^ (c >>> 8);
  return (c ^ 0xFFFFFFFF) >>> 0;
}
function putU16(a, o, v) { a[o] = v & 0xFF; a[o + 1] = (v >>> 8) & 0xFF; }
function putU32(a, o, v) {
  a[o] = v & 0xFF; a[o + 1] = (v >>> 8) & 0xFF;
  a[o + 2] = (v >>> 16) & 0xFF; a[o + 3] = (v >>> 24) & 0xFF;
}
function zipLocalHeader(nameBytes, crc, size) {
  const h = new Uint8Array(30 + nameBytes.length);
  putU32(h, 0, 0x04034b50);
  putU16(h, 4, 20);
  putU16(h, 6, 0x0800); // UTF-8 names
  putU16(h, 8, 0); // stored
  putU16(h, 10, ZIP_DOS_TIME);
  putU16(h, 12, ZIP_DOS_DATE);
  putU32(h, 14, crc);
  putU32(h, 18, size);
  putU32(h, 22, size);
  putU16(h, 26, nameBytes.length);
  putU16(h, 28, 0);
  h.set(nameBytes, 30);
  return h;
}
function zipCentralHeader(nameBytes, crc, size, offset) {
  const h = new Uint8Array(46 + nameBytes.length);
  putU32(h, 0, 0x02014b50);
  putU16(h, 4, 20); // made by
  putU16(h, 6, 20); // needed
  putU16(h, 8, 0x0800);
  putU16(h, 10, 0); // stored
  putU16(h, 12, ZIP_DOS_TIME);
  putU16(h, 14, ZIP_DOS_DATE);
  putU32(h, 16, crc);
  putU32(h, 20, size);
  putU32(h, 24, size);
  putU16(h, 28, nameBytes.length);
  putU16(h, 30, 0);
  putU16(h, 32, 0);
  putU16(h, 34, 0);
  putU16(h, 36, 0);
  putU32(h, 38, 0);
  putU32(h, 42, offset);
  h.set(nameBytes, 46);
  return h;
}
function zipEocd(count, cdSize, cdOffset) {
  const h = new Uint8Array(22);
  putU32(h, 0, 0x06054b50);
  putU16(h, 4, 0);
  putU16(h, 6, 0);
  putU16(h, 8, count);
  putU16(h, 10, count);
  putU32(h, 12, cdSize);
  putU32(h, 16, cdOffset);
  putU16(h, 20, 0);
  return h;
}

// Build a single .zip (stored, no compression) from the verified cache so the
// user can keep it on their device and re-import later without downloading.
async function exportFiles() {
  try {
    post({ type: 'export-progress', text: '準備匯出模型…' });
    const parts = [];
    const central = [];
    let offset = 0;
    for (let i = 0; i < ALL_FILES.length; i++) {
      const name = ALL_FILES[i];
      post({ type: 'export-progress', text: '讀取快取模型檔 ' + (i + 1) + '/' + ALL_FILES.length + '：' + name });
      const hit = await cacheGet(name);
      if (!hit) throw new Error('瀏覽器快取缺少 ' + name + '，請等模型就緒或重新下載後再匯出。');
      const u8 = new Uint8Array(await hit.arrayBuffer());
      const v = await verifyModelBuffer(name, u8.buffer);
      if (!v.ok) throw new Error('快取中的 ' + name + ' 驗證失敗：' + v.reason + '。請重新下載或匯入後再匯出。');
      await markVerified(name);
      post({ type: 'export-progress', text: '計算檢查碼 ' + (i + 1) + '/' + ALL_FILES.length + '：' + name });
      const crc = crc32(u8);
      const nameBytes = textEncoder.encode(name);
      parts.push(zipLocalHeader(nameBytes, crc, u8.length), u8);
      central.push(zipCentralHeader(nameBytes, crc, u8.length, offset));
      offset += 30 + nameBytes.length + u8.length;
      if (offset > 0xFFFFFFFF) throw new Error('模型檔總大小超過 ZIP 上限。');
    }
    const cdParts = [];
    let cdSize = 0;
    for (const c of central) { cdParts.push(c); cdSize += c.length; }
    const eocd = zipEocd(ALL_FILES.length, cdSize, offset);
    const blob = new Blob([...parts, ...cdParts, eocd], { type: 'application/zip' });
    post({ type: 'export-done', blob, filename: EXPORT_FILENAME, size: blob.size });
  } catch (err) {
    post({ type: 'export-error', message: (err && err.message) ? err.message : String(err) });
  }
}

// Parse a .zip produced by exportFiles() (or any zip that stores the six
// model files, optionally deflated via DecompressionStream).
async function readZipEntries(arrayBuffer) {
  const u8 = new Uint8Array(arrayBuffer);
  const dv = new DataView(arrayBuffer);
  let eocd = -1;
  const minPos = Math.max(0, u8.length - 22 - 65535);
  for (let i = u8.length - 22; i >= minPos; i--) {
    if (dv.getUint32(i, true) === 0x06054b50) { eocd = i; break; }
  }
  if (eocd < 0) throw new Error('不是有效的 ZIP 檔');
  const count = dv.getUint16(eocd + 10, true);
  const cdSize = dv.getUint32(eocd + 12, true);
  const cdOffset = dv.getUint32(eocd + 16, true);
  if (cdOffset + cdSize > u8.length) throw new Error('ZIP 目錄超出檔案範圍');
  const out = [];
  let p = cdOffset;
  for (let i = 0; i < count; i++) {
    if (p + 46 > u8.length || dv.getUint32(p, true) !== 0x02014b50) throw new Error('ZIP 目錄項目損毀');
    const flags = dv.getUint16(p + 8, true);
    const method = dv.getUint16(p + 10, true);
    const crc = dv.getUint32(p + 16, true);
    const csize = dv.getUint32(p + 20, true);
    const usize = dv.getUint32(p + 24, true);
    const nlen = dv.getUint16(p + 28, true);
    const elen = dv.getUint16(p + 30, true);
    const clen = dv.getUint16(p + 32, true);
    const loff = dv.getUint32(p + 42, true);
    const name = new TextDecoder('utf-8').decode(u8.subarray(p + 46, p + 46 + nlen));
    p += 46 + nlen + elen + clen;
    const base = name.split('/').pop() || name;
    if (!ALL_FILES.includes(base)) continue;
    if (flags & 1) throw new Error('不支援加密的 ZIP：' + base);
    if (loff + 30 > u8.length || dv.getUint32(loff, true) !== 0x04034b50) throw new Error('ZIP 標頭損毀：' + base);
    const lnlen = dv.getUint16(loff + 26, true);
    const lelen = dv.getUint16(loff + 28, true);
    const start = loff + 30 + lnlen + lelen;
    if (start + csize > u8.length) throw new Error('ZIP 資料超出檔案範圍：' + base);
    let data;
    if (method === 0) {
      data = u8.slice(start, start + csize);
    } else if (method === 8) {
      if (typeof DecompressionStream !== 'function') throw new Error('此瀏覽器不支援解壓 ZIP 內的檔案：' + base);
      const stream = new Blob([u8.subarray(start, start + csize)]).stream().pipeThrough(new DecompressionStream('deflate-raw'));
      data = new Uint8Array(await new Response(stream).arrayBuffer());
    } else {
      throw new Error('不支援的 ZIP 壓縮方式（' + method + '）：' + base);
    }
    if (data.length !== usize) throw new Error('ZIP 解壓後大小不符：' + base);
    if (crc32(data) !== crc) throw new Error('ZIP CRC32 檢查失敗：' + base);
    out.push({ name: base, data: data.buffer });
  }
  if (!out.length) throw new Error('ZIP 裡找不到語音模型檔');
  return out;
}

// Import one exported .zip only. Raw model files are never accepted from the
// file picker. The ZIP is unpacked in memory (CRC32 + size checked), then each
// of the six files is verified against its expected size and SHA-256 before
// it is written to the browser cache; failures are reported by file name.
async function importAnyFiles(files) {
  try {
    const list = (files || []).filter((f) => f && f.name && f.data);
    const names = [];
    const failed = [];
    if (list.length !== 1 || !/\.zip$/i.test(list[0].name)) {
      failed.push({ name: '匯入模型檔', reason: '一次只能匯入單一 .zip，不接受原始模型檔' });
      post({ type: 'imported', names, failed });
      return;
    }
    const f = list[0];
    let z;
    try {
      post({ type: 'import-progress', text: '讀取 ZIP：' + f.name });
      z = await readZipEntries(f.data);
      post({ type: 'import-progress', text: '已從 ZIP 取出 ' + z.length + ' 個模型檔，正在驗證…' });
    } catch (err) {
      failed.push({ name: f.name, reason: (err && err.message) ? err.message : String(err) });
      post({ type: 'imported', names, failed });
      return;
    }
    const entries = [];
    for (const e of z) entries.push(e);
    for (const e of entries) {
      post({ type: 'import-progress', text: '驗證 ' + e.name + '（SHA-256）…' });
      const v = await verifyModelBuffer(e.name, e.data);
      if (!v.ok) {
        failed.push({ name: e.name, reason: v.reason });
        continue;
      }
      const stored = await cachePutBuffer(e.name, e.data);
      if (stored) {
        await markVerified(e.name);
        names.push(e.name);
      } else {
        failed.push({ name: e.name, reason: '無法寫入瀏覽器快取' });
      }
    }
    post({ type: 'imported', names, failed });
  } catch (err) {
    post({ type: 'imported', names: [], failed: [{ name: '匯入', reason: (err && err.message) ? err.message : String(err) }] });
  }
}

self.onmessage = function (ev) {
  const msg = ev.data || {};
  switch (msg.type) {
    case 'init':
      initRuntime(msg);
      break;
    case 'start':
      if (msg.language && msg.language !== language && ready) {
        language = msg.language;
        try { buildRecognizer(language); } catch (err) { post({ type: 'error', message: '切換語言失敗：' + err.message }); }
      }
      startListening();
      break;
    case 'stop':
      stopListening();
      break;
    case 'discard':
      discardCurrentUtterance();
      break;
    case 'audio':
      if (msg.samples && msg.samples.length) {
        handleAudio(msg.samples, msg.sampleRate || vadSampleRate);
      }
      break;
    case 'set-language':
      if (msg.language && msg.language !== language) {
        language = msg.language;
        if (ready) {
          try { buildRecognizer(language); } catch (err) { post({ type: 'error', message: '切換語言失敗：' + err.message }); }
        }
      }
      break;
    case 'import-files':
      importAnyFiles(msg.files);
      break;
    case 'export-files':
      exportFiles();
      break;
    case 'cache-info':
      (async function () {
        const info = {};
        for (const name of ALL_FILES) {
          const hit = await cacheGet(name);
          info[name] = hit ? (Number(hit.headers.get('Content-Length')) || -1) : 0;
        }
        post({ type: 'cache-info', info });
      })();
      break;
    default:
      break;
  }
};

self.addEventListener('error', function (e) {
  post({ type: 'error', message: 'Worker 錯誤：' + (e.message || 'unknown') });
});
self.addEventListener('unhandledrejection', function (e) {
  const r = e.reason;
  post({ type: 'error', message: 'Worker 非同步錯誤：' + (r && r.message ? r.message : String(r)) });
});
