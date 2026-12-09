package knowledge

import (
	"context"
	"strings"

	"github.com/cortexgo/cortexgo/internal/tenant"
)

// Shared tenant handling for external vector stores (Milvus, pgvector).
//
// The adapters store chunks under tenant-scoped IDs exactly like the
// in-memory and file indexes, so two tenants importing the same document ID
// never overwrite or delete each other's rows. Clients should push the tenant
// from tenant.ID(ctx) down into their queries; the adapters additionally drop
// any hit owned by another tenant so a client that ignores the tenant cannot
// leak data.

// scopeExternalChunks returns tenant-scoped copies of chunks for a client
// upsert. The caller's slice is not modified.
func scopeExternalChunks(ctx context.Context, chunks []Chunk) []Chunk {
	scoped := make([]Chunk, len(chunks))
	for n, chunk := range chunks {
		scoped[n] = cloneChunk(scopeChunk(ctx, chunk))
	}
	return scoped
}

// externalHitOwner returns the tenant that owns a stored row. Clients that do
// not round-trip TenantID are handled by reading the scoped document ID.
func externalHitOwner(tenantID, documentID string) string {
	if tenantID != "" {
		return tenantID
	}
	if separator := strings.IndexByte(documentID, 0); separator >= 0 {
		return documentID[:separator]
	}
	return ""
}

// externalHitsToResults converts client hits into results visible to the
// tenant in ctx, preserving the client's ranking.
func externalHitsToResults(ctx context.Context, hits []MilvusHit) []VectorResult {
	current := tenant.ID(ctx)
	results := make([]VectorResult, 0, len(hits))
	for _, hit := range hits {
		owner := externalHitOwner(hit.TenantID, hit.DocumentID)
		if owner != current {
			continue
		}
		chunk := Chunk{
			ID: hit.ID, DocumentID: hit.DocumentID, TenantID: owner, Text: hit.Text, Title: hit.Title,
			Source: hit.Source, Page: hit.Page, Ordinal: hit.Ordinal, Metadata: cloneMetadata(hit.Metadata),
		}
		results = append(results, VectorResult{Chunk: chunk, Citation: CitationForChunk(chunk), Score: hit.Score})
	}
	return results
}
