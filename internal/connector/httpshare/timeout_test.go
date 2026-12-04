package httpshare

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// A request that outlives its connector's write timeout is answered (#154).
// Past the write deadline net/http closes the connection without a word; the
// client saw EOF, retried it as a transport error, and nothing was logged.

func TestARequestPastItsWriteTimeoutIsAnswered(t *testing.T) {
	port := freePort(t)
	cancelled := make(chan struct{})
	acquire(t, Spec{Owner: "api", Type: "rest", Port: port, Routes: []string{"/slow"},
		WriteTimeout: 500 * time.Millisecond,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
				close(cancelled)
			case <-time.After(3 * time.Second):
			}
			fmt.Fprint(w, "too late")
		}),
		OnTimeout: func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusGatewayTimeout)
			fmt.Fprint(w, `{"error":"request timed out"}`)
		},
	})

	start := time.Now()
	code, body := get(t, port, "/slow")
	if elapsed := time.Since(start); elapsed >= 500*time.Millisecond {
		t.Errorf("answered after %v, at or past the write timeout", elapsed)
	}
	if code != http.StatusGatewayTimeout || body != `{"error":"request timed out"}` {
		t.Errorf("got %d %q, want the connector's timeout answer", code, body)
	}
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Error("the handler's context was not cancelled, so its work carries on for nobody")
	}
}

func TestATimeoutWithoutAnAnswerOfItsOwnIsA504(t *testing.T) {
	port := freePort(t)
	acquire(t, Spec{Owner: "api", Type: "rest", Port: port, Routes: []string{"/slow"},
		WriteTimeout: 300 * time.Millisecond,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}),
	})
	if code, _ := get(t, port, "/slow"); code != http.StatusGatewayTimeout {
		t.Errorf("got %d, want 504", code)
	}
}

func TestAFastRequestIsUntouched(t *testing.T) {
	port := freePort(t)
	acquire(t, Spec{Owner: "api", Type: "rest", Port: port, Routes: []string{"/fast"},
		WriteTimeout: 500 * time.Millisecond,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Who", "api")
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, "done")
		}),
	})
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/fast", port))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusCreated || string(body) != "done" || resp.Header.Get("X-Who") != "api" {
		t.Errorf("got %d %q %v", resp.StatusCode, body, resp.Header)
	}
}

// A response already under way cannot be replaced by another: it keeps going,
// and only the write deadline bounds it, as before.
func TestAResponseAlreadyStartedIsNotReplaced(t *testing.T) {
	port := freePort(t)
	acquire(t, Spec{Owner: "api", Type: "rest", Port: port, Routes: []string{"/stream"},
		WriteTimeout: time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, "a")
			w.(http.Flusher).Flush()
			time.Sleep(950 * time.Millisecond)
			fmt.Fprint(w, "b")
		}),
	})
	if code, body := get(t, port, "/stream"); code != 200 || body != "ab" {
		t.Errorf("got %d %q, want the handler's own response", code, body)
	}
}

// An upgrade (a WebSocket) takes the connection over: there is no response to
// answer with.
func TestAnUpgradeIsLeftAlone(t *testing.T) {
	port := freePort(t)
	acquire(t, Spec{Owner: "api", Type: "graphql", Port: port, Routes: []string{"/ws"},
		WriteTimeout: time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(950 * time.Millisecond)
			conn, buf, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Errorf("hijack: %v", err)
				return
			}
			defer conn.Close()
			fmt.Fprint(buf, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: test\r\nConnection: Upgrade\r\n\r\n")
			buf.Flush()
		}),
	})
	conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprint(conn, "GET /ws HTTP/1.1\r\nHost: x\r\nUpgrade: test\r\nConnection: Upgrade\r\n\r\n")
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil || !strings.Contains(line, "101") {
		t.Errorf("got %q (%v), want the handler's own upgrade", line, err)
	}
}

// A panicking handler runs on a goroutine of its own here; its panic must
// not take the process down.
func TestAPanicInAGuardedHandlerDoesNotCrash(t *testing.T) {
	port := freePort(t)
	acquire(t, Spec{Owner: "api", Type: "rest", Port: port, Routes: []string{"/boom", "/ok"},
		WriteTimeout: time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/boom" {
				panic("boom")
			}
			fmt.Fprint(w, "ok")
		}),
	})
	if resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/boom", port)); err == nil {
		resp.Body.Close()
	}
	if code, body := get(t, port, "/ok"); code != 200 || body != "ok" {
		t.Errorf("after a panic: %d %q", code, body)
	}
}
