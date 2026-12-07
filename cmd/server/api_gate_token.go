package main

// The cs_gate cookie: a stateless, HMAC-signed pass with an expiry.
//
//	value   = base64url(payload) "." base64url(HMAC-SHA256(key, "cs_gate.v1|" + payload))
//	payload = "v1|<iat unix>|<exp unix>|<16 random bytes, hex>"
//
// Stateless so that every replica sharing the signing key accepts it and
// checking it costs one HMAC, no DB. It cannot be revoked before exp short
// of rotating the key, which is acceptable: it only proves a solved
// challenge, not an identity.

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"strconv"
	"strings"
	"time"
)

const (
	gateTokenVersion = "v1"
	gateTokenMACCtx  = "cs_gate.v1|"
	// gateTokenSkew is the clock skew tolerated between replicas.
	gateTokenSkew = time.Minute
)

// gateB64 is strict: non-canonical encodings (stray trailing bits) are
// refused, so each token has exactly one accepted spelling.
var gateB64 = base64.RawURLEncoding.Strict()

func gateTokenMAC(key []byte, payload string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(gateTokenMACCtx))
	m.Write([]byte(payload))
	return m.Sum(nil)
}

// signGateToken mints a cs_gate value valid from now for ttl.
func signGateToken(key []byte, now time.Time, ttl time.Duration) (string, time.Time, error) {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", time.Time{}, err
	}
	iat := now.Unix()
	exp := now.Add(ttl).Unix()
	payload := gateTokenVersion + "|" + strconv.FormatInt(iat, 10) + "|" +
		strconv.FormatInt(exp, 10) + "|" + hex.EncodeToString(nonce[:])
	value := gateB64.EncodeToString([]byte(payload)) + "." + gateB64.EncodeToString(gateTokenMAC(key, payload))
	return value, time.Unix(exp, 0), nil
}

// verifyGateToken checks a cs_gate value and returns its expiry. It refuses
// anything oversized, malformed, wrongly signed, expired, issued in the
// future, or lasting longer than maxTTL (both with gateTokenSkew of slack).
func verifyGateToken(key []byte, value string, now time.Time, maxTTL time.Duration) (time.Time, bool) {
	if len(value) == 0 || len(value) > apiGateMaxCookieLen {
		return time.Time{}, false
	}
	p64, s64, ok := strings.Cut(value, ".")
	if !ok {
		return time.Time{}, false
	}
	payloadB, err := gateB64.DecodeString(p64)
	if err != nil {
		return time.Time{}, false
	}
	sig, err := gateB64.DecodeString(s64)
	if err != nil {
		return time.Time{}, false
	}
	payload := string(payloadB)
	if !hmac.Equal(sig, gateTokenMAC(key, payload)) {
		return time.Time{}, false
	}
	// Signed by us from here on; the checks below guard against old or
	// foreign-version tokens, not forgery.
	parts := strings.Split(payload, "|")
	if len(parts) != 4 || parts[0] != gateTokenVersion {
		return time.Time{}, false
	}
	iat, err1 := strconv.ParseInt(parts[1], 10, 64)
	exp, err2 := strconv.ParseInt(parts[2], 10, 64)
	if err1 != nil || err2 != nil || exp <= iat {
		return time.Time{}, false
	}
	nowU := now.Unix()
	if nowU >= exp ||
		time.Duration(exp-iat)*time.Second > maxTTL+gateTokenSkew ||
		time.Duration(iat-nowU)*time.Second > gateTokenSkew {
		return time.Time{}, false
	}
	return time.Unix(exp, 0), true
}
