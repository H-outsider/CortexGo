package api

import (
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

type contextKey string

const requestIDKey contextKey = "request_id"

func RequestID(ctx context.Context) string { v, _ := ctx.Value(requestIDKey).(string); return v }
func newID() string {
	b := make([]byte, 16)
	if _, e := rand.Read(b); e == nil {
		return hex.EncodeToString(b)
	}
	return fmt.Sprintf("%d", time.Now().UnixNano())
}

type Metrics struct{ Requests, Errors, InFlight uint64 }

// responseRecorder captures the final status and response size while
// preserving streaming support for SSE handlers.
type responseRecorder struct {
	http.ResponseWriter
	status      int
	bytes       int
	wroteHeader bool
}

func (w *responseRecorder) WriteHeader(status int) {
	if w.wroteHeader {
		return
	}
	w.status = status
	w.wroteHeader = true
	w.ResponseWriter.WriteHeader(status)
}

func (w *responseRecorder) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	n, err := w.ResponseWriter.Write(p)
	w.bytes += n
	return n, err
}

func (w *responseRecorder) Status() int {
	if w.status == 0 {
		return http.StatusOK
	}
	return w.status
}

func (w *responseRecorder) Bytes() int { return w.bytes }

func (w *responseRecorder) Flush() {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (m *Metrics) Handler(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	fmt.Fprintf(w, "cortexgo_http_requests_total %d\ncortexgo_http_errors_total %d\ncortexgo_http_inflight %d\n", atomic.LoadUint64(&m.Requests), atomic.LoadUint64(&m.Errors), atomic.LoadUint64(&m.InFlight))
}
func (m *Metrics) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder := &responseRecorder{ResponseWriter: w}
		atomic.AddUint64(&m.Requests, 1)
		atomic.AddUint64(&m.InFlight, 1)
		defer func() {
			if recorder.Status() >= http.StatusBadRequest {
				atomic.AddUint64(&m.Errors, 1)
			}
			atomic.AddUint64(&m.InFlight, ^uint64(0))
		}()
		next.ServeHTTP(recorder, r)
	})
}
func requestMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get(headerRequestID)
		if id == "" || len(id) > 128 || strings.ContainsAny(id, "\r\n \t") {
			id = newID()
		}
		w.Header().Set(headerRequestID, id)
		w.Header().Set(headerTraceID, id)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), requestIDKey, id)))
	})
}

type CORSConfig struct {
	AllowedOrigins   []string
	AllowedMethods   []string
	AllowedHeaders   []string
	AllowCredentials bool
	MaxAge           time.Duration
}

type SecurityHeadersConfig struct {
	ContentSecurityPolicy string
	ReferrerPolicy        string
	PermissionsPolicy     string
	FrameOptions          string
	HSTS                  string
	Disable               bool
}

func corsMiddleware(config CORSConfig, next http.Handler) http.Handler {
	methods := config.AllowedMethods
	if len(methods) == 0 {
		methods = []string{http.MethodGet, http.MethodPost, http.MethodOptions}
	}
	headers := config.AllowedHeaders
	if len(headers) == 0 {
		headers = []string{"Authorization", "Content-Type", "X-API-Key", "X-Tenant-ID", "X-Request-ID"}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := strings.TrimSpace(r.Header.Get("Origin"))
		if origin == "" {
			next.ServeHTTP(w, r)
			return
		}
		allowedOrigin, wildcard := matchOrigin(origin, config.AllowedOrigins, config.AllowCredentials)
		if !allowedOrigin {
			http.Error(w, "origin is not allowed", http.StatusForbidden)
			return
		}
		w.Header().Add("Vary", "Origin")
		if wildcard {
			w.Header().Set("Access-Control-Allow-Origin", "*")
		} else {
			w.Header().Set("Access-Control-Allow-Origin", origin)
		}
		if config.AllowCredentials {
			w.Header().Set("Access-Control-Allow-Credentials", "true")
		}
		if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
			requestedMethod := strings.TrimSpace(r.Header.Get("Access-Control-Request-Method"))
			if !containsFold(methods, requestedMethod) || !requestedHeadersAllowed(r.Header.Get("Access-Control-Request-Headers"), headers) {
				http.Error(w, "CORS preflight is not allowed", http.StatusForbidden)
				return
			}
			w.Header().Add("Vary", "Access-Control-Request-Method")
			w.Header().Add("Vary", "Access-Control-Request-Headers")
			w.Header().Set("Access-Control-Allow-Headers", strings.Join(headers, ", "))
			w.Header().Set("Access-Control-Allow-Methods", strings.Join(methods, ", "))
			if config.MaxAge > 0 {
				w.Header().Set("Access-Control-Max-Age", fmt.Sprintf("%d", int(config.MaxAge.Seconds())))
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func securityHeadersMiddleware(config SecurityHeadersConfig, next http.Handler) http.Handler {
	if config.Disable {
		return next
	}
	csp := config.ContentSecurityPolicy
	if csp == "" {
		csp = "default-src 'none'; frame-ancestors 'none'; base-uri 'none'"
	}
	referrer := config.ReferrerPolicy
	if referrer == "" {
		referrer = "no-referrer"
	}
	permissions := config.PermissionsPolicy
	if permissions == "" {
		permissions = "camera=(), microphone=(), geolocation=()"
	}
	frameOptions := config.FrameOptions
	if frameOptions == "" {
		frameOptions = "DENY"
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", csp)
		w.Header().Set("Referrer-Policy", referrer)
		w.Header().Set("Permissions-Policy", permissions)
		w.Header().Set("X-Frame-Options", frameOptions)
		if config.HSTS != "" && r.TLS != nil {
			w.Header().Set("Strict-Transport-Security", config.HSTS)
		}
		next.ServeHTTP(w, r)
	})
}

func matchOrigin(origin string, allowed []string, credentials bool) (bool, bool) {
	for _, candidate := range allowed {
		candidate = strings.TrimSpace(candidate)
		if candidate == "*" && !credentials {
			return true, true
		}
		if candidate == origin {
			return true, false
		}
	}
	return false, false
}

func containsFold(values []string, target string) bool {
	for _, value := range values {
		if strings.EqualFold(strings.TrimSpace(value), target) {
			return true
		}
	}
	return false
}

func requestedHeadersAllowed(requested string, allowed []string) bool {
	if strings.TrimSpace(requested) == "" {
		return true
	}
	for _, header := range strings.Split(requested, ",") {
		if !containsFold(allowed, strings.TrimSpace(header)) {
			return false
		}
	}
	return true
}
func gzipMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !acceptsGzip(r.Header.Get("Accept-Encoding")) || r.URL.Path == "/metrics" {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Add("Vary", "Accept-Encoding")
		w.Header().Del("Content-Length")
		gz := gzip.NewWriter(w)
		defer gz.Close()
		next.ServeHTTP(gzipResponseWriter{ResponseWriter: w, Writer: gz}, r)
	})
}
func acceptsGzip(v string) bool {
	for _, part := range strings.Split(v, ",") {
		p := strings.Split(strings.TrimSpace(part), ";")
		if strings.EqualFold(strings.TrimSpace(p[0]), "gzip") {
			for _, x := range p[1:] {
				if strings.TrimSpace(x) == "q=0" || strings.TrimSpace(x) == "q=0.0" {
					return false
				}
			}
			return true
		}
	}
	return false
}

type gzipResponseWriter struct {
	http.ResponseWriter
	Writer *gzip.Writer
}

func (w gzipResponseWriter) Flush() {
	_ = w.Writer.Flush()
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w gzipResponseWriter) Write(p []byte) (int, error) { return w.Writer.Write(p) }
