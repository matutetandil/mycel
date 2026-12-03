package httpserve

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

func serve(t *testing.T, handler http.Handler) (*http.Server, string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: handler}
	go func() { _ = srv.Serve(DropSilentOnShutdown(srv, ln)) }()
	return srv, ln.Addr().String()
}

func shutdownTime(t *testing.T, srv *http.Server) time.Duration {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start := time.Now()
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	return time.Since(start)
}

// A connection that never sent a byte held Shutdown for five seconds.
func TestShutdownDoesNotWaitForAConnectionThatSentNothing(t *testing.T) {
	srv, addr := serve(t, http.NotFoundHandler())
	silent, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	time.Sleep(50 * time.Millisecond) // accepted by the server

	if took := shutdownTime(t, srv); took > time.Second {
		t.Errorf("shutdown took %v waiting for a connection that sent nothing", took)
	}
	// And the server closed it.
	_ = silent.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := silent.Read(make([]byte, 1)); err != io.EOF {
		t.Errorf("the silent connection was not closed: %v", err)
	}
}

// A request in flight still finishes: only silence is dropped.
func TestShutdownStillWaitsForARequestInFlight(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{})
	srv, addr := serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		fmt.Fprint(w, "done")
	}))
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fmt.Fprint(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	<-started

	go func() {
		time.Sleep(300 * time.Millisecond)
		close(release)
	}()
	if took := shutdownTime(t, srv); took < 250*time.Millisecond {
		t.Errorf("shutdown returned after %v, before the request in flight finished", took)
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatalf("the request in flight was cut: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "done") {
		t.Errorf("body = %q", body)
	}
}
