/* The one place that knows where the API lives. Every /api request and the
 * WebSocket go through window.CSApi, so the same files work embedded in the
 * Go server (apiBase '') and from a static host that calls the API on another
 * origin (apiBase 'https://api.example'). Reads window.CS_DEPLOYMENT, set by
 * deployment.js, which must load first. .eslintrc.json keeps raw '/api'
 * fetches out of every other file. */
(function () {
  'use strict';
  var dep = window.CS_DEPLOYMENT || {};
  var base = String(dep.apiBase || '').replace(/\/+$/, '');
  var auth = dep.auth !== false;
  var classicBase = String(dep.classicUrl || '').replace(/\/+$/, '');

  // Logins on another origin send the session cookie, which no server accepts
  // across origins yet, so CORS blocks every request. build.sh refuses the
  // pair; a hand-edited deployment.js gets told why instead.
  if (base && auth && window.console) {
    window.console.warn('CoreScope: deployment.js pairs an apiBase on another origin with auth: true. ' +
      'The server does not accept the session cookie across origins, so every API request will be blocked. ' +
      'Set auth: false, or serve this UI from the API origin.');
  }

  // url('/api/nodes?limit=50') is the full URL of an API path.
  function url(path) {
    if (typeof path !== 'string' || path.charAt(0) !== '/') throw new Error('api path must start with /: ' + path);
    return base + path;
  }

  // wsUrl('/ws') is the WebSocket URL on the API host.
  function wsUrl(path) {
    if (base) return base.replace(/^http/, 'ws') + path;
    return (location.protocol === 'https:' ? 'wss:' : 'ws:') + '//' + location.host + path;
  }

  // credentials picks what a request may carry. Same origin keeps the
  // browser default. Cross-origin with logins sends the session cookie, which
  // no server accepts yet: build.sh refuses that combination. Cross-origin
  // without logins sends nothing: the server's embed CORS tier never allows
  // credentials, so an 'include' request would be blocked.
  function credentials() {
    if (!base) return 'same-origin';
    return auth ? 'include' : 'omit';
  }

  // --- API gate (opt-in, server side) -------------------------------------
  // When the server has apiGate on, every /api request and /ws needs a cs_gate
  // cookie, minted by POST /api/gate/verify after a Cloudflare Turnstile check.
  // gateReady() resolves when requests may proceed; CSApi.fetch waits on it,
  // so callers never know the gate exists. Gate off: one GET /api/gate.
  var GATE_MARGIN_MS = 60 * 1000;      // re-check this long before the pass expires
  var GATE_OPEN_MS = 5 * 60 * 1000;    // how long a failed /api/gate check is not repeated
  var TURNSTILE_SRC = 'https://challenges.cloudflare.com/turnstile/v0/api.js?render=explicit';
  var gate = { passed: false, expiresAt: 0, openUntil: 0, lastVerifyAt: 0 };
  var VERIFY_STICK_MS = 10 * 1000;     // a 401 sooner than this after a verify means the cookie was dropped
  var gateInflight = null;
  var gateWarned = false;

  function isGatePath(path) { return /^\/api\/gate(?:[\/?]|$)/.test(path); }

  function gateOpen() {
    var now = Date.now();
    if (now < gate.openUntil) return true;
    return gate.passed && (gate.expiresAt === 0 || now < gate.expiresAt * 1000 - GATE_MARGIN_MS);
  }

  function rawFetch(path, opts) {
    var o = {};
    if (opts) for (var k in opts) if (Object.prototype.hasOwnProperty.call(opts, k)) o[k] = opts[k];
    if (!o.credentials) o.credentials = credentials();
    return fetch(url(path), o);
  }

  function loadTurnstile() {
    if (window.turnstile) return Promise.resolve(window.turnstile);
    return new Promise(function (resolve, reject) {
      var s = document.createElement('script');
      s.src = TURNSTILE_SRC;
      s.async = true;
      s.onload = function () { window.turnstile ? resolve(window.turnstile) : reject(new Error('turnstile missing')); };
      s.onerror = function () { if (s.parentNode) s.parentNode.removeChild(s); reject(new Error('turnstile blocked')); };
      document.head.appendChild(s);
    });
  }

  function verifyMessage(status) {
    if (status === 429) return 'Too many attempts. Wait a moment, then try again.';
    if (status === 503) return 'Verification is temporarily unavailable. Try again in a moment.';
    if (status === 403) return 'We could not verify this browser. Try again.';
    return 'Verification failed. Try again.';
  }

  // buildOverlay makes the card and returns its parts. `quiet` keeps it
  // off-screen (still rendered, so Turnstile can run) until reveal().
  function buildOverlay(quiet, titleText, blurbText) {
    var el = document.createElement('div');
    el.className = 'api-gate-overlay' + (quiet ? ' api-gate-quiet' : '');
    var card = document.createElement('div');
    card.className = 'api-gate-card';
    card.setAttribute('role', 'dialog');
    card.setAttribute('aria-modal', 'true');
    card.setAttribute('aria-labelledby', 'apiGateTitle');
    var title = document.createElement('h2');
    title.id = 'apiGateTitle';
    title.textContent = titleText;
    var blurb = document.createElement('p');
    blurb.className = 'api-gate-blurb';
    blurb.textContent = blurbText;
    var widget = document.createElement('div');
    widget.className = 'api-gate-widget';
    var status = document.createElement('p');
    status.className = 'api-gate-status';
    status.setAttribute('role', 'status');
    status.setAttribute('aria-live', 'polite');
    var button = document.createElement('button');
    button.type = 'button';
    button.className = 'api-gate-retry';
    button.hidden = true;
    card.appendChild(title); card.appendChild(blurb); card.appendChild(widget);
    card.appendChild(status); card.appendChild(button);
    el.appendChild(card);
    var prev = document.activeElement;
    if (quiet) el.setAttribute('aria-hidden', 'true');
    document.body.appendChild(el);
    return {
      el: el, widget: widget, status: status, button: button,
      reveal: function () {
        el.className = 'api-gate-overlay';
        if (el.removeAttribute) el.removeAttribute('aria-hidden');
      },
      close: function () {
        if (el.parentNode) el.parentNode.removeChild(el);
        // Hand focus back to whatever had it before the overlay opened.
        if (prev && prev.isConnected !== false && typeof prev.focus === 'function') prev.focus();
      }
    };
  }

  // The server answered 401 gate_required right after a successful verify:
  // the browser is not keeping the cs_gate cookie, and re-verifying would
  // loop. Say so once, and offer a reload instead of another challenge.
  var cookieOverlay = null;
  function showCookieBlocked() {
    if (cookieOverlay) return;
    var o = buildOverlay(false, 'Verification did not stick', 'CoreScope could not keep your browser check.');
    cookieOverlay = o;
    o.status.textContent = "Your browser didn't keep the verification cookie. Allow cookies for this site (and use HTTPS), then reload.";
    o.button.textContent = 'Reload';
    o.button.hidden = false;
    o.button.addEventListener('click', function () { location.reload(); });
    if (o.button.focus) o.button.focus();
  }

  // challenge runs Turnstile until the server accepts a token. It starts
  // hidden (interaction-only appearance) and reveals itself only when the
  // visitor must act or something failed. It only resolves; failures stay on
  // screen with a "Try again" button.
  function challenge(siteKey) {
    return new Promise(function (resolve) {
      var o = buildOverlay(true, 'Checking your browser', 'CoreScope verifies visitors before loading data.');
      var status = o.status, retry = o.button;
      retry.textContent = 'Try again';
      var ts = null, widgetId = null, busy = false;
      function fail(msg) {
        busy = false;
        o.reveal();
        status.textContent = msg;
        retry.hidden = false;
        if (retry.focus) retry.focus();
      }
      function done(expiresAt) {
        gate.passed = true;
        gate.expiresAt = Number(expiresAt) || 0;
        gate.openUntil = 0;
        gate.lastVerifyAt = Date.now();
        if (ts && widgetId != null) { try { ts.remove(widgetId); } catch (e) { /* already gone */ } }
        o.close();
        resolve();
      }
      function onToken(token) {
        if (busy) return;
        busy = true;
        status.textContent = 'Verifying…';
        postJSON('/api/gate/verify', { token: token }).then(function (res) {
          if (!res.ok) { fail(verifyMessage(res.status)); return; }
          return res.json().then(function (j) { done(j && j.expiresAt); }, function () { done(0); });
        }, function () { fail('Could not reach the server. Check your connection and try again.'); });
      }
      function render() {
        loadTurnstile().then(function (t) {
          ts = t;
          widgetId = t.render(o.widget, {
            sitekey: siteKey,
            action: 'api_session',
            appearance: 'interaction-only',
            callback: onToken,
            'before-interactive-callback': function () { o.reveal(); },
            'error-callback': function () { fail('The browser check failed to run. Try again.'); },
            'expired-callback': function () { fail('The check expired. Try again.'); }
          });
        }, function () { fail('Could not load the browser check. Disable blockers for this site, then try again.'); });
      }
      retry.addEventListener('click', function () {
        retry.hidden = true;
        status.textContent = '';
        busy = false;
        if (ts && widgetId != null) { try { ts.reset(widgetId); } catch (e) { render(); } } else render();
      });
      render();
    });
  }

  function runGate() {
    return rawFetch('/api/gate').then(function (res) {
      if (!res.ok) throw new Error('gate status ' + res.status);
      return res.json();
    }).then(function (info) {
      var now = Date.now();
      if (!info || !info.enabled) { gate.passed = true; gate.expiresAt = 0; return; }
      if (base && !gateWarned) {
        gateWarned = true;
        if (window.console) window.console.warn('CoreScope: the API gate is on, but its cs_gate cookie is not sent cross-origin. This version does not support a gate with apiBase on another origin.');
      }
      var exp = Number(info.expiresAt) || 0;
      if (info.passed && (exp === 0 || now < exp * 1000 - GATE_MARGIN_MS)) {
        gate.passed = true; gate.expiresAt = exp; gate.openUntil = 0;
        return;
      }
      return challenge(info.siteKey);
    }).catch(function () {
      // Older server, or the check could not run: let requests through and
      // let the server decide (a 401 gate_required re-enters the gate).
      gate.openUntil = Date.now() + GATE_OPEN_MS;
    });
  }

  // gateReady() resolves when API requests may proceed. Concurrent callers
  // share one check.
  function gateReady() {
    if (gateOpen()) return Promise.resolve();
    if (!gateInflight) {
      gateInflight = runGate().then(function () { gateInflight = null; }, function () { gateInflight = null; });
    }
    return gateInflight;
  }

  function gateRequired(res) {
    return res && res.status === 401 && res.headers && typeof res.headers.get === 'function' &&
      res.headers.get('X-CS-Gate') === 'required';
  }

  function apiFetch(path, opts) {
    if (isGatePath(path)) return rawFetch(path, opts);
    // Gate already open (or off): fetch synchronously, exactly as before the
    // gate existed; only a pending check makes the request wait.
    var sent = gateOpen() ? Promise.resolve(rawFetch(path, opts)) : gateReady().then(function () { return rawFetch(path, opts); });
    return sent.then(function (res) {
      if (!gateRequired(res)) return res;
      if (Date.now() - gate.lastVerifyAt < VERIFY_STICK_MS) { showCookieBlocked(); return res; }
      // The pass expired or was never accepted: re-gate, retry once.
      gate.passed = false; gate.expiresAt = 0; gate.openUntil = 0;
      return gateReady().then(function () { return rawFetch(path, opts); });
    });
  }

  // postJSON sends a JSON body as text/plain, so a cross-origin POST stays a
  // CORS simple request with no preflight. The server decodes the body as JSON
  // whatever its Content-Type; cmd/server/simple_post_test.go pins that.
  function postJSON(path, body) {
    return apiFetch(path, { method: 'POST', body: JSON.stringify(body), headers: { 'Content-Type': 'text/plain;charset=UTF-8' } });
  }

  // classicHref('#/account') opens the same route on the embedded UI, or
  // returns null when this build has no classic UI to send people to.
  function classicHref(hash) {
    if (!classicBase) return null;
    var h = typeof hash === 'string' ? hash : (location.hash || '');
    return classicBase + '/' + (h && h.charAt(0) !== '#' ? '#' + h : h);
  }

  window.CSApi = {
    base: base,
    auth: auth,
    crossOrigin: !!base,
    // anonymous: a static build that must not offer logins or admin actions.
    anonymous: !!base && !auth,
    // embedded: the server serves this UI (the classic descriptor on its own
    // origin). A packaged build in the web container is same-origin but not
    // embedded.
    embedded: !base && (dep.channel || 'classic') === 'classic',
    channel: dep.channel || 'classic',
    commit: dep.commit || null,
    url: url,
    wsUrl: wsUrl,
    fetch: apiFetch,
    postJSON: postJSON,
    gateReady: gateReady,
    gateOpen: gateOpen,
    // gateSuspect marks the cached pass stale (e.g. a WebSocket upgrade was
    // refused) so the next gateReady() re-checks GET /api/gate. It keeps the
    // recent-verify stamp, so a dropped cookie still cannot loop.
    gateSuspect: function () { gate.passed = false; gate.expiresAt = 0; gate.openUntil = 0; },
    // Test hook: mark the gate passed so a suite that stubs fetch sees no /api/gate.
    _gateAssumePassed: function () { gate.passed = true; gate.expiresAt = 0; },
    classicHref: classicHref
  };
})();
