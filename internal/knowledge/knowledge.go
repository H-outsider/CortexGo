package knowledge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
)

type Document struct {
	ID       string
	Title    string
	Content  string
	Source   string
	Pages    []DocumentPage
	Metadata map[string]string
}

type DocumentPage struct {
	Number  int    `json:"number"`
	Content string `json:"content"`
}

type Chunk struct {
	ID         string
	DocumentID string
	TenantID   string
	Title      string
	Text       string
	Ordinal    int
	Source     string
	Page       int
	Metadata   map[string]string
}

type Result struct {
	Chunk        Chunk
	Citation     Citation
	Score        float64
	LexicalScore float64
	VectorScore  float64
	RerankScore  float64
}

type Citation struct {
	ID           string `json:"citation_id"`
	DocumentID   string `json:"document_id"`
	Source       string `json:"source,omitempty"`
	Page         int    `json:"page,omitempty"`
	ChunkOrdinal int    `json:"chunk_ordinal"`
}

func CitationForChunk(chunk Chunk) Citation {
	documentID := publicDocumentID(chunk)
	source := chunk.Source
	if source == "" {
		source = chunk.Metadata["source"]
	}
	page := chunk.Page
	if page == 0 {
		if parsed, err := strconv.Atoi(chunk.Metadata["page"]); err == nil {
			page = parsed
		}
	}
	identity := fmt.Sprintf("%s\x00%s\x00%d\x00%d", chunk.TenantID, documentID, page, chunk.Ordinal)
	digest := sha256.Sum256([]byte(identity))
	return Citation{
		ID: "cit_" + hex.EncodeToString(digest[:16]), DocumentID: documentID,
		Source: source, Page: page, ChunkOrdinal: chunk.Ordinal,
	}
}

func publicDocumentID(chunk Chunk) string {
	prefix := chunk.TenantID + "\x00"
	if chunk.TenantID != "" && strings.HasPrefix(chunk.DocumentID, prefix) {
		return strings.TrimPrefix(chunk.DocumentID, prefix)
	}
	return chunk.DocumentID
}

type Index interface {
	Add(ctx context.Context, document Document) error
	Search(ctx context.Context, query string, limit int) ([]Result, error)
}

// ChunkIndex accepts already-split chunks. It is used by asynchronous import
// pipelines to avoid splitting a large document again during indexing.
type ChunkIndex interface {
	UpsertChunks(context.Context, []Chunk) error
}

// MetadataFilter matches chunks whose metadata contains all requested values.
type MetadataFilter map[string]string

type FilteredIndex interface {
	SearchWithFilter(ctx context.Context, query string, limit int, filter MetadataFilter) ([]Result, error)
}

type DocumentRemover interface {
	RemoveDocument(ctx context.Context, documentID string) error
}

func contextError(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
		return nil
	}
}

func cloneMetadata(metadata map[string]string) map[string]string {
	if metadata == nil {
		return nil
	}
	clone := make(map[string]string, len(metadata))
	for key, value := range metadata {
		clone[key] = value
	}
	return clone
}

func cloneChunk(chunk Chunk) Chunk {
	chunk.Metadata = cloneMetadata(chunk.Metadata)
	return chunk
}
