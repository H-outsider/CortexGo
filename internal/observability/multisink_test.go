package observability

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cortexgo/cortexgo/internal/core"
	"github.com/cortexgo/cortexgo/internal/telemetry"
)

type recordingSink struct {
	err    error
	events []core.Event
	models []telemetry.ModelEvent
}

func (s *recordingSink) Publish(_ context.Context, e core.Event) error {
	s.events = append(s.events, e)
	return s.err
}

func (s *recordingSink) RecordModel(_ context.Context, e telemetry.ModelEvent) {
	s.models = append(s.models, e)
}

// One failing exporter (for example an unreachable Langfuse) must not stop
// the remaining sinks from receiving the event.
func TestMultiSinkPublishesToAllSinksAndJoinsErrors(t *testing.T) {
	errFirst := errors.New("first down")
	errThird := errors.New("third down")
	first := &recordingSink{err: errFirst}
	second := &recordingSink{}
	third := &recordingSink{err: errThird}
	err := MultiSink{first, second, third}.Publish(context.Background(), core.Event{ID: "e1"})
	if !errors.Is(err, errFirst) || !errors.Is(err, errThird) {
		t.Fatalf("err = %v, want both sink errors", err)
	}
	for i, sink := range []*recordingSink{first, second, third} {
		if len(sink.events) != 1 {
			t.Fatalf("sink %d received %d events", i, len(sink.events))
		}
	}
	if err := (MultiSink{second}).Publish(context.Background(), core.Event{}); err != nil {
		t.Fatalf("healthy sinks returned %v", err)
	}
}

func TestMultiSinkRecordsModelOnEverySink(t *testing.T) {
	a, b := &recordingSink{}, &recordingSink{}
	MultiSink{a, b}.RecordModel(context.Background(), telemetry.ModelEvent{Model: "m"})
	if len(a.models) != 1 || len(b.models) != 1 {
		t.Fatalf("a=%d b=%d", len(a.models), len(b.models))
	}
}

type ingestionCapture struct {
	mu     sync.Mutex
	bodies []string
}

func (c *ingestionCapture) server(t *testing.T, status int) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		c.bodies = append(c.bodies, string(data))
		c.mu.Unlock()
		w.WriteHeader(status)
	}))
	t.Cleanup(s.Close)
	return s
}

// Two generations that start in the same clock tick (common under load and
// on platforms with coarse timers) must not share an ingestion ID, or the
// backend treats the second as an update of the first.
func TestLangfuseGenerationIDsAreUnique(t *testing.T) {
	capture := &ingestionCapture{}
	s := capture.server(t, http.StatusOK)
	l := &Langfuse{BaseURL: s.URL + "/", PublicKey: "pk", SecretKey: "sk"}
	started := time.Unix(1700000000, 0)
	l.RecordModel(context.Background(), telemetry.ModelEvent{Operation: "chat", Model: "m", StartedAt: started})
	l.RecordModel(context.Background(), telemetry.ModelEvent{Operation: "chat", Model: "m", StartedAt: started, Err: errors.New("boom")})

	ids := map[string]bool{}
	for _, body := range capture.bodies {
		var payload struct {
			Batch []ingestionEvent `json:"batch"`
		}
		if err := json.Unmarshal([]byte(body), &payload); err != nil || len(payload.Batch) != 1 {
			t.Fatalf("body %s err %v", body, err)
		}
		if payload.Batch[0].Type != "generation-create" {
			t.Fatalf("type = %s", payload.Batch[0].Type)
		}
		ids[payload.Batch[0].ID] = true
	}
	if len(capture.bodies) != 2 || len(ids) != 2 {
		t.Fatalf("bodies=%d unique ids=%d", len(capture.bodies), len(ids))
	}
	if !strings.Contains(capture.bodies[1], `"statusMessage":"boom"`) {
		t.Fatalf("error not exported: %s", capture.bodies[1])
	}
}

func TestLangfuseReportsConfigurationAndHTTPErrors(t *testing.T) {
	if err := (&Langfuse{}).Publish(context.Background(), core.Event{}); err == nil || !strings.Contains(err.Error(), "incomplete") {
		t.Fatalf("err = %v", err)
	}
	capture := &ingestionCapture{}
	s := capture.server(t, http.StatusUnauthorized)
	l := &Langfuse{BaseURL: s.URL, PublicKey: "pk", SecretKey: "sk", HTTPClient: s.Client()}
	err := l.Publish(context.Background(), core.Event{ID: "e", Type: "step"})
	if err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(capture.bodies[0], `"span-create"`) {
		t.Fatalf("body = %s", capture.bodies[0])
	}
	unreachable := &Langfuse{BaseURL: "http://127.0.0.1:1", PublicKey: "pk", SecretKey: "sk"}
	if err := unreachable.Publish(context.Background(), core.Event{}); err == nil {
		t.Fatal("expected transport error")
	}
}
