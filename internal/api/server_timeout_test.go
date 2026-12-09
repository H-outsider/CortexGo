package api

import (
	"context"
	"net"
	"net/http"
	"testing"
	"time"
)

func TestApplyServerTimeoutsFillsOnlyZeroValues(t *testing.T) {
	srv := &http.Server{ReadTimeout: -1, IdleTimeout: time.Minute}
	applyServerTimeouts(srv)
	if srv.ReadHeaderTimeout != DefaultReadHeaderTimeout {
		t.Fatalf("ReadHeaderTimeout=%v", srv.ReadHeaderTimeout)
	}
	if srv.ReadTimeout != -1 || srv.IdleTimeout != time.Minute {
		t.Fatalf("explicit values overwritten: read=%v idle=%v", srv.ReadTimeout, srv.IdleTimeout)
	}
	if srv.WriteTimeout != 0 {
		t.Fatalf("WriteTimeout must stay unset for SSE, got %v", srv.WriteTimeout)
	}
}

func TestServeClosesConnectionThatNeverFinishesHeaders(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.NotFoundHandler(), ReadHeaderTimeout: 50 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serveUntilDone(ctx, srv, func() error { return srv.Serve(listener) }) }()
	defer func() { cancel(); <-done }()

	conn, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("GET / HTTP/1.1\r\nHost: x\r\n")); err != nil { // headers never end
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 1)
	for {
		if _, err := conn.Read(buf); err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				t.Fatal("server kept a connection with unfinished headers open")
			}
			return // connection closed by the server, as expected
		}
	}
}
