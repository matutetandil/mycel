package grpc

import (
	"context"
	"io"
	"log/slog"
	"net"
	"strings"
	"testing"

	"github.com/matutetandil/mycel/v3/internal/ratelimit"
)

// #182: the service-wide limit reached REST only. Over a real connection, so
// the test covers the wiring from SetRateLimiter to a refused call, not the
// interceptor alone.
func TestTheServiceWideLimitAppliesToGRPC(t *testing.T) {
	dir := protoDir(t)
	port := freePort(t)
	server := NewServerConnector("api", &ServerConfig{
		Host: "127.0.0.1", Port: port,
		ProtoPath: dir, ProtoFiles: []string{"user.proto"},
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := server.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	limiter := ratelimit.New(&ratelimit.Config{Enabled: true, RequestsPerSecond: 1, Burst: 2, KeyExtractor: "ip"})
	defer limiter.Close()
	server.SetRateLimiter(limiter)

	ran := 0
	server.RegisterRoute("UserService/GetUser", func(ctx context.Context, input map[string]interface{}) (interface{}, error) {
		ran++
		return map[string]interface{}{"id": 1, "name": "Ada"}, nil
	})
	if err := server.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close(context.Background()) })
	address := net.JoinHostPort("127.0.0.1", itoa(port))
	waitForListener(t, address)

	client := dialing(t, dir, address)
	var last error
	refused := 0
	for i := 0; i < 6; i++ {
		if _, err := client.Call(context.Background(), "UserService/GetUser", map[string]interface{}{"id": 1}); err != nil {
			refused++
			last = err
		}
	}
	if refused < 4 {
		t.Fatalf("%d of 6 calls refused with a burst of 2, want at least 4", refused)
	}
	if ran > 2 {
		t.Errorf("the flow ran %d times; refused calls must not reach it", ran)
	}
	if !strings.Contains(last.Error(), "ResourceExhausted") && !strings.Contains(last.Error(), "rate limit") {
		t.Errorf("refusal = %v, want ResourceExhausted", last)
	}
}
