package knowledge

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/cortexgo/cortexgo/internal/tool"
)

// SearchTool exposes an Index as a model-callable tool with citation metadata.
func SearchTool(index Index) tool.Definition {
	return tool.Definition{
		Name:        "knowledge_search",
		Description: "Search the knowledge base and return matching text with citations.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"},"limit":{"type":"integer"},"metadata":{"type":"object"}},"required":["query"],"additionalProperties":false}`),
		Handler: func(ctx context.Context, input json.RawMessage) (json.RawMessage, error) {
			if index == nil {
				return nil, fmt.Errorf("knowledge index is not configured")
			}
			var request struct {
				Query    string         `json:"query"`
				Limit    int            `json:"limit"`
				Metadata MetadataFilter `json:"metadata"`
			}
			if err := json.Unmarshal(input, &request); err != nil {
				return nil, err
			}
			if request.Limit <= 0 {
				request.Limit = 5
			}
			var results []Result
			var err error
			if filtered, ok := index.(FilteredIndex); ok {
				results, err = filtered.SearchWithFilter(ctx, request.Query, request.Limit, request.Metadata)
			} else {
				results, err = index.Search(ctx, request.Query, request.Limit)
			}
			if err != nil {
				return nil, err
			}
			response := make([]map[string]any, 0, len(results))
			for _, result := range results {
				citation := result.Citation
				if citation.ID == "" {
					citation = CitationForChunk(result.Chunk)
				}
				response = append(response, map[string]any{
					"citation":      citation.ID,
					"citation_id":   citation.ID,
					"document_id":   citation.DocumentID,
					"source":        citation.Source,
					"page":          citation.Page,
					"chunk_ordinal": citation.ChunkOrdinal,
					"title":         result.Chunk.Title,
					"text":          result.Chunk.Text,
					"score":         result.Score,
					"lexical_score": result.LexicalScore,
					"vector_score":  result.VectorScore,
					"rerank_score":  result.RerankScore,
				})
			}
			return json.Marshal(response)
		},
	}
}
