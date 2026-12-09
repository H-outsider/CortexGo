package core

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"github.com/cortexgo/cortexgo/internal/tool"
)

// Runs publish from concurrent workers; the in-memory sink must not race or
// lose events (run with -race).
func TestMemoryEventSinkIsSafeForConcurrentPublish(t *testing.T) {
	sink := &MemoryEventSink{}
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				_ = sink.Publish(context.Background(), Event{Type: "step"})
			}
		}()
	}
	wg.Wait()
	if got := len(sink.Snapshot()); got != 800 {
		t.Fatalf("events = %d, want 800", got)
	}
}

func TestMemoryEventSinkSnapshotIsACopy(t *testing.T) {
	sink := &MemoryEventSink{}
	_ = sink.Publish(context.Background(), Event{ID: "a"})
	snapshot := sink.Snapshot()
	snapshot[0].ID = "mutated"
	if sink.Snapshot()[0].ID != "a" {
		t.Fatal("snapshot aliases the sink's storage")
	}
}

func TestChannelEventSinkDeliversAndHonoursCancellation(t *testing.T) {
	sink := NewChannelEventSink(0)
	if cap(sink.Events) != 1 {
		t.Fatalf("capacity = %d, want minimum of 1", cap(sink.Events))
	}
	if err := sink.Publish(context.Background(), Event{ID: "first"}); err != nil {
		t.Fatal(err)
	}
	if got := <-sink.Events; got.ID != "first" {
		t.Fatalf("got %q", got.ID)
	}
	// Fill the buffer, then a publish with a cancelled context must return
	// instead of blocking the caller.
	_ = sink.Publish(context.Background(), Event{ID: "fill"})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := sink.Publish(ctx, Event{ID: "blocked"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestDefinitionToolExposesDefinition(t *testing.T) {
	d := tool.Definition{Name: "n", Description: "d", InputSchema: json.RawMessage(`{}`)}
	var tl Tool = DefinitionTool{Definition: d}
	if tl.Name() != "n" || tl.Description() != "d" || string(tl.InputSchema()) != `{}` {
		t.Fatalf("tool = %#v", tl)
	}
}
