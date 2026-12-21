package websocket

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/matutetandil/mycel/v3/internal/ratelimit"
)

// #182: the service-wide limit reached REST only. A request over it is
// refused with a 429 before the server reads it.
func TestTheServiceWideLimitAppliesToWebSocket(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	server := New("api", &Config{Port: port, Host: "127.0.0.1", Path: "/ws", PingInterval: time.Second, PongTimeout: time.Second}, logger)
	limiter := ratelimit.New(&ratelimit.Config{Enabled: true, RequestsPerSecond: 0.001, Burst: 2, KeyExtractor: "ip"})
	defer limiter.Close()
	server.SetRateLimiter(limiter)
	if err := server.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close(context.Background()) })

	client := &http.Client{Timeout: 300 * time.Millisecond}
	refused := 0
	var body string
	for i := 0; i < 5; i++ {
		req, _ := http.NewRequest("GET", fmt.Sprintf("http://127.0.0.1:%d/ws", port), strings.NewReader(""))
		resp, err := client.Do(req)
		if err != nil {
			continue // an accepted stream that stays open
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			refused++
			b, _ := io.ReadAll(resp.Body)
			body = string(b)
		}
		resp.Body.Close()
	}
	if refused != 3 {
		t.Fatalf("%d of 5 refused with a burst of 2, want 3", refused)
	}
	if !strings.Contains(body, "rate limit exceeded") {
		t.Errorf("refusal body = %q", body)
	}
}
