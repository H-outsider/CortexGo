package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/cortexgo/cortexgo/internal/apperror"
	"github.com/cortexgo/cortexgo/internal/security"
	tenantctx "github.com/cortexgo/cortexgo/internal/tenant"
)

// Canonical header names; using the canonical form avoids a per-request
// allocation in http.Header lookups.
const (
	headerAPIKey        = "X-Api-Key"
	headerAuthorization = "Authorization"
	headerTenantID      = "X-Tenant-Id"
	headerRequestID     = "X-Request-Id"
	headerTraceID       = "X-Trace-Id"
	headerRetryAfter    = "Retry-After"
)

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
	if mode == "single" && s.authenticatorCount() > 1 {
		return fmt.Errorf("%w: single mode requires exactly one authenticator", ErrAuthenticationConfig)
	}
	return nil
}

func (s *Server) authenticatorCount() int {
	n := 0
	if s.Authenticate != nil {
		n++
	}
	if s.APIKeys != nil {
		n++
	}
	if s.JWT != nil {
		n++
	}
	return n
}

// authResult is the outcome of running the configured authenticators.
type authResult struct {
	identity      security.Identity
	authenticated bool
	configured    bool
	// conflict is set when two credentials authenticate different tenants.
	conflict bool
}

// authenticate runs every configured authenticator. Identities without a
// tenant are ignored. When several credentials succeed they must agree on the
// tenant, and their roles are combined.
func (s *Server) authenticate(r *http.Request) authResult {
	if s.authenticatorCount() == 0 {
		return authResult{}
	}
	result := authResult{configured: true}
	accept := func(id security.Identity) {
		if id.Tenant == "" || result.conflict {
			return
		}
		if !result.authenticated {
			result.identity, result.authenticated = id, true
			return
		}
		if id.Tenant != result.identity.Tenant {
			result.conflict = true
			return
		}
		roles := make([]string, 0, len(result.identity.Roles)+len(id.Roles))
		result.identity.Roles = append(append(roles, result.identity.Roles...), id.Roles...)
	}
	if s.Authenticate != nil {
		if id, ok := s.Authenticate(r); ok {
			accept(id)
		}
	}
	if s.APIKeys != nil {
		if key := r.Header.Get(headerAPIKey); key != "" {
			if id, ok := s.APIKeys.Authenticate(key); ok {
				accept(id)
			}
		}
	}
	if s.JWT != nil {
		if bearer, err := security.ParseBearer(r.Header.Get(headerAuthorization)); err == nil {
			if id, err := s.JWT.Verify(bearer); err == nil {
				accept(id)
			}
		}
	}
	if result.conflict {
		return authResult{configured: true, conflict: true}
	}
	return result
}

// authorize resolves the request tenant and enforces authentication, tenant
// consistency, authorization and the legacy rate limiter. On failure it writes
// the error response and returns false.
func (s *Server) authorize(w http.ResponseWriter, r *http.Request) (Tenant, bool) {
	tenant := Tenant{ID: "default"}
	auth := s.authenticate(r)
	if auth.conflict {
		s.writeError(w, r, apperror.New("tenant_mismatch", "authentication identities belong to different tenants", http.StatusForbidden))
		return Tenant{}, false
	}
	if auth.configured && !auth.authenticated {
		s.writeError(w, r, apperror.New("unauthorized", "valid API key, JWT, or custom credentials are required", http.StatusUnauthorized))
		return Tenant{}, false
	}
	if auth.authenticated {
		tenant = Tenant{ID: auth.identity.Tenant, Roles: auth.identity.Roles}
	}
	if s.ResolveTenant != nil {
		resolved, resolvedOK := s.ResolveTenant(r)
		if auth.authenticated {
			if resolvedOK && resolved.ID != tenant.ID {
				s.writeError(w, r, apperror.New("tenant_mismatch", "tenant mismatch", http.StatusForbidden))
				return Tenant{}, false
			}
		} else {
			tenant = resolved
			if !resolvedOK {
				tenant.ID = ""
			}
		}
		if tenant.ID == "" {
			s.writeError(w, r, apperror.New("tenant_required", "tenant is required", http.StatusUnauthorized))
			return Tenant{}, false
		}
	}
	if s.Authorizer != nil && !s.Authorizer.Allow(tenant, "chat") {
		s.writeError(w, r, apperror.New("permission_denied", "permission denied", http.StatusForbidden))
		return Tenant{}, false
	}
	if s.Admission == nil && s.Limiter != nil {
		if ok, retry := s.Limiter.Allow(tenant.ID); !ok {
			setRetryAfter(w, retry)
			s.writeError(w, r, apperror.New("rate_limited", "rate limit exceeded", http.StatusTooManyRequests))
			return Tenant{}, false
		}
	}
	return tenant, true
}

// withRequestTenant stores the API tenant and the shared storage tenant ID in
// one derived context.
func withRequestTenant(ctx context.Context, t Tenant) context.Context {
	return tenantctx.WithID(withTenant(ctx, t), t.ID)
}
