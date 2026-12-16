package main

import (
	"strings"
	"testing"
	"time"
)

const testGateKey = "0123456789abcdef0123456789abcdef" // 32 bytes

func validGateConfig() *APIGateConfig {
	return &APIGateConfig{
		Enabled:    true,
		SigningKey: testGateKey,
		Turnstile: APIGateTurnstileConfig{
			SiteKey: "site-key", SecretKey: "secret-value",
			Hostnames: []string{" Scope.Example.org ", "", "www.example.org"},
		},
	}
}

func TestResolveAPIGateOff(t *testing.T) {
	for _, c := range []*APIGateConfig{nil, {Enabled: false, SigningKey: "short"}} {
		set, err := resolveAPIGate(c, noEnv)
		if set != nil || err != nil {
			t.Fatalf("resolve(%+v) = %v, %v; want nil, nil", c, set, err)
		}
	}
}

func TestResolveAPIGateValid(t *testing.T) {
	set, err := resolveAPIGate(validGateConfig(), noEnv)
	if err != nil {
		t.Fatal(err)
	}
	if set.ttl != 720*time.Minute || !set.secure || set.siteKey != "site-key" ||
		set.secret != "secret-value" || string(set.key) != testGateKey {
		t.Fatalf("settings = %+v", set)
	}
	if len(set.hostnames) != 2 || !set.hostnames["scope.example.org"] || !set.hostnames["www.example.org"] {
		t.Fatalf("hostnames = %v", set.hostnames)
	}

	c := validGateConfig()
	c.SessionTTLMinutes = 30
	c.InsecureCookie = true
	set, _ = resolveAPIGate(c, noEnv)
	if set.ttl != 30*time.Minute || set.secure {
		t.Fatalf("ttl/secure = %v/%v", set.ttl, set.secure)
	}
	c.SessionTTLMinutes = -5
	if set, _ = resolveAPIGate(c, noEnv); set.ttl != apiGateDefaultTTL {
		t.Fatalf("negative TTL -> %v", set.ttl)
	}
}

func TestResolveAPIGateEnvOverrides(t *testing.T) {
	c := validGateConfig()
	c.SigningKey = ""
	c.Turnstile.SecretKey = ""
	envKey := strings.Repeat("k", 40)
	env := func(k string) string {
		switch k {
		case apiGateKeyEnv:
			return envKey
		case apiGateTurnstileEnv:
			return "env-secret"
		}
		return ""
	}
	set, err := resolveAPIGate(c, env)
	if err != nil {
		t.Fatal(err)
	}
	if string(set.key) != envKey || set.secret != "env-secret" {
		t.Fatalf("env not applied: %+v", set)
	}
	// Env wins over config values too.
	set, _ = resolveAPIGate(validGateConfig(), env)
	if string(set.key) != envKey || set.secret != "env-secret" {
		t.Fatalf("env did not win: %+v", set)
	}
}

func TestResolveAPIGateErrors(t *testing.T) {
	cases := map[string]func(c *APIGateConfig){
		"signingKey": func(c *APIGateConfig) { c.SigningKey = "" },
		"short key":  func(c *APIGateConfig) { c.SigningKey = strings.Repeat("x", 31) },
		"secretKey":  func(c *APIGateConfig) { c.Turnstile.SecretKey = "  " },
		"siteKey":    func(c *APIGateConfig) { c.Turnstile.SiteKey = "" },
		"hostnames":  func(c *APIGateConfig) { c.Turnstile.Hostnames = []string{" ", ""} },
		"nil hosts":  func(c *APIGateConfig) { c.Turnstile.Hostnames = nil },
		"scheme":     func(c *APIGateConfig) { c.Turnstile.Hostnames = []string{"https://scope.example.org"} },
		"port":       func(c *APIGateConfig) { c.Turnstile.Hostnames = []string{"scope.example.org:443"} },
	}
	for name, mod := range cases {
		c := validGateConfig()
		c.Turnstile.SecretKey = "TOPSECRET-value"
		mod(c)
		set, err := resolveAPIGate(c, noEnv)
		if err == nil || set != nil {
			t.Errorf("%s: want error, got %v, %v", name, set, err)
			continue
		}
		if strings.Contains(err.Error(), "TOPSECRET") || strings.Contains(err.Error(), testGateKey) {
			t.Errorf("%s: error leaks a secret: %v", name, err)
		}
	}
}

func TestResolveAPIGateTinyTTL(t *testing.T) {
	for _, m := range []int{1, 4} {
		c := validGateConfig()
		c.SessionTTLMinutes = m
		if set, err := resolveAPIGate(c, noEnv); err == nil || set != nil {
			t.Errorf("sessionTTLMinutes %d accepted", m)
		}
	}
	c := validGateConfig()
	c.SessionTTLMinutes = apiGateMinTTLMinutes
	if set, err := resolveAPIGate(c, noEnv); err != nil || set.ttl != 5*time.Minute {
		t.Errorf("sessionTTLMinutes 5 = %v, %v", set, err)
	}
}
