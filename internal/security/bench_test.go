package security

import (
	"strings"
	"testing"
	"time"
)

func BenchmarkJWTVerify(b *testing.B) {
	t := &testing.T{}
	secret := []byte("0123456789abcdef0123456789abcdef")
	verifier := NewJWTVerifierWithConfig(secret, JWTConfig{Issuer: "iss", Audiences: []string{"api"}})
	token := signJWT(t, "default", secret, map[string]any{
		"sub": "user", "tenant_id": "tenant-a", "roles": []string{"chat", "admin"},
		"iss": "iss", "aud": []string{"api"}, "exp": time.Now().Add(time.Hour).Unix(),
	})
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := verifier.Verify(token); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkAPIKeyAuthenticateParallel(b *testing.B) {
	store := NewAPIKeyStore()
	created, err := store.Create(Identity{Subject: "s", Tenant: "t", Roles: []string{"chat"}}, 0)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, ok := store.Authenticate(created.Key); !ok {
				b.Error("authentication failed")
				return
			}
		}
	})
}

func BenchmarkSanitizePrompt(b *testing.B) {
	prompt := strings.Repeat("hello world ", 1000)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = SanitizePrompt(prompt)
	}
}
