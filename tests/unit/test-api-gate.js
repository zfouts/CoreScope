/* The browser side of the API gate in public/api-base.js: CSApi.gateReady,
 * the wait inside CSApi.fetch, the 401 gate_required re-gate, and the
 * Turnstile overlay. Real api-base.js in a vm, with a stubbed fetch,
 * window.turnstile and a minimal document. */
'use strict';
const assert = require('assert');
const { loadApiBase } = require('./api-base-sandbox');

let passed = 0, failed = 0;
let chain = Promise.resolve();
function test(name, fn) {
  chain = chain.then(fn).then(
    () => { passed++; console.log('  ✅ ' + name); },
    (e) => { failed++; console.log('  ❌ ' + name + ': ' + (e && e.stack || e)); });
}
const tick = () => new Promise(r => setImmediate(r));
async function until(cond) { for (let i = 0; i < 50 && !cond(); i++) await tick(); assert(cond(), 'condition not reached'); }

function el(tag) {
  const e = { tag, children: [], attrs: {}, listeners: {}, hidden: false, textContent: '', parentNode: null };
  e.appendChild = c => { c.parentNode = e; e.children.push(c); return c; };
  e.removeChild = c => { e.children = e.children.filter(x => x !== c); c.parentNode = null; };
  e.setAttribute = (k, v) => { e.attrs[k] = v; };
  e.addEventListener = (n, f) => { e.listeners[n] = f; };
  e.focus = () => { e.focused = true; };
  e.removeAttribute = k => { delete e.attrs[k]; };
  return e;
}
function findByClass(root, cls) {
  if (root.className === cls) return root;
  for (const c of root.children) { const r = findByClass(c, cls); if (r) return r; }
  return null;
}

// routes: { gate: info | Error | {status}, verify: [responses] }
function setup(gateInfo, opts) {
  opts = opts || {};
  const calls = [];
  const verifyQueue = (opts.verify || []).slice();
  const apiResponses = (opts.api || []).slice();
  const body = el('body');
  const ctx = {
    location: { protocol: 'http:', host: 'analyzer.test', hash: '' },
    document: { createElement: el, body, head: el('head'), activeElement: opts.active || null },
    console: { warn() { ctx.warned = (ctx.warned || 0) + 1; }, log() {} },
    fetch(u, o) {
      calls.push({ url: u, opts: o });
      if (u === '/api/gate') {
        if (gateInfo instanceof Error) return Promise.reject(gateInfo);
        if (gateInfo.status) return Promise.resolve({ ok: false, status: gateInfo.status });
        return Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve(gateInfo) });
      }
      if (u === '/api/gate/verify') {
        const r = verifyQueue.shift() || { status: 200, expiresAt: Math.floor(Date.now() / 1000) + 3600 };
        return Promise.resolve({ ok: r.status === 200, status: r.status, json: () => Promise.resolve({ expiresAt: r.expiresAt }) });
      }
      const r = apiResponses.shift() || { status: 200 };
      const headers = { get: n => (r.gate && n === 'X-CS-Gate') ? 'required' : null };
      return Promise.resolve({ ok: r.status === 200, status: r.status, headers });
    },
  };
  ctx.window = ctx;
  const ts = { renders: 0, resets: 0, removed: 0, cb: null };
  ts.render = (c, o) => { ts.lastOpts = o; ts.renders++; ts.cb = o.callback; ts.opts = o; return 'w' + ts.renders; };
  ts.reset = () => { ts.resets++; };
  ts.remove = () => { ts.removed++; };
  ctx.turnstile = ts;
  const api = loadApiBase(ctx, null, { gate: true });
  const n = p => calls.filter(c => c.url === p).length;
  return { api, calls, ts, body, n, ctx };
}
const future = () => Math.floor(Date.now() / 1000) + 3600;
const ENABLED = { enabled: true, siteKey: 'sk', action: 'api_session', passed: false, expiresAt: 0 };

console.log('API gate');

test('gate off: one /api/gate, then requests go straight through', async () => {
  const s = setup({ enabled: false, siteKey: '', passed: false, expiresAt: 0 });
  await s.api.fetch('/api/a'); await s.api.fetch('/api/b');
  assert.strictEqual(s.n('/api/gate'), 1);
  assert.strictEqual(s.ts.renders, 0);
  assert.strictEqual(s.n('/api/a'), 1);
});

test('passed with a future expiry: no Turnstile', async () => {
  const s = setup({ enabled: true, siteKey: 'sk', passed: true, expiresAt: future() });
  await s.api.fetch('/api/a');
  assert.strictEqual(s.ts.renders, 0);
  assert.strictEqual(s.n('/api/gate/verify'), 0);
  assert.strictEqual(s.n('/api/a'), 1);
});

test('enabled, not passed: Turnstile, POST token, then the request', async () => {
  const s = setup(ENABLED);
  const p = s.api.fetch('/api/a');
  await until(() => s.ts.renders === 1);
  assert.strictEqual(s.ts.opts.sitekey, 'sk');
  assert.strictEqual(s.ts.opts.action, 'api_session');
  const overlay = findByClass(s.body, 'api-gate-overlay api-gate-quiet');
  assert(overlay, 'overlay present (quiet)');
  assert.strictEqual(s.n('/api/a'), 0, 'request waits for the gate');
  s.ts.cb('tok1');
  const res = await p;
  assert.strictEqual(res.status, 200);
  const v = s.calls.find(c => c.url === '/api/gate/verify');
  assert.strictEqual(JSON.parse(v.opts.body).token, 'tok1');
  assert.strictEqual(v.opts.method, 'POST');
  assert.strictEqual(findByClass(s.body, 'api-gate-overlay'), null, 'overlay removed');
  assert.strictEqual(s.ts.removed, 1);
});

test('10 concurrent fetches: one /api/gate and one verify', async () => {
  const s = setup(ENABLED);
  const ps = Array.from({ length: 10 }, (_, i) => s.api.fetch('/api/x' + i));
  await until(() => s.ts.renders === 1);
  s.ts.cb('tok');
  await Promise.all(ps);
  assert.strictEqual(s.n('/api/gate'), 1);
  assert.strictEqual(s.n('/api/gate/verify'), 1);
  assert.strictEqual(s.ts.renders, 1);
});

test('401 gate_required: re-gate and retry once', async () => {
  const s = setup({ enabled: false }, { api: [{ status: 401, gate: true }, { status: 200 }] });
  const res = await s.api.fetch('/api/a');
  assert.strictEqual(res.status, 200);
  assert.strictEqual(s.n('/api/a'), 2);
  assert.strictEqual(s.n('/api/gate'), 2);
});

test('401 gate_required on the retry too: no loop', async () => {
  const s = setup({ enabled: false }, { api: [{ status: 401, gate: true }, { status: 401, gate: true }, { status: 401, gate: true }] });
  const res = await s.api.fetch('/api/a');
  assert.strictEqual(res.status, 401);
  assert.strictEqual(s.n('/api/a'), 2);
});

test('a plain 401 (no X-CS-Gate) is returned untouched', async () => {
  const s = setup({ enabled: false }, { api: [{ status: 401 }] });
  const res = await s.api.fetch('/api/a');
  assert.strictEqual(res.status, 401);
  assert.strictEqual(s.n('/api/a'), 1);
  assert.strictEqual(s.n('/api/gate'), 1);
});

test('expired pass: gate is re-checked', async () => {
  const s = setup({ enabled: true, siteKey: 'sk', passed: true, expiresAt: Math.floor(Date.now() / 1000) + 30 });
  // 30s left is inside the 60s margin: counts as expired, server says "passed" but about to lapse -> challenge
  const p = s.api.fetch('/api/a');
  await until(() => s.ts.renders === 1);
  s.ts.cb('t');
  await p;
  assert.strictEqual(s.n('/api/gate'), 1);
  assert.strictEqual(s.api.gateOpen(), true);
});

test('/api/gate network failure: requests still proceed, check not repeated', async () => {
  const s = setup(new Error('offline'));
  await s.api.fetch('/api/a'); await s.api.fetch('/api/b');
  assert.strictEqual(s.n('/api/a'), 1);
  assert.strictEqual(s.n('/api/b'), 1);
  assert.strictEqual(s.n('/api/gate'), 1);
});

test('/api/gate 404 (older server): requests proceed', async () => {
  const s = setup({ status: 404 });
  const res = await s.api.fetch('/api/a');
  assert.strictEqual(res.status, 200);
});

test('verify 403: error state, Try again resets the widget, new token succeeds', async () => {
  const s = setup(ENABLED, { verify: [{ status: 403 }] });
  const p = s.api.fetch('/api/a');
  await until(() => s.ts.renders === 1);
  s.ts.cb('bad');
  const overlay = () => findByClass(s.body, 'api-gate-overlay');
  await until(() => findByClass(s.body, 'api-gate-retry').hidden === false);
  assert(/Try again/.test(findByClass(s.body, 'api-gate-status').textContent));
  assert(overlay(), 'overlay stays up');
  findByClass(s.body, 'api-gate-retry').listeners.click();
  assert.strictEqual(s.ts.resets, 1);
  s.ts.cb('good');
  const res = await p;
  assert.strictEqual(res.status, 200);
  assert.strictEqual(s.n('/api/gate/verify'), 2);
  assert.strictEqual(overlay(), null);
});

test('crossOrigin with the gate enabled warns once and proceeds', async () => {
  const warns = [];
  const ctx = {
    location: { protocol: 'http:', host: 'analyzer.test', hash: '' },
    document: { createElement: el, body: el('body'), head: el('head') },
    console: { warn: m => warns.push(m) },
    fetch: (u) => Promise.resolve(/\/api\/gate$/.test(u)
      ? { ok: true, json: () => Promise.resolve({ enabled: true, siteKey: 'sk', passed: true, expiresAt: 0 }) }
      : { ok: true, status: 200, headers: { get: () => null } }),
  };
  ctx.window = ctx;
  const api = loadApiBase(ctx, { apiBase: 'https://api.test', auth: false }, { gate: true });
  await api.fetch('/api/a');
  api.fetch('/api/b');
  await tick();
  assert.strictEqual(warns.filter(w => /gate/.test(w)).length, 1);
});

test('gate open: fetch is called synchronously, as before the gate existed', async () => {
  const s = setup({ enabled: false, siteKey: '', passed: false, expiresAt: 0 });
  await s.api.fetch('/api/warm');
  const before = s.n('/api/now');
  const p = s.api.fetch('/api/now');
  assert.strictEqual(s.n('/api/now'), before + 1, 'fetch must fire before the first await');
  assert.strictEqual(typeof p.then(() => {}).then, 'function', 'returns a real Promise');
  await p;
});

test('quiet first pass: overlay hidden until before-interactive', async () => {
  const s = setup(ENABLED);
  const p = s.api.fetch('/api/a');
  await until(() => s.ts.renders === 1);
  assert.strictEqual(s.ts.opts.appearance, 'interaction-only');
  const ov = findByClass(s.body, 'api-gate-overlay api-gate-quiet');
  assert(ov, 'starts quiet');
  s.ts.opts['before-interactive-callback']();
  assert(findByClass(s.body, 'api-gate-overlay'), 'revealed');
  assert.strictEqual(findByClass(s.body, 'api-gate-overlay api-gate-quiet'), null);
  s.ts.cb('t');
  await p;
});

test('failure reveals a quiet overlay', async () => {
  const s = setup(ENABLED, { verify: [{ status: 403 }] });
  const p = s.api.fetch('/api/a');
  await until(() => s.ts.renders === 1);
  s.ts.cb('bad');
  await until(() => findByClass(s.body, 'api-gate-retry').hidden === false);
  assert.strictEqual(findByClass(s.body, 'api-gate-overlay api-gate-quiet'), null);
  findByClass(s.body, 'api-gate-retry').listeners.click();
  s.ts.cb('ok');
  await p;
});

test('cookie that does not stick: one challenge, then Reload overlay, no loop', async () => {
  const always401 = Array.from({ length: 20 }, () => ({ status: 401, gate: true }));
  const s = setup(ENABLED, { api: always401 });
  const p = s.api.fetch('/api/a');
  await until(() => s.ts.renders === 1);
  s.ts.cb('t');
  const res = await p;
  assert.strictEqual(res.status, 401);
  assert.strictEqual(s.ts.renders, 1, 'at most one challenge');
  assert.strictEqual(s.n('/api/gate/verify'), 1);
  assert.strictEqual(s.n('/api/a'), 1, 'no retry after a fresh verify');
  const btn = findByClass(s.body, 'api-gate-retry');
  assert(btn && btn.textContent === 'Reload' && btn.hidden === false);
  assert(/cookie/.test(findByClass(s.body, 'api-gate-status').textContent));
  await s.api.fetch('/api/b');
  assert.strictEqual(s.ts.renders, 1);
});

test('gateSuspect makes the next gateReady re-check /api/gate', async () => {
  const s = setup({ enabled: false });
  await s.api.fetch('/api/a');
  assert.strictEqual(s.api.gateOpen(), true);
  s.api.gateSuspect();
  assert.strictEqual(s.api.gateOpen(), false);
  await s.api.gateReady();
  assert.strictEqual(s.n('/api/gate'), 2);
});

test('closing the overlay returns focus to the prior element', async () => {
  const prev = el('button');
  const s = setup(ENABLED, { active: prev });
  const p = s.api.fetch('/api/a');
  await until(() => s.ts.renders === 1);
  prev.focused = false;
  s.ts.cb('t');
  await p;
  assert.strictEqual(prev.focused, true);
});

chain.then(() => {
  console.log(`\n${passed} passed, ${failed} failed`);
  process.exit(failed ? 1 : 0);
});
