package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/mux"
)

const gateHost = "scope.example.org"

func testGateSettings() *apiGateSettings {
	return &apiGateSettings{
		ttl: time.Hour, key: []byte(testGateKey), secure: true,
		siteKey: "site-key", secret: "secret-value",
		hostnames: map[string]bool{gateHost: true},
	}
}

// gateCookie mints a cs_gate cookie for set, issued at iat.
func gateCookie(t testing.TB, set *apiGateSettings, iat time.Time) *http.Cookie {
	t.Helper()
	v, _, err := signGateToken(set.key, iat, set.ttl)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Cookie{Name: apiGateCookieName, Value: v}
}

func gateReq(router http.Handler, method, path string, mods ...reqMod) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	req.RemoteAddr = "203.0.113.10:5555"
	for _, m := range mods {
		m(req)
	}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

func withCookie(c *http.Cookie) reqMod { return func(r *http.Request) { r.AddCookie(c) } }

func expectGated(t *testing.T, what string, w *httptest.ResponseRecorder) {
	t.Helper()
	if w.Code != http.StatusUnauthorized || w.Header().Get("X-CS-Gate") != "required" ||
		!strings.Contains(w.Body.String(), `"`+apiGateRequiredError+`"`) {
		t.Errorf("%s: got %d %q headers %v; want 401 gate_required", what, w.Code, w.Body.String(), w.Header())
	}
}

func expectNotGated(t *testing.T, what string, w *httptest.ResponseRecorder) {
	t.Helper()
	if w.Code == http.StatusUnauthorized || w.Header().Get("X-CS-Gate") != "" {
		t.Errorf("%s: gated (%d %q)", what, w.Code, w.Body.String())
	}
}

// gateTestRouter is the production router (RegisterRoutes) plus /ws and the
// static catch-all, as main.go wires them.
func gateTestRouter(t *testing.T) (*Server, *mux.Router) {
	srv, router := setupTestServer(t)
	router.HandleFunc("/ws", srv.hub.ServeWS)
	router.PathPrefix("/").Handler(wsOrStatic(srv.hub, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("static"))
	})))
	return srv, router
}

func TestAPIGateOffUnchanged(t *testing.T) {
	// The middleware alone: identical status, headers and body to next.
	srv := &Server{cfg: &Config{}}
	for _, path := range []string{"/api/stats", "/ws", "/"} {
		direct := httptest.NewRecorder()
		dummyHandler.ServeHTTP(direct, httptest.NewRequest("GET", path, nil))
		via := httptest.NewRecorder()
		srv.apiGateMiddleware(dummyHandler).ServeHTTP(via, httptest.NewRequest("GET", path, nil))
		if via.Code != direct.Code || via.Body.String() != direct.Body.String() ||
			len(via.Header()) != len(direct.Header()) {
			t.Errorf("%s: gate off changed the response: %d %v vs %d %v", path, via.Code, via.Header(), direct.Code, direct.Header())
		}
	}

	// The full router: /api/stats and /ws answer as before, no gate headers.
	_, router := gateTestRouter(t)
	w := gateReq(router, "GET", "/api/stats")
	if w.Code != http.StatusOK || w.Header().Get("Vary") != "" || w.Header().Get("X-CS-Gate") != "" {
		t.Fatalf("/api/stats gate off = %d %v", w.Code, w.Header())
	}
	// /ws without upgrade headers: the upgrader's own refusal, not the gate.
	w = gateReq(router, "GET", "/ws")
	if w.Code != http.StatusBadRequest || w.Header().Get("X-CS-Gate") != "" {
		t.Fatalf("/ws gate off = %d %v", w.Code, w.Header())
	}
	w = gateReq(router, "GET", "/api/gate")
	if w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"enabled":false,"siteKey":"","action":"","passed":true,"expiresAt":0}` {
		t.Fatalf("/api/gate off = %d %s", w.Code, w.Body.String())
	}
	if w = gateReq(router, "POST", "/api/gate/verify"); w.Code != http.StatusNotFound {
		t.Fatalf("/api/gate/verify off = %d", w.Code)
	}
}

func TestAPIGateOnRouter(t *testing.T) {
	srv, router := gateTestRouter(t)
	set := testGateSettings()
	srv.cfg.CORSAllowedOrigins = []string{"https://" + gateHost}
	srv.apiGate = newAPIGate(set, nil)

	upgrade := func(r *http.Request) {
		r.Header.Set("Connection", "Upgrade")
		r.Header.Set("Upgrade", "websocket")
	}
	expectGated(t, "/api/packets", gateReq(router, "GET", "/api/packets"))
	expectGated(t, "/api/health", gateReq(router, "GET", "/api/health"))
	expectGated(t, "/api/nope", gateReq(router, "GET", "/api/nope"))
	expectGated(t, "/ws", gateReq(router, "GET", "/ws", upgrade))
	expectGated(t, "upgrade at /", gateReq(router, "GET", "/", upgrade))
	expectGated(t, "garbage cookie", gateReq(router, "GET", "/api/packets",
		withCookie(&http.Cookie{Name: apiGateCookieName, Value: "nope"})))
	expectGated(t, "expired cookie", gateReq(router, "GET", "/api/packets",
		withCookie(gateCookie(t, set, time.Now().Add(-2*time.Hour)))))
	other := testGateSettings()
	other.key = []byte(strings.Repeat("q", 32))
	expectGated(t, "foreign key cookie", gateReq(router, "GET", "/api/packets",
		withCookie(gateCookie(t, other, time.Now()))))

	// 401s carry CORS headers (gate runs after corsMiddleware) and Vary.
	w := gateReq(router, "GET", "/api/packets", header("Origin", "https://"+gateHost))
	expectGated(t, "cors", w)
	if w.Header().Get("Access-Control-Allow-Origin") != "https://"+gateHost {
		t.Errorf("401 lacks CORS headers: %v", w.Header())
	}
	if !strings.Contains(strings.Join(w.Header().Values("Vary"), ","), "Cookie") {
		t.Errorf("401 lacks Vary: Cookie: %v", w.Header())
	}

	c := gateCookie(t, set, time.Now())
	for _, p := range []string{"/api/packets", "/api/health", "/api/stats"} {
		w := gateReq(router, "GET", p, withCookie(c))
		if w.Code != http.StatusOK {
			t.Errorf("%s with cookie = %d %s", p, w.Code, w.Body.String())
		}
		if !strings.Contains(strings.Join(w.Header().Values("Vary"), ","), "Cookie") {
			t.Errorf("%s lacks Vary: Cookie", p)
		}
	}
	// The cookie reaches the WebSocket upgrader (400: not a real handshake).
	expectNotGated(t, "/ws with cookie", gateReq(router, "GET", "/ws", withCookie(c)))

	expectNotGated(t, "/api/healthz", gateReq(router, "GET", "/api/healthz"))
	expectNotGated(t, "OPTIONS", gateReq(router, "OPTIONS", "/api/packets", header("Origin", "https://"+gateHost)))
	w = gateReq(router, "GET", "/")
	if w.Code != 200 || w.Body.String() != "static" || w.Header().Get("Vary") != "" {
		t.Errorf("static / = %d %q %v", w.Code, w.Body.String(), w.Header())
	}
	expectNotGated(t, "static asset", gateReq(router, "GET", "/app.js"))

	// GET /api/gate is ungated and reports the pass.
	st := decode[apiGateStatus](t, gateReq(router, "GET", "/api/gate"))
	if !st.Enabled || st.SiteKey != "site-key" || st.Action != apiGateAction || st.Passed || st.ExpiresAt != 0 {
		t.Errorf("status without cookie = %+v", st)
	}
	exp, _ := verifyGateToken(set.key, c.Value, time.Now(), set.ttl)
	st = decode[apiGateStatus](t, gateReq(router, "GET", "/api/gate", withCookie(c)))
	if !st.Passed || st.ExpiresAt != exp.Unix() {
		t.Errorf("status with cookie = %+v, want exp %d", st, exp.Unix())
	}
}

func TestAPIGateExemptRoutes(t *testing.T) {
	srv := &Server{cfg: &Config{}, apiGate: newAPIGate(testGateSettings(), nil)}
	r := mux.NewRouter()
	r.Use(srv.corsMiddleware)
	r.Use(srv.apiGateMiddleware)
	for tpl := range apiGateExemptRoutes {
		r.Handle(tpl, dummyHandler)
	}
	for _, p := range []string{"/api/auth/login", "/api/auth/register", "/api/health", "/api/gate/verify/x"} {
		r.Handle(p, dummyHandler)
	}
	for tpl := range apiGateExemptRoutes {
		for _, m := range []string{"GET", "POST"} {
			if w := gateReq(r, m, tpl); w.Code != 200 {
				t.Errorf("exempt %s %s = %d", m, tpl, w.Code)
			}
		}
	}
	for _, p := range []string{"/api/auth/login", "/api/auth/register", "/api/health", "/api/gate/verify/x"} {
		expectGated(t, p, gateReq(r, "POST", p))
	}
}

func TestAPIGateLoggedInAndDeviceToken(t *testing.T) {
	f := newAuthFixture(t)
	r := mux.NewRouter()
	r.Use(f.srv.corsMiddleware)
	r.Use(f.srv.apiGateMiddleware)
	f.srv.registerAuthRoutes(r)
	r.HandleFunc("/api/packets", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	f.router = r
	alice := f.registerAndActivate(t, "alice@example.org", "Alice", pw)

	f.srv.apiGate = newAPIGate(testGateSettings(), nil)

	// A logged-in web session passes without cs_gate.
	if w := f.serve("GET", "/api/packets", nil, as(alice)); w.Code != 200 {
		t.Fatalf("logged in /api/packets = %d %s", w.Code, w.Body.String())
	}
	if w := f.serve("GET", "/api/auth/me", nil, as(alice)); w.Code != 200 {
		t.Fatalf("logged in /api/auth/me = %d %s", w.Code, w.Body.String())
	}
	st := decode[apiGateStatus](t, func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/api/gate", nil)
		req.AddCookie(alice.cookie)
		f.srv.handleAPIGateStatus(w, req)
		return w
	}())
	if !st.Passed || st.ExpiresAt != 0 {
		t.Errorf("status logged in = %+v", st)
	}

	// Logging in is not exempt: a script must pass the gate first.
	expectGated(t, "login", f.serve("POST", "/api/auth/login", loginRequest{Email: "alice@example.org", Password: pw}))

	// The device-token login is exempt; the token then works on its own
	// routes only.
	w := f.do("POST", "/api/auth/device-token", deviceTokenRequest{Email: "alice@example.org", Password: pw, DeviceName: "x"})
	expectStatus(t, w, 200)
	tok := decode[deviceTokenResponse](t, w).Token
	bearer := header("Authorization", "Bearer "+tok)
	if w := f.serve("GET", "/api/auth/me", nil, bearer); w.Code != 200 {
		t.Fatalf("bearer /api/auth/me = %d %s", w.Code, w.Body.String())
	}
	expectGated(t, "bearer on /api/packets", f.serve("GET", "/api/packets", nil, bearer))
	expectGated(t, "bad bearer", f.serve("GET", "/api/auth/me", nil, header("Authorization", "Bearer nope")))
	expectGated(t, "anonymous", f.serve("GET", "/api/packets", nil))
}

// BenchmarkAPIGateMiddlewareCookie is the per-request cost of the common
// path: a gated request carrying a valid cs_gate cookie.
func BenchmarkAPIGateMiddlewareCookie(b *testing.B) {
	set := testGateSettings()
	srv := &Server{cfg: &Config{}, apiGate: newAPIGate(set, nil)}
	r := mux.NewRouter()
	r.Use(srv.apiGateMiddleware)
	r.Handle("/api/packets", http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	req := httptest.NewRequest("GET", "/api/packets", nil)
	req.AddCookie(gateCookie(b, set, time.Now()))
	w := &benchRW{h: http.Header{}}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		clear(w.h)
		w.code = 0
		r.ServeHTTP(w, req)
	}
	if w.code != 0 {
		b.Fatalf("status %d (gated)", w.code)
	}
}

// benchRW is a reusable ResponseWriter; code stays 0 unless WriteHeader
// runs (the benchmark handlers never call it, the gate's 401 does).
type benchRW struct {
	h    http.Header
	code int
}

func (w *benchRW) Header() http.Header         { return w.h }
func (w *benchRW) Write(p []byte) (int, error) { return len(p), nil }
func (w *benchRW) WriteHeader(code int)        { w.code = code }

// BenchmarkAPIGateMiddlewareOff is the same request with the gate off, the
// baseline the cookie path is compared with.
func BenchmarkAPIGateMiddlewareOff(b *testing.B) {
	srv := &Server{cfg: &Config{}}
	r := mux.NewRouter()
	r.Use(srv.apiGateMiddleware)
	r.Handle("/api/packets", http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	req := httptest.NewRequest("GET", "/api/packets", nil)
	w := &benchRW{h: http.Header{}}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		clear(w.h)
		r.ServeHTTP(w, req)
	}
}

func TestAPIGateCacheControl(t *testing.T) {
	set := testGateSettings()
	srv := &Server{cfg: &Config{}}
	var gotWriter http.ResponseWriter
	r := mux.NewRouter()
	r.Use(srv.corsMiddleware)
	r.Use(srv.apiGateMiddleware)
	public := func(cc string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			gotWriter = w
			w.Header().Set("Cache-Control", cc)
			w.Write([]byte("{}"))
		}
	}
	r.Handle("/api/channels/known", public("public, max-age=3600"))
	r.Handle("/api/flush", public("PUBLIC,max-age=60, must-revalidate"))
	r.Handle("/api/header-only", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=10")
		w.WriteHeader(http.StatusNoContent)
	}))
	r.Handle("/api/healthz", public("public, max-age=5"))
	r.Handle("/ws", public("public"))

	// Gate off: untouched, and the handler gets the original writer.
	w := gateReq(r, "GET", "/api/channels/known")
	if cc := w.Header().Get("Cache-Control"); cc != "public, max-age=3600" {
		t.Errorf("gate off Cache-Control = %q", cc)
	}
	if gotWriter != http.ResponseWriter(w) {
		t.Error("gate off wrapped the writer")
	}

	srv.apiGate = newAPIGate(set, nil)
	c := withCookie(gateCookie(t, set, time.Now()))
	for path, want := range map[string]string{
		"/api/channels/known": "private, max-age=3600",
		"/api/flush":          "private,max-age=60, must-revalidate",
		"/api/header-only":    "private, max-age=10",
		"/api/healthz":        "private, max-age=5",
	} {
		w := gateReq(r, "GET", path, c)
		if cc := w.Header().Get("Cache-Control"); cc != want {
			t.Errorf("%s Cache-Control = %q, want %q", path, cc, want)
		}
	}
	// The wrapper keeps http.Flusher (the recorder has it) and unwraps.
	w = gateReq(r, "GET", "/api/channels/known", c)
	if _, ok := gotWriter.(http.Flusher); !ok {
		t.Error("wrapped writer lost http.Flusher")
	}
	if u, ok := gotWriter.(interface{ Unwrap() http.ResponseWriter }); !ok || u.Unwrap() != http.ResponseWriter(w) {
		t.Error("wrapped writer does not unwrap to the original")
	}
	// A writer without Flush is not given one.
	if _, ok := privateCacheWriter(struct{ http.ResponseWriter }{w}, httptest.NewRequest("GET", "/api/x", nil)).(http.Flusher); ok {
		t.Error("wrapper invented http.Flusher")
	}
	// WebSocket upgrades are not wrapped (the upgrader hijacks).
	w = gateReq(r, "GET", "/ws", c, func(r *http.Request) { r.Header.Set("Upgrade", "websocket") })
	if gotWriter != http.ResponseWriter(w) {
		t.Error("upgrade request was wrapped")
	}

	// The gate's own 401 is never cached.
	w = gateReq(r, "GET", "/api/channels/known")
	expectGated(t, "no cookie", w)
	if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("401 Cache-Control = %q", cc)
	}
}
