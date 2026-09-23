package api

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cortexgo/cortexgo/internal/agent"
	"github.com/cortexgo/cortexgo/internal/memory"
	"github.com/cortexgo/cortexgo/internal/provider"
	"github.com/cortexgo/cortexgo/internal/reliability"
	"github.com/cortexgo/cortexgo/internal/security"
)

func TestCORSWhitelistAndPreflight(t *testing.T) {
	s := NewServer(agent.New(provider.Echo{}, memory.NewInMemory()))
	s.CORS = CORSConfig{
		AllowedOrigins: []string{"https://app.example.com"},
		AllowedMethods: []string{http.MethodPost, http.MethodOptions},
		AllowedHeaders: []string{"Content-Type", "Authorization"},
		MaxAge:         10 * time.Minute,
	}
	h := s.Handler()

	preflight := httptest.NewRequest(http.MethodOptions, "/chat", nil)
	preflight.Header.Set("Origin", "https://app.example.com")
	preflight.Header.Set("Access-Control-Request-Method", http.MethodPost)
	preflight.Header.Set("Access-Control-Request-Headers", "content-type, authorization")
	recorder := httptest.NewRecorder()
	h.ServeHTTP(recorder, preflight)
	if recorder.Code != http.StatusNoContent || recorder.Header().Get("Access-Control-Allow-Origin") != "https://app.example.com" {
		t.Fatalf("preflight: status=%d headers=%v", recorder.Code, recorder.Header())
	}
	if recorder.Header().Get("Access-Control-Max-Age") != "600" || !strings.Contains(recorder.Header().Get("Vary"), "Origin") {
		t.Fatalf("preflight cache headers=%v", recorder.Header())
	}

	disallowed := httptest.NewRequest(http.MethodPost, "/chat", strings.NewReader(`{"input":"hello"}`))
	disallowed.Header.Set("Origin", "https://evil.example")
	recorder = httptest.NewRecorder()
	h.ServeHTTP(recorder, disallowed)
	if recorder.Code != http.StatusForbidden || recorder.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("disallowed origin: status=%d headers=%v", recorder.Code, recorder.Header())
	}

	badHeaders := httptest.NewRequest(http.MethodOptions, "/chat", nil)
	badHeaders.Header.Set("Origin", "https://app.example.com")
	badHeaders.Header.Set("Access-Control-Request-Method", http.MethodPost)
	badHeaders.Header.Set("Access-Control-Request-Headers", "X-Forbidden")
	recorder = httptest.NewRecorder()
	h.ServeHTTP(recorder, badHeaders)
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("disallowed preflight headers status=%d", recorder.Code)
	}
}

func TestSecurityHeadersAreApplied(t *testing.T) {
	s := NewServer(agent.New(provider.Echo{}, memory.NewInMemory()))
	s.SecurityHeaders.HSTS = "max-age=31536000; includeSubDomains"
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	req.TLS = &tls.ConnectionState{}
	recorder := httptest.NewRecorder()
	s.Handler().ServeHTTP(recorder, req)
	for header, want := range map[string]string{
		"X-Content-Type-Options":    "nosniff",
		"X-Frame-Options":           "DENY",
		"Referrer-Policy":           "no-referrer",
		"Permissions-Policy":        "camera=(), microphone=(), geolocation=()",
		"Strict-Transport-Security": "max-age=31536000; includeSubDomains",
	} {
		if got := recorder.Header().Get(header); got != want {
			t.Fatalf("%s=%q, want %q", header, got, want)
		}
	}
	if !strings.Contains(recorder.Header().Get("Content-Security-Policy"), "default-src 'none'") {
		t.Fatalf("CSP=%q", recorder.Header().Get("Content-Security-Policy"))
	}
}

func TestLoggerRecordsActualStatusAndMetricsErrors(t *testing.T) {
	s := NewServer(agent.New(provider.Echo{}, memory.NewInMemory()))
	s.Metrics = &Metrics{}
	var mu sync.Mutex
	statuses := make([]int, 0, 2)
	s.Logger = func(_ string, _ string, _ string, status int, _ time.Duration) {
		mu.Lock()
		statuses = append(statuses, status)
		mu.Unlock()
	}
	h := s.Handler()

	unauthorized := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/chat", strings.NewReader(`{"input":"hello"}`))
	s.Authenticate = func(*http.Request) (security.Identity, bool) { return security.Identity{}, false }
	h.ServeHTTP(unauthorized, req)
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized status = %d", unauthorized.Code)
	}

	badRequest := httptest.NewRecorder()
	s.Authenticate = nil
	h.ServeHTTP(badRequest, httptest.NewRequest(http.MethodPost, "/chat", strings.NewReader(`{}`)))
	if badRequest.Code != http.StatusBadRequest {
		t.Fatalf("bad request status = %d", badRequest.Code)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(statuses) != 2 || statuses[0] != http.StatusUnauthorized || statuses[1] != http.StatusBadRequest {
		t.Fatalf("logged statuses = %#v", statuses)
	}
	if got := s.Metrics.Errors; got != 2 {
		t.Fatalf("metrics errors = %d, want 2", got)
	}
}

func TestAuthenticationUsesORSemanticsAndDetectsInvalidMode(t *testing.T) {
	keys := security.NewAPIKeyStore()
	keys.Put("valid", security.Identity{Subject: "key-user", Tenant: "tenant-key"})
	s := NewServer(agent.New(provider.Echo{}, memory.NewInMemory()))
	s.Authenticate = func(*http.Request) (security.Identity, bool) {
		return security.Identity{}, false
	}
	s.APIKeys = keys
	h := s.Handler()
	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/chat", strings.NewReader(`{"input":"hello"}`))
	req.Header.Set("X-API-Key", "valid")
	h.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("API key should satisfy OR authentication: %d %s", recorder.Code, recorder.Body)
	}

	invalid := NewServer(agent.New(provider.Echo{}, memory.NewInMemory()))
	invalid.AuthenticationMode = "invalid"
	if err := invalid.ValidateAuthentication(); !errors.Is(err, ErrAuthenticationConfig) {
		t.Fatalf("invalid mode error = %v", err)
	}

	single := NewServer(agent.New(provider.Echo{}, memory.NewInMemory()))
	single.AuthenticationMode = "single"
	single.Authenticate = func(*http.Request) (security.Identity, bool) {
		return security.Identity{Tenant: "custom"}, true
	}
	single.APIKeys = keys
	if err := single.ValidateAuthentication(); !errors.Is(err, ErrAuthenticationConfig) {
		t.Fatalf("single mode conflict error = %v", err)
	}
}

func TestAuthenticationRejectsConflictingTenants(t *testing.T) {
	keys := security.NewAPIKeyStore()
	keys.Put("valid", security.Identity{Tenant: "tenant-key"})
	s := NewServer(agent.New(provider.Echo{}, memory.NewInMemory()))
	s.Authenticate = func(*http.Request) (security.Identity, bool) {
		return security.Identity{Tenant: "tenant-custom"}, true
	}
	s.APIKeys = keys
	h := s.Handler()
	req := httptest.NewRequest(http.MethodPost, "/chat", strings.NewReader(`{"input":"hello"}`))
	req.Header.Set("X-API-Key", "valid")
	recorder := httptest.NewRecorder()
	h.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("conflicting tenants status = %d, want 403", recorder.Code)
	}
}

func TestHealthAndChat(t *testing.T) {
	h := NewServer(agent.New(provider.Echo{}, memory.NewInMemory())).Handler()
	r := httptest.NewRecorder()
	h.ServeHTTP(r, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if r.Code != http.StatusOK || !strings.Contains(r.Body.String(), `"status":"ok"`) {
		t.Fatalf("health: %d %s", r.Code, r.Body)
	}
	r = httptest.NewRecorder()
	h.ServeHTTP(r, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"session_id":"s1","input":"hello"}`)))
	if r.Code != http.StatusOK {
		t.Fatalf("chat: %d %s", r.Code, r.Body)
	}
	var got map[string]any
	if err := json.Unmarshal(r.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["object"] != "chat.completion" {
		t.Fatalf("response=%v", got)
	}
}

func TestChatValidation(t *testing.T) {
	h := NewServer(agent.New(provider.Echo{}, memory.NewInMemory())).Handler()
	r := httptest.NewRecorder()
	h.ServeHTTP(r, httptest.NewRequest(http.MethodPost, "/chat", strings.NewReader(`{}`)))
	if r.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", r.Code, r.Body)
	}
}

func TestHTTPErrorsAreSanitizedAndDetailedErrorsAreLogged(t *testing.T) {
	detail := "Authorization: Bearer secret-token postgres://user:pass@db/app /private/config"
	tests := []struct {
		name    string
		err     error
		status  int
		code    string
		message string
	}{
		{
			name:    "provider",
			err:     &provider.Error{Op: "chat", Status: http.StatusUnauthorized, Kind: provider.ErrorClient, Err: errors.New(detail)},
			status:  http.StatusBadGateway,
			code:    "provider_rejected",
			message: "model provider rejected the request",
		},
		{
			name:    "unknown",
			err:     errors.New(detail),
			status:  http.StatusInternalServerError,
			code:    "internal_error",
			message: "internal server error",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s := NewServer(agent.New(sensitiveModel{err: test.err}, memory.NewInMemory()))
			var logged error
			s.ErrorLogger = func(_, _, _ string, err error) { logged = err }
			recorder := httptest.NewRecorder()
			s.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/chat", strings.NewReader(`{"input":"hello"}`)))
			if recorder.Code != test.status {
				t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body)
			}
			var response errorResponse
			if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if response.Error.Code != test.code || response.Error.Message != test.message {
				t.Fatalf("response error = %#v", response.Error)
			}
			if strings.Contains(recorder.Body.String(), detail) || strings.Contains(recorder.Body.String(), "secret-token") || strings.Contains(recorder.Body.String(), "postgres://") {
				t.Fatalf("response leaked internal detail: %s", recorder.Body)
			}
			if logged == nil || !strings.Contains(logged.Error(), detail) {
				t.Fatalf("internal error was not logged: %v", logged)
			}
		})
	}
}

func TestStreamingErrorsAreSanitized(t *testing.T) {
	detail := "Authorization: Bearer stream-secret /private/provider"
	s := NewServer(agent.New(sensitiveModel{err: &provider.Error{Op: "stream", Kind: provider.ErrorServer, Err: errors.New(detail)}}, memory.NewInMemory()))
	recorder := httptest.NewRecorder()
	s.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/chat", strings.NewReader(`{"input":"hello","stream":true}`)))
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), `"code":"provider_unavailable"`) {
		t.Fatalf("stream response: %d %s", recorder.Code, recorder.Body)
	}
	if strings.Contains(recorder.Body.String(), detail) || strings.Contains(recorder.Body.String(), "stream-secret") || strings.Contains(recorder.Body.String(), "/private/provider") {
		t.Fatalf("stream response leaked internal detail: %s", recorder.Body)
	}
}

func TestTenantRBACAndRateLimit(t *testing.T) {
	s := NewServer(agent.New(provider.Echo{}, memory.NewInMemory()))
	s.ResolveTenant = HeaderTenantResolver
	s.Limiter = NewSlidingWindowLimiter(1, time.Minute)
	h := s.Handler()
	request := func() *httptest.ResponseRecorder {
		r := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/chat", strings.NewReader(`{"input":"hello"}`))
		req.Header.Set("X-Tenant-ID", "acme")
		h.ServeHTTP(r, req)
		return r
	}
	if r := request(); r.Code != http.StatusOK {
		t.Fatalf("allowed request: %d %s", r.Code, r.Body)
	}
	if r := request(); r.Code != http.StatusTooManyRequests || r.Header().Get("Retry-After") == "" {
		t.Fatalf("limited request: %d headers=%v", r.Code, r.Header())
	}
}

func TestUnifiedAdmissionReturnsRecognizableBudgetError(t *testing.T) {
	s := NewServer(agent.New(provider.Echo{}, memory.NewInMemory()))
	s.Admission = reliability.NewAdmissionController(nil, reliability.AdmissionLimit{MaxTokens: 5})
	s.AdmissionEstimator = func(_, _ string) (int, float64) { return 6, 0 }
	recorder := httptest.NewRecorder()
	s.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/chat", strings.NewReader(`{"input":"hello"}`)))
	if recorder.Code != http.StatusTooManyRequests {
		t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body)
	}
	var response errorResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Error.Code != "token_budget_exceeded" || recorder.Header().Get("Retry-After") == "" {
		t.Fatalf("response=%#v headers=%v", response, recorder.Header())
	}
}

func TestUnifiedAdmissionRetainsEstimateWhenProviderOmitsUsage(t *testing.T) {
	s := NewServer(agent.New(provider.Echo{}, memory.NewInMemory()))
	s.Admission = reliability.NewAdmissionController(nil, reliability.AdmissionLimit{MaxTokens: 7})
	s.AdmissionEstimator = func(_, _ string) (int, float64) { return 4, 0 }
	h := s.Handler()

	first := httptest.NewRecorder()
	h.ServeHTTP(first, httptest.NewRequest(http.MethodPost, "/chat", strings.NewReader(`{"input":"first"}`)))
	if first.Code != http.StatusOK {
		t.Fatalf("first request: status=%d body=%s", first.Code, first.Body)
	}
	second := httptest.NewRecorder()
	h.ServeHTTP(second, httptest.NewRequest(http.MethodPost, "/chat", strings.NewReader(`{"input":"second"}`)))
	if second.Code != http.StatusTooManyRequests || !strings.Contains(second.Body.String(), `"code":"token_budget_exceeded"`) {
		t.Fatalf("second request: status=%d body=%s", second.Code, second.Body)
	}
}

type sensitiveModel struct{ err error }

func (m sensitiveModel) Chat(context.Context, []provider.Message) (provider.ChatResult, error) {
	return provider.ChatResult{}, m.err
}
