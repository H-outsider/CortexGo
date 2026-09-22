package agent

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/cortexgo/cortexgo/internal/memory"
	"github.com/cortexgo/cortexgo/internal/provider"
)

func TestAgentValidationReturnsTypedErrors(t *testing.T) {
	missingModel := New(nil, memory.NewInMemory())
	var configErr *ConfigError
	if err := missingModel.Validate(); !errors.As(err, &configErr) || configErr.Field != "model" || !errors.Is(err, ErrInvalidAgent) {
		t.Fatalf("missing model error = %v", err)
	}
	if _, err := missingModel.Chat(context.Background(), "session", "hello"); !errors.Is(err, ErrInvalidAgent) {
		t.Fatalf("chat missing model error = %v", err)
	}

	missingMemory := New(provider.Echo{}, nil)
	if err := missingMemory.Validate(); !errors.As(err, &configErr) || configErr.Field != "memory" {
		t.Fatalf("missing memory error = %v", err)
	}

	valid := New(provider.Echo{}, memory.NewInMemory())
	if _, err := valid.Chat(context.Background(), " ", "hello"); !errors.As(err, &configErr) || configErr.Field != "sessionID" {
		t.Fatalf("empty session error = %v", err)
	}
}

func TestLocalSessionLockerCleansUpAndHonorsCancellation(t *testing.T) {
	locker := NewLocalSessionLocker()
	ctx := context.Background()
	release, err := locker.Acquire(ctx, "tenant-a\x00session-1")
	if err != nil {
		t.Fatal(err)
	}

	waitCtx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if _, err := locker.Acquire(waitCtx, "tenant-a\x00session-1"); err == nil {
		t.Fatal("expected cancellation while waiting for session lock")
	}
	otherRelease, err := locker.Acquire(ctx, "tenant-b\x00session-1")
	if err != nil {
		t.Fatalf("same session ID in another tenant should not block: %v", err)
	}
	otherRelease()
	release()

	lastRelease, err := locker.Acquire(ctx, "tenant-a\x00session-1")
	if err != nil {
		t.Fatalf("lock was not released: %v", err)
	}
	lastRelease()
}

func TestAgentSerializesSameTenantSession(t *testing.T) {
	model := &blockingModel{entered: make(chan struct{}, 2), release: make(chan struct{})}
	a := New(model, memory.NewInMemory())

	ctx := WithTenantID(context.Background(), "tenant-a")
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		if _, err := a.Chat(ctx, "session-1", "first"); err != nil {
			t.Errorf("first chat: %v", err)
		}
	}()
	select {
	case <-model.entered:
	case <-time.After(time.Second):
		t.Fatal("first model call did not start")
	}

	secondDone := make(chan struct{})
	go func() {
		defer close(secondDone)
		if _, err := a.Chat(ctx, "session-1", "second"); err != nil {
			t.Errorf("second chat: %v", err)
		}
	}()
	select {
	case <-model.entered:
		t.Fatal("same session entered the model concurrently")
	case <-time.After(30 * time.Millisecond):
	}

	close(model.release)
	wg.Wait()
	select {
	case <-secondDone:
	case <-time.After(time.Second):
		t.Fatal("second chat did not finish")
	}
	history, err := a.memory.List(ctx, "session-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 4 {
		t.Fatalf("expected two complete turns, got %d messages: %#v", len(history), history)
	}
}

func TestAgentAllowsSameSessionIDAcrossTenants(t *testing.T) {
	model := &blockingModel{entered: make(chan struct{}, 2), release: make(chan struct{})}
	a := New(model, memory.NewInMemory())

	var wg sync.WaitGroup
	for _, tenant := range []string{"tenant-a", "tenant-b"} {
		wg.Add(1)
		go func(tenant string) {
			defer wg.Done()
			if _, err := a.Chat(WithTenantID(context.Background(), tenant), "same", tenant); err != nil {
				t.Errorf("chat for %s: %v", tenant, err)
			}
		}(tenant)
	}
	for range 2 {
		select {
		case <-model.entered:
		case <-time.After(time.Second):
			t.Fatal("different tenants were unexpectedly serialized")
		}
	}
	close(model.release)
	wg.Wait()
}

func TestAgentsRejectStaleSessionVersionAcrossInstances(t *testing.T) {
	path := filepath.Join(t.TempDir(), "memory.json")
	firstStore, err := memory.OpenFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	secondStore, err := memory.OpenFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	model := &blockingModel{entered: make(chan struct{}, 2), release: make(chan struct{})}
	agents := []*Agent{New(model, firstStore), New(model, secondStore)}

	errs := make(chan error, len(agents))
	for i, a := range agents {
		go func(n int, a *Agent) {
			_, err := a.Chat(context.Background(), "shared", []string{"first", "second"}[n])
			errs <- err
		}(i, a)
	}
	for range agents {
		select {
		case <-model.entered:
		case <-time.After(time.Second):
			t.Fatal("concurrent agents did not reach the model")
		}
	}
	close(model.release)

	var succeeded, conflicted int
	for range agents {
		switch err := <-errs; {
		case err == nil:
			succeeded++
		case errors.Is(err, memory.ErrVersionConflict):
			conflicted++
		default:
			t.Fatalf("unexpected chat error: %v", err)
		}
	}
	if succeeded != 1 || conflicted != 1 {
		t.Fatalf("succeeded=%d conflicted=%d", succeeded, conflicted)
	}
	history, err := firstStore.List(context.Background(), "shared")
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 2 || history[0].Role != "user" || history[1].Role != "assistant" {
		t.Fatalf("history after conflict = %#v", history)
	}
}

func TestStreamCallbackFailureCancelsModelAndDoesNotPersistPartialReply(t *testing.T) {
	store := memory.NewInMemory()
	model := &cancelAwareStreamModel{canceled: make(chan struct{})}
	a := New(model, store)
	callbackErr := errors.New("client write failed")

	_, err := a.ChatStreamWithResult(context.Background(), "stream-failure", "hello", func(string) error {
		return callbackErr
	})
	if !errors.Is(err, callbackErr) {
		t.Fatalf("stream error = %v", err)
	}
	select {
	case <-model.canceled:
	case <-time.After(time.Second):
		t.Fatal("model context was not canceled after callback failure")
	}
	if history, err := store.List(context.Background(), "stream-failure"); err != nil || len(history) != 0 {
		t.Fatalf("partial stream was persisted: history=%#v err=%v", history, err)
	}
}

func TestStreamRequestCancellationDoesNotPersistPartialReply(t *testing.T) {
	store := memory.NewInMemory()
	model := &cancelAwareStreamModel{emitted: make(chan struct{}), canceled: make(chan struct{})}
	a := New(model, store)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := a.ChatStreamWithResult(ctx, "stream-canceled", "hello", func(string) error { return nil })
		done <- err
	}()
	select {
	case <-model.emitted:
	case <-time.After(time.Second):
		t.Fatal("model did not emit partial output")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("stream error = %v", err)
	}
	if history, err := store.List(context.Background(), "stream-canceled"); err != nil || len(history) != 0 {
		t.Fatalf("canceled stream was persisted: history=%#v err=%v", history, err)
	}
}

type blockingModel struct {
	entered chan struct{}
	release chan struct{}
}

type cancelAwareStreamModel struct {
	emitted  chan struct{}
	canceled chan struct{}
}

func (m *cancelAwareStreamModel) Chat(ctx context.Context, _ []provider.Message) (provider.ChatResult, error) {
	return provider.ChatResult{}, ctx.Err()
}

func (m *cancelAwareStreamModel) ChatStream(ctx context.Context, _ []provider.Message, onDelta func(string) error) (provider.ChatResult, error) {
	if m.emitted != nil {
		close(m.emitted)
	}
	if err := onDelta("partial"); err != nil {
		select {
		case <-ctx.Done():
			close(m.canceled)
		case <-time.After(time.Second):
			return provider.ChatResult{}, errors.New("stream context was not canceled")
		}
		return provider.ChatResult{}, err
	}
	<-ctx.Done()
	if m.canceled != nil {
		close(m.canceled)
	}
	return provider.ChatResult{}, ctx.Err()
}

func (m *blockingModel) Chat(ctx context.Context, messages []provider.Message) (provider.ChatResult, error) {
	m.entered <- struct{}{}
	select {
	case <-m.release:
	case <-ctx.Done():
		return provider.ChatResult{}, ctx.Err()
	}
	return provider.ChatResult{Content: messages[len(messages)-1].Content, Model: "blocking", FinishReason: "stop"}, nil
}
