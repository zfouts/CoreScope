package main

// Opt-in API gate (off by default). When enabled, /api/* and /ws answer only
// requests carrying a valid cs_gate cookie (minted by POST /api/gate/verify
// after a Cloudflare Turnstile check), a valid logged-in web session, or, on
// the device routes, a device token. See docs/deployment-api-gate.md.
//
// This file is the shared contract: the config shape, the resolved settings,
// and the HTTP contract constants. Behaviour lives in api_gate.go and
// api_gate_token.go.

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// APIGateConfig is the "apiGate" block of config.json.
type APIGateConfig struct {
	Enabled bool `json:"enabled"`
	// SessionTTLMinutes is how long a cs_gate cookie lasts. Default 720 (12h).
	SessionTTLMinutes int `json:"sessionTTLMinutes,omitempty"`
	// SigningKey signs cs_gate cookies; at least 32 bytes. The env var
	// CORESCOPE_API_GATE_KEY wins over this. Every replica must share it.
	SigningKey string `json:"signingKey,omitempty"`
	// InsecureCookie drops the Secure flag, for plain-HTTP local testing
	// only. The cookie is Secure by default because behind a TLS-terminating
	// proxy the server cannot see that the visitor used HTTPS.
	InsecureCookie bool                   `json:"insecureCookie,omitempty"`
	Turnstile      APIGateTurnstileConfig `json:"turnstile"`
}

// APIGateTurnstileConfig is the operator's Turnstile widget.
type APIGateTurnstileConfig struct {
	SiteKey string `json:"siteKey"`
	// SecretKey is the widget secret. The env var CORESCOPE_TURNSTILE_SECRET
	// wins over this.
	SecretKey string `json:"secretKey,omitempty"`
	// Hostnames are the frontend hostnames siteverify must report (and the
	// only Origin hosts POST /api/gate/verify accepts). Never include
	// localhost in a production config.
	Hostnames []string `json:"hostnames"`
}

// Env vars that override the secret fields.
const (
	apiGateKeyEnv       = "CORESCOPE_API_GATE_KEY"
	apiGateTurnstileEnv = "CORESCOPE_TURNSTILE_SECRET"
)

// HTTP contract (the frontend in public/api-base.js depends on these).
const (
	apiGateCookieName   = "cs_gate"
	apiGateAction       = "api_session" // Turnstile data-action / siteverify action
	apiGateDefaultTTL   = 720 * time.Minute
	apiGateMinKeyBytes  = 32
	apiGateMaxTokenLen  = 2048 // Turnstile response token
	apiGateMaxCookieLen = 512
	apiGateMaxBodyBytes = 4096
	// apiGateRequiredError is the "error" of the 401 every gated request gets
	// without a pass; the response also carries header X-CS-Gate: required.
	apiGateRequiredError = "gate_required"
)

// apiGateSettings is the resolved, validated gate (nil = gate off).
type apiGateSettings struct {
	ttl       time.Duration
	key       []byte
	secure    bool
	siteKey   string
	secret    string
	hostnames map[string]bool // lower-cased
}

// apiGateStatus is GET /api/gate (always ungated).
//   - Enabled false: the gate is off; Passed is true.
//   - Passed: this request already passes (valid cs_gate, or a logged-in
//     web session). ExpiresAt is the cs_gate expiry in Unix seconds, or 0
//     when the pass does not come from a cs_gate (logged in / gate off).
type apiGateStatus struct {
	Enabled   bool   `json:"enabled"`
	SiteKey   string `json:"siteKey"`
	Action    string `json:"action"`
	Passed    bool   `json:"passed"`
	ExpiresAt int64  `json:"expiresAt"`
}

// apiGateVerifyRequest is the POST /api/gate/verify body. Like every
// CSApi.postJSON body it may arrive as text/plain; decode it as JSON anyway.
type apiGateVerifyRequest struct {
	Token string `json:"token"`
}

// apiGateVerifyResponse is the 200 body of POST /api/gate/verify, sent with
// the Set-Cookie. Failures use writeError's {"error": "..."} shape:
//
//	400 bad_request          malformed body / token empty or too long
//	403 origin_not_allowed   Origin missing or its host not in hostnames
//	403 verification_failed  siteverify said no, or action/hostname/challenge_ts wrong
//	404                      the gate is off
//	429 rate_limited         per-client or global budget spent (Retry-After set)
//	503 verify_unavailable   siteverify unreachable / non-2xx / bad JSON, or
//	                         the concurrency cap is full (fail closed)
type apiGateVerifyResponse struct {
	ExpiresAt int64 `json:"expiresAt"`
}

// resolveAPIGate validates cfg into the settings the server runs with:
// (nil, nil) when the gate is absent or disabled. getenv supplies the
// secret overrides (os.Getenv in production). Errors name the field, never
// its value.
func resolveAPIGate(cfg *APIGateConfig, getenv func(string) string) (*apiGateSettings, error) {
	if cfg == nil || !cfg.Enabled {
		return nil, nil
	}
	key := envOrValue(getenv, apiGateKeyEnv, cfg.SigningKey)
	if len(key) < apiGateMinKeyBytes {
		return nil, fmt.Errorf("apiGate.signingKey (or %s) must be at least %d bytes", apiGateKeyEnv, apiGateMinKeyBytes)
	}
	secret := envOrValue(getenv, apiGateTurnstileEnv, cfg.Turnstile.SecretKey)
	if secret == "" {
		return nil, fmt.Errorf("apiGate.turnstile.secretKey (or %s) is required", apiGateTurnstileEnv)
	}
	siteKey := strings.TrimSpace(cfg.Turnstile.SiteKey)
	if siteKey == "" {
		return nil, errors.New("apiGate.turnstile.siteKey is required")
	}
	hosts := map[string]bool{}
	for _, h := range cfg.Turnstile.Hostnames {
		h = strings.ToLower(strings.TrimSpace(h))
		if h == "" {
			continue
		}
		// A scheme, path or port would never equal siteverify's hostname
		// nor an Origin's host, so the gate could never be passed.
		if strings.ContainsAny(h, "/:") {
			return nil, fmt.Errorf("apiGate.turnstile.hostnames entry %q must be a bare hostname (no scheme, port or path)", h)
		}
		hosts[h] = true
	}
	if len(hosts) == 0 {
		return nil, errors.New("apiGate.turnstile.hostnames must list at least one hostname")
	}
	ttl := time.Duration(cfg.SessionTTLMinutes) * time.Minute
	if cfg.SessionTTLMinutes <= 0 {
		ttl = apiGateDefaultTTL
	} else if cfg.SessionTTLMinutes < apiGateMinTTLMinutes {
		// The client renews 60 s before expiry; a tiny TTL would keep it
		// renewing forever and the gate could never be passed for long.
		return nil, fmt.Errorf("apiGate.sessionTTLMinutes must be at least %d (or 0 for the default)", apiGateMinTTLMinutes)
	}
	return &apiGateSettings{
		ttl:       ttl,
		key:       []byte(key),
		secure:    !cfg.InsecureCookie,
		siteKey:   siteKey,
		secret:    secret,
		hostnames: hosts,
	}, nil
}

// apiGateMinTTLMinutes is the shortest sessionTTLMinutes accepted.
const apiGateMinTTLMinutes = 5
