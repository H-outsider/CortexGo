// Package api exposes the HTTP interface for CortexGo agents.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/cortexgo/cortexgo/internal/agent"
	"github.com/cortexgo/cortexgo/internal/apperror"
	"github.com/cortexgo/cortexgo/internal/provider"
	"github.com/cortexgo/cortexgo/internal/reliability"
	"github.com/cortexgo/cortexgo/internal/security"
	tenantctx "github.com/cortexgo/cortexgo/internal/tenant"
)

type Server struct {
	Agent         *agent.Agent
	MaxBodyBytes  int64
	ResolveTenant TenantResolver
	Authorizer    Authorizer
	Authenticate  func(*http.Request) (security.Identity, bool)
	Limiter       *SlidingWindowLimiter
	// Admission replaces the legacy Limiter with atomic per-tenant request,
	// concurrency, token, and cost controls.
	Admission *reliability.AdmissionController
	// AdmissionEstimator reserves expected usage before invoking the model.
	// When nil, CortexGo estimates input tokens and reserves no cost.
	AdmissionEstimator func(model, input string) (tokens int, costUSD float64)
	// AdmissionCost calculates actual cost from provider usage during settlement.
	AdmissionCost func(model string, usage provider.Usage) float64
	APIKeys       *security.APIKeyStore
	JWT           *security.JWTVerifier
	// AuthenticationMode controls the configured authenticators. Empty and
	// "or" mean any authenticator may succeed; "single" requires exactly one.
	AuthenticationMode string
	CORS               CORSConfig
	SecurityHeaders    SecurityHeadersConfig
	Metrics            *Metrics
	Logger             func(requestID, method, path string, status int, duration time.Duration)
	ErrorLogger        func(requestID, method, path string, err error)
}

type errorResponse struct {
	Error errorBody `json:"error"`
}

type errorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

var ErrAuthenticationConfig = errors.New("api: invalid authentication configuration")

// ValidateAuthentication checks the configured authentication chain. The
// default semantics are OR: any configured authenticator may authenticate a
// request. This method can be called during application startup.
func (s *Server) ValidateAuthentication() error {
	if s == nil {
		return fmt.Errorf("%w: server is nil", ErrAuthenticationConfig)
	}
	mode := s.AuthenticationMode
	if mode == "" {
		mode = "or"
	}
	if mode != "or" && mode != "single" {
		return fmt.Errorf("%w: unsupported authentication mode %q", ErrAuthenticationConfig, mode)
	}
	if mode == "single" {
		configured := 0
		if s.Authenticate != nil {
			configured++
		}
		if s.APIKeys != nil {
			configured++
		}
		if s.JWT != nil {
			configured++
		}
		if configured > 1 {
			return fmt.Errorf("%w: single mode requires exactly one authenticator", ErrAuthenticationConfig)
		}
	}
	return nil
}

func (s *Server) authenticate(r *http.Request) (security.Identity, bool, bool, bool) {
	configured := s.Authenticate != nil || s.APIKeys != nil || s.JWT != nil
	if !configured {
		return security.Identity{}, false, false, false
	}
	identities := make([]security.Identity, 0, 3)
	if s.Authenticate != nil {
		if id, ok := s.Authenticate(r); ok && id.Tenant != "" {
			identities = append(identities, id)
		}
	}
	if key := r.Header.Get("X-API-Key"); key != "" && s.APIKeys != nil {
		if id, ok := s.APIKeys.Authenticate(key); ok && id.Tenant != "" {
			identities = append(identities, id)
		}
	}
	if bearer, err := security.ParseBearer(r.Header.Get("Authorization")); err == nil && s.JWT != nil {
		if id, err := s.JWT.Verify(bearer); err == nil && id.Tenant != "" {
			identities = append(identities, id)
		}
	}
	if len(identities) == 0 {
		return security.Identity{}, false, true, false
	}
	identity := identities[0]
	roles := append([]string(nil), identity.Roles...)
	for _, other := range identities[1:] {
		if other.Tenant != identity.Tenant {
			return security.Identity{}, false, true, true
		}
		roles = append(roles, other.Roles...)
	}
	identity.Roles = roles
	return identity, true, true, false
}

func NewServer(a *agent.Agent) *Server { return &Server{Agent: a, MaxBodyBytes: 1 << 20} }
func (s *Server) Handler() http.Handler {
	if err := s.ValidateAuthentication(); err != nil {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			s.writeError(w, r, apperror.Wrap(err, "configuration_error", "service configuration is invalid", http.StatusInternalServerError))
		})
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", s.health)
	mux.HandleFunc("/v1/chat/completions", s.chat)
	mux.HandleFunc("/chat", s.chat)
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) {
		if s.Metrics == nil {
			s.writeError(w, r, apperror.New("not_found", "metrics disabled", http.StatusNotFound))
			return
		}
		s.Metrics.Handler(w, r)
	})
	mux.HandleFunc("/openapi.json", openAPI)
	base := withJSON(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder := &responseRecorder{ResponseWriter: w}
		start := time.Now()
		defer func() {
			if s.Logger != nil {
				s.Logger(RequestID(r.Context()), r.Method, r.URL.Path, recorder.Status(), time.Since(start))
			}
		}()
		w = recorder
		if r.URL.Path == "/healthz" {
			mux.ServeHTTP(w, r)
			return
		}
		tenant := Tenant{ID: "default"}
		id, authenticated, authConfigured, identityConflict := s.authenticate(r)
		if identityConflict {
			s.writeError(w, r, apperror.New("tenant_mismatch", "authentication identities belong to different tenants", http.StatusForbidden))
			return
		}
		if authConfigured && !authenticated {
			s.writeError(w, r, apperror.New("unauthorized", "valid API key, JWT, or custom credentials are required", http.StatusUnauthorized))
			return
		}
		if authenticated {
			tenant = Tenant{ID: id.Tenant, Roles: id.Roles}
		}
		if s.ResolveTenant != nil {
			resolved, rok := s.ResolveTenant(r)
			if authenticated {
				if rok && resolved.ID != tenant.ID {
					s.writeError(w, r, apperror.New("tenant_mismatch", "tenant mismatch", http.StatusForbidden))
					return
				}
			} else {
				tenant = resolved
			}
			ok := true
			if !authenticated {
				ok = rok
			}
			if !ok || tenant.ID == "" {
				s.writeError(w, r, apperror.New("tenant_required", "tenant is required", http.StatusUnauthorized))
				return
			}
		}
		if s.Authorizer != nil && !s.Authorizer.Allow(tenant, "chat") {
			s.writeError(w, r, apperror.New("permission_denied", "permission denied", http.StatusForbidden))
			return
		}
		if s.Admission == nil && s.Limiter != nil {
			if ok, retry := s.Limiter.Allow(tenant.ID); !ok {
				if retry < 0 {
					retry = 0
				}
				w.Header().Set("Retry-After", fmt.Sprintf("%d", int(retry.Seconds())+1))
				s.writeError(w, r, apperror.New("rate_limited", "rate limit exceeded", http.StatusTooManyRequests))
				return
			}
		}
		r = r.WithContext(withTenant(r.Context(), tenant))
		mux.ServeHTTP(w, r)
	}))
	base = corsMiddleware(s.CORS, base)
	base = requestMiddleware(base)
	base = securityHeadersMiddleware(s.SecurityHeaders, base)
	base = gzipMiddleware(base)
	if s.Metrics != nil {
		base = s.Metrics.middleware(base)
	}
	return base
}

func withJSON(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if r.URL.Path != "/healthz" {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
		}
		next.ServeHTTP(w, r)
	})
}
func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.writeError(w, r, apperror.New("method_not_allowed", "method not allowed", http.StatusMethodNotAllowed))
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

type chatRequest struct {
	SessionID string `json:"session_id"`
	Input     string `json:"input"`
	Stream    bool   `json:"stream"`
	Model     string `json:"model"`
	Messages  []struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	} `json:"messages"`
}

func (s *Server) chat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.writeError(w, r, apperror.New("method_not_allowed", "method not allowed", http.StatusMethodNotAllowed))
		return
	}
	if s.Agent == nil {
		s.writeError(w, r, apperror.New("service_unavailable", "agent is not configured", http.StatusServiceUnavailable))
		return
	}
	limit := s.MaxBodyBytes
	if limit <= 0 {
		limit = 1 << 20
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	defer r.Body.Close()
	var req chatRequest
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(&req); err != nil {
		var maxBytesErr *http.MaxBytesError
		switch {
		case errors.As(err, &maxBytesErr):
			s.writeError(w, r, apperror.Wrap(err, "request_too_large", "request body is too large", http.StatusRequestEntityTooLarge))
		case errors.Is(err, io.EOF):
			s.writeError(w, r, apperror.Wrap(err, "invalid_request", "request body is required", http.StatusBadRequest))
		default:
			s.writeError(w, r, apperror.Wrap(err, "invalid_request", "invalid JSON request body", http.StatusBadRequest))
		}
		return
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		s.writeError(w, r, apperror.Wrap(err, "invalid_request", "request must contain exactly one JSON object", http.StatusBadRequest))
		return
	}
	req.Input = security.SanitizePrompt(req.Input)
	if strings.TrimSpace(req.Input) == "" {
		for i := len(req.Messages) - 1; i >= 0; i-- {
			if req.Messages[i].Role == "user" {
				req.Input = req.Messages[i].Content
				break
			}
		}
	}
	req.Input = security.SanitizePrompt(req.Input)
	if strings.TrimSpace(req.Input) == "" {
		s.writeError(w, r, apperror.New("invalid_request", "input or a user message is required", http.StatusBadRequest))
		return
	}
	if req.SessionID == "" {
		req.SessionID = "default"
	}
	if tenant, ok := TenantFromContext(r.Context()); ok {
		r = r.WithContext(tenantctx.WithID(r.Context(), tenant.ID))
	}
	permit, err := s.acquireAdmission(r, req)
	if err != nil {
		s.writeAdmissionError(w, r, err)
		return
	}
	if req.Stream {
		s.stream(w, r, req, permit)
		return
	}
	result, err := s.Agent.ChatWithResult(r.Context(), req.SessionID, req.Input)
	if err != nil {
		_ = permit.Settle(0, 0)
		s.writeError(w, r, err)
		return
	}
	if err := s.settleAdmission(permit, req.Model, result); err != nil {
		s.writeAdmissionError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, completionResponse(req.Model, result, req.Input))
}

func (s *Server) acquireAdmission(r *http.Request, req chatRequest) (*reliability.AdmissionPermit, error) {
	if s.Admission == nil {
		return nil, nil
	}
	tenantID := "default"
	if tenant, ok := TenantFromContext(r.Context()); ok && tenant.ID != "" {
		tenantID = tenant.ID
	}
	tokens, cost := 0, 0.0
	if s.AdmissionEstimator != nil {
		tokens, cost = s.AdmissionEstimator(req.Model, req.Input)
	} else if req.Input != "" {
		// This conservative dependency-free fallback estimates only input usage.
		// Production deployments should reserve expected output via AdmissionEstimator.
		tokens = (len([]rune(req.Input)) + 3) / 4
	}
	return s.Admission.Acquire(r.Context(), reliability.AdmissionRequest{
		Tenant: tenantID, EstimatedTokens: tokens, EstimatedCostUSD: cost,
	})
}

func (s *Server) settleAdmission(permit *reliability.AdmissionPermit, model string, result agent.ChatResult) error {
	if permit == nil {
		return nil
	}
	reservedTokens, reservedCost := permit.ReservedUsage()
	tokens := result.Usage.TotalTokens
	if tokens == 0 {
		tokens = result.Usage.PromptTokens + result.Usage.CompletionTokens
	}
	if tokens == 0 {
		tokens = reservedTokens
	}
	cost := reservedCost
	if s.AdmissionCost != nil {
		if model == "" {
			model = result.Model
		}
		cost = s.AdmissionCost(model, result.Usage)
	}
	return permit.Settle(tokens, cost)
}

func (s *Server) writeAdmissionError(w http.ResponseWriter, r *http.Request, err error) {
	var admissionErr *reliability.AdmissionError
	if errors.As(err, &admissionErr) && admissionErr.RetryAfter > 0 {
		w.Header().Set("Retry-After", fmt.Sprintf("%d", int(admissionErr.RetryAfter.Seconds())+1))
	}
	s.writeError(w, r, err)
}

func completionResponse(model string, result agent.ChatResult, input string) map[string]any {
	if model == "" {
		model = result.Model
	}
	if model == "" {
		model = "cortexgo"
	}
	return map[string]any{"id": fmt.Sprintf("chatcmpl-%d", time.Now().UnixNano()), "object": "chat.completion", "created": time.Now().Unix(), "model": model, "choices": []any{map[string]any{"index": 0, "message": map[string]string{"role": "assistant", "content": result.Content}, "finish_reason": result.FinishReason}}, "usage": result.Usage}
}
func (s *Server) stream(w http.ResponseWriter, r *http.Request, req chatRequest, permit *reliability.AdmissionPermit) {
	fl, ok := w.(http.Flusher)
	if !ok {
		_ = permit.Settle(0, 0)
		s.writeError(w, r, apperror.New("streaming_unsupported", "streaming unsupported", http.StatusInternalServerError))
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	enc := func(v any) error {
		if err := r.Context().Err(); err != nil {
			return err
		}
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
			return err
		}
		fl.Flush()
		return r.Context().Err()
	}
	result, err := s.Agent.ChatStreamWithResult(r.Context(), req.SessionID, req.Input, func(delta string) error {
		return enc(map[string]any{"choices": []any{map[string]any{"delta": map[string]string{"content": delta}, "index": 0}}})
	})
	if err != nil {
		_ = permit.Settle(0, 0)
		if r.Context().Err() == nil {
			public := apperror.From(err)
			s.logInternalError(r, err, public.Status)
			_ = enc(errorResponse{Error: errorBody{Code: public.Code, Message: public.Message}})
		}
		return
	}
	if err := s.settleAdmission(permit, req.Model, result); err != nil {
		if r.Context().Err() == nil {
			public := apperror.From(err)
			_ = enc(errorResponse{Error: errorBody{Code: public.Code, Message: public.Message}})
		}
		return
	}
	if _, err := fmt.Fprint(w, "data: [DONE]\n\n"); err != nil {
		return
	}
	fl.Flush()
}
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) writeError(w http.ResponseWriter, r *http.Request, err error) {
	public := apperror.From(err)
	if public == nil {
		public = apperror.New("internal_error", "internal server error", http.StatusInternalServerError)
	}
	s.logInternalError(r, err, public.Status)
	writeJSON(w, public.Status, errorResponse{Error: errorBody{Code: public.Code, Message: public.Message}})
}

func (s *Server) logInternalError(r *http.Request, err error, status int) {
	if s.ErrorLogger == nil || err == nil || status < http.StatusInternalServerError {
		return
	}
	requestID, method, path := "", "", ""
	if r != nil {
		requestID = RequestID(r.Context())
		method = r.Method
		path = r.URL.Path
	}
	s.ErrorLogger(requestID, method, path, err)
}

// Serve starts the server and returns when ctx is cancelled or the server fails.
func Serve(ctx context.Context, srv *http.Server) error {
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	select {
	case err := <-errc:
		if err == http.ErrServerClosed {
			return nil
		}
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	}
}

// ServeTLS starts an HTTPS server and shuts it down when ctx is cancelled.
func ServeTLS(ctx context.Context, srv *http.Server, certFile, keyFile string) error {
	errC := make(chan error, 1)
	go func() { errC <- srv.ListenAndServeTLS(certFile, keyFile) }()
	select {
	case err := <-errC:
		if err == http.ErrServerClosed {
			return nil
		}
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return srv.Shutdown(shutdown)
	}
}
