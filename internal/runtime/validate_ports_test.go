package runtime

import (
	"strings"
	"testing"

	"github.com/matutetandil/mycel/v3/internal/connector"
	"github.com/matutetandil/mycel/v3/internal/flow"
	"github.com/matutetandil/mycel/v3/internal/parser"
)

func portConn(name, typ, driver string, props map[string]interface{}) *connector.Config {
	if props == nil {
		props = map[string]interface{}{}
	}
	return &connector.Config{Name: name, Type: typ, Driver: driver, Properties: props}
}

func restFlow(name, conn, operation string) *flow.Config {
	return &flow.Config{Name: name, From: &flow.FromConfig{
		Connector:       conn,
		ConnectorParams: map[string]interface{}{"operation": operation},
	}}
}

func TestServerPorts(t *testing.T) {
	cases := []struct {
		name       string
		connectors []*connector.Config
		flows      []*flow.Config
		want       []string // substrings of the single error; nil = no error
	}{
		{
			name: "graphql and rest on one port with distinct routes",
			connectors: []*connector.Config{
				portConn("api", "graphql", "server", map[string]interface{}{"port": 3001}),
				portConn("ops", "rest", "", map[string]interface{}{"port": 3001}),
			},
			flows: []*flow.Config{restFlow("invalidate", "ops", "POST /cache/invalidate")},
		},
		{
			name: "a rest flow on the graphql endpoint",
			connectors: []*connector.Config{
				portConn("api", "graphql", "", map[string]interface{}{"port": 3001}),
				portConn("ops", "rest", "", map[string]interface{}{"port": 3001}),
			},
			flows: []*flow.Config{restFlow("shadow", "ops", "GET /graphql")},
			want:  []string{`connector "api"`, `connector "ops"`, `"/graphql"`, "3001"},
		},
		{
			name: "a rest flow on a custom graphql endpoint",
			connectors: []*connector.Config{
				portConn("api", "graphql", "", map[string]interface{}{"port": 3001, "endpoint": "/gql"}),
				portConn("ops", "rest", "", map[string]interface{}{"port": 3001}),
			},
			flows: []*flow.Config{restFlow("shadow", "ops", "POST /gql")},
			want:  []string{`"/gql"`},
		},
		{
			name: "a rest flow on the graphql subscriptions path",
			connectors: []*connector.Config{
				portConn("api", "graphql", "", map[string]interface{}{"port": 3001,
					"subscriptions": map[string]interface{}{"path": "/subs"}}),
				portConn("ops", "rest", "", map[string]interface{}{"port": 3001}),
			},
			flows: []*flow.Config{restFlow("shadow", "ops", "GET /subs")},
			want:  []string{`"/subs"`},
		},
		{
			name: "subscriptions switched off take no path",
			connectors: []*connector.Config{
				portConn("api", "graphql", "", map[string]interface{}{"port": 3001,
					"subscriptions": map[string]interface{}{"enabled": false, "path": "/subs"}}),
				portConn("ops", "rest", "", map[string]interface{}{"port": 3001}),
			},
			flows: []*flow.Config{restFlow("subs", "ops", "GET /subs")},
		},
		{
			name: "two rest connectors on one port, one path each",
			connectors: []*connector.Config{
				portConn("public", "rest", "", map[string]interface{}{"port": 3000}),
				portConn("internal", "rest", "", nil), // default port 3000
			},
			flows: []*flow.Config{
				restFlow("a", "public", "GET /users/:id"),
				restFlow("b", "internal", "POST /internal/sync"),
			},
		},
		{
			name: "two rest connectors serving one path with different methods",
			connectors: []*connector.Config{
				portConn("public", "rest", "", map[string]interface{}{"port": 3000}),
				portConn("internal", "rest", "", map[string]interface{}{"port": 3000}),
			},
			flows: []*flow.Config{
				restFlow("read", "public", "GET /users/:id"),
				restFlow("write", "internal", "PUT /users/:id"),
			},
			want: []string{`"/users/{id}"`},
		},
		{
			name: "one connector serving a path with two methods is not a collision",
			connectors: []*connector.Config{
				portConn("api", "rest", "", map[string]interface{}{"port": 3000}),
				portConn("gql", "graphql", "", map[string]interface{}{"port": 3000}),
			},
			flows: []*flow.Config{
				restFlow("read", "api", "GET /users/:id"),
				restFlow("write", "api", "PUT /users/:id"),
			},
		},
		{
			name: "a graphql server bound to another host",
			connectors: []*connector.Config{
				portConn("api", "graphql", "", map[string]interface{}{"port": 3001, "host": "127.0.0.1"}),
				portConn("ops", "rest", "", map[string]interface{}{"port": 3001}),
			},
			want: []string{"127.0.0.1", "same host"},
		},
		{
			name: "a websocket server on the port graphql serves",
			connectors: []*connector.Config{
				portConn("api", "graphql", "", map[string]interface{}{"port": 3001}),
				portConn("live", "websocket", "", nil), // default port 3001
			},
			want: []string{`connector "api"`, `connector "live"`, "3001", "only rest and graphql"},
		},
		{
			name: "two servers that cannot share on one port",
			connectors: []*connector.Config{
				portConn("events", "sse", "", map[string]interface{}{"port": 4000}),
				portConn("live", "websocket", "", map[string]interface{}{"port": 4000}),
			},
			want: []string{`connector "events"`, `connector "live"`, "4000"},
		},
		{
			name: "clients are not listeners",
			connectors: []*connector.Config{
				portConn("api", "rest", "", map[string]interface{}{"port": 5432}),
				portConn("db", "database", "postgres", map[string]interface{}{"port": 5432}),
				portConn("remote", "grpc", "client", map[string]interface{}{"port": 5432}),
				portConn("partner", "soap", "", map[string]interface{}{"endpoint": "http://x"}),
				portConn("upstream", "graphql", "client", map[string]interface{}{"port": 5432}),
			},
		},
		{
			name: "a tcp server on a rest port",
			connectors: []*connector.Config{
				portConn("api", "rest", "", map[string]interface{}{"port": 9000}),
				portConn("legacy", "tcp", "", nil), // default port 9000
			},
			want: []string{`connector "api"`, `connector "legacy"`, "9000"},
		},
		{
			name: "distinct ports",
			connectors: []*connector.Config{
				portConn("api", "graphql", "", map[string]interface{}{"port": 4000}),
				portConn("ops", "rest", "", map[string]interface{}{"port": 3000}),
				portConn("live", "websocket", "", nil),
			},
			flows: []*flow.Config{restFlow("x", "ops", "POST /graphql")},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			errs := ValidateServerPorts(&parser.Configuration{Connectors: tc.connectors, Flows: tc.flows})
			if tc.want == nil {
				if len(errs) != 0 {
					t.Fatalf("unexpected errors: %v", errs)
				}
				return
			}
			if len(errs) != 1 {
				t.Fatalf("got %d errors, want 1: %v", len(errs), errs)
			}
			for _, w := range tc.want {
				if !strings.Contains(errs[0].Error(), w) {
					t.Errorf("error does not mention %s: %v", w, errs[0])
				}
			}
		})
	}
}
