package tcp

import (
	"context"
	"errors"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/matutetandil/mycel/v3/internal/ratelimit"
)

// #182: the service-wide limit reached REST only. TCP counts connections as
// they are accepted; one over the limit is closed before anything is read.
func TestTheServiceWideLimitAppliesToTCPConnections(t *testing.T) {
	port := freePort(t)
	server, err := NewServer("api", "127.0.0.1", port, "json")
	if err != nil {
		t.Fatal(err)
	}
	limiter := ratelimit.New(&ratelimit.Config{Enabled: true, RequestsPerSecond: 0.001, Burst: 2, KeyExtractor: "ip"})
	defer limiter.Close()
	server.SetRateLimiter(limiter)
	if err := server.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := server.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close(context.Background()) })

	open, closed := 0, 0
	for i := 0; i < 5; i++ {
		conn, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(port), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_ = conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		_, err = conn.Read(make([]byte, 1))
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			open++ // still accepted and waiting for a request
		} else {
			closed++
		}
	}
	if open != 2 || closed != 3 {
		t.Fatalf("open %d, closed %d; want the burst of 2 accepted and the other 3 closed", open, closed)
	}
}
