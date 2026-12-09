package security

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func signJWTWithHeader(t *testing.T, header map[string]any, secret []byte, claims map[string]any) string {
	t.Helper()
	h, err := json.Marshal(header)
	if err != nil {
		t.Fatal(err)
	}
	p, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	signingInput := base64.RawURLEncoding.EncodeToString(h) + "." + base64.RawURLEncoding.EncodeToString(p)
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(signingInput))
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func TestJWTVerifierRejectsAlgorithmConfusionAndMalformedTokens(t *testing.T) {
	now := time.Date(2026, time.September, 23, 12, 0, 0, 0, time.UTC)
	secret := []byte("0123456789abcdef0123456789abcdef")
	verifier := NewJWTVerifierWithConfig(secret, JWTConfig{Now: func() time.Time { return now }})
	claims := map[string]any{"sub": "u", "tenant_id": "t", "exp": now.Add(time.Hour).Unix()}
	valid := signJWT(t, "default", secret, claims)
	parts := strings.Split(valid, ".")
	encode := func(v any) string {
		b, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	tampered := encode(map[string]any{"sub": "u", "tenant_id": "other", "exp": now.Add(time.Hour).Unix()})

	cases := map[string]string{
		"alg none unsigned":   encode(map[string]any{"alg": "none", "kid": "default"}) + "." + parts[1] + ".",
		"alg none signed":     signJWTWithHeader(t, map[string]any{"alg": "none", "kid": "default"}, secret, claims),
		"alg lowercase":       signJWTWithHeader(t, map[string]any{"alg": "hs256", "kid": "default"}, secret, claims),
		"alg RS256 confusion": signJWTWithHeader(t, map[string]any{"alg": "RS256", "kid": "default"}, secret, claims),
		"alg HS512":           signJWTWithHeader(t, map[string]any{"alg": "HS512", "kid": "default"}, secret, claims),
		"missing kid":         signJWTWithHeader(t, map[string]any{"alg": "HS256"}, secret, claims),
		"tampered payload":    parts[0] + "." + tampered + "." + parts[2],
		"empty signature":     parts[0] + "." + parts[1] + ".",
		"padded signature":    parts[0] + "." + parts[1] + "." + parts[2] + "=",
		"two segments":        parts[0] + "." + parts[1],
		"four segments":       valid + ".x",
		"bad header base64":   "!!!." + parts[1] + "." + parts[2],
		"header not json":     base64.RawURLEncoding.EncodeToString([]byte("nope")) + "." + parts[1] + "." + parts[2],
		"empty":               "",
	}
	for name, token := range cases {
		t.Run(name, func(t *testing.T) {
			if id, err := verifier.Verify(token); err == nil {
				t.Fatalf("token accepted: %#v", id)
			}
		})
	}
	if _, err := verifier.Verify(valid); err != nil {
		t.Fatalf("valid token rejected: %v", err)
	}
}

func TestJWTVerifierRejectsUnsignedClaimsShapes(t *testing.T) {
	now := time.Date(2026, time.September, 23, 12, 0, 0, 0, time.UTC)
	secret := []byte("0123456789abcdef0123456789abcdef")
	verifier := NewJWTVerifierWithConfig(secret, JWTConfig{
		Issuer: "iss", Audiences: []string{"api"}, Now: func() time.Time { return now },
	})
	exp := now.Add(time.Hour).Unix()
	cases := []struct {
		name   string
		claims map[string]any
		want   error
	}{
		{"missing exp", map[string]any{"iss": "iss", "aud": "api"}, ErrJWTExpired},
		{"zero exp", map[string]any{"iss": "iss", "aud": "api", "exp": 0}, ErrJWTExpired},
		{"float exp", map[string]any{"iss": "iss", "aud": "api", "exp": 1.5}, ErrJWTInvalid},
		{"future iat", map[string]any{"iss": "iss", "aud": "api", "exp": exp, "iat": now.Add(time.Minute).Unix()}, ErrJWTNotYetValid},
		{"missing issuer", map[string]any{"aud": "api", "exp": exp}, ErrJWTIssuerMismatch},
		{"string audience mismatch", map[string]any{"iss": "iss", "aud": "other", "exp": exp}, ErrJWTAudienceMismatch},
		{"missing audience", map[string]any{"iss": "iss", "exp": exp}, ErrJWTAudienceMismatch},
		{"audience wrong type", map[string]any{"iss": "iss", "aud": 7, "exp": exp}, ErrJWTInvalid},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := verifier.Verify(signJWT(t, "default", secret, tc.claims)); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
	id, err := verifier.Verify(signJWT(t, "default", secret, map[string]any{"iss": "iss", "aud": "api", "exp": exp, "roles": []string{"r"}}))
	if err != nil || len(id.Roles) != 1 || !id.ExpiresAt.Equal(time.Unix(exp, 0)) {
		t.Fatalf("id=%#v err=%v", id, err)
	}
}

func TestJWTVerifierRejectsShortHMACKeys(t *testing.T) {
	now := time.Now()
	short := []byte("short-secret")
	verifier := NewJWTVerifier(short)
	token := signJWT(t, "default", short, map[string]any{"exp": now.Add(time.Hour).Unix()})
	if _, err := verifier.Verify(token); !errors.Is(err, ErrJWTSigningKey) {
		t.Fatalf("short key err = %v, want ErrJWTSigningKey", err)
	}
	empty := NewJWTVerifier(nil)
	if _, err := empty.Verify(signJWT(t, "default", nil, map[string]any{"exp": now.Add(time.Hour).Unix()})); !errors.Is(err, ErrJWTSigningKey) {
		t.Fatalf("empty key err = %v", err)
	}
}

func TestJWTVerifierNegativeClockSkewIsIgnored(t *testing.T) {
	now := time.Date(2026, time.September, 23, 12, 0, 0, 0, time.UTC)
	secret := []byte("0123456789abcdef0123456789abcdef")
	verifier := NewJWTVerifierWithConfig(secret, JWTConfig{ClockSkew: -time.Hour, Now: func() time.Time { return now }})
	token := signJWT(t, "default", secret, map[string]any{"exp": now.Add(time.Minute).Unix(), "iat": now.Unix()})
	if _, err := verifier.Verify(token); err != nil {
		t.Fatalf("valid token rejected with negative skew: %v", err)
	}
}

func TestJWTVerifierRejectsNonCanonicalSignatureEncoding(t *testing.T) {
	now := time.Now()
	secret := []byte("0123456789abcdef0123456789abcdef")
	verifier := NewJWTVerifier(secret)
	token := signJWT(t, "default", secret, map[string]any{"exp": now.Add(time.Hour).Unix()})
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	last := strings.IndexByte(alphabet, token[len(token)-1])
	// 32 signature bytes use 43 base64 characters; the final character carries
	// two unused low bits. Flipping them must not yield another valid token.
	for bits := 1; bits < 4; bits++ {
		variant := token[:len(token)-1] + string(alphabet[last^bits])
		if _, err := verifier.Verify(variant); err == nil {
			t.Fatalf("non-canonical signature encoding accepted (bits=%d)", bits)
		}
	}
}

func TestJWTVerifierRevokedAndUnknownKeys(t *testing.T) {
	now := time.Now()
	secret := []byte("0123456789abcdef0123456789abcdef")
	verifier := NewJWTVerifier(secret)
	verifier.Rotate("k2", []byte("abcdefghijklmnopqrstuvwxyz012345"))
	token := signJWT(t, "k2", []byte("abcdefghijklmnopqrstuvwxyz012345"), map[string]any{"exp": now.Add(time.Hour).Unix()})
	if _, err := verifier.Verify(token); err != nil {
		t.Fatal(err)
	}
	// A token signed with the default key but claiming kid=k2 must fail.
	if _, err := verifier.Verify(signJWT(t, "k2", secret, map[string]any{"exp": now.Add(time.Hour).Unix()})); !errors.Is(err, ErrJWTInvalid) {
		t.Fatalf("cross-key err = %v", err)
	}
	verifier.RevokeKey("k2")
	if _, err := verifier.Verify(token); !errors.Is(err, ErrJWTSigningKey) {
		t.Fatalf("revoked key err = %v", err)
	}
	if _, err := verifier.Verify(signJWT(t, "unknown", secret, map[string]any{"exp": now.Add(time.Hour).Unix()})); !errors.Is(err, ErrJWTSigningKey) {
		t.Fatalf("unknown kid err = %v", err)
	}
}
