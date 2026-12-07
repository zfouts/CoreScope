//go:build e2etest

package main

// E2E-only hook, compiled only with -tags e2etest (CI's corescope-server-e2e):
// CORESCOPE_E2E_TURNSTILE_VERIFY_URL points the API gate's siteverify call at
// a local fake, because Cloudflare's always-pass test secret answers without
// an action and so can never pass the gate's action check. Never part of a
// release build: production always talks to Cloudflare.

import "os"

func init() {
	if u := os.Getenv("CORESCOPE_E2E_TURNSTILE_VERIFY_URL"); u != "" {
		turnstileVerifyURL = u
	}
}
