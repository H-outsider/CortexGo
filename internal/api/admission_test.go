package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cortexgo/cortexgo/internal/agent"
	"github.com/cortexgo/cortexgo/internal/memory"
	"github.com/cortexgo/cortexgo/internal/provider"
	"github.com/cortexgo/cortexgo/internal/reliability"
)

type panicModel struct{}

func (panicModel) Chat(context.Context, []provider.Message) (provider.ChatResult, error) {
	panic("provider bug")
}

func (panicModel) ChatStream(context.Context, []provider.Message, func(string) error) (provider.ChatResult, error) {
	panic("provider bug")
}

func TestAdmissionPermitIsReleasedWhenHandlerPanics(t *testing.T) {
	for _, body := range []string{`{"input":"hi"}`, `{"input":"hi","stream":true}`} {
		s := NewServer(agent.New(panicModel{}, memory.NewInMemory()))
		s.Admission = reliability.NewAdmissionController(nil, reliability.AdmissionLimit{MaxConcurrent: 1})
		h := s.Handler()
		func() {
			defer func() { _ = recover() }() // net/http recovers handler panics the same way
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/chat", strings.NewReader(body)))
		}()
		if usage := s.Admission.Snapshot("default"); usage.InFlight != 0 {
			t.Fatalf("%s: concurrency slot leaked after panic: %#v", body, usage)
		}
	}
}

// disconnectingModel streams some output and then observes the client going away.
type disconnectingModel struct {
	cancel context.CancelFunc
	chunks int
}

func (m disconnectingModel) Chat(context.Context, []provider.Message) (provider.ChatResult, error) {
	return provider.ChatResult{Content: "x"}, nil
}

func (m disconnectingModel) ChatStream(ctx context.Context, _ []provider.Message, onDelta func(string) error) (provider.ChatResult, error) {
	for i := 0; i < m.chunks; i++ {
		if err := onDelta(strings.Repeat("word ", 40)); err != nil {
			return provider.ChatResult{}, err
		}
	}
	m.cancel()
	if err := onDelta("tail"); err != nil {
		return provider.ChatResult{}, err
	}
	return provider.ChatResult{Content: "done", Usage: provider.Usage{TotalTokens: 1000}}, nil
}

func TestStreamingDisconnectStillChargesDeliveredOutput(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := NewServer(agent.New(disconnectingModel{cancel: cancel, chunks: 5}, memory.NewInMemory()))
	s.Admission = reliability.NewAdmissionController(nil, reliability.AdmissionLimit{MaxTokens: 100000})
	s.AdmissionEstimator = func(_, _ string) (int, float64) { return 10, 0 }
	req := httptest.NewRequest(http.MethodPost, "/chat", strings.NewReader(`{"input":"hi","stream":true}`)).WithContext(ctx)
	recorder := httptest.NewRecorder()
	s.Handler().ServeHTTP(recorder, req)
	if !strings.Contains(recorder.Body.String(), "word") {
		t.Fatalf("no output was streamed: %s", recorder.Body)
	}
	usage := s.Admission.Snapshot("default")
	if usage.InFlight != 0 {
		t.Fatalf("permit not released: %#v", usage)
	}
	// 5 deltas * 200 bytes were delivered; at ~4 bytes/token that is ~250
	// tokens. Refunding to zero would let clients bypass the token budget by
	// disconnecting just before the stream completes.
	if usage.Tokens < 250 {
		t.Fatalf("delivered output was refunded: tokens=%d", usage.Tokens)
	}
}

func TestStreamingFailureBeforeOutputRefundsReservation(t *testing.T) {
	s := NewServer(agent.New(sensitiveModel{err: &provider.Error{Op: "stream", Kind: provider.ErrorServer}}, memory.NewInMemory()))
	s.Admission = reliability.NewAdmissionController(nil, reliability.AdmissionLimit{MaxTokens: 100})
	s.AdmissionEstimator = func(_, _ string) (int, float64) { return 50, 0 }
	s.Handler().ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/chat", strings.NewReader(`{"input":"hi","stream":true}`)))
	if usage := s.Admission.Snapshot("default"); usage.Tokens != 0 || usage.InFlight != 0 {
		t.Fatalf("usage = %#v", usage)
	}
}
