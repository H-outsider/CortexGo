package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cortexgo/cortexgo/internal/agent"
	"github.com/cortexgo/cortexgo/internal/provider"
)

func envMap(values map[string]string) func(string) string {
	return func(key string) string { return values[key] }
}

func TestRunEchoREPL(t *testing.T) {
	var stdout, stderr bytes.Buffer
	stdin := strings.NewReader("\nhello\n/exit\nnever sent\n")
	err := run(context.Background(), []string{"-stream=false", "-show-usage"}, envMap(nil), stdin, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "hello") || strings.Contains(stdout.String(), "never sent") {
		t.Fatalf("stdout = %q", stdout.String())
	}
	if !strings.Contains(stderr.String(), "provider=echo session=default") || !strings.Contains(stderr.String(), "usage model=") {
		t.Fatalf("stderr = %q", stderr.String())
	}
}

func TestRunStreamsUntilEOF(t *testing.T) {
	var stdout, stderr bytes.Buffer
	memoryFile := filepath.Join(t.TempDir(), "memory.json")
	env := envMap(map[string]string{"CORTEXGO_SESSION_ID": "s1", "CORTEXGO_TOOLS": "off", "CORTEXGO_MEMORY_FILE": memoryFile})
	if err := run(context.Background(), nil, env, strings.NewReader("streamed"), &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "streamed") || !strings.Contains(stderr.String(), "agent> ") || !strings.Contains(stderr.String(), "session=s1") {
		t.Fatalf("stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
}

func TestRunHelpIsNotAnError(t *testing.T) {
	var stderr bytes.Buffer
	if err := run(context.Background(), []string{"-h"}, envMap(nil), strings.NewReader(""), io.Discard, &stderr); err != nil {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(stderr.String(), "-provider") {
		t.Fatalf("usage not printed: %q", stderr.String())
	}
}

func TestRunReportsConfigurationErrors(t *testing.T) {
	cases := map[string][]string{
		"flag provided but not defined": {"-nope"},
		"unsupported provider":          {"-provider=nope"},
		"require -provider=openai":      {"-knowledge-query=x"},
	}
	for want, args := range cases {
		err := run(context.Background(), args, envMap(nil), strings.NewReader(""), io.Discard, io.Discard)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("args %v: err = %v, want %q", args, err, want)
		}
	}
}

// blockingReader never returns, like an idle terminal.
type blockingReader struct{ done chan struct{} }

func (r blockingReader) Read([]byte) (int, error) {
	<-r.done
	return 0, io.EOF
}

// A shutdown signal must end the REPL even while it waits for input.
func TestRunStopsOnCancellationWhileWaitingForInput(t *testing.T) {
	reader := blockingReader{done: make(chan struct{})}
	defer close(reader.done)
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() { result <- run(ctx, nil, envMap(nil), reader, io.Discard, io.Discard) }()
	time.Sleep(10 * time.Millisecond)
	cancel()
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("run did not return after cancellation")
	}
}

type scriptedChatter struct {
	err    error
	cancel context.CancelFunc
}

func (s scriptedChatter) ChatWithResult(context.Context, string, string) (agent.ChatResult, error) {
	if s.cancel != nil {
		s.cancel()
	}
	return agent.ChatResult{}, s.err
}

func (s scriptedChatter) ChatStreamWithResult(ctx context.Context, session, input string, _ func(string) error) (agent.ChatResult, error) {
	return s.ChatWithResult(ctx, session, input)
}

func TestChatLoopErrorHandling(t *testing.T) {
	boom := errors.New("provider down")
	err := chatLoop(context.Background(), config{}, scriptedChatter{err: boom}, strings.NewReader("hi\n"), io.Discard, io.Discard)
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want provider error", err)
	}
	// An error caused by an interrupt is a clean exit.
	ctx, cancel := context.WithCancel(context.Background())
	err = chatLoop(ctx, config{stream: true}, scriptedChatter{err: context.Canceled, cancel: cancel}, strings.NewReader("hi\n"), io.Discard, io.Discard)
	if err != nil {
		t.Fatalf("err = %v, want nil after cancellation", err)
	}
}

func TestEnvHelpers(t *testing.T) {
	env := envMap(map[string]string{"S": " v ", "I": "7", "NEG": "-1", "BAD": "x", "D": "2s", "ZERO": "0s", "T": "Yes", "F": "off"})
	if envDefault(env, "S", "f") != "v" || envDefault(env, "MISSING", "f") != "f" {
		t.Fatal("envDefault")
	}
	if envInt(env, "I", 1) != 7 || envInt(env, "NEG", 1) != 1 || envInt(env, "BAD", 1) != 1 || envInt(env, "MISSING", 1) != 1 {
		t.Fatal("envInt")
	}
	if envDuration(env, "D", time.Second) != 2*time.Second || envDuration(env, "ZERO", time.Second) != time.Second || envDuration(env, "BAD", time.Second) != time.Second {
		t.Fatal("envDuration")
	}
	if !envBool(env, "T", false) || envBool(env, "F", true) || !envBool(env, "BAD", true) {
		t.Fatal("envBool")
	}
}

func TestNewModelOpenAIAndUnsupported(t *testing.T) {
	if _, err := newModel("openai", provider.OpenAICompatible{}); err == nil {
		t.Fatal("openai without base URL must fail")
	}
	model, err := newModel(" OpenAI ", provider.OpenAICompatible{BaseURL: "http://x", Model: "m"})
	if err != nil || model.(provider.OpenAICompatible).Model != "m" {
		t.Fatalf("model=%#v err=%v", model, err)
	}
	if _, err := newModel("other", provider.OpenAICompatible{}); err == nil {
		t.Fatal("unsupported provider must fail")
	}
}
