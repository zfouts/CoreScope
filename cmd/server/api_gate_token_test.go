package main

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"
)

func TestGateTokenRoundTrip(t *testing.T) {
	key := []byte(testGateKey)
	now := time.Unix(1_800_000_000, 0)
	v, exp, err := signGateToken(key, now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if exp.Unix() != now.Add(time.Hour).Unix() || len(v) > apiGateMaxCookieLen {
		t.Fatalf("exp %v len %d", exp, len(v))
	}
	got, ok := verifyGateToken(key, v, now.Add(30*time.Minute), time.Hour)
	if !ok || !got.Equal(exp) {
		t.Fatalf("verify = %v, %v", got, ok)
	}
	// Two tokens minted at the same instant differ (random nonce).
	v2, _, _ := signGateToken(key, now, time.Hour)
	if v2 == v {
		t.Fatal("tokens are not unique")
	}
}

// forgeGateToken signs an arbitrary payload with key, as signGateToken would.
func forgeGateToken(key []byte, payload string) string {
	return gateB64.EncodeToString([]byte(payload)) + "." + gateB64.EncodeToString(gateTokenMAC(key, payload))
}

func TestGateTokenRejects(t *testing.T) {
	key := []byte(testGateKey)
	now := time.Unix(1_800_000_000, 0)
	v, _, _ := signGateToken(key, now, time.Hour)
	p64, s64, _ := strings.Cut(v, ".")
	payload, _ := gateB64.DecodeString(p64)
	nonce := strings.Repeat("ab", 16)
	iat, exp := "1800000000", "1800003600"

	tampered := []byte(payload)
	tampered[len(tampered)-1] ^= 1
	sig, _ := gateB64.DecodeString(s64)
	sig[0] ^= 1

	cases := map[string]struct {
		key   []byte
		value string
		now   time.Time
	}{
		"tampered payload": {key, gateB64.EncodeToString(tampered) + "." + s64, now},
		"tampered sig":     {key, p64 + "." + gateB64.EncodeToString(sig), now},
		"wrong key":        {[]byte(strings.Repeat("z", 32)), v, now},
		"expired":          {key, v, now.Add(time.Hour)},
		"long expired":     {key, v, now.Add(48 * time.Hour)},
		"oversized":        {key, v + strings.Repeat("A", apiGateMaxCookieLen), now},
		"empty":            {key, "", now},
		"no dot":           {key, p64 + s64, now},
		"bad base64":       {key, "!!!." + s64, now},
		"bad sig base64":   {key, p64 + ".***", now},
		"wrong version":    {key, forgeGateToken(key, "v2|"+iat+"|"+exp+"|"+nonce), now},
		"too few fields":   {key, forgeGateToken(key, "v1|"+iat+"|"+exp), now},
		"non-numeric":      {key, forgeGateToken(key, "v1|x|"+exp+"|"+nonce), now},
		"ttl too long":     {key, forgeGateToken(key, "v1|"+iat+"|1800007300|"+nonce), now},
		"exp before iat":   {key, forgeGateToken(key, "v1|"+exp+"|"+iat+"|"+nonce), now},
		"iat in future":    {key, v, now.Add(-2 * time.Minute)},
	}
	for name, c := range cases {
		if _, ok := verifyGateToken(c.key, c.value, c.now, time.Hour); ok {
			t.Errorf("%s: accepted", name)
		}
	}
	// Within the skew: a ttl up to maxTTL+1min and iat up to 1 min ahead pass.
	if _, ok := verifyGateToken(key, forgeGateToken(key, "v1|"+iat+"|1800003660|"+nonce), now, time.Hour); !ok {
		t.Error("ttl within skew refused")
	}
	if _, ok := verifyGateToken(key, v, now.Add(-time.Minute), time.Hour); !ok {
		t.Error("iat within skew refused")
	}
}

// A non-canonical encoding (the signature's unused trailing bits set) decodes
// to the same bytes under the lenient decoder; the strict one refuses it.
func TestGateTokenNonCanonicalRejected(t *testing.T) {
	key := []byte(testGateKey)
	now := time.Unix(1_800_000_000, 0)
	v, _, _ := signGateToken(key, now, time.Hour)
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	last := strings.IndexByte(alphabet, v[len(v)-1])
	mutated := v[:len(v)-1] + string(alphabet[last^1])
	_, s1, _ := strings.Cut(v, ".")
	_, s2, _ := strings.Cut(mutated, ".")
	a, _ := base64.RawURLEncoding.DecodeString(s1)
	b, err := base64.RawURLEncoding.DecodeString(s2)
	if err != nil || string(a) != string(b) {
		t.Fatalf("test setup: mutation is not a same-bytes re-spelling (%v)", err)
	}
	if _, ok := verifyGateToken(key, v, now, time.Hour); !ok {
		t.Fatal("canonical token refused")
	}
	if _, ok := verifyGateToken(key, mutated, now, time.Hour); ok {
		t.Error("non-canonical token accepted")
	}
}
