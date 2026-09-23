package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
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
	client := p.HTTPClient
	if client == nil {
		client = &http.Client{}
	}
	url := strings.TrimRight(p.BaseURL, "/") + "/v1/embeddings"
	retries := nonNegative(p.MaxRetries)
	for attempt := 0; ; attempt++ {
		p.logf("embedding request attempt=%d model=%s inputs=%d", attempt+1, model, len(texts))
		req, err := http.NewRequestWithContext(requestCtx, http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			return nil, &Error{Op: "create embed request", Err: err}
		}
		req.Header.Set("Content-Type", "application/json")
		if p.APIKey != "" {
			req.Header.Set("Authorization", "Bearer "+p.APIKey)
		}
		resp, err := client.Do(req)
		if err != nil {
			if !contextRetryable(requestCtx, err) || attempt >= retries {
				return nil, classifiedError("embed request", err, attempt+1)
			}
			if waitErr := waitForRetry(requestCtx, retryDelay(p.RetryBackoff, attempt)); waitErr != nil {
				return nil, classifiedError("embed retry", waitErr, attempt+1)
			}
			continue
		}
		data, readErr := readResponseBody(resp.Body, p.responseLimit())
		resp.Body.Close()
		if readErr != nil {
			return nil, &Error{Op: "read embed response", Kind: ErrorResponse, Attempts: attempt + 1, Err: readErr}
		}
		if retryableStatus(resp.StatusCode) {
			retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
			if attempt >= retries {
				return nil, withAttempt(httpStatusError("embed", resp.StatusCode, data, retryAfter), attempt+1)
			}
			delay := retryDelay(p.RetryBackoff, attempt)
			if retryAfter > 0 {
				delay = retryAfter
			}
			if waitErr := waitForRetry(requestCtx, delay); waitErr != nil {
				return nil, classifiedError("embed retry", waitErr, attempt+1)
			}
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, withAttempt(httpStatusError("embed", resp.StatusCode, data, 0), attempt+1)
		}
		var result embeddingResponse
		if err := json.Unmarshal(data, &result); err != nil {
			return nil, &Error{Op: "decode embed response", Kind: ErrorResponse, Attempts: attempt + 1, Err: err}
		}
		if result.Error != nil {
			return nil, &Error{Op: "embed", Kind: ErrorResponse, Attempts: attempt + 1, Err: fmt.Errorf("%s", result.Error.Message)}
		}
		if len(result.Data) != len(texts) {
			return nil, &Error{Op: "embed", Kind: ErrorResponse, Attempts: attempt + 1, Err: fmt.Errorf("expected %d embeddings, got %d", len(texts), len(result.Data))}
		}
		vectors := make([][]float64, len(texts))
		for _, item := range result.Data {
			if item.Index < 0 || item.Index >= len(vectors) || len(item.Embedding) == 0 {
				return nil, &Error{Op: "embed", Kind: ErrorResponse, Attempts: attempt + 1, Err: fmt.Errorf("invalid embedding index or vector")}
			}
			vectors[item.Index] = item.Embedding
		}
		for index, vector := range vectors {
			if len(vector) == 0 {
				return nil, &Error{Op: "embed", Kind: ErrorResponse, Attempts: attempt + 1, Err: fmt.Errorf("missing embedding at index %d", index)}
			}
		}
		return vectors, nil
	}
}

// EmbeddingModelName identifies the exact model used by vector indexes. It is
// consumed structurally by knowledge.EmbeddingModelDescriptor.
func (p OpenAICompatible) EmbeddingModelName() string {
	if p.EmbeddingModel != "" {
		return p.EmbeddingModel
	}
	return p.Model
}
