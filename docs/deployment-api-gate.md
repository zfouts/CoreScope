# API gate (Cloudflare Turnstile)

An opt-in gate in front of `/api/*` and the `/ws` WebSocket. A visitor's
browser passes a [Cloudflare Turnstile](https://developers.cloudflare.com/turnstile/)
check once and receives a signed session cookie (`cs_gate`); requests without
a valid pass get `401`. It is **off by default**: with `apiGate` absent or
`enabled: false` nothing changes.

## What it does, and what it does not

It raises the cost of scraping the API with a plain script (`curl`, `requests`).
It does **not** make public data private: the dashboard is still public, and a
headless browser or a CAPTCHA-solving service can still pass the check. Treat it
as a speed bump, not access control.

Third-party note: when the gate is on, visitors' browsers load a script from
`challenges.cloudflare.com`. Mention that in your privacy notice if you have one.

## How it works

When the gate is on, every `/api/*` request and the `/ws` upgrade needs one of:

- a valid `cs_gate` cookie (HttpOnly, SameSite=Lax, Secure unless
  `insecureCookie` is set; lifetime `sessionTTLMinutes`, default 720 = 12 h),
- a logged-in web session (when `userManagement` is enabled), or
- only on the CoreDrive device routes: a device token.

Anything else gets `401 {"error":"gate_required"}` with the header
`X-CS-Gate: required`.

The browser frontend handles this on its own: it calls `GET /api/gate`, runs
Turnstile (usually invisible, sometimes a checkbox in an overlay), POSTs the
token to `POST /api/gate/verify`, receives the cookie, and re-checks before it
expires. Most visitors see nothing: the check renders only when Cloudflare needs an
interaction. Nothing for visitors to configure.

The server verifies each token with Cloudflare's `siteverify`: it must report
success, action `api_session`, a hostname listed in `turnstile.hostnames`, and a
challenge age of at most 5 minutes. Any failure to verify fails closed.

### Always open (no pass needed)

| Path | Why |
|------|-----|
| `GET /api/gate`, `POST /api/gate/verify` | The gate itself |
| `/api/healthz` | Health checks (point your monitor here) |
| `/api/auth/device-token` | CoreDrive device login |
| `/api/mail/brevo/webhook`, `/api/mail/postal/webhook` | Mail provider callbacks |
| `/api/mqtt-hook/emqx/authn`, `/api/mqtt-hook/emqx/authz` | Broker callbacks |

`/api/health` **is** gated (it reveals internals); use `/api/healthz` for
probes. Web login and registration are gated too, so creating an account
requires passing Turnstile.

### Limits on the verify endpoint

10 requests per minute per client, 300 per minute globally, 16 in flight at
once. The `Origin` header's host must be in `turnstile.hostnames`. That check
only stops other websites from triggering verification in a visitor's browser;
a script can send any `Origin`. The real protection is Turnstile's own hostname
and action checks.

## Before you enable it

With the gate on, these stop working unless they pass the gate:

- third-party sites or embeds that read the API cross-origin,
- scripts and integrations that call the API without a login,
- any app calling data routes without a device token (CoreDrive device routes
  keep working).

Check for such users first.

## Setup

1. **Create a widget.** Cloudflare dashboard, Turnstile, Add widget. Mode
   **Managed**. Add the hostname(s) visitors use (for example
   `corescope.example.org`). Note the site key and secret key.
2. **Generate a signing key** (at least 32 bytes):
   ```sh
   openssl rand -base64 48
   ```
3. **Configure.** Add an `apiGate` block to `config.json` (see below) and prefer
   env vars for the two secrets:
   ```sh
   CORESCOPE_API_GATE_KEY='<output of openssl rand>'
   CORESCOPE_TURNSTILE_SECRET='<widget secret key>'
   ```
   The env vars override `apiGate.signingKey` and `apiGate.turnstile.secretKey`.
4. **Set `webSocket.trustedProxies`** to your reverse proxy / CDN ranges (see
   [deployment-behind-cdn.md](./deployment-behind-cdn.md)). Strongly
   recommended, not optional: the verify limits are per client, which needs the
   real client IP. Without it only the global limits apply (the server logs a
   warning), and one client flooding `/api/gate/verify` can exhaust the global
   300/min budget and lock out NEW visitors. Visitors who already passed are
   unaffected.
5. **Check who loses access** (see [Before you enable it](#before-you-enable-it)).
6. **Restart** and check it ([Verify](#verify-it-works)).

If you run several replicas, they must all share the same signing key.
Rotating the key signs everyone out of the gate; browsers re-pass Turnstile,
usually invisibly.

## Configuration

```json
"apiGate": {
  "enabled": true,
  "sessionTTLMinutes": 720,
  "signingKey": "",
  "insecureCookie": false,
  "turnstile": {
    "siteKey": "0x4AAAAAAAexample",
    "secretKey": "",
    "hostnames": ["corescope.example.org"]
  }
}
```

| Field | Default | Description |
|-------|---------|-------------|
| `apiGate.enabled` | `false` | Turn the gate on |
| `apiGate.sessionTTLMinutes` | `720` | Lifetime of the `cs_gate` cookie, minutes. Minimum 5 |
| `apiGate.signingKey` | — | Signs the cookie; at least 32 bytes. Env `CORESCOPE_API_GATE_KEY` wins |
| `apiGate.insecureCookie` | `false` | Drop the `Secure` flag. Plain-HTTP local testing only |
| `apiGate.turnstile.siteKey` | — | Widget site key (public) |
| `apiGate.turnstile.secretKey` | — | Widget secret. Env `CORESCOPE_TURNSTILE_SECRET` wins |
| `apiGate.turnstile.hostnames` | — | Frontend hostnames Cloudflare must report; also the only `Origin` hosts the verify endpoint accepts. Never list `localhost` in production |

Startup **refuses to run** when the gate is enabled and the signing key is
shorter than 32 bytes, the secret is empty, the site key is empty,
`hostnames` is empty, or `sessionTTLMinutes` is set below 5.

## Verify it works

```sh
# No pass: 401 with the gate_required error and X-CS-Gate: required
curl -si https://corescope.example.org/api/packets | head -n 12

# The gate status endpoint is always open
curl -s https://corescope.example.org/api/gate
# {"enabled":true,"siteKey":"...","action":"api_session","passed":false,"expiresAt":0}

# Health checks keep working
curl -si https://corescope.example.org/api/healthz | head -n 1
```

Then open the site in a browser: it should load normally, and the browser
should hold a `cs_gate` cookie.

### Testing keys

For a staging or local trial, Cloudflare publishes
[dummy keys](https://developers.cloudflare.com/turnstile/troubleshooting/testing/)
that always pass: site key `1x00000000000000000000AA`, secret
`1x0000000000000000000000000000000AA`. On plain `http://localhost` also set
`insecureCookie: true`. Never ship test keys or `insecureCookie` to production.

## Troubleshooting

| Symptom | Cause and fix |
|---------|---------------|
| Server exits at startup naming `apiGate` | One of the startup checks above failed: key under 32 bytes, empty secret, empty site key, or empty `hostnames` |
| `403 origin_not_allowed` on `/api/gate/verify` | The page's `Origin` host is not in `turnstile.hostnames`. Add the exact hostname visitors use |
| `403 verification_failed` | Cloudflare rejected the token, or its action, hostname or age was wrong. Check the widget's hostnames and that site key and secret belong to the same widget |
| `503 verify_unavailable` | The server cannot reach `challenges.cloudflare.com` over outbound HTTPS (firewall, egress proxy, DNS), or the concurrency cap is full. Fails closed by design |
| `429 rate_limited` | Verify budget spent; wait for `Retry-After`. If every visitor trips it, `webSocket.trustedProxies` is missing and all clients look like one |
| Everyone is gated again after a restart | The signing key changed (or differs between replicas). Pin `CORESCOPE_API_GATE_KEY` |
| Pass seems lost or stale | A CDN is caching `/api/*`. Bypassing the cache for `/api/*` is a requirement with the gate on: the server sends private caching on gated responses and `no-store` on 401s, but a CDN that ignores origin headers must still be configured ([deployment-behind-cdn.md](./deployment-behind-cdn.md)) |
| Visitors see a message asking them to allow cookies or use HTTPS | Their browser blocks cookies, or the site is served over plain HTTP without `insecureCookie` |
| Cookie never sticks on `http://` | Cookie is `Secure` by default; use HTTPS, or `insecureCookie: true` for local testing only |

## Limitations

- Not supported: a static UI served from a different origin than the API.
  Cookies are not sent cross-origin. The classic server-served UI and the web
  container (same origin through Caddy) both work.
- The `cs_gate` cookie is a bearer pass: anyone holding it (copied, or shared
  across machines) can use it until it expires. Nothing binds it to an IP.
  A shorter `sessionTTLMinutes` shortens the reuse window. Per-session request
  budgets are a possible follow-up.
- Does not stop headless browsers or CAPTCHA-solving services.
- Needs outbound HTTPS from the server to Cloudflare, and visitors' browsers
  to `challenges.cloudflare.com`.
