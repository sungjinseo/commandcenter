package oidc

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"commandcenter/internal/oidc/oidctest"
)

// Attacks on ID-token verification. Each refused token must fail in the ID
// token check itself ("id token: ..."), not somewhere before it.

func newAttackIdP(t *testing.T) *oidctest.Server {
	t.Helper()
	idp := oidctest.New(t, false)
	idp.Claims = map[string]any{"preferred_username": "alice", "groups": []string{"devs"}}
	return idp
}

func wantIDTokenError(t *testing.T, name string, err error) {
	t.Helper()
	if err == nil {
		t.Errorf("%s: accepted", name)
	} else if !strings.Contains(err.Error(), "id token") {
		t.Errorf("%s: failed outside the ID token check: %v", name, err)
	}
}

func TestRejectsAlgNone(t *testing.T) {
	idp := newAttackIdP(t)
	idp.Alg = "none"
	_, err := login(t, newProvider(t, idp), idp)
	wantIDTokenError(t, "alg none", err)
}

func TestRejectsHS256WithPublicKey(t *testing.T) {
	// The RSA public key (PEM) used as the HMAC secret: the classic
	// algorithm-confusion attack.
	idp := newAttackIdP(t)
	idp.Alg = "HS256"
	_, err := login(t, newProvider(t, idp), idp)
	wantIDTokenError(t, "HS256", err)
}

func TestAllowsOnlyRS256AndES256(t *testing.T) {
	for _, alg := range []string{"RS384", "PS256"} {
		idp := newAttackIdP(t)
		idp.Alg = alg
		_, err := login(t, newProvider(t, idp), idp)
		wantIDTokenError(t, alg, err)
	}
	for _, alg := range []string{"RS256", "ES256"} {
		idp := newAttackIdP(t)
		idp.Alg = alg
		if _, err := login(t, newProvider(t, idp), idp); err != nil {
			t.Errorf("%s: %v", alg, err)
		}
	}
}

func TestRejectsExpiredWrongAudIssNonce(t *testing.T) {
	now := time.Now()
	cases := map[string]func(idp *oidctest.Server){
		"expired":           func(idp *oidctest.Server) { idp.Expired = true },
		"expired past skew": func(idp *oidctest.Server) { idp.Claims["exp"] = now.Add(-2 * time.Minute).Unix() },
		"no exp":            func(idp *oidctest.Server) { idp.Claims["exp"] = nil },
		"iat in future":     func(idp *oidctest.Server) { idp.Claims["iat"] = now.Add(5 * time.Minute).Unix() },
		"wrong aud":         func(idp *oidctest.Server) { idp.Claims["aud"] = "other-client" },
		"aud not a string":  func(idp *oidctest.Server) { idp.Claims["aud"] = 42 },
		"multi aud, other azp": func(idp *oidctest.Server) {
			idp.Claims["aud"], idp.Claims["azp"] = []string{"cc-client", "x"}, "x"
		},
		"wrong iss":       func(idp *oidctest.Server) { idp.Claims["iss"] = "https://other.example" },
		"iss with suffix": func(idp *oidctest.Server) { idp.Claims["iss"] = idp.URL + "/x" },
		"wrong nonce":     func(idp *oidctest.Server) { idp.Claims["nonce"] = "other" },
		"no nonce":        func(idp *oidctest.Server) { idp.Claims["nonce"] = nil },
		"no sub":          func(idp *oidctest.Server) { idp.Claims["sub"] = "" },
	}
	for name, mut := range cases {
		idp := newAttackIdP(t)
		mut(idp)
		_, err := login(t, newProvider(t, idp), idp)
		wantIDTokenError(t, name, err)
	}
	// Still accepted: an exp within the clock skew, and an issuer with a
	// trailing slash.
	for name, mut := range map[string]func(idp *oidctest.Server){
		"exp within skew":    func(idp *oidctest.Server) { idp.Claims["exp"] = now.Add(-30 * time.Second).Unix() },
		"iss trailing slash": func(idp *oidctest.Server) { idp.Claims["iss"] = idp.URL + "/" },
	} {
		idp := newAttackIdP(t)
		mut(idp)
		if _, err := login(t, newProvider(t, idp), idp); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestUnknownKidRefetchesAtMostOncePerMinute(t *testing.T) {
	idp := newAttackIdP(t)
	p := newProvider(t, idp)
	if _, err := login(t, p, idp); err != nil {
		t.Fatal(err)
	}
	// The provider rotates its key: tokens now name a kid the cached JWKS
	// does not have. Within a minute of the last fetch it is not refetched.
	idp.RotateRSAKey(t, 2048)
	for i := range 2 {
		_, err := login(t, p, idp)
		wantIDTokenError(t, "unknown kid", err)
		if idp.JWKSCalls != 1 {
			t.Fatalf("attempt %d: %d jwks calls, want 1", i+1, idp.JWKSCalls)
		}
	}
	// A minute later the unknown kid refetches the JWKS, which has it.
	p.mu.Lock()
	p.keysAt = p.keysAt.Add(-jwksMinFetch - time.Second)
	p.mu.Unlock()
	if _, err := login(t, p, idp); err != nil {
		t.Fatalf("after a minute: %v", err)
	}
	if idp.JWKSCalls != 2 {
		t.Fatalf("%d jwks calls, want 2", idp.JWKSCalls)
	}
}

func TestRejectsJSONSerialization(t *testing.T) {
	// A correctly signed token in the JWS JSON serialization: only the
	// compact form is an ID token.
	idp := newAttackIdP(t)
	idp.JSONForm = true
	_, err := login(t, newProvider(t, idp), idp)
	wantIDTokenError(t, "JSON serialization", err)
}

func TestRejectsWeakRSAKey(t *testing.T) {
	idp := newAttackIdP(t)
	idp.RotateRSAKey(t, 1024)
	_, err := login(t, newProvider(t, idp), idp)
	wantIDTokenError(t, "1024-bit RSA key", err)
}

func TestRejectsTokenOutsideTheBase64urlAlphabet(t *testing.T) {
	// go-jose would skip a line break inside a part and verify the
	// re-encoded text, which the provider did sign.
	for name, edit := range map[string]func(string) string{
		"line break": func(tok string) string { return tok[:10] + "\n" + tok[10:] },
		"padding":    func(tok string) string { return tok + "==" },
		"space":      func(tok string) string { return " " + tok },
	} {
		idp := newAttackIdP(t)
		idp.EditToken = edit
		_, err := login(t, newProvider(t, idp), idp)
		wantIDTokenError(t, name, err)
	}
}

// flipTrailingBit sets the lowest unused bit of the last character of
// part i of tok; ok is false when that part has no unused bits.
func flipTrailingBit(tok string, i int) (string, bool) {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	parts := strings.Split(tok, ".")
	p := parts[i]
	if len(p)%4 == 0 {
		return tok, false
	}
	parts[i] = p[:len(p)-1] + string(alphabet[strings.IndexByte(alphabet, p[len(p)-1])^1])
	return strings.Join(parts, "."), true
}

func TestRejectsNonCanonicalTrailingBits(t *testing.T) {
	// go-jose decodes leniently and verifies the re-encoded text, so the
	// same signed token with an unused bit flipped would verify.
	for i, name := range []string{"header", "payload", "signature"} {
		flipped := false
		for _, pad := range []string{"", "x", "xx"} { // one of three lengths leaves unused bits
			idp := newAttackIdP(t)
			idp.Header = map[string]any{"x-pad": pad}
			idp.Claims["x-pad"] = pad
			idp.EditToken = func(tok string) string {
				out, ok := flipTrailingBit(tok, i)
				flipped = flipped || ok
				return out
			}
			_, err := login(t, newProvider(t, idp), idp)
			if flipped {
				wantIDTokenError(t, name, err)
				break
			}
		}
		if !flipped {
			t.Fatalf("%s: no length with unused bits", name)
		}
	}
}

func TestRejectsUnencodedPayload(t *testing.T) {
	// RFC 7797: a token signed over its payload unencoded. go-jose would
	// verify it; it was never an ID token.
	for _, hdr := range []map[string]any{{"b64": false, "crit": []string{"b64"}}, {"b64": false}} {
		idp := newAttackIdP(t)
		idp.Header = hdr
		_, err := login(t, newProvider(t, idp), idp)
		wantIDTokenError(t, "b64 false", err)
	}
	// "b64": true is the ordinary encoding.
	idp := newAttackIdP(t)
	idp.Header = map[string]any{"b64": true}
	if _, err := login(t, newProvider(t, idp), idp); err != nil {
		t.Fatalf("b64 true: %v", err)
	}
}

// Refused since go-jose verifies ID tokens (CHANGELOG, Removed): before, an
// unknown crit header was ignored.

func TestRejectsUnknownCriticalHeader(t *testing.T) {
	idp := newAttackIdP(t)
	idp.Header = map[string]any{"crit": []string{"x-ext"}, "x-ext": 1}
	_, err := login(t, newProvider(t, idp), idp)
	wantIDTokenError(t, "crit", err)
}

func TestJWKSSkipsUnreadableKeys(t *testing.T) {
	big := make([]byte, 513) // a 4097-bit modulus: above go-jose's 4096
	big[0] = 1
	for name, k := range map[string]map[string]any{
		"unknown kty":      {"kty": "XYZ", "kid": "bad"},
		"bad RSA encoding": {"kty": "RSA", "kid": "bad", "n": "!!", "e": "AQAB"},
		"RSA over 4096":    {"kty": "RSA", "kid": "bad", "n": b64url(big), "e": "AQAB"},
		"not an object":    {"kty": []int{1}, "kid": "bad"},
	} {
		// A token signed with a good key still logs in.
		idp := newAttackIdP(t)
		idp.ExtraJWKs = []map[string]any{k}
		if _, err := login(t, newProvider(t, idp), idp); err != nil {
			t.Errorf("%s, good key: %v", name, err)
		}
		// A token naming the skipped key finds none: the unknown-kid path,
		// which within the minute does not refetch.
		idp.Header = map[string]any{"kid": "bad"}
		p := newProvider(t, idp)
		_, err := login(t, p, idp)
		wantIDTokenError(t, name+", its kid", err)
		if err != nil && !strings.Contains(err.Error(), "no key for the token's kid") {
			t.Errorf("%s, its kid: %v", name, err)
		}
		if idp.JWKSCalls != 2 { // one per provider
			t.Errorf("%s: %d jwks calls, want 2", name, idp.JWKSCalls)
		}
	}
	// Keys go-jose reads but no token may use are fine too: an encryption
	// key and a symmetric one.
	idp := newAttackIdP(t)
	idp.ExtraJWKs = []map[string]any{{"kty": "oct", "kid": "hmac", "k": "c2VjcmV0"}, {"kty": "RSA", "kid": "rsa-1", "use": "enc", "n": "AQAB", "e": "AQAB"}}
	if _, err := login(t, newProvider(t, idp), idp); err != nil {
		t.Fatalf("extra readable keys: %v", err)
	}
}

func b64url(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }
