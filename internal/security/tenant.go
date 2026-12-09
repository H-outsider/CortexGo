package security

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/cortexgo/cortexgo/internal/core"
	"github.com/cortexgo/cortexgo/internal/knowledge"
	"github.com/cortexgo/cortexgo/internal/memory"
	"github.com/cortexgo/cortexgo/internal/provider"
	"github.com/cortexgo/cortexgo/internal/tenant"
)

type tenantKey struct{}

// WithTenant marks ctx with a tenant for the isolation wrappers in this
// package. It also sets the shared tenant.ID used by storage adapters, so a
// wrapped store scopes its own keys instead of operating in global mode.
func WithTenant(ctx context.Context, tenantID string) context.Context {
	return context.WithValue(tenant.WithID(ctx, tenantID), tenantKey{}, tenantID)
}

type TenantVector struct{ DB knowledge.VectorDatabase }

func (v TenantVector) Upsert(ctx context.Context, chunks []knowledge.Chunk, vectors [][]float64) error {
	t, e := requireTenant(ctx)
	if e != nil {
		return e
	}
	scoped := make([]knowledge.Chunk, len(chunks))
	for n, chunk := range chunks {
		chunk.Metadata = withTenantMetadata(chunk.Metadata, t)
		scoped[n] = chunk
	}
	return v.DB.Upsert(ctx, scoped, vectors)
}

// withTenantMetadata returns a copy of metadata tagged with the tenant, so
// the caller's map is never mutated and a caller-supplied tenant_id is
// always overwritten.
func withTenantMetadata(metadata map[string]string, tenantID string) map[string]string {
	scoped := make(map[string]string, len(metadata)+1)
	for key, value := range metadata {
		scoped[key] = value
	}
	scoped["tenant_id"] = tenantID
	return scoped
}
func (v TenantVector) SearchVector(ctx context.Context, vector []float64, limit int) ([]knowledge.VectorResult, error) {
	t, e := requireTenant(ctx)
	if e != nil {
		return nil, e
	}
	return v.DB.SearchVectorWithFilter(ctx, vector, limit, knowledge.MetadataFilter{"tenant_id": t})
}
func (v TenantVector) SearchVectorWithFilter(ctx context.Context, vector []float64, limit int, filter knowledge.MetadataFilter) ([]knowledge.VectorResult, error) {
	t, e := requireTenant(ctx)
	if e != nil {
		return nil, e
	}
	if filter == nil {
		filter = knowledge.MetadataFilter{}
	}
	filter["tenant_id"] = t
	return v.DB.SearchVectorWithFilter(ctx, vector, limit, filter)
}

// RemoveDocument requires a tenant so the wrapped database, which scopes
// document IDs by tenant.ID, can only delete the caller's documents.
func (v TenantVector) RemoveDocument(ctx context.Context, id string) error {
	if _, e := requireTenant(ctx); e != nil {
		return e
	}
	return v.DB.RemoveDocument(ctx, id)
}

// Count returns 0 without a tenant instead of exposing the global count.
func (v TenantVector) Count(ctx context.Context) int {
	if _, e := requireTenant(ctx); e != nil {
		return 0
	}
	return v.DB.Count(ctx)
}

type TenantTask struct {
	Task     core.Task
	TenantID string
}

func (t TenantTask) ID() string   { return t.Task.ID() }
func (t TenantTask) Kind() string { return t.Task.Kind() }
func (t TenantTask) Execute(ctx context.Context, run *core.Run) error {
	run.TenantID = t.TenantID
	return t.Task.Execute(WithTenant(ctx, t.TenantID), run)
}

// TenantFromContext returns the tenant set by WithTenant, falling back to the
// shared tenant.ID so contexts built by the API layer are recognized.
func TenantFromContext(ctx context.Context) (string, bool) {
	if v, ok := ctx.Value(tenantKey{}).(string); ok {
		return v, true
	}
	if v := tenant.ID(ctx); v != "" {
		return v, true
	}
	return "", false
}
func requireTenant(ctx context.Context) (string, error) {
	t, ok := TenantFromContext(ctx)
	if !ok || strings.TrimSpace(t) == "" {
		return "", fmt.Errorf("security: tenant is required")
	}
	return t, nil
}

type TenantMemory struct{ Store memory.Store }

func (s TenantMemory) Append(ctx context.Context, session string, messages ...provider.Message) error {
	t, e := requireTenant(ctx)
	if e != nil {
		return e
	}
	return s.Store.Append(ctx, t+":"+session, messages...)
}
func (s TenantMemory) List(ctx context.Context, session string) ([]provider.Message, error) {
	t, e := requireTenant(ctx)
	if e != nil {
		return nil, e
	}
	return s.Store.List(ctx, t+":"+session)
}
func (s TenantMemory) Replace(ctx context.Context, session string, messages ...provider.Message) error {
	t, e := requireTenant(ctx)
	if e != nil {
		return e
	}
	if r, ok := s.Store.(memory.ReplaceStore); ok {
		return r.Replace(ctx, t+":"+session, messages...)
	}
	return fmt.Errorf("security: wrapped memory store does not support replace")
}

type TenantIndex struct{ Index knowledge.Index }

func (i TenantIndex) Add(ctx context.Context, doc knowledge.Document) error {
	t, e := requireTenant(ctx)
	if e != nil {
		return e
	}
	doc.Metadata = withTenantMetadata(doc.Metadata, t)
	return i.Index.Add(ctx, doc)
}
func (i TenantIndex) Search(ctx context.Context, q string, l int) ([]knowledge.Result, error) {
	t, e := requireTenant(ctx)
	if e != nil {
		return nil, e
	}
	if f, ok := i.Index.(knowledge.FilteredIndex); ok {
		return f.SearchWithFilter(ctx, q, l, knowledge.MetadataFilter{"tenant_id": t})
	}
	return nil, fmt.Errorf("security: tenant isolation requires filtered index")
}

func ValidateUpload(path string, max int64, allowed map[string]bool) error {
	if path == "" || filepath.Base(path) != path {
		return fmt.Errorf("security: invalid upload path")
	}
	ext := strings.ToLower(filepath.Ext(path))
	if !allowed[ext] {
		return fmt.Errorf("security: file type %q is not allowed", ext)
	}
	if max > 0 {
		info, e := os.Stat(path)
		if e != nil {
			return e
		}
		if info.Size() > max {
			return fmt.Errorf("security: upload exceeds size limit")
		}
	}
	return nil
}
