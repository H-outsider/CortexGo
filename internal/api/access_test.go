package api

import (
	"compress/gzip"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cortexgo/cortexgo/internal/agent"
	"github.com/cortexgo/cortexgo/internal/memory"
	"github.com/cortexgo/cortexgo/internal/provider"
	"github.com/cortexgo/cortexgo/internal/security"
	tenantctx "github.com/cortexgo/cortexgo/internal/tenant"
)

const testJWTSecret = "0123456789abcdef0123456789abcdef"

func testJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	header, _ := json.Marshal(map[string]any{"alg": "HS256", "typ": "JWT", "kid": "default"})
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	input := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(payload)
	mac := hmac.New(sha256.New, []byte(testJWTSecret))
	_, _ = mac.Write([]byte(input))
	return input + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func newEchoServer() *Server { return NewServer(agent.New(provider.Echo{}, memory.NewInMemory())) }

func do(h http.Handler, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, reader)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestSlidingWindowLimiterForgetsIdleKeys(t *testing.T) {
	l := NewSlidingWindowLimiter(5, time.Millisecond)
	for i := 0; i < 5000; i++ {
		l.Allow(fmt.Sprintf("tenant-%d", i))
	}
	time.Sleep(5 * time.Millisecond)
	if ok, _ := l.Allow("active"); !ok {
		t.Fatal("active key rejected")
	}
	l.mu.Lock()
	retained := len(l.hits)
	l.mu.Unlock()
	if retained > 1 {
		t.Fatalf("limiter retained %d idle keys", retained)
	}
}

func TestSlidingWindowLimiterDefaultsAndRetry(t *testing.T) {
	l := NewSlidingWindowLimiter(0, 0)
	if l.limit != 1 || l.window != time.Minute {
		t.Fatalf("defaults = %d %v", l.limit, l.window)
	}
	if ok, _ := l.Allow("k"); !ok {
		t.Fatal("first request rejected")
	}
	ok, retry := l.Allow("k")
	if ok || retry <= 0 || retry > time.Minute {
		t.Fatalf("ok=%v retry=%v", ok, retry)
	}
	if ok, _ := l.Allow("other"); !ok {
		t.Fatal("keys are not independent")
	}
}

func TestJWTAuthenticationAndRoleMerging(t *testing.T) {
	keys := security.NewAPIKeyStore()
	keys.Put("key-acme", security.Identity{Tenant: "acme", Roles: []string{"reader"}})
	keys.Put("key-other", security.Identity{Tenant: "other", Roles: []string{"chat"}})
	s := newEchoServer()
	s.APIKeys = keys
	s.JWT = security.NewJWTVerifier([]byte(testJWTSecret))
	rbac := NewRBAC()
	rbac.Grant("chat", "chat")
	s.Authorizer = rbac
	h := s.Handler()
	exp := time.Now().Add(time.Hour).Unix()
	chatToken := testJWT(t, map[string]any{"tenant_id": "acme", "roles": []string{"chat"}, "exp": exp})
	body := `{"input":"hello"}`

	if rec := do(h, http.MethodPost, "/chat", body, map[string]string{"Authorization": "Bearer " + chatToken}); rec.Code != http.StatusOK {
		t.Fatalf("JWT chat: %d %s", rec.Code, rec.Body)
	}
	if rec := do(h, http.MethodPost, "/chat", body, map[string]string{"X-API-Key": "key-acme"}); rec.Code != http.StatusForbidden {
		t.Fatalf("reader-only key should be denied: %d", rec.Code)
	}
	// Same tenant: roles are combined.
	if rec := do(h, http.MethodPost, "/chat", body, map[string]string{"X-API-Key": "key-acme", "Authorization": "Bearer " + chatToken}); rec.Code != http.StatusOK {
		t.Fatalf("merged roles: %d %s", rec.Code, rec.Body)
	}
	// A valid credential for another tenant must not be combined.
	if rec := do(h, http.MethodPost, "/chat", body, map[string]string{"X-API-Key": "key-other", "Authorization": "Bearer " + chatToken}); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-tenant credentials: %d", rec.Code)
	}
	for name, headers := range map[string]map[string]string{
		"no credentials":  {},
		"expired JWT":     {"Authorization": "Bearer " + testJWT(t, map[string]any{"tenant_id": "acme", "exp": time.Now().Add(-time.Hour).Unix()})},
		"JWT w/o tenant":  {"Authorization": "Bearer " + testJWT(t, map[string]any{"roles": []string{"chat"}, "exp": exp})},
		"garbage bearer":  {"Authorization": "Bearer abc.def.ghi"},
		"basic auth":      {"Authorization": "Basic dXNlcjpwYXNz"},
		"unknown API key": {"X-API-Key": "nope"},
	} {
		if rec := do(h, http.MethodPost, "/chat", body, headers); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: status=%d", name, rec.Code)
		}
	}
}

func TestTenantHeaderCannotOverrideAuthenticatedTenant(t *testing.T) {
	keys := security.NewAPIKeyStore()
	keys.Put("key", security.Identity{Tenant: "acme"})
	s := newEchoServer()
	s.APIKeys = keys
	s.ResolveTenant = HeaderTenantResolver
	var seen string
	s.Agent = agent.New(tenantEchoModel{seen: &seen}, memory.NewInMemory())
	h := s.Handler()
	if rec := do(h, http.MethodPost, "/chat", `{"input":"x"}`, map[string]string{"X-API-Key": "key", "X-Tenant-ID": "victim"}); rec.Code != http.StatusForbidden {
		t.Fatalf("tenant override: %d", rec.Code)
	}
	if rec := do(h, http.MethodPost, "/chat", `{"input":"x"}`, map[string]string{"X-API-Key": "key", "X-Tenant-ID": "acme"}); rec.Code != http.StatusOK || seen != "acme" {
		t.Fatalf("matching tenant: %d seen=%q", rec.Code, seen)
	}
	if rec := do(h, http.MethodPost, "/chat", `{"input":"x"}`, map[string]string{"X-API-Key": "key"}); rec.Code != http.StatusOK {
		t.Fatalf("no header: %d", rec.Code)
	}

	anon := newEchoServer()
	anon.ResolveTenant = HeaderTenantResolver
	if rec := do(anon.Handler(), http.MethodPost, "/chat", `{"input":"x"}`, map[string]string{"X-Tenant-ID": "  "}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("blank tenant header: %d", rec.Code)
	}
}

type tenantEchoModel struct{ seen *string }

func (m tenantEchoModel) Chat(ctx context.Context, _ []provider.Message) (provider.ChatResult, error) {
	*m.seen = tenantctx.ID(ctx)
	return provider.ChatResult{Content: "ok"}, nil
}

func TestChatRequestValidation(t *testing.T) {
	s := newEchoServer()
	s.MaxBodyBytes = 64
	h := s.Handler()
	cases := []struct {
		name, method, body string
		status             int
		code               string
	}{
		{"wrong method", http.MethodGet, "", http.StatusMethodNotAllowed, "method_not_allowed"},
		{"empty body", http.MethodPost, "", http.StatusBadRequest, "invalid_request"},
		{"invalid json", http.MethodPost, "{", http.StatusBadRequest, "invalid_request"},
		{"trailing object", http.MethodPost, `{"input":"a"}{"input":"b"}`, http.StatusBadRequest, "invalid_request"},
		{"too large", http.MethodPost, `{"input":"` + strings.Repeat("a", 100) + `"}`, http.StatusRequestEntityTooLarge, "request_too_large"},
		{"only assistant message", http.MethodPost, `{"messages":[{"role":"assistant","content":"x"}]}`, http.StatusBadRequest, "invalid_request"},
		{"nul only", http.MethodPost, `{"input":"\u0000"}`, http.StatusBadRequest, "invalid_request"},
	}
	for _, tc := range cases {
		rec := do(h, tc.method, "/chat", tc.body, nil)
		if rec.Code != tc.status || !strings.Contains(rec.Body.String(), `"code":"`+tc.code+`"`) {
			t.Errorf("%s: %d %s", tc.name, rec.Code, rec.Body)
		}
	}
	rec := do(h, http.MethodPost, "/v1/chat/completions", `{"messages":[{"role":"user","content":"hi"}]}`, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"object":"chat.completion"`) {
		t.Fatalf("messages fallback: %d %s", rec.Code, rec.Body)
	}

	noAgent := &Server{}
	if rec := do(noAgent.Handler(), http.MethodPost, "/chat", `{"input":"x"}`, nil); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("nil agent: %d", rec.Code)
	}
}

func TestAuxiliaryEndpoints(t *testing.T) {
	s := newEchoServer()
	h := s.Handler()
	if rec := do(h, http.MethodGet, "/openapi.json", "", nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"openapi":"3.0.3"`) {
		t.Fatalf("openapi: %d %s", rec.Code, rec.Body)
	}
	if rec := do(h, http.MethodPost, "/openapi.json", "", nil); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("openapi POST: %d", rec.Code)
	}
	if rec := do(h, http.MethodPost, "/healthz", "", nil); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("health POST: %d", rec.Code)
	}
	if rec := do(h, http.MethodGet, "/metrics", "", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("metrics disabled: %d", rec.Code)
	}
	s.Metrics = &Metrics{}
	h = s.Handler()
	do(h, http.MethodGet, "/healthz", "", nil)
	if rec := do(h, http.MethodGet, "/metrics", "", nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "cortexgo_http_requests_total 2") {
		t.Fatalf("metrics: %d %s", rec.Code, rec.Body)
	}

	bad := newEchoServer()
	bad.AuthenticationMode = "xor"
	if rec := do(bad.Handler(), http.MethodGet, "/healthz", "", nil); rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "xor") {
		t.Fatalf("invalid config: %d %s", rec.Code, rec.Body)
	}
	var nilServer *Server
	if err := nilServer.ValidateAuthentication(); err == nil {
		t.Fatal("nil server validated")
	}
}

func TestCORSNeverReflectsOriginForWildcardWithCredentials(t *testing.T) {
	s := newEchoServer()
	s.CORS = CORSConfig{AllowedOrigins: []string{"*"}, AllowCredentials: true}
	rec := do(s.Handler(), http.MethodGet, "/healthz", "", map[string]string{"Origin": "https://evil.example"})
	if rec.Header().Get("Access-Control-Allow-Origin") != "" || rec.Header().Get("Access-Control-Allow-Credentials") != "" {
		t.Fatalf("wildcard+credentials reflected origin: %v", rec.Header())
	}

	s.CORS = CORSConfig{AllowedOrigins: []string{"*"}}
	rec = do(s.Handler(), http.MethodGet, "/healthz", "", map[string]string{"Origin": "https://any.example"})
	if rec.Header().Get("Access-Control-Allow-Origin") != "*" || rec.Header().Get("Access-Control-Allow-Credentials") != "" {
		t.Fatalf("wildcard: %v", rec.Header())
	}

	s.CORS = CORSConfig{AllowedOrigins: []string{"https://app.example"}, AllowCredentials: true}
	h := s.Handler()
	for _, origin := range []string{"https://app.example.evil", "http://app.example", "https://APP.example", "null"} {
		if rec := do(h, http.MethodGet, "/healthz", "", map[string]string{"Origin": origin}); rec.Code != http.StatusForbidden || rec.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Errorf("origin %q allowed: %d %v", origin, rec.Code, rec.Header())
		}
	}
	rec = do(h, http.MethodOptions, "/chat", "", map[string]string{"Origin": "https://app.example", "Access-Control-Request-Method": "DELETE"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("disallowed preflight method: %d", rec.Code)
	}
}

func TestRequestIDSanitizationAndGzip(t *testing.T) {
	h := newEchoServer().Handler()
	rec := do(h, http.MethodGet, "/healthz", "", map[string]string{"X-Request-ID": "abc-123"})
	if rec.Header().Get("X-Request-ID") != "abc-123" || rec.Header().Get("X-Trace-ID") != "abc-123" {
		t.Fatalf("request id: %v", rec.Header())
	}
	for _, bad := range []string{"has space", strings.Repeat("a", 129)} {
		rec = do(h, http.MethodGet, "/healthz", "", map[string]string{"X-Request-ID": bad})
		if got := rec.Header().Get("X-Request-ID"); got == bad || len(got) != 32 {
			t.Fatalf("untrusted request id kept: %q", got)
		}
	}

	rec = do(h, http.MethodGet, "/healthz", "", map[string]string{"Accept-Encoding": "gzip"})
	if rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("gzip not applied: %v", rec.Header())
	}
	zr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(zr)
	if !strings.Contains(string(body), `"status":"ok"`) {
		t.Fatalf("gzip body = %q", body)
	}
	rec = do(h, http.MethodGet, "/healthz", "", map[string]string{"Accept-Encoding": "gzip;q=0, br"})
	if rec.Header().Get("Content-Encoding") != "" {
		t.Fatal("gzip applied despite q=0")
	}
}

func TestStreamingSuccessWritesDone(t *testing.T) {
	h := newEchoServer().Handler()
	rec := do(h, http.MethodPost, "/chat", `{"input":"hello","stream":true}`, nil)
	if rec.Code != http.StatusOK || !strings.HasSuffix(rec.Body.String(), "data: [DONE]\n\n") || rec.Header().Get("Content-Type") != "text/event-stream" {
		t.Fatalf("stream: %d %v %q", rec.Code, rec.Header(), rec.Body)
	}
}

func TestServeShutsDownOnCancel(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skip("cannot listen:", err)
	}
	addr := listener.Addr().String()
	_ = listener.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	srv := &http.Server{Addr: addr, Handler: newEchoServer().Handler(), ReadHeaderTimeout: time.Second}
	go func() { done <- Serve(ctx, srv) }()
	deadline := time.Now().Add(2 * time.Second)
	for {
		resp, err := http.Get("http://" + addr + "/healthz")
		if err == nil {
			_ = resp.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("server did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Serve returned %v", err)
	}
	if err := Serve(context.Background(), &http.Server{Addr: "bad-address:-1"}); err == nil {
		t.Fatal("invalid address served")
	}
	if err := ServeTLS(context.Background(), &http.Server{Addr: "127.0.0.1:0"}, "missing.crt", "missing.key"); err == nil {
		t.Fatal("ServeTLS without certificates succeeded")
	}
}
