package feishu

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cortexgo/cortexgo/internal/agent"
)

// gatedAgent blocks until released or its context ends.
type gatedAgent struct {
	started chan struct{}
	release chan struct{}
}

func (a *gatedAgent) ChatWithResult(ctx context.Context, _, _ string) (agent.ChatResult, error) {
	close(a.started)
	select {
	case <-a.release:
		return agent.ChatResult{Content: "完整答复"}, nil
	case <-ctx.Done():
		return agent.ChatResult{}, ctx.Err()
	}
}

// ctxSender records sends and fails like the real SDK when ctx is done.
type ctxSender struct {
	mu   sync.Mutex
	sent []string
}

func (s *ctxSender) SendText(ctx context.Context, _, text string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent = append(s.sent, text)
	return nil
}
func (s *ctxSender) ReplyText(ctx context.Context, _, text string) error {
	return s.SendText(ctx, "", text)
}
func (s *ctxSender) texts() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.sent...)
}

func privateEvent(t *testing.T, id string) []byte {
	t.Helper()
	return []byte(`{"event":{"sender":{"sender_id":{"open_id":"ou_1"}},"message":{"message_id":"` + id + `","chat_id":"oc_p","chat_type":"p2p","message_type":"text","content":"{\"text\":\"hi\"}"}}}`)
}

// The SDK cancels the event context as soon as the connection stops. A
// message that is being answered at that moment must still get its answer
// when it finishes within the shutdown grace period.
func TestShutdownLetsInFlightMessageFinish(t *testing.T) {
	a := &gatedAgent{started: make(chan struct{}), release: make(chan struct{})}
	sender := &ctxSender{}
	bot := &Bot{Agent: a, Sender: sender}
	eventCtx, stopConnection := context.WithCancel(context.Background())
	handled := make(chan error, 1)
	go func() {
		handled <- bot.handleSDKEvent(eventCtx, decodeEvent(t, string(privateEvent(t, "om_1"))), log.New(io.Discard, "", 0))
	}()
	<-a.started
	stopConnection()

	shutdown := make(chan error, 1)
	go func() { shutdown <- bot.Shutdown(context.Background()) }()
	select {
	case err := <-shutdown:
		t.Fatalf("shutdown returned before the in-flight message finished: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(a.release)
	if err := <-handled; err != nil {
		t.Fatal(err)
	}
	if err := <-shutdown; err != nil {
		t.Fatal(err)
	}
	if got := sender.texts(); len(got) != 1 || got[0] != "完整答复" {
		t.Fatalf("sent = %q", got)
	}
}

// When the grace period runs out the agent call is cancelled, but the user
// still gets the fallback reply instead of silence.
func TestShutdownGraceExceededStillSendsFallback(t *testing.T) {
	a := &gatedAgent{started: make(chan struct{}), release: make(chan struct{})}
	sender := &ctxSender{}
	var logs bytes.Buffer
	bot := &Bot{Agent: a, Sender: sender, Logger: log.New(&logs, "", 0)}
	eventCtx, stopConnection := context.WithCancel(context.Background())
	handled := make(chan error, 1)
	go func() {
		handled <- bot.handleSDKEvent(eventCtx, decodeEvent(t, string(privateEvent(t, "om_2"))), log.New(io.Discard, "", 0))
	}()
	<-a.started
	stopConnection()

	grace, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := bot.Shutdown(grace); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("shutdown err = %v", err)
	}
	if err := <-handled; err != nil {
		t.Fatal(err)
	}
	if got := sender.texts(); len(got) != 1 || !strings.Contains(got[0], "暂时无法处理") {
		t.Fatalf("sent = %q", got)
	}
	if !strings.Contains(logs.String(), "agent failed for message om_2") || strings.Contains(logs.String(), "hi") {
		t.Fatalf("logs = %q", logs.String())
	}
}

func TestEventsAfterShutdownAreRejected(t *testing.T) {
	a := &fakeAgent{result: agent.ChatResult{Content: "x"}}
	sender := &fakeSender{}
	bot := &Bot{Agent: a, Sender: sender}
	if err := bot.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	err := bot.handleSDKEvent(context.Background(), decodeEvent(t, string(privateEvent(t, "om_3"))), log.New(io.Discard, "", 0))
	if !errors.Is(err, ErrShuttingDown) || len(sender.sent) != 0 {
		t.Fatalf("err=%v sent=%v", err, sender.sent)
	}
}
