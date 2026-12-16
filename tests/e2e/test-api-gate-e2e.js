/**
 * E2E: the opt-in API gate (docs/deployment-api-gate.md) in a real browser.
 *
 * The browser runs Cloudflare's REAL Turnstile test widget (sitekey
 * 1x00000000000000000000AA, script from challenges.cloudflare.com), so this
 * needs outbound network. Cloudflare's test secret answers siteverify without
 * an action and so can never pass the gate's action check; the SERVER's
 * siteverify call is therefore pointed at a fake started by this file, through
 * CORESCOPE_E2E_TURNSTILE_VERIFY_URL (honoured only by the -tags e2etest build).
 *
 * This file spawns the fake siteverify AND the gate-enabled server itself, so
 * the env var is guaranteed to be set. Environment:
 *   BASE_URL    where the server listens (default http://localhost:13583)
 *   SERVER_BIN  the e2etest server binary (default ./corescope-server-e2e)
 *   PUBLIC_DIR  static dir (default public)
 *   FIXTURE_DB  seed DB, copied to a temp dir, never opened in place
 *               (default test-fixtures/e2e-fixture.db)
 *   CHROMIUM_PATH  Chrome/Chromium binary if Playwright's own is missing
 *
 * Local run:
 *   (cd cmd/server && go build -tags e2etest -o ../../corescope-server-e2e .)
 *   node tests/e2e/test-api-gate-e2e.js
 */
'use strict';
const fs = require('fs');
const os = require('os');
const path = require('path');
const http = require('http');
const { spawn } = require('child_process');
const { chromium } = require('playwright');

const BASE = (process.env.BASE_URL || 'http://localhost:13583').replace(/\/$/, '');
const PORT = new URL(BASE).port || '80';
const ROOT = path.resolve(__dirname, '..', '..');
const SERVER_BIN = path.resolve(ROOT, process.env.SERVER_BIN || 'corescope-server-e2e');
const PUBLIC_DIR = path.resolve(ROOT, process.env.PUBLIC_DIR || 'public');
const FIXTURE_DB = path.resolve(ROOT, process.env.FIXTURE_DB || 'test-fixtures/e2e-fixture.db');
const SITE_KEY = '1x00000000000000000000AA';

let passed = 0, failed = 0;
async function step(name, fn) {
  try { await fn(); passed++; console.log('  ✓ ' + name); }
  catch (e) { failed++; console.error('  ✗ ' + name + ': ' + e.message); }
}
function assert(c, m) { if (!c) throw new Error(m || 'assertion failed'); }

// A token siteverify refuses. At least 16 characters: shorter tokens never
// reach siteverify (the server's free pre-filter answers 400 bad_request).
const FAIL_TOKEN = 'fail-me-0123456789';

// Fake Cloudflare siteverify: success for any token except FAIL_TOKEN.
const verifyCalls = [];
function startFakeSiteverify() {
  return new Promise((resolve) => {
    const srv = http.createServer((req, res) => {
      let body = '';
      req.on('data', (c) => { body += c; });
      req.on('end', () => {
        const form = new URLSearchParams(body);
        verifyCalls.push({ method: req.method, secret: form.get('secret'), response: form.get('response') });
        res.setHeader('Content-Type', 'application/json');
        if (form.get('response') === FAIL_TOKEN) {
          res.end(JSON.stringify({ success: false, 'error-codes': ['invalid-input-response'] }));
        } else {
          res.end(JSON.stringify({
            success: true, action: 'api_session', hostname: 'localhost',
            challenge_ts: new Date().toISOString(), 'error-codes': [],
          }));
        }
      });
    });
    srv.listen(0, '127.0.0.1', () => resolve(srv));
  });
}

async function waitHealthy(proc) {
  for (let i = 0; i < 60; i++) {
    if (proc.exitCode !== null) throw new Error('server exited early with ' + proc.exitCode);
    try { const r = await fetch(BASE + '/api/healthz'); if (r.ok) return; } catch (_) { /* not up yet */ }
    await new Promise((r) => setTimeout(r, 500));
  }
  throw new Error('server did not become healthy');
}

async function main() {
  assert(fs.existsSync(SERVER_BIN), 'server binary missing: ' + SERVER_BIN + ' (build with -tags e2etest)');
  const tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'cs-gate-'));
  const fake = await startFakeSiteverify();
  let server = null, browser = null;
  const cleanup = () => {
    if (server && server.exitCode === null) server.kill('SIGTERM');
    fake.close();
    fs.rmSync(tmp, { recursive: true, force: true });
  };
  try {
    fs.copyFileSync(FIXTURE_DB, path.join(tmp, 'gate.db'));
    fs.writeFileSync(path.join(tmp, 'config.json'), JSON.stringify({
      port: Number(PORT),
      apiGate: {
        enabled: true,
        signingKey: 'e2e-gate-signing-key-0123456789abcdef-xyz',
        insecureCookie: true,
        turnstile: {
          siteKey: SITE_KEY,
          secretKey: '1x0000000000000000000000000000000AA',
          hostnames: ['localhost'],
        },
      },
    }));
    server = spawn(SERVER_BIN, ['-config-dir', tmp, '-port', PORT, '-db', path.join(tmp, 'gate.db'), '-public', PUBLIC_DIR], {
      env: Object.assign({}, process.env, {
        CORESCOPE_E2E_TURNSTILE_VERIFY_URL: 'http://127.0.0.1:' + fake.address().port + '/siteverify',
      }),
      stdio: ['ignore', 'inherit', 'inherit'],
    });
    await waitHealthy(server);

    console.log('\nRunning API gate E2E against ' + BASE + '\n');

    await step('(a) ungated requests get 401 gate_required; healthz and /api/gate stay open', async () => {
      const r = await fetch(BASE + '/api/packets?limit=1');
      assert(r.status === 401, 'packets status ' + r.status);
      assert(r.headers.get('x-cs-gate') === 'required', 'X-CS-Gate: ' + r.headers.get('x-cs-gate'));
      assert((await r.json()).error === 'gate_required', 'error body');
      assert((await fetch(BASE + '/api/healthz')).status === 200, 'healthz not 200');
      const g = await (await fetch(BASE + '/api/gate')).json();
      assert(g.enabled === true && g.passed === false, 'gate status ' + JSON.stringify(g));
    });

    await step('(e) verify rejects a failed token (403 verification_failed) and a foreign Origin (403 origin_not_allowed)', async () => {
      const post = (origin, token) => fetch(BASE + '/api/gate/verify', {
        method: 'POST', headers: { 'Content-Type': 'application/json', Origin: origin },
        body: JSON.stringify({ token }),
      });
      // fetch() forbids setting Origin in browsers, but Node's undici allows it.
      let r = await post('http://localhost:' + PORT, FAIL_TOKEN);
      assert(r.status === 403, 'fail-me status ' + r.status);
      assert((await r.json()).error === 'verification_failed', 'fail-me error');
      assert(!(r.headers.get('set-cookie') || '').includes('cs_gate'), 'cookie set on failure');
      r = await post('http://evil.example', 'any-token-0123456789');
      assert(r.status === 403, 'evil origin status ' + r.status);
      assert((await r.json()).error === 'origin_not_allowed', 'evil origin error');
    });

    browser = await chromium.launch({
      headless: true,
      executablePath: process.env.CHROMIUM_PATH || undefined,
      args: ['--no-sandbox', '--disable-gpu', '--disable-dev-shm-usage'],
    });
    const context = await browser.newContext();
    const page = await context.newPage();
    page.setDefaultTimeout(20000);

    await step('(b) browser passes the Turnstile widget; data renders, cs_gate is HttpOnly, overlay gone', async () => {
      const before = verifyCalls.length;
      await page.goto(BASE + '/#/nodes', { waitUntil: 'domcontentloaded' });
      await page.waitForSelector('.api-gate-overlay', { state: 'detached', timeout: 30000 });
      await page.waitForSelector('#nodesBody tr[data-key]', { timeout: 20000 });
      const cookie = (await context.cookies(BASE)).find((c) => c.name === 'cs_gate');
      assert(cookie, 'no cs_gate cookie');
      assert(cookie.httpOnly === true, 'cs_gate not HttpOnly');
      const calls = verifyCalls.slice(before);
      assert(calls.length >= 1, 'fake siteverify never called');
      assert(calls.every((c) => c.method === 'POST' && c.secret === '1x0000000000000000000000000000000AA' && c.response),
        'siteverify call missing secret/response: ' + JSON.stringify(calls));
    });

    await step('(c) with the cookie, API requests succeed', async () => {
      const r = await page.request.get(BASE + '/api/packets?limit=1');
      assert(r.status() === 200, 'status ' + r.status());
      const g = await (await page.request.get(BASE + '/api/gate')).json();
      assert(g.passed === true, 'gate status ' + JSON.stringify(g));
    });

    await step('(d) a tampered cs_gate cookie still hits the gate', async () => {
      const ctx2 = await browser.newContext();
      try {
        await ctx2.addCookies([{ name: 'cs_gate', value: 'tampered.value', url: BASE }]);
        const r = await ctx2.request.get(BASE + '/api/packets?limit=1');
        assert(r.status() === 401, 'status ' + r.status());
        assert(r.headers()['x-cs-gate'] === 'required', 'X-CS-Gate header');
      } finally { await ctx2.close(); }
    });
  } finally {
    if (browser) await browser.close();
    cleanup();
  }
  console.log('\n' + passed + ' passed, ' + failed + ' failed');
  process.exit(failed ? 1 : 0);
}

main().catch((e) => { console.error(e); process.exit(1); });
