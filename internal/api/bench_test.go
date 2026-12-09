package api

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/cortexgo/cortexgo/internal/agent"
	"github.com/cortexgo/cortexgo/internal/memory"
	"github.com/cortexgo/cortexgo/internal/provider"
	"github.com/cortexgo/cortexgo/internal/reliability"
	"github.com/cortexgo/cortexgo/internal/security"
)

func benchJWT(secret []byte, claims map[string]any) string {
	header, _ := json.Marshal(map[string]any{"alg": "HS256", "typ": "JWT", "kid": "default"})
	payload, _ := json.Marshal(claims)
	input := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(payload)
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(input))
	return input + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func benchServer(b *testing.B) (*Server, string, string) {
	b.Helper()
	s := NewServer(agent.New(provider.Echo{}, memory.NewInMemory()))
	s.APIKeys = security.NewAPIKeyStore()
	created, err := s.APIKeys.Create(security.Identity{Subject: "u", Tenant: "acme", Roles: []string{"chat"}}, 0)
	if err != nil {
		b.Fatal(err)
	}
	secret := []byte("0123456789abcdef0123456789abcdef")
	s.JWT = security.NewJWTVerifier(secret)
	rbac := NewRBAC()
	rbac.Grant("chat", "chat")
	s.Authorizer = rbac
	s.Admission = reliability.NewAdmissionController(nil, reliability.AdmissionLimit{MaxConcurrent: 1 << 20, MaxTokens: 1 << 50})
	token := benchJWT(secret, map[string]any{"sub": "u", "tenant_id": "acme", "roles": []string{"chat"}, "exp": time.Now().Add(time.Hour).Unix()})
	return s, created.Key, token
}

// BenchmarkAuthMiddlewareAPIKey measures the full middleware chain for an
// authenticated, authorized request that does no model work.
func BenchmarkAuthMiddlewareAPIKey(b *testing.B) {
	s, key, _ := benchServer(b)
	h := s.Handler()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodGet, "/openapi.json", nil)
		req.Header.Set("X-API-Key", key)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("status=%d", rec.Code)
		}
	}
}

func BenchmarkAuthMiddlewareJWT(b *testing.B) {
	s, _, token := benchServer(b)
	h := s.Handler()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodGet, "/openapi.json", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("status=%d", rec.Code)
		}
	}
}
