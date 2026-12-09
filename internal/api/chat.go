package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/cortexgo/cortexgo/internal/agent"
	"github.com/cortexgo/cortexgo/internal/apperror"
	"github.com/cortexgo/cortexgo/internal/reliability"
	"github.com/cortexgo/cortexgo/internal/security"
)

const defaultMaxBodyBytes = 1 << 20

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatRequest struct {
	SessionID string        `json:"session_id"`
	Input     string        `json:"input"`
	Stream    bool          `json:"stream"`
	Model     string        `json:"model"`
	Messages  []chatMessage `json:"messages"`
}

func (s *Server) chat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.writeError(w, r, apperror.New("method_not_allowed", "method not allowed", http.StatusMethodNotAllowed))
		return
	}
	if s.Agent == nil {
		s.writeError(w, r, apperror.New("service_unavailable", "agent is not configured", http.StatusServiceUnavailable))
		return
	}
	req, err := s.decodeChatRequest(w, r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	permit, err := s.acquireAdmission(r, req)
	if err != nil {
		s.writeAdmissionError(w, r, err)
		return
	}
	// Release is a no-op after Settle; deferring it guarantees the
	// concurrency slot is returned even if the agent panics.
	defer permit.Release()
	if req.Stream {
		s.stream(w, r, req, permit)
		return
	}
	result, err := s.Agent.ChatWithResult(r.Context(), req.SessionID, req.Input)
	if err != nil {
		s.writeError(w, r, err) // the deferred Release refunds the reservation
		return
	}
	if err := s.settleAdmission(permit, req.Model, result); err != nil {
		s.writeAdmissionError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, completionResponse(req.Model, result))
}

// decodeChatRequest reads exactly one bounded JSON object and resolves the
// prompt from either input or the last user message.
func (s *Server) decodeChatRequest(w http.ResponseWriter, r *http.Request) (chatRequest, error) {
	limit := s.MaxBodyBytes
	if limit <= 0 {
		limit = defaultMaxBodyBytes
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	defer r.Body.Close()
	var req chatRequest
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(&req); err != nil {
		var maxBytesErr *http.MaxBytesError
		switch {
		case errors.As(err, &maxBytesErr):
			return req, apperror.Wrap(err, "request_too_large", "request body is too large", http.StatusRequestEntityTooLarge)
		case errors.Is(err, io.EOF):
			return req, apperror.Wrap(err, "invalid_request", "request body is required", http.StatusBadRequest)
		default:
			return req, apperror.Wrap(err, "invalid_request", "invalid JSON request body", http.StatusBadRequest)
		}
	}
	if err := dec.Decode(new(json.RawMessage)); err != io.EOF {
		// err is nil when a second JSON value decodes successfully;
		// apperror.Wrap(nil) would return nil and surface as a 500.
		public := apperror.New("invalid_request", "request must contain exactly one JSON object", http.StatusBadRequest)
		if err != nil {
			public = apperror.Wrap(err, public.Code, public.Message, public.Status)
		}
		return req, public
	}
	req.Input = security.SanitizePrompt(req.Input)
	if strings.TrimSpace(req.Input) == "" {
		req.Input = security.SanitizePrompt(lastUserMessage(req.Messages))
	}
	if strings.TrimSpace(req.Input) == "" {
		return req, apperror.New("invalid_request", "input or a user message is required", http.StatusBadRequest)
	}
	if req.SessionID == "" {
		req.SessionID = "default"
	}
	return req, nil
}

func lastUserMessage(messages []chatMessage) string {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "user" {
			return messages[i].Content
		}
	}
	return ""
}

// estimateTokens is a dependency-free approximation of ~4 characters/token.
func estimateTokens(runes int) int { return (runes + 3) / 4 }

func (s *Server) acquireAdmission(r *http.Request, req chatRequest) (*reliability.AdmissionPermit, error) {
	if s.Admission == nil {
		return nil, nil
	}
	tenantID := "default"
	if tenant, ok := TenantFromContext(r.Context()); ok && tenant.ID != "" {
		tenantID = tenant.ID
	}
	tokens, cost := 0, 0.0
	if s.AdmissionEstimator != nil {
		tokens, cost = s.AdmissionEstimator(req.Model, req.Input)
	} else {
		// This conservative fallback estimates only input usage. Production
		// deployments should reserve expected output via AdmissionEstimator.
		tokens = estimateTokens(utf8.RuneCountInString(req.Input))
	}
	return s.Admission.Acquire(r.Context(), reliability.AdmissionRequest{
		Tenant: tenantID, EstimatedTokens: tokens, EstimatedCostUSD: cost,
	})
}

func (s *Server) settleAdmission(permit *reliability.AdmissionPermit, model string, result agent.ChatResult) error {
	if permit == nil {
		return nil
	}
	reservedTokens, reservedCost := permit.ReservedUsage()
	tokens := result.Usage.TotalTokens
	if tokens == 0 {
		tokens = result.Usage.PromptTokens + result.Usage.CompletionTokens
	}
	if tokens == 0 {
		tokens = reservedTokens
	}
	cost := reservedCost
	if s.AdmissionCost != nil {
		if model == "" {
			model = result.Model
		}
		cost = s.AdmissionCost(model, result.Usage)
	}
	return permit.Settle(tokens, cost)
}

// settleInterruptedStream charges a stream that failed after output reached
// the client. Refunding it would let a client consume most of a response and
// disconnect just before completion to bypass the token budget, so the
// reservation is kept and raised to cover the input plus delivered output.
func settleInterruptedStream(permit *reliability.AdmissionPermit, input string, deliveredRunes int) {
	if permit == nil || deliveredRunes == 0 {
		return
	}
	reservedTokens, reservedCost := permit.ReservedUsage()
	tokens := estimateTokens(utf8.RuneCountInString(input)) + estimateTokens(deliveredRunes)
	if reservedTokens > tokens {
		tokens = reservedTokens
	}
	_ = permit.Settle(tokens, reservedCost)
}

func (s *Server) writeAdmissionError(w http.ResponseWriter, r *http.Request, err error) {
	var admissionErr *reliability.AdmissionError
	if errors.As(err, &admissionErr) && admissionErr.RetryAfter > 0 {
		setRetryAfter(w, admissionErr.RetryAfter)
	}
	s.writeError(w, r, err)
}

func completionResponse(model string, result agent.ChatResult) map[string]any {
	if model == "" {
		model = result.Model
	}
	if model == "" {
		model = "cortexgo"
	}
	now := time.Now()
	return map[string]any{
		"id": fmt.Sprintf("chatcmpl-%d", now.UnixNano()), "object": "chat.completion", "created": now.Unix(), "model": model,
		"choices": []any{map[string]any{"index": 0, "message": map[string]string{"role": "assistant", "content": result.Content}, "finish_reason": result.FinishReason}},
		"usage":   result.Usage,
	}
}

// sseWriter writes Server-Sent Events and stops as soon as the client goes away.
type sseWriter struct {
	w              http.ResponseWriter
	flusher        http.Flusher
	ctx            context.Context
	deliveredRunes int
}

// event writes one data frame. contentRunes is credited to deliveredRunes once
// the frame has been written, even if the client disconnects right after.
func (e *sseWriter) event(v any, contentRunes int) error {
	if err := e.ctx.Err(); err != nil {
		return err
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(e.w, "data: %s\n\n", b); err != nil {
		return err
	}
	e.deliveredRunes += contentRunes
	e.flusher.Flush()
	return e.ctx.Err()
}

func (e *sseWriter) delta(content string) error {
	chunk := map[string]any{"choices": []any{map[string]any{"delta": map[string]string{"content": content}, "index": 0}}}
	return e.event(chunk, utf8.RuneCountInString(content))
}

func (s *Server) stream(w http.ResponseWriter, r *http.Request, req chatRequest, permit *reliability.AdmissionPermit) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		s.writeError(w, r, apperror.New("streaming_unsupported", "streaming unsupported", http.StatusInternalServerError))
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	sse := &sseWriter{w: w, flusher: flusher, ctx: r.Context()}
	result, err := s.Agent.ChatStreamWithResult(r.Context(), req.SessionID, req.Input, sse.delta)
	if err != nil {
		settleInterruptedStream(permit, req.Input, sse.deliveredRunes)
		s.streamError(sse, r, err)
		return
	}
	if err := s.settleAdmission(permit, req.Model, result); err != nil {
		s.streamError(sse, r, err)
		return
	}
	if _, err := fmt.Fprint(w, "data: [DONE]\n\n"); err != nil {
		return
	}
	flusher.Flush()
}

// streamError reports a sanitized error event unless the client is gone.
func (s *Server) streamError(sse *sseWriter, r *http.Request, err error) {
	if r.Context().Err() != nil {
		return
	}
	public := apperror.From(err)
	s.logInternalError(r, err, public.Status)
	_ = sse.event(errorResponse{Error: errorBody{Code: public.Code, Message: public.Message}}, 0)
}
