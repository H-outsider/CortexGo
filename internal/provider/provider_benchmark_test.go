package provider

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

// staticTransport serves a fixed response body without touching the network so
// benchmarks measure request encoding and response decoding only.
type staticTransport struct{ body string }

func (s staticTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		_, _ = io.Copy(io.Discard, req.Body)
		_ = req.Body.Close()
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(s.body)),
		Request:    req,
	}, nil
}

func benchmarkStreamBody(contentEvents int) string {
	var b strings.Builder
	for i := 0; i < contentEvents; i++ {
		fmt.Fprintf(&b, "data: {\"model\":\"m\",\"choices\":[{\"delta\":{\"content\":\"token-%d \"}}]}\n\n", i)
	}
	b.WriteString(`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call-1","type":"function","function":{"name":"lookup","arguments":"{\"id\":"}}]}}]}` + "\n\n")
	for i := 0; i < 20; i++ {
		b.WriteString(`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1"}}]}}]}` + "\n\n")
	}
	b.WriteString(`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"}"}}]},"finish_reason":"tool_calls"}]}` + "\n\n")
	b.WriteString(`data: {"usage":{"prompt_tokens":10,"completion_tokens":500,"total_tokens":510}}` + "\n\n")
	b.WriteString("data: [DONE]\n\n")
	return b.String()
}

func BenchmarkChatStreamDecode(b *testing.B) {
	for _, events := range []int{50, 1000} {
		b.Run(fmt.Sprintf("events=%d", events), func(b *testing.B) {
			body := benchmarkStreamBody(events)
			p := OpenAICompatible{BaseURL: "http://bench", Model: "m", HTTPClient: &http.Client{Transport: staticTransport{body: body}}}
			messages := []Message{{Role: "user", Content: "hi"}}
			ctx := context.Background()
			b.SetBytes(int64(len(body)))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				result, err := p.ChatStream(ctx, messages, func(string) error { return nil })
				if err != nil || len(result.ToolCalls) != 1 {
					b.Fatalf("result = %#v err = %v", result, err)
				}
			}
		})
	}
}

func BenchmarkChat(b *testing.B) {
	body := `{"model":"m","choices":[{"message":{"role":"assistant","content":"hello there"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`
	p := OpenAICompatible{BaseURL: "http://bench", Model: "m", HTTPClient: &http.Client{Transport: staticTransport{body: body}}}
	messages := make([]Message, 0, 40)
	for i := 0; i < 40; i++ {
		messages = append(messages, Message{Role: "user", Content: strings.Repeat("context ", 20)})
	}
	ctx := context.Background()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := p.Chat(ctx, messages); err != nil {
			b.Fatal(err)
		}
	}
}
