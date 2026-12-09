// Package api exposes the HTTP interface for CortexGo agents.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/cortexgo/cortexgo/internal/agent"
	"github.com/cortexgo/cortexgo/internal/apperror"
	"github.com/cortexgo/cortexgo/internal/provider"
	"github.com/cortexgo/cortexgo/internal/reliability"
	"github.com/cortexgo/cortexgo/internal/security"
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

func NewServer(a *agent.Agent) *Server { return &Server{Agent: a, MaxBodyBytes: defaultMaxBodyBytes} }

// Handler builds the HTTP handler. Middleware order, outermost first:
// metrics, gzip, security headers, request ID, CORS, JSON content type,
// access logging, then authentication/authorization (skipped for /healthz).
func (s *Server) Handler() http.Handler {
	if err := s.ValidateAuthentication(); err != nil {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			s.writeError(w, r, apperror.Wrap(err, "configuration_error", "service configuration is invalid", http.StatusInternalServerError))
		})
	}
	mux := s.routes()
	base := withJSON(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder := &responseRecorder{ResponseWriter: w}
		if s.Logger != nil {
			start := time.Now()
			defer func() {
				s.Logger(RequestID(r.Context()), r.Method, r.URL.Path, recorder.Status(), time.Since(start))
			}()
		}
		if r.URL.Path == "/healthz" {
			mux.ServeHTTP(recorder, r)
			return
		}
		tenant, ok := s.authorize(recorder, r)
		if !ok {
			return
		}
		mux.ServeHTTP(recorder, r.WithContext(withRequestTenant(r.Context(), tenant)))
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

func (s *Server) routes() *http.ServeMux {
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
	mux.HandleFunc("/openapi.json", s.openAPI)
	return mux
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

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// setRetryAfter sets Retry-After in whole seconds, rounding up so clients do
// not retry before the limit actually resets.
func setRetryAfter(w http.ResponseWriter, retry time.Duration) {
	if retry < 0 {
		retry = 0
	}
	w.Header().Set(headerRetryAfter, strconv.Itoa(int(retry.Seconds())+1))
}

// writeError writes a client-safe error. Internal details are only passed to
// ErrorLogger for 5xx responses.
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
// Zero-valued read and idle timeouts are replaced with safe defaults.
func Serve(ctx context.Context, srv *http.Server) error {
	return serveUntilDone(ctx, srv, srv.ListenAndServe)
}

// ServeTLS starts an HTTPS server and shuts it down when ctx is cancelled.
func ServeTLS(ctx context.Context, srv *http.Server, certFile, keyFile string) error {
	return serveUntilDone(ctx, srv, func() error { return srv.ListenAndServeTLS(certFile, keyFile) })
}

// Defaults applied by Serve and ServeTLS to timeouts left at zero. They stop
// slow-header (Slowloris) and slow-body clients from holding connections
// forever. No write timeout is set because SSE responses stream for as long
// as the model runs. Set a field to a negative value to disable it.
const (
	DefaultReadHeaderTimeout = 10 * time.Second
	DefaultReadTimeout       = 60 * time.Second
	DefaultIdleTimeout       = 120 * time.Second
)

func applyServerTimeouts(srv *http.Server) {
	if srv.ReadHeaderTimeout == 0 {
		srv.ReadHeaderTimeout = DefaultReadHeaderTimeout
	}
	if srv.ReadTimeout == 0 {
		srv.ReadTimeout = DefaultReadTimeout
	}
	if srv.IdleTimeout == 0 {
		srv.IdleTimeout = DefaultIdleTimeout
	}
}

func serveUntilDone(ctx context.Context, srv *http.Server, listen func() error) error {
	applyServerTimeouts(srv)
	errc := make(chan error, 1)
	go func() { errc <- listen() }()
	select {
	case err := <-errc:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	}
}
