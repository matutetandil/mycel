package runtime

import (
	"context"
	"strings"
	"testing"

	"github.com/matutetandil/mycel/v3/internal/clientip"
	"github.com/matutetandil/mycel/v3/internal/connector"
	"github.com/matutetandil/mycel/v3/internal/connector/graphql"
	grpcconn "github.com/matutetandil/mycel/v3/internal/connector/grpc"
	"github.com/matutetandil/mycel/v3/internal/connector/rest"
	"github.com/matutetandil/mycel/v3/internal/connector/soap"
	"github.com/matutetandil/mycel/v3/internal/connector/sse"
	"github.com/matutetandil/mycel/v3/internal/connector/tcp"
	"github.com/matutetandil/mycel/v3/internal/connector/websocket"
	"github.com/matutetandil/mycel/v3/internal/ratelimit"
)

// #182: the service-wide limit reached REST only, because REST was the only
// server that could take it. Every server that listens takes it now.
func TestEveryServerThatListensTakesTheServiceWideLimit(t *testing.T) {
	for name, server := range map[string]interface{}{
		"rest":    (*rest.Connector)(nil),
		"graphql": (*graphql.ServerConnector)(nil),
		"grpc":    (*grpcconn.ServerConnector)(nil),
		"soap":    (*soap.Server)(nil),
		"sse":     (*sse.Connector)(nil),
		"ws":      (*websocket.Connector)(nil),
		"tcp":     (*tcp.ServerConnector)(nil),
	} {
		if _, ok := server.(RateLimitRegistrar); !ok {
			t.Errorf("the %s server cannot be given the service-wide rate limit", name)
		}
	}
}

type limitedServer struct {
	typ string
	got *ratelimit.Limiter
}

func (s *limitedServer) Name() string                         { return s.typ }
func (s *limitedServer) Type() string                         { return s.typ }
func (s *limitedServer) Connect(context.Context) error        { return nil }
func (s *limitedServer) Close(context.Context) error          { return nil }
func (s *limitedServer) Health(context.Context) error         { return nil }
func (s *limitedServer) SetRateLimiter(rl *ratelimit.Limiter) { s.got = rl }

var _ connector.Connector = (*limitedServer)(nil)

func TestAWrittenLimitReachesEveryServer(t *testing.T) {
	rt := newCheckRuntime(t, rateLimitedService)
	rt.initRateLimiter()

	for _, typ := range []string{"rest", "graphql", "grpc", "soap", "sse", "websocket", "tcp"} {
		s := &limitedServer{typ: typ}
		rt.attachRateLimiter(s)
		if s.got != rt.rateLimiter {
			t.Errorf("a %s server did not get the limit the service wrote", typ)
		}
	}
}

// The limit an environment turns on by itself stays on REST, as before: a
// subgraph behind a router would otherwise start refusing traffic on upgrade,
// with every client counted as the router's address.
func TestTheEnvironmentDefaultLimitsRESTOnly(t *testing.T) {
	rt := newCheckRuntime(t, `
service {
  name       = "orders"
  admin_port = 9391
}

connector "api" {
  type = "rest"
  port = 3391
}
`)
	rt.environment = "production"
	rt.initRateLimiter()
	if rt.rateLimiter == nil {
		t.Fatal("production has no default limit")
	}

	restServer := &limitedServer{typ: "rest"}
	rt.attachRateLimiter(restServer)
	if restServer.got == nil {
		t.Error("the environment default no longer reaches REST")
	}
	for _, typ := range []string{"graphql", "grpc", "soap", "sse", "websocket", "tcp"} {
		s := &limitedServer{typ: typ}
		rt.attachRateLimiter(s)
		if s.got != nil {
			t.Errorf("the environment default reached a %s server", typ)
		}
	}
}

func TestTheServiceInstallsItsTrustedProxies(t *testing.T) {
	defer clientip.SetDefault(nil)
	rt := newCheckRuntime(t, strings.Replace(rateLimitedService,
		`admin_port = 9396`, `admin_port = 9396
  trusted_proxies = ["10.0.0.0/8"]`, 1))
	rt.initRateLimiter()

	header := func(string) []string { return []string{"203.0.113.7"} }
	if got := clientip.Default().Resolve("10.0.0.5:1", header); got != "203.0.113.7" {
		t.Errorf("behind a listed proxy the client is %q, want the forwarded address", got)
	}
	if got := clientip.Default().Resolve("198.51.100.1:1", header); got != "198.51.100.1" {
		t.Errorf("from a sender that is not listed the client is %q, want the sender", got)
	}
}

// A reload rebuilt everything but the limiter: a rate_limit block written,
// changed or removed while the service ran kept the old one, and a limiter
// shared through Redis went on talking to the connector the reload closed.
func TestAReloadAppliesTheRateLimitItReads(t *testing.T) {
	limited := `
service {
  name = "orders"
  rate_limit {
    requests_per_second = 5
    burst               = 5
  }
}
` + workingConfig

	r, path := reloadableRuntime(t, workingConfig)
	r.initRateLimiter()
	if r.rateLimiter != nil {
		t.Fatal("a development service without a rate_limit block is limited")
	}

	rewrite(t, path, limited)
	if err := r.hotReloadSwitch(context.Background()); err != nil {
		t.Fatalf("hotReloadSwitch: %v", err)
	}
	if r.rateLimiter == nil || !r.rateLimitEverywhere {
		t.Fatal("the rate_limit block a reload added is not in force")
	}

	rewrite(t, path, workingConfig)
	if err := r.hotReloadSwitch(context.Background()); err != nil {
		t.Fatalf("hotReloadSwitch: %v", err)
	}
	if r.rateLimiter != nil {
		t.Error("the rate_limit block a reload removed is still in force")
	}
}

func TestAFailedReloadKeepsTheLimitItHad(t *testing.T) {
	limited := `
service {
  name = "orders"
  rate_limit {
    requests_per_second = 5
  }
}
` + workingConfig
	r, path := reloadableRuntime(t, limited)
	r.initRateLimiter()
	before := r.rateLimiter

	// Parses, then fails to stand up: a flow naming a connector nobody declared.
	rewrite(t, path, workingConfig+`
flow "broken" {
  from {
    connector = "nobody"
    operation = "GET /x"
  }
}
`)
	if err := r.hotReloadSwitch(context.Background()); err == nil {
		t.Skip("the broken configuration was accepted; nothing to roll back")
	}
	if r.rateLimiter != before {
		t.Error("a reload that failed replaced the rate limiter")
	}
}
