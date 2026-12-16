package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/mux"
)

// fakeSiteverify is an httptest siteverify; answer builds each reply.
type fakeSiteverify struct {
	mu     sync.Mutex
	forms  []url.Values
	answer func(w http.ResponseWriter)
}

func (f *fakeSiteverify) lastForm() url.Values {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.forms) == 0 {
		return nil
	}
	return f.forms[len(f.forms)-1]
}

func svOK(mod func(*turnstileSiteverify)) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		sv := turnstileSiteverify{Success: true, Action: apiGateAction, Hostname: gateHost,
			ChallengeTS: time.Now().UTC().Add(-10 * time.Second).Format(time.RFC3339Nano)}
		if mod != nil {
			mod(&sv)
		}
		json.NewEncoder(w).Encode(sv)
	}
}

type verifyFixture struct {
	srv    *Server
	router *mux.Router
	sv     *fakeSiteverify
}

func newVerifyFixture(t *testing.T) *verifyFixture {
	t.Helper()
	sv := &fakeSiteverify{answer: svOK(nil)}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		sv.mu.Lock()
		sv.forms = append(sv.forms, r.PostForm)
		answer := sv.answer
		sv.mu.Unlock()
		answer(w)
	}))
	t.Cleanup(ts.Close)
	old := turnstileVerifyURL
	turnstileVerifyURL = ts.URL
	t.Cleanup(func() { turnstileVerifyURL = old })

	srv := &Server{cfg: &Config{}, apiGate: newAPIGate(testGateSettings(), nil)}
	r := mux.NewRouter()
	r.Use(srv.corsMiddleware)
	r.Use(srv.apiGateMiddleware)
	r.HandleFunc("/api/gate", srv.handleAPIGateStatus).Methods("GET")
	r.HandleFunc("/api/gate/verify", srv.handleAPIGateVerify).Methods("POST")
	return &verifyFixture{srv: srv, router: r, sv: sv}
}

func (f *verifyFixture) post(body string, mods ...reqMod) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "/api/gate/verify", strings.NewReader(body))
	req.RemoteAddr = "203.0.113.10:5555"
	req.Header.Set("Content-Type", "text/plain;charset=UTF-8")
	req.Header.Set("Origin", "https://"+gateHost)
	for _, m := range mods {
		m(req)
	}
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, req)
	return w
}

const okBody = `{"token":"turnstile-token-0123"}`

func expectGateError(t *testing.T, what string, w *httptest.ResponseRecorder, code int, msg string) {
	t.Helper()
	if w.Code != code || !strings.Contains(w.Body.String(), `"error":"`+msg+`"`) {
		t.Errorf("%s = %d %s; want %d %s", what, w.Code, w.Body.String(), code, msg)
	}
	for _, c := range w.Result().Cookies() {
		if c.Name == apiGateCookieName {
			t.Errorf("%s set a cs_gate cookie", what)
		}
	}
}

func TestAPIGateVerifySuccess(t *testing.T) {
	f := newVerifyFixture(t)
	w := f.post(okBody)
	expectStatus(t, w, 200)
	resp := decode[apiGateVerifyResponse](t, w)
	var c *http.Cookie
	for _, k := range w.Result().Cookies() {
		if k.Name == apiGateCookieName {
			c = k
		}
	}
	if c == nil {
		t.Fatal("no cs_gate cookie")
	}
	if c.Path != "/" || !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode || c.MaxAge != 3600 {
		t.Errorf("cookie flags = %+v", c)
	}
	exp, ok := verifyGateToken([]byte(testGateKey), c.Value, time.Now(), time.Hour)
	if !ok || exp.Unix() != resp.ExpiresAt {
		t.Errorf("cookie verify = %v %v, resp %d", exp, ok, resp.ExpiresAt)
	}
	form := f.sv.lastForm()
	if form.Get("secret") != "secret-value" || form.Get("response") != "turnstile-token-0123" || form.Get("remoteip") != "203.0.113.10" {
		t.Errorf("siteverify form = %v", form)
	}

	// The cookie now opens gated routes; GET /api/gate says so.
	st := decode[apiGateStatus](t, gateReq(f.router, "GET", "/api/gate", withCookie(c)))
	if !st.Passed || st.ExpiresAt != resp.ExpiresAt {
		t.Errorf("status = %+v", st)
	}

	// InsecureCookie drops Secure.
	f.srv.apiGate.set.secure = false
	for _, k := range f.post(okBody, fromIP("203.0.113.11")).Result().Cookies() {
		if k.Name == apiGateCookieName && k.Secure {
			t.Error("insecure cookie still Secure")
		}
	}
	// A client that cannot be told apart sends no remoteip.
	expectStatus(t, f.post(okBody, fromIP("127.0.0.1")), 200)
	if _, has := f.sv.lastForm()["remoteip"]; has {
		t.Errorf("remoteip sent for an indistinct client: %v", f.sv.lastForm())
	}
}

func TestAPIGateVerifySiteverifyRefusals(t *testing.T) {
	cases := map[string]func(*turnstileSiteverify){
		"success false":  func(sv *turnstileSiteverify) { sv.Success = false },
		"wrong action":   func(sv *turnstileSiteverify) { sv.Action = "login" },
		"wrong hostname": func(sv *turnstileSiteverify) { sv.Hostname = "evil.example" },
		"stale ts": func(sv *turnstileSiteverify) {
			sv.ChallengeTS = time.Now().Add(-6 * time.Minute).UTC().Format(time.RFC3339)
		},
		"future ts": func(sv *turnstileSiteverify) {
			sv.ChallengeTS = time.Now().Add(6 * time.Minute).UTC().Format(time.RFC3339)
		},
		"unparseable ts": func(sv *turnstileSiteverify) { sv.ChallengeTS = "yesterday" },
		"missing ts":     func(sv *turnstileSiteverify) { sv.ChallengeTS = "" },
	}
	for name, mod := range cases {
		f := newVerifyFixture(t)
		f.sv.answer = svOK(mod)
		expectGateError(t, name, f.post(okBody), http.StatusForbidden, "verification_failed")
	}
	// Hostname matching is case-insensitive.
	f := newVerifyFixture(t)
	f.sv.answer = svOK(func(sv *turnstileSiteverify) { sv.Hostname = strings.ToUpper(gateHost) })
	expectStatus(t, f.post(okBody), 200)
}

func TestAPIGateVerifyUnavailable(t *testing.T) {
	cases := map[string]func(http.ResponseWriter){
		"500":      func(w http.ResponseWriter) { w.WriteHeader(500) },
		"bad JSON": func(w http.ResponseWriter) { w.Write([]byte("<html>")) },
		"redirect": func(w http.ResponseWriter) {
			w.Header().Set("Location", "https://example.org/")
			w.WriteHeader(http.StatusFound)
		},
	}
	for name, answer := range cases {
		f := newVerifyFixture(t)
		f.sv.answer = answer
		expectGateError(t, name, f.post(okBody), http.StatusServiceUnavailable, "verify_unavailable")
	}

	// Network error: nothing listens.
	f := newVerifyFixture(t)
	dead := httptest.NewServer(http.NotFoundHandler())
	turnstileVerifyURL = dead.URL
	dead.Close()
	expectGateError(t, "network error", f.post(okBody), http.StatusServiceUnavailable, "verify_unavailable")

	// Concurrency cap full: refused without calling siteverify.
	f = newVerifyFixture(t)
	for i := 0; i < apiGateVerifyConcurrency; i++ {
		f.srv.apiGate.slots <- struct{}{}
	}
	expectGateError(t, "concurrency full", f.post(okBody), http.StatusServiceUnavailable, "verify_unavailable")
	if f.sv.lastForm() != nil {
		t.Error("siteverify called with the cap full")
	}
}

func TestAPIGateVerifyBadRequests(t *testing.T) {
	f := newVerifyFixture(t)
	long, _ := json.Marshal(apiGateVerifyRequest{Token: strings.Repeat("a", apiGateMaxTokenLen+1)})
	for name, body := range map[string]string{
		"oversized token": string(long),
		"empty token":     `{"token":""}`,
		"no token":        `{}`,
		"not JSON":        `token=abc`,
		"oversized body":  `{"token":"a","x":"` + strings.Repeat("b", apiGateMaxBodyBytes) + `"}`,
	} {
		expectGateError(t, name, f.post(body), http.StatusBadRequest, "bad_request")
	}
	// A token exactly at the limit is accepted.
	max, _ := json.Marshal(apiGateVerifyRequest{Token: strings.Repeat("a", apiGateMaxTokenLen)})
	expectStatus(t, f.post(string(max)), 200)

	for name, origin := range map[string]string{
		"missing Origin": "",
		"foreign Origin": "https://evil.example",
		"null Origin":    "null",
		"suffix trick":   "https://" + gateHost + ".evil.example",
	} {
		expectGateError(t, name, f.post(okBody, header("Origin", origin)), http.StatusForbidden, "origin_not_allowed")
	}
	// Port and case are ignored.
	expectStatus(t, f.post(okBody, header("Origin", "https://SCOPE.example.org:8443")), 200)
	if n := len(f.sv.forms); n != 2 {
		t.Errorf("siteverify called %d times, want 2 (only for accepted requests)", n)
	}
}

func TestAPIGateVerifyRateLimits(t *testing.T) {
	f := newVerifyFixture(t)
	for i := 0; i < apiGateVerifyPerClientPerMin; i++ {
		expectStatus(t, f.post(okBody), 200)
	}
	w := f.post(okBody)
	expectGateError(t, "per-client", w, http.StatusTooManyRequests, "rate_limited")
	if w.Header().Get("Retry-After") == "" {
		t.Error("429 without Retry-After")
	}
	// Another client is unaffected.
	expectStatus(t, f.post(okBody, fromIP("198.51.100.7")), 200)

	// Global budget, across clients.
	f = newVerifyFixture(t)
	f.srv.apiGate.global = newRateLimiter(1, time.Minute)
	expectStatus(t, f.post(okBody, fromIP("198.51.100.1")), 200)
	w = f.post(okBody, fromIP("198.51.100.2"))
	expectGateError(t, "global", w, http.StatusTooManyRequests, "rate_limited")
	if w.Header().Get("Retry-After") == "" {
		t.Error("global 429 without Retry-After")
	}
}

func TestAPIGateVerifyOff(t *testing.T) {
	srv := &Server{cfg: &Config{}}
	w := httptest.NewRecorder()
	srv.handleAPIGateVerify(w, httptest.NewRequest("POST", "/api/gate/verify", strings.NewReader(okBody)))
	if w.Code != http.StatusNotFound {
		t.Fatalf("gate off verify = %d", w.Code)
	}
}

func TestAPIGateVerifyTokenPrefilter(t *testing.T) {
	f := newVerifyFixture(t)
	f.srv.apiGate.global = newRateLimiter(1, time.Minute)
	for name, tok := range map[string]string{
		"15 chars": strings.Repeat("a", 15),
		"space":    "aaaaaaaa aaaaaaaa",
		"tab":      "aaaaaaaa\taaaaaaaa",
		"newline":  "aaaaaaaa\naaaaaaaa",
		"control":  "aaaaaaaa\x01aaaaaaaa",
		"nbsp":     "aaaaaaaa\u00a0aaaaaaaa",
		"del":      "aaaaaaaa\x7faaaaaaaa",
	} {
		body, _ := json.Marshal(apiGateVerifyRequest{Token: tok})
		// Even a bad Origin: the pre-filter answers first.
		expectGateError(t, name, f.post(string(body), header("Origin", "https://evil.example")), http.StatusBadRequest, "bad_request")
	}
	if f.sv.lastForm() != nil {
		t.Fatal("siteverify called for a pre-filtered token")
	}
	// Nothing was charged: the single global token is still there, and
	// Turnstile's 21-character dummy token is plausible.
	expectStatus(t, f.post(`{"token":"XXXX.DUMMY.TOKEN.XXXX"}`), 200)
	if !apiGateTokenPlausible(strings.Repeat("a", apiGateMinTokenLen)) {
		t.Error("a token of the minimum length is refused")
	}
}
