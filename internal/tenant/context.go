// Package tenant provides the shared tenant context used by all CortexGo
// entry points and storage adapters.
package tenant

import "context"

type contextKey struct{}

func WithID(ctx context.Context, id string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, contextKey{}, id)
}

func ID(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(contextKey{}).(string)
	return id
}

// ScopeID returns a stable storage key without changing identifiers for the
// legacy single-tenant mode where no tenant is present.
func ScopeID(ctx context.Context, id string) string {
	if tenantID := ID(ctx); tenantID != "" {
		return tenantID + "\x00" + id
	}
	return id
}
