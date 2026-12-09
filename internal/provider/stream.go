package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"
)

const (
	sseInitialBuffer = 64 * 1024
	sseMaxLine       = 1024 * 1024
)

// ChatStream consumes Server-Sent Events and calls onDelta for each text delta.
func (p OpenAICompatible) ChatStream(ctx context.Context, messages []Message, onDelta func(string) error) (ChatResult, error) {
	return p.ChatStreamWithOptions(ctx, messages, onDelta)
}

func (p OpenAICompatible) ChatStreamWithOptions(ctx context.Context, messages []Message, onDelta func(string) error, options ...ChatOptions) (ChatResult, error) {
	if err := p.requireChatConfig(); err != nil {
		return ChatResult{}, err
	}
	if onDelta == nil {
		return ChatResult{}, fmt.Errorf("provider: onDelta is required")
	}
	body, err := json.Marshal(chatRequest{
		Model:         p.Model,
		Messages:      messages,
		Stream:        true,
		StreamOptions: &streamOptions{IncludeUsage: true},
		Tools:         chatTools(options),
	})
	if err != nil {
		return ChatResult{}, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	requestCtx, cancel := context.WithTimeout(ctx, p.timeout(120*time.Second))
	defer cancel()

	// Retries are only possible before the first byte of a successful stream:
	// once deltas reach the caller a replay would duplicate output.
	resp, attempts, err := p.post(requestCtx, postRequest{op: "stream", path: chatCompletionsPath, body: body, accept: "text/event-stream"})
	if err != nil {
		return ChatResult{}, err
	}
	defer resp.Body.Close()
	return decodeChatStream(requestCtx, resp.Body, attempts, onDelta)
}

type streamEvent struct {
	Model   string `json:"model"`
	Choices []struct {
		Delta struct {
			Content   string           `json:"content"`
			ToolCalls []streamToolCall `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *Usage `json:"usage"`
}

type streamToolCall struct {
	// Index is optional: some OpenAI-compatible gateways omit it and send each
	// tool call complete in a single delta.
	Index    *int             `json:"index"`
	ID       string           `json:"id"`
	Type     string           `json:"type"`
	Function ToolCallFunction `json:"function"`
}

var sseDone = []byte("[DONE]")

// decodeChatStream folds an OpenAI-style SSE body into a ChatResult, invoking
// onDelta for every content fragment in arrival order.
func decodeChatStream(ctx context.Context, body io.Reader, attempts int, onDelta func(string) error) (ChatResult, error) {
	events := newSSEReader(body)
	var (
		result  ChatResult
		content strings.Builder
		calls   toolCallAssembler
	)
	for {
		data, err := events.next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return ChatResult{}, responseError(ctx, "read stream", err, attempts)
		}
		if bytes.Equal(data, sseDone) {
			break
		}
		var event streamEvent
		if err := json.Unmarshal(data, &event); err != nil {
			return ChatResult{}, &Error{Op: "decode stream event", Kind: ErrorResponse, Attempts: attempts, Err: err}
		}
		if event.Model != "" {
			result.Model = event.Model
		}
		if event.Usage != nil {
			result.Usage = *event.Usage
		}
		if len(event.Choices) == 0 {
			continue
		}
		choice := event.Choices[0]
		if choice.FinishReason != "" {
			result.FinishReason = choice.FinishReason
		}
		if delta := choice.Delta.Content; delta != "" {
			content.WriteString(delta)
			if err := onDelta(delta); err != nil {
				return ChatResult{}, classifiedError("stream callback", err, attempts)
			}
		}
		for _, call := range choice.Delta.ToolCalls {
			calls.add(call)
		}
	}
	result.Content = content.String()
	result.ToolCalls = calls.result()
	return result, nil
}

// sseReader yields the data payload of each Server-Sent Event. Multiple
// "data:" lines in one event are joined with "\n" as the SSE specification
// requires; comments and non-data fields are ignored.
type sseReader struct {
	scanner *bufio.Scanner
	data    []byte
}

func newSSEReader(body io.Reader) *sseReader {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, sseInitialBuffer), sseMaxLine)
	return &sseReader{scanner: scanner}
}

// next returns the next event's data (valid until the following call) or
// io.EOF when the body ends.
func (r *sseReader) next() ([]byte, error) {
	r.data = r.data[:0]
	hasData := false
	for r.scanner.Scan() {
		line := bytes.TrimSpace(r.scanner.Bytes())
		if len(line) == 0 {
			if hasData {
				return r.data, nil
			}
			continue
		}
		value, ok := bytes.CutPrefix(line, []byte("data:"))
		if !ok {
			continue // comment (":") or another field such as event/id/retry
		}
		if hasData {
			r.data = append(r.data, '\n')
		}
		r.data = append(r.data, bytes.TrimSpace(value)...)
		hasData = true
	}
	if err := r.scanner.Err(); err != nil {
		return nil, err
	}
	if hasData {
		return r.data, nil
	}
	return nil, io.EOF
}

// toolCallAssembler merges streamed tool-call fragments. Fragments are keyed
// by their index; a fragment that carries a new, different id for an index
// already in use, or one without an index, starts a new call.
type toolCallAssembler struct {
	calls []ToolCall
	keys  []int       // sort key per call: the provider index, or a synthetic one
	slots map[int]int // provider index -> position in calls
	last  int         // position of the most recently updated call
}

func (a *toolCallAssembler) add(delta streamToolCall) {
	position := -1
	if delta.Index != nil {
		if existing, ok := a.slots[*delta.Index]; ok {
			position = existing
		}
	} else if len(a.calls) > 0 {
		position = a.last
	}
	if position >= 0 && delta.ID != "" && a.calls[position].ID != "" && a.calls[position].ID != delta.ID {
		position = -1
	}
	if position < 0 {
		key := a.nextKey()
		if delta.Index != nil {
			if _, used := a.slots[*delta.Index]; !used {
				key = *delta.Index
			}
		}
		if a.slots == nil {
			a.slots = make(map[int]int)
		}
		a.calls = append(a.calls, ToolCall{})
		a.keys = append(a.keys, key)
		position = len(a.calls) - 1
		a.slots[key] = position
		if delta.Index != nil {
			a.slots[*delta.Index] = position
		}
	}

	call := &a.calls[position]
	if call.ID == "" {
		call.ID = delta.ID
	}
	if call.Type == "" {
		call.Type = delta.Type
	}
	if call.Function.Name == "" {
		call.Function.Name = delta.Function.Name
	}
	call.Function.Arguments += delta.Function.Arguments
	a.last = position
}

func (a *toolCallAssembler) nextKey() int {
	next := 0
	for _, key := range a.keys {
		if key >= next {
			next = key + 1
		}
	}
	return next
}

func (a *toolCallAssembler) result() []ToolCall {
	if len(a.calls) == 0 {
		return nil
	}
	order := make([]int, len(a.calls))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(i, j int) bool { return a.keys[order[i]] < a.keys[order[j]] })
	ordered := make([]ToolCall, 0, len(order))
	for _, position := range order {
		call := a.calls[position]
		if call.Type == "" {
			call.Type = "function"
		}
		ordered = append(ordered, call)
	}
	return ordered
}
