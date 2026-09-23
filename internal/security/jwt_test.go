package security

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func TestJWTVerifierValidatesIssuerAudienceAndNotBefore(t *testing.T) {
	now := time.Date(2026, time.September, 23, 12, 0, 0, 0, time.UTC)
	secret := []byte("0123456789abcdef0123456789abcdef")
	verifier := NewJWTVerifierWithConfig(secret, JWTConfig{
		Issuer: "https://issuer.example", Audiences: []string{"cortexgo-api"},
		ClockSkew: 30 * time.Second, Now: func() time.Time { return now },
	})
	claims := map[string]any{
		"sub": "user", "tenant_id": "tenant-a", "roles": []string{"chat"},
		"iss": "https://issuer.example", "aud": []string{"other", "cortexgo-api"},
		"nbf": now.Add(20 * time.Second).Unix(), "exp": now.Add(time.Hour).Unix(),
	}
	identity, err := verifier.Verify(signJWT(t, "default", secret, claims))
	if err != nil || identity.Subject != "user" || identity.Tenant != "tenant-a" {
		t.Fatalf("identity=%#v err=%v", identity, err)
	}

	claims["iss"] = "https://wrong.example"
	if _, err := verifier.Verify(signJWT(t, "default", secret, claims)); !errors.Is(err, ErrJWTIssuerMismatch) {
		t.Fatalf("issuer error = %v", err)
	}
	claims["iss"] = "https://issuer.example"
	claims["aud"] = "wrong-api"
	if _, err := verifier.Verify(signJWT(t, "default", secret, claims)); !errors.Is(err, ErrJWTAudienceMismatch) {
		t.Fatalf("audience error = %v", err)
	}
	claims["aud"] = "cortexgo-api"
	claims["nbf"] = now.Add(31 * time.Second).Unix()
	if _, err := verifier.Verify(signJWT(t, "default", secret, claims)); !errors.Is(err, ErrJWTNotYetValid) {
		t.Fatalf("nbf error = %v", err)
	}
}

func TestJWTVerifierExpirationUsesClockSkew(t *testing.T) {
	now := time.Date(2026, time.September, 23, 12, 0, 0, 0, time.UTC)
	secret := []byte("0123456789abcdef0123456789abcdef")
	verifier := NewJWTVerifierWithConfig(secret, JWTConfig{ClockSkew: 30 * time.Second, Now: func() time.Time { return now }})
	claims := map[string]any{"exp": now.Add(-20 * time.Second).Unix()}
	if _, err := verifier.Verify(signJWT(t, "default", secret, claims)); err != nil {
		t.Fatalf("token within clock skew rejected: %v", err)
	}
	claims["exp"] = now.Add(-31 * time.Second).Unix()
	if _, err := verifier.Verify(signJWT(t, "default", secret, claims)); !errors.Is(err, ErrJWTExpired) {
		t.Fatalf("expiration error = %v", err)
	}
}

func TestJWTVerifierRotationWindow(t *testing.T) {
	now := time.Date(2026, time.September, 23, 12, 0, 0, 0, time.UTC)
	oldSecret := []byte("old-secret-012345678901234567890")
	newSecret := []byte("new-secret-012345678901234567890")
	verifier := NewJWTVerifierWithConfig(oldSecret, JWTConfig{
		RotationWindow: 5 * time.Minute, Now: func() time.Time { return now },
	})
	oldToken := signJWT(t, "default", oldSecret, map[string]any{"exp": now.Add(time.Hour).Unix()})
	verifier.Rotate("next", newSecret)
	newToken := signJWT(t, "next", newSecret, map[string]any{"exp": now.Add(time.Hour).Unix()})
	if _, err := verifier.Verify(oldToken); err != nil {
		t.Fatalf("old key rejected during overlap: %v", err)
	}
	if _, err := verifier.Verify(newToken); err != nil {
		t.Fatalf("new key rejected: %v", err)
	}
	now = now.Add(5 * time.Minute)
	if _, err := verifier.Verify(oldToken); !errors.Is(err, ErrJWTSigningKey) {
		t.Fatalf("retired key error = %v", err)
	}
	if _, err := verifier.Verify(newToken); err != nil {
		t.Fatalf("new key expired with old key: %v", err)
	}
}

func signJWT(t *testing.T, kid string, secret []byte, claims map[string]any) string {
	t.Helper()
	header, err := json.Marshal(map[string]any{"alg": "HS256", "typ": "JWT", "kid": kid})
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	encodedHeader := base64.RawURLEncoding.EncodeToString(header)
	encodedPayload := base64.RawURLEncoding.EncodeToString(payload)
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(encodedHeader + "." + encodedPayload))
	return encodedHeader + "." + encodedPayload + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}
