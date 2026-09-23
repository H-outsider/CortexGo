package knowledge

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/cortexgo/cortexgo/internal/tool"
)

func TestSearchToolReturnsCitations(t *testing.T) {
	index := NewInMemoryIndex()
	if err := index.Add(context.Background(), Document{ID: "doc-1", Title: "Guide", Content: "CortexGo supports vector search."}); err != nil {
		t.Fatal(err)
	}
	definition := SearchTool(index)
	registry := tool.NewRegistry()
	if err := registry.Register(definition); err != nil {
		t.Fatal(err)
	}
	output, err := registry.Invoke(context.Background(), definition.Name, json.RawMessage(`{"query":"vector search"}`))
	if err != nil {
		t.Fatal(err)
	}
	var results []struct {
		Citation     string  `json:"citation"`
		CitationID   string  `json:"citation_id"`
		Source       string  `json:"source"`
		Page         int     `json:"page"`
		ChunkOrdinal int     `json:"chunk_ordinal"`
		Text         string  `json:"text"`
		Score        float64 `json:"score"`
		LexicalScore float64 `json:"lexical_score"`
		VectorScore  float64 `json:"vector_score"`
		RerankScore  float64 `json:"rerank_score"`
	}
	if err := json.Unmarshal(output, &results); err != nil || len(results) != 1 || results[0].Citation == "" || results[0].Citation != results[0].CitationID || results[0].ChunkOrdinal != 0 || results[0].Score <= 0 || results[0].LexicalScore <= 0 {
		t.Fatalf("results=%s err=%v", output, err)
	}
}
