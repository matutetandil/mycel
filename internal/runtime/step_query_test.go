package runtime

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/matutetandil/mycel/v3/internal/connector"
	"github.com/matutetandil/mycel/v3/internal/connector/graphql"
	"github.com/matutetandil/mycel/v3/internal/flow"
	"github.com/matutetandil/mycel/v3/internal/parser"
	"github.com/matutetandil/mycel/v3/pkg/connectors"
	"github.com/matutetandil/mycel/v3/pkg/schema"
)

// `query` where nothing runs SQL (#140).
//
// A step written `query = "query Q($id: ID!) { ... }"` against a GraphQL
// client passed validate, was handed over as raw SQL with an empty target, and
// the client — which executes the target — posted an empty document: the
// server answered "Syntax Error: Unexpected <EOF>". The form that works puts the
// document in `operation`; nothing showed it.

func queryCheckConfig(conns []*connector.Config, f *flow.Config) *parser.Configuration {
	return &parser.Configuration{Connectors: conns, Flows: []*flow.Config{f}}
}

func TestQueryOnAConnectorThatDoesNotRunSQLIsRefused(t *testing.T) {
	reg := schema.NewRegistryWith(connectors.RegisterAll)
	conns := []*connector.Config{
		{Name: "api", Type: "rest", Properties: map[string]interface{}{"port": 3000}},
		{Name: "gql", Type: "graphql", Driver: "client", Properties: map[string]interface{}{"endpoint": "http://x/graphql"}},
		{Name: "erp", Type: "http", Properties: map[string]interface{}{"base_url": "http://x"}},
		{Name: "mongo", Type: "database", Driver: "mongodb", Properties: map[string]interface{}{}},
		{Name: "pg", Type: "database", Driver: "postgres", Properties: map[string]interface{}{}},
		{Name: "lite", Type: "database", Driver: "sqlite", Properties: map[string]interface{}{}},
		{Name: "pricing", Type: "profiled", Properties: map[string]interface{}{}},
	}
	from := &flow.FromConfig{Connector: "api", ConnectorParams: map[string]interface{}{"operation": "GET /x/:id"}}
	q := map[string]interface{}{"query": "SELECT 1"}

	cases := []struct {
		name string
		f    *flow.Config
		want []string // nil = accepted
	}{
		{
			name: "the issue: a graphql document in query on a step",
			f: &flow.Config{Name: "get_thing", From: from, Steps: []*flow.StepConfig{{
				Name: "remote", Connector: "gql",
				ConnectorParams: map[string]interface{}{"query": "query Q($id: ID!) { thing(id: $id) { name } }"},
			}}},
			want: []string{`flow "get_thing"`, `step "remote"`, `"gql"`, "graphql", `"operation"`},
		},
		{
			name: "query on an http client step",
			f:    &flow.Config{Name: "f", From: from, Steps: []*flow.StepConfig{{Name: "s", Connector: "erp", ConnectorParams: q}}},
			want: []string{`"erp"`, `"GET /path"`},
		},
		{
			name: "query on a mongodb step",
			f:    &flow.Config{Name: "f", From: from, Steps: []*flow.StepConfig{{Name: "s", Connector: "mongo", ConnectorParams: q}}},
			want: []string{`"mongo"`, "query_filter"},
		},
		{
			name: "query on a destination that does not run SQL",
			f:    &flow.Config{Name: "f", From: from, To: &flow.ToConfig{Connector: "erp", ConnectorParams: q}},
			want: []string{"to block", `"erp"`},
		},
		{
			name: "query on the second of several destinations",
			f: &flow.Config{Name: "f", From: from, MultiTo: []*flow.ToConfig{
				{Connector: "pg", ConnectorParams: q},
				{Connector: "gql", ConnectorParams: q},
			}},
			want: []string{"to block #2", `"gql"`},
		},
		{
			name: "a coordinate preflight against a client",
			f: &flow.Config{Name: "f", From: from, Coordinate: &flow.CoordinateConfig{
				Preflight: &flow.PreflightConfig{Connector: "erp", Query: "SELECT 1"},
			}},
			want: []string{"coordinate preflight", `"erp"`},
		},
		{
			name: "query on postgres and sqlite steps",
			f: &flow.Config{Name: "f", From: from, Steps: []*flow.StepConfig{
				{Name: "a", Connector: "pg", ConnectorParams: q},
				{Name: "b", Connector: "lite", ConnectorParams: q},
			}},
		},
		{
			name: "a profiled connector, whose backend is chosen at run time",
			f:    &flow.Config{Name: "f", From: from, Steps: []*flow.StepConfig{{Name: "s", Connector: "pricing", ConnectorParams: q}}},
		},
		{
			name: "operation on a graphql client step",
			f: &flow.Config{Name: "f", From: from, Steps: []*flow.StepConfig{{Name: "s", Connector: "gql",
				ConnectorParams: map[string]interface{}{"operation": "query { thing { name } }"}}}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var errs []error
			for _, err := range ValidateFlowSchemas(queryCheckConfig(conns, tc.f), reg) {
				if strings.Contains(err.Error(), `sets "query"`) {
					errs = append(errs, err)
				}
			}
			if tc.want == nil {
				if len(errs) != 0 {
					t.Fatalf("refused: %v", errs)
				}
				return
			}
			if len(errs) != 1 {
				t.Fatalf("got %d errors, want 1: %v", len(errs), errs)
			}
			for _, w := range tc.want {
				if !strings.Contains(errs[0].Error(), w) {
					t.Errorf("the error does not mention %s: %v", w, errs[0])
				}
			}
		})
	}
}

// The form the GraphQL connector page now shows, run: the document in
// `operation`, its variables in `params`, a header per request, and the answer
// read from step.<name>.
func TestAGraphQLClientStepAsDocumented(t *testing.T) {
	var got struct {
		Query     string                 `json:"query"`
		Variables map[string]interface{} `json:"variables"`
	}
	var store string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		store = r.Header.Get("Store")
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":{"thing":{"name":"widget"}}}`)
	}))
	defer server.Close()

	client := graphql.NewClient("catalog", &graphql.ClientConfig{Endpoint: server.URL}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	h := writingHandler(t, []*flow.StepConfig{{
		Name: "remote", Connector: "db",
		ConnectorParams: map[string]interface{}{
			"operation": "query Q($id: ID!) { thing(id: $id) { name } }",
			"params":    map[string]interface{}{"id": "input.id"},
			"headers":   map[string]interface{}{"Store": "input.store"},
		},
	}}, client)

	results, err := h.executeSteps(context.Background(), map[string]interface{}{"id": "42", "store": "au"})
	if err != nil {
		t.Fatalf("executeSteps: %v", err)
	}
	if !strings.Contains(got.Query, "thing(id: $id)") {
		t.Errorf("the server was sent %q, want the document", got.Query)
	}
	if got.Variables["id"] != "42" {
		t.Errorf("variables = %v, want id from params", got.Variables)
	}
	if store != "au" {
		t.Errorf("Store header = %q", store)
	}

	remote, _ := results["remote"].(map[string]interface{})
	thing, _ := remote["thing"].(map[string]interface{})
	if thing["name"] != "widget" {
		t.Errorf("step.remote = %v, want step.remote.thing.name to read widget", results["remote"])
	}
}
