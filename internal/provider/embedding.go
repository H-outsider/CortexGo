package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

type embeddingRequest struct {
	Model string   `json:"model"`
	Input []string `json:"input"`
}

type embeddingResponse struct {
	Data []struct {
		Index     int       `json:"index"`
		Embedding []float64 `json:"embedding"`
	} `json:"data"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// Embed implements knowledge.EmbeddingModel using an OpenAI-compatible endpoint.
func (p OpenAICompatible) Embed(ctx context.Context, texts []string) ([][]float64, error) {
	model := p.EmbeddingModel
	if model == "" {
		model = p.Model
	}
	if p.BaseURL == "" || model == "" {
		return nil, &Error{Op: "embed", Err: fmt.Errorf("BaseURL and Model are required")}
	}
	if len(texts) == 0 {
		return nil, &Error{Op: "embed", Err: fmt.Errorf("input must not be empty")}
	}
	body, err := json.Marshal(embeddingRequest{Model: model, Input: texts})
	if err != nil {
		return nil, &Error{Op: "encode embed request", Err: err}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	requestCtx, cancel := context.WithTimeout(ctx, p.timeout(60*time.Second))
	defer cancel()
	resp, attempts, err := p.post(requestCtx, postRequest{op: "embed", path: "/v1/embeddings", body: body, model: model})
	if err != nil {
		return nil, err
	}
	data, err := p.readBody(requestCtx, "read embed response", resp.Body, attempts)
	_ = resp.Body.Close()
	if err != nil {
		return nil, err
	}
	var result embeddingResponse
	if err := json.Unmarshal(data, &result); err != nil {
		return nil, &Error{Op: "decode embed response", Kind: ErrorResponse, Attempts: attempts, Err: err}
	}
	if result.Error != nil {
		return nil, &Error{Op: "embed", Kind: ErrorResponse, Attempts: attempts, Err: fmt.Errorf("%s", result.Error.Message)}
	}
	if len(result.Data) != len(texts) {
		return nil, &Error{Op: "embed", Kind: ErrorResponse, Attempts: attempts, Err: fmt.Errorf("expected %d embeddings, got %d", len(texts), len(result.Data))}
	}
	vectors := make([][]float64, len(texts))
	for _, item := range result.Data {
		if item.Index < 0 || item.Index >= len(vectors) || len(item.Embedding) == 0 {
			return nil, &Error{Op: "embed", Kind: ErrorResponse, Attempts: attempts, Err: fmt.Errorf("invalid embedding index or vector")}
		}
		vectors[item.Index] = item.Embedding
	}
	for index, vector := range vectors {
		if len(vector) == 0 {
			return nil, &Error{Op: "embed", Kind: ErrorResponse, Attempts: attempts, Err: fmt.Errorf("missing embedding at index %d", index)}
		}
	}
	return vectors, nil
}

// EmbeddingModelName identifies the exact model used by vector indexes. It is
// consumed structurally by knowledge.EmbeddingModelDescriptor.
func (p OpenAICompatible) EmbeddingModelName() string {
	if p.EmbeddingModel != "" {
		return p.EmbeddingModel
	}
	return p.Model
}
