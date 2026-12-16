package main

// Opt-in API gate: the middleware that admits /api/* and /ws requests, and
// the two gate routes (GET /api/gate, POST /api/gate/verify). The contract
// is in api_gate_config.go, the cookie format in api_gate_token.go.
//
// A request passes with, checked in this order (cheapest first):
//  1. a valid cs_gate cookie (one HMAC, no DB);
//  2. a device token on a route device tokens may use (bearerScopesFor);
//  3. a logged-in web session (cs_session).
//
// With the gate off (s.apiGate nil) the middleware is a plain pass-through.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/gorilla/mux"
)

// turnstileVerifyURL is Cloudflare's siteverify endpoint; a var so tests can
// point it at an httptest server.
var turnstileVerifyURL = "https://challenges.cloudflare.com/turnstile/v0/siteverify"

const (
	apiGateVerifyPerClientPerMin = 10
	apiGateVerifyGlobalPerMin    = 300
	apiGateVerifyConcurrency     = 16
	apiGateVerifyTimeout         = 10 * time.Second
	// apiGateChallengeMaxAge bounds how far siteverify's challenge_ts may be
	// from now.
	apiGateChallengeMaxAge = 5 * time.Minute
	// apiGateSiteverifyMaxBody caps how much of a siteverify answer is read.
	apiGateSiteverifyMaxBody = 64 << 10
)

// apiGateExemptRoutes are the mux path templates the gate never blocks: the
// gate's own routes, the readiness probe, and the machine endpoints that
// authenticate by other means (device-token login, mail-provider webhooks,
// the EMQX hooks). Matched exactly. /api/health is NOT exempt (it carries
// stats); neither is any other /api/auth/* route.
var apiGateExemptRoutes = map[string]bool{
	"/api/gate":                 true,
	"/api/gate/verify":          true,
	"/api/healthz":              true,
	"/api/auth/device-token":    true,
	"/api/mail/brevo/webhook":   true,
	"/api/mail/postal/webhook":  true,
	"/api/mqtt-hook/emqx/authn": true,
	"/api/mqtt-hook/emqx/authz": true,
}

// apiGate is the running gate: its settings plus the verify route's limits.
type apiGate struct {
	set    *apiGateSettings
	perIP  clientLimiter
	global *rateLimiter
	slots  chan struct{} // siteverify concurrency cap
	client *http.Client
	now    func() time.Time
}

func newAPIGate(set *apiGateSettings, trustedProxies []string) *apiGate {
	return &apiGate{
		set: set,
		perIP: clientLimiter{
			ipr: &wsLimiter{state: map[string]*wsIPState{},
				trustedProxies: parseCIDRList(trustedProxies, "webSocket.trustedProxies")},
			rl:  newRateLimiter(apiGateVerifyPerClientPerMin, time.Minute),
			tag: "api-gate", what: "gate verify",
		},
		global: newRateLimiter(apiGateVerifyGlobalPerMin, time.Minute),
		slots:  make(chan struct{}, apiGateVerifyConcurrency),
		client: &http.Client{
			Timeout: apiGateVerifyTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		now: time.Now,
	}
}

// initAPIGate resolves cfg.APIGate and, when it is enabled, turns the gate
// on. Called once at startup, before RegisterRoutes.
func (s *Server) initAPIGate(getenv func(string) string) error {
	set, err := resolveAPIGate(s.cfg.APIGate, getenv)
	if err != nil || set == nil {
		return err
	}
	trusted := s.cfg.WSTrustedProxies()
	s.apiGate = newAPIGate(set, trusted)
	hosts := make([]string, 0, len(set.hostnames))
	for h := range set.hostnames {
		hosts = append(hosts, h)
	}
	sort.Strings(hosts)
	log.Printf("[api-gate] enabled (ttl %s, hostnames %s)", set.ttl, strings.Join(hosts, ", "))
	if len(trusted) == 0 {
		log.Printf("[api-gate] WARNING: webSocket.trustedProxies is empty: behind a reverse proxy every "+
			"visitor looks alike, so the per-client verify limit is off: one client flooding /api/gate/verify "+
			"can exhaust the global budget (%d/min) for every new visitor. Visitors who already passed are unaffected.",
			apiGateVerifyGlobalPerMin)
	}
	return nil
}

// cookieExp returns the expiry of r's cs_gate cookie when it is valid.
func (g *apiGate) cookieExp(r *http.Request) (time.Time, bool) {
	c, err := r.Cookie(apiGateCookieName)
	if err != nil {
		return time.Time{}, false
	}
	return verifyGateToken(g.set.key, c.Value, g.now(), g.set.ttl)
}

// webSessionOK reports whether r carries a logged-in web session.
func (s *Server) webSessionOK(w http.ResponseWriter, r *http.Request) bool {
	if s.auth == nil {
		return false
	}
	u, _ := s.auth.currentUser(w, r)
	return u != nil
}

// bearerOK reports whether r carries a device token valid on its route.
func (s *Server) bearerOK(r *http.Request) bool {
	if s.auth == nil {
		return false
	}
	tok, ok := bearerToken(r)
	if !ok || bearerScopesFor(r.Method, r.URL.Path) == nil {
		return false
	}
	_, _, code := s.auth.bearerUser(r, tok)
	return code == 0
}

// apiGateGated reports whether the gate applies to r: /api/*, /ws, and a
// WebSocket upgrade at any path (wsOrStatic upgrades wherever the static
// handler answers, so the path alone would let /ws be reached through "/").
func apiGateGated(r *http.Request) bool {
	return strings.HasPrefix(r.URL.Path, "/api/") || r.URL.Path == "/ws" ||
		strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
}

func apiGateExempt(r *http.Request) bool {
	route := mux.CurrentRoute(r)
	if route == nil {
		return false
	}
	tpl, err := route.GetPathTemplate()
	return err == nil && apiGateExemptRoutes[tpl]
}

// apiGateMiddleware refuses gated requests that do not pass (see the file
// comment) with 401 gate_required and X-CS-Gate: required.
func (s *Server) apiGateMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g := s.apiGate
		if g == nil || r.Method == http.MethodOptions || !apiGateGated(r) {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Add("Vary", "Cookie")
		if apiGateExempt(r) {
			next.ServeHTTP(privateCacheWriter(w, r), r)
			return
		}
		if _, ok := g.cookieExp(r); ok || s.bearerOK(r) || s.webSessionOK(w, r) {
			next.ServeHTTP(privateCacheWriter(w, r), r)
			return
		}
		w.Header().Set("X-CS-Gate", "required")
		w.Header().Set("Cache-Control", "no-store")
		writeError(w, http.StatusUnauthorized, apiGateRequiredError)
	})
}

// privateCacheWriter wraps w so that a response the gate let through never
// leaves with Cache-Control "public": a shared cache (CDN) would otherwise
// serve gated data to clients that never passed. WebSocket upgrades are not
// wrapped (the upgrader needs http.Hijacker).
func privateCacheWriter(w http.ResponseWriter, r *http.Request) http.ResponseWriter {
	if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		return w
	}
	cw := &gateCacheWriter{ResponseWriter: w}
	if f, ok := w.(http.Flusher); ok {
		return &gateCacheFlushWriter{gateCacheWriter: cw, f: f}
	}
	return cw
}

// gateCacheWriter rewrites Cache-Control public -> private once, just before
// the header goes out.
type gateCacheWriter struct {
	http.ResponseWriter
	sent bool
}

func (w *gateCacheWriter) fix() {
	if w.sent {
		return
	}
	w.sent = true
	h := w.ResponseWriter.Header()
	if vals := h.Values("Cache-Control"); len(vals) > 0 {
		h["Cache-Control"] = privatizeCacheControl(vals)
	}
}

func (w *gateCacheWriter) WriteHeader(code int) {
	w.fix()
	w.ResponseWriter.WriteHeader(code)
}

func (w *gateCacheWriter) Write(p []byte) (int, error) {
	w.fix()
	return w.ResponseWriter.Write(p)
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (w *gateCacheWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// gateCacheFlushWriter is gateCacheWriter for an underlying http.Flusher.
type gateCacheFlushWriter struct {
	*gateCacheWriter
	f http.Flusher
}

func (w *gateCacheFlushWriter) Flush() {
	w.fix()
	w.f.Flush()
}

// privatizeCacheControl replaces every "public" directive with "private",
// keeping the others (max-age etc.).
func privatizeCacheControl(vals []string) []string {
	out := make([]string, len(vals))
	for i, v := range vals {
		parts := strings.Split(v, ",")
		for j, p := range parts {
			if strings.EqualFold(strings.TrimSpace(p), "public") {
				parts[j] = strings.Replace(p, strings.TrimSpace(p), "private", 1)
			}
		}
		out[i] = strings.Join(parts, ",")
	}
	return out
}

// apiGateMinTokenLen is the shortest token worth a siteverify call.
const apiGateMinTokenLen = 16

// apiGateTokenPlausible is the free pre-filter before any budget is charged:
// length within [apiGateMinTokenLen, apiGateMaxTokenLen] and no whitespace
// or control characters.
func apiGateTokenPlausible(tok string) bool {
	if len(tok) < apiGateMinTokenLen || len(tok) > apiGateMaxTokenLen {
		return false
	}
	for _, c := range tok {
		if unicode.IsSpace(c) || unicode.IsControl(c) {
			return false
		}
	}
	return true
}

// handleAPIGateStatus is GET /api/gate (ungated, registered always).
func (s *Server) handleAPIGateStatus(w http.ResponseWriter, r *http.Request) {
	g := s.apiGate
	if g == nil {
		writeJSON(w, apiGateStatus{Passed: true})
		return
	}
	st := apiGateStatus{Enabled: true, SiteKey: g.set.siteKey, Action: apiGateAction}
	if exp, ok := g.cookieExp(r); ok {
		st.Passed, st.ExpiresAt = true, exp.Unix()
	} else {
		st.Passed = s.webSessionOK(w, r)
	}
	writeJSON(w, st)
}

// turnstileSiteverify is the part of Cloudflare's siteverify answer the
// gate checks.
type turnstileSiteverify struct {
	Success     bool   `json:"success"`
	Action      string `json:"action"`
	Hostname    string `json:"hostname"`
	ChallengeTS string `json:"challenge_ts"`
}

// originHostAllowed reports whether r's Origin header names one of the gate's
// hostnames (scheme and port ignored).
func (g *apiGate) originHostAllowed(r *http.Request) bool {
	o := r.Header.Get("Origin")
	if o == "" {
		return false
	}
	u, err := url.Parse(o)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return false
	}
	return g.set.hostnames[strings.ToLower(u.Hostname())]
}

// handleAPIGateVerify is POST /api/gate/verify: exchange a Turnstile token
// for a cs_gate cookie. 404 with the gate off.
func (s *Server) handleAPIGateVerify(w http.ResponseWriter, r *http.Request) {
	g := s.apiGate
	if g == nil {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, apiGateMaxBodyBytes)
	var req apiGateVerifyRequest
	// Decoded whatever the Content-Type: CSApi.postJSON sends text/plain.
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil ||
		!apiGateTokenPlausible(req.Token) {
		writeError(w, http.StatusBadRequest, "bad_request")
		return
	}
	if !g.originHostAllowed(r) {
		writeError(w, http.StatusForbidden, "origin_not_allowed")
		return
	}
	if ok, wait := g.perIP.take(r); !ok {
		writeGateRateLimited(w, wait)
		return
	}
	if ok, wait := g.global.take("global"); !ok {
		// The client did nothing wrong: give its token back.
		g.perIP.refundN(r, 1)
		writeGateRateLimited(w, wait)
		return
	}
	select {
	case g.slots <- struct{}{}:
		defer func() { <-g.slots }()
	default:
		log.Printf("[api-gate] verify refused: concurrency_full")
		writeError(w, http.StatusServiceUnavailable, "verify_unavailable")
		return
	}

	var remoteIP string
	if ip, distinct := g.perIP.ipr.clientIPRightmost(r); distinct && ip != nil {
		remoteIP = ip.String()
	}
	sv, err := g.siteverify(r.Context(), req.Token, remoteIP)
	if err != nil {
		log.Printf("[api-gate] verify unavailable: %v", err)
		writeError(w, http.StatusServiceUnavailable, "verify_unavailable")
		return
	}
	if reason := g.checkSiteverify(sv); reason != "" {
		log.Printf("[api-gate] verify failed: %s", reason)
		writeError(w, http.StatusForbidden, "verification_failed")
		return
	}

	value, exp, err := signGateToken(g.set.key, g.now(), g.set.ttl)
	if err != nil {
		log.Printf("[api-gate] verify failed: sign_error")
		writeError(w, http.StatusServiceUnavailable, "verify_unavailable")
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: apiGateCookieName, Value: value, Path: "/",
		Expires: exp, MaxAge: int(g.set.ttl.Seconds()),
		HttpOnly: true, Secure: g.set.secure, SameSite: http.SameSiteLaxMode,
	})
	writeJSON(w, apiGateVerifyResponse{ExpiresAt: exp.Unix()})
}

// checkSiteverify returns "" when sv is a pass for this gate, else a reason
// code for the log.
func (g *apiGate) checkSiteverify(sv *turnstileSiteverify) string {
	if !sv.Success {
		return "not_success"
	}
	if sv.Action != apiGateAction {
		return "action_mismatch"
	}
	if !g.set.hostnames[strings.ToLower(sv.Hostname)] {
		return "hostname_mismatch"
	}
	ts, err := time.Parse(time.RFC3339Nano, sv.ChallengeTS)
	if err != nil {
		return "challenge_ts_invalid"
	}
	if d := g.now().Sub(ts); d > apiGateChallengeMaxAge || d < -apiGateChallengeMaxAge {
		return "challenge_ts_stale"
	}
	return ""
}

// siteverify asks Cloudflare about token. Errors carry a reason code only,
// never the token, secret or answer body.
func (g *apiGate) siteverify(ctx context.Context, token, remoteIP string) (*turnstileSiteverify, error) {
	form := url.Values{"secret": {g.set.secret}, "response": {token}}
	if remoteIP != "" {
		form.Set("remoteip", remoteIP)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, turnstileVerifyURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, errors.New("siteverify_request_build")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := g.client.Do(req)
	if err != nil {
		return nil, errors.New("siteverify_unreachable")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, errors.New("siteverify_status_" + strconv.Itoa(resp.StatusCode))
	}
	var sv turnstileSiteverify
	if err := json.NewDecoder(io.LimitReader(resp.Body, apiGateSiteverifyMaxBody)).Decode(&sv); err != nil {
		return nil, errors.New("siteverify_bad_json")
	}
	return &sv, nil
}

// writeGateRateLimited answers 429 rate_limited with a Retry-After of at
// least 1 s.
func writeGateRateLimited(w http.ResponseWriter, wait time.Duration) {
	w.Header().Set("Retry-After", strconv.Itoa(retryAfterSecs(wait)))
	writeError(w, http.StatusTooManyRequests, "rate_limited")
}
