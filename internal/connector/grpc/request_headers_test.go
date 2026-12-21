package grpc

import (
	"context"
	"io"
	"log/slog"
	"net"
	"testing"

	"google.golang.org/grpc/metadata"
)

// #183 sibling: a gRPC flow got the message and nothing of the call's
// metadata, which is where a gRPC caller puts what an HTTP caller puts in
// headers.
func servingHeaders(t *testing.T, expose []string) (string, string, *map[string]interface{}) {
	t.Helper()
	dir := protoDir(t)
	port := freePort(t)
	server := NewServerConnector("api", &ServerConfig{
		Host: "127.0.0.1", Port: port,
		ProtoPath: dir, ProtoFiles: []string{"user.proto"},
		ExposeHeaders: expose,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := server.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	var got map[string]interface{}
	server.RegisterRoute("UserService/GetUser", func(ctx context.Context, input map[string]interface{}) (interface{}, error) {
		got = input
		return map[string]interface{}{"id": 1, "name": "Ada"}, nil
	})
	if err := server.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close(context.Background()) })
	address := net.JoinHostPort("127.0.0.1", itoa(port))
	waitForListener(t, address)
	return dir, address, &got
}

func callWithMetadata(t *testing.T, dir, address string) {
	t.Helper()
	client := dialing(t, dir, address)
	ctx := metadata.AppendToOutgoingContext(context.Background(),
		"x-request-id", "r-1", "authorization", "Bearer secret")
	if _, err := client.Call(ctx, "UserService/GetUser", map[string]interface{}{"id": 1}); err != nil {
		t.Fatal(err)
	}
}

func TestAGRPCFlowReadsTheCallMetadata(t *testing.T) {
	dir, address, got := servingHeaders(t, nil)
	callWithMetadata(t, dir, address)

	h, ok := (*got)["headers"].(map[string]interface{})
	if !ok {
		t.Fatalf("input.headers = %#v", (*got)["headers"])
	}
	if h["x-request-id"] != "r-1" || h["authorization"] != "Bearer secret" {
		t.Errorf("headers = %v", h)
	}
}

func TestExposeHeadersNarrowsWhatAGRPCFlowSees(t *testing.T) {
	dir, address, got := servingHeaders(t, []string{"x-request-id"})
	callWithMetadata(t, dir, address)

	h, _ := (*got)["headers"].(map[string]interface{})
	if len(h) != 1 || h["x-request-id"] != "r-1" {
		t.Errorf("headers = %v, want only x-request-id", h)
	}
}
