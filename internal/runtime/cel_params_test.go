package runtime

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/matutetandil/mycel/v3/internal/connector"
	"github.com/matutetandil/mycel/v3/internal/flow"
	"github.com/matutetandil/mycel/v3/pkg/connectors"
	"github.com/matutetandil/mycel/v3/pkg/schema"
)

// cel_params and a read's body (#191).

// bodyReader is a Reader that takes its query as a document, the way
// Elasticsearch does, and records what it was asked.
type bodyReader struct {
	rows []map[string]interface{}

	mu      sync.Mutex
	queries []connector.Query
}

func (b *bodyReader) Name() string                  { return "es" }
func (b *bodyReader) Type() string                  { return "elasticsearch" }
func (b *bodyReader) Connect(context.Context) error { return nil }
func (b *bodyReader) Close(context.Context) error   { return nil }
func (b *bodyReader) Health(context.Context) error  { return nil }
func (b *bodyReader) QueriesWithBody() bool         { return true }

func (b *bodyReader) Read(_ context.Context, q connector.Query) (*connector.Result, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.queries = append(b.queries, q)
	return &connector.Result{Rows: b.rows}, nil
}

func (b *bodyReader) asked() []connector.Query {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]connector.Query(nil), b.queries...)
}

func TestCELParamsAreAlwaysExpressionsAndKeepTheirType(t *testing.T) {
	// The rollup a scheduled flow runs: no input to mention, so params'
	// rule would send the expression as text.
	db := &pipelineReader{}
	h := pipelineHandler(t, db)
	h.Config.Steps = []*flow.StepConfig{{
		Name: "rollup", Connector: "events_db",
		ConnectorParams: map[string]interface{}{
			"query":  "INSERT INTO daily_stats SELECT ... WHERE received_at >= :since AND received_at < :until",
			"params": map[string]interface{}{"store": "nz", "literal": "timestamp(now())"},
			"cel_params": map[string]interface{}{
				"since": "timestamp('2026-12-21T00:00:00Z')",
				"until": "timestamp('2026-12-21T00:00:00Z') + duration('24h')",
			},
		},
	}}
	if _, err := h.executeSteps(context.Background(), map[string]interface{}{}); err != nil {
		t.Fatalf("steps failed: %v", err)
	}
	filters := db.asked()[0].Filters
	since, ok := filters["since"].(time.Time)
	if !ok {
		t.Fatalf("since = %#v, want a time", filters["since"])
	}
	if until, _ := filters["until"].(time.Time); until.Sub(since) != 24*time.Hour {
		t.Errorf("until = %#v, want a day after since", filters["until"])
	}
	// params keeps its rule: no input. or step., so the literal it looks like.
	if filters["store"] != "nz" || filters["literal"] != "timestamp(now())" {
		t.Errorf("params = %#v, want them as written", filters)
	}
}

func TestACELParamThatFailsFailsTheStep(t *testing.T) {
	db := &pipelineReader{}
	h := pipelineHandler(t, db)
	h.Config.Steps = []*flow.StepConfig{{
		Name: "s", Connector: "events_db",
		ConnectorParams: map[string]interface{}{
			"query":      "SELECT 1",
			"cel_params": map[string]interface{}{"since": "timestamp('not a date')"},
		},
	}}
	_, err := h.executeSteps(context.Background(), map[string]interface{}{})
	if err == nil || !strings.Contains(err.Error(), "since") {
		t.Fatalf("err = %v, want one naming the param", err)
	}
	if len(db.asked()) != 0 {
		t.Error("the query ran without its parameter")
	}
}

func TestAReadStepSendsItsBodyAsTheQuery(t *testing.T) {
	es := &bodyReader{rows: []map[string]interface{}{{"by_category": map[string]interface{}{"buckets": []interface{}{}}}}}
	h := stepHandler(t, []*flow.StepConfig{{
		Name: "counts", Connector: "es",
		ConnectorParams: map[string]interface{}{
			"operation": "aggregate", "target": "products",
			"body": map[string]interface{}{
				"query": map[string]interface{}{
					"bool": map[string]interface{}{"must": []interface{}{
						map[string]interface{}{"match": map[string]interface{}{"name": "input.q"}},
						map[string]interface{}{"range": map[string]interface{}{"at": map[string]interface{}{"gte": ":since"}}},
					}},
				},
				"aggs": map[string]interface{}{"by_category": map[string]interface{}{"terms": map[string]interface{}{"field": "category.keyword"}}},
			},
			"cel_params": map[string]interface{}{"since": "timestamp('2026-12-21T00:00:00Z')"},
		},
	}}, map[string]connector.Connector{"es": es})

	results, err := h.executeSteps(context.Background(), map[string]interface{}{"q": "wireless"})
	if err != nil {
		t.Fatalf("steps failed: %v", err)
	}
	asked := es.asked()
	if len(asked) != 1 || asked[0].RawQuery == nil {
		t.Fatalf("asked %#v, want the body as the query", asked)
	}
	must := asked[0].RawQuery["query"].(map[string]interface{})["bool"].(map[string]interface{})["must"].([]interface{})
	if got := must[0].(map[string]interface{})["match"].(map[string]interface{})["name"]; got != "wireless" {
		t.Errorf("a nested input.q = %#v, want the request's value — only the top level used to be evaluated", got)
	}
	if _, ok := must[1].(map[string]interface{})["range"].(map[string]interface{})["at"].(map[string]interface{})["gte"].(time.Time); !ok {
		t.Errorf(":since = %#v, want a time", must[1])
	}
	if _, ok := results["counts"].(map[string]interface{})["by_category"]; !ok {
		t.Errorf("step.counts = %#v, want the aggregations", results["counts"])
	}
}

func TestABodyIsNotAQueryForAConnectorThatDoesNotSaySo(t *testing.T) {
	// A database step's body stays what it was: nothing it reads.
	db := &pipelineReader{}
	h := pipelineHandler(t, db)
	h.Config.Steps = []*flow.StepConfig{{
		Name: "s", Connector: "events_db",
		ConnectorParams: map[string]interface{}{
			"operation": "SELECT", "target": "t",
			"body": map[string]interface{}{"a": ":nothing"},
		},
	}}
	if _, err := h.executeSteps(context.Background(), map[string]interface{}{}); err != nil {
		t.Fatalf("steps failed: %v", err)
	}
	if q := db.asked()[0]; q.RawQuery != nil {
		t.Errorf("RawQuery = %#v, want none", q.RawQuery)
	}
}

func TestAReadFlowDestinationTakesCELParamsAndItsBody(t *testing.T) {
	es := &bodyReader{rows: []map[string]interface{}{{"n": int64(1)}}}
	h := pipelineHandler(t, &pipelineReader{})
	h.Connectors.Replace("es", es)
	h.Dest = es
	h.SourceType = "rest"
	h.Config.From = &flow.FromConfig{Connector: "api", ConnectorParams: map[string]interface{}{"operation": "GET /stats/:store"}}
	h.Config.To = &flow.ToConfig{Connector: "es", ConnectorParams: map[string]interface{}{
		"target": "events", "operation": "aggregate",
		"body": map[string]interface{}{
			"query": map[string]interface{}{"term": map[string]interface{}{"store": ":store"}},
			"range": map[string]interface{}{"gte": ":since"},
		},
		"cel_params": map[string]interface{}{"since": "timestamp(now()) - duration('24h')"},
	}}

	if _, err := h.executeFlowCoreInternal(context.Background(), map[string]interface{}{"store": "nz"}); err != nil {
		t.Fatalf("flow failed: %v", err)
	}
	q := es.asked()[0]
	if q.RawQuery["query"].(map[string]interface{})["term"].(map[string]interface{})["store"] != "nz" {
		t.Errorf("body = %#v, want :store from the path", q.RawQuery)
	}
	if _, ok := q.RawQuery["range"].(map[string]interface{})["gte"].(time.Time); !ok {
		t.Errorf("range = %#v, want :since as a time", q.RawQuery["range"])
	}
	if _, ok := q.Filters["since"].(time.Time); !ok {
		t.Errorf("filters = %#v, want since among them for a raw query", q.Filters)
	}
}

func TestValidateChecksCELParams(t *testing.T) {
	reg := schema.NewRegistryWith(connectors.RegisterAll)
	conns := []*connector.Config{
		{Name: "api", Type: "rest", Properties: map[string]interface{}{"port": 3000}},
		{Name: "db", Type: "database", Driver: "postgres", Properties: map[string]interface{}{}},
		{Name: "audit", Type: "database", Driver: "postgres", Properties: map[string]interface{}{}},
	}
	get := &flow.FromConfig{Connector: "api", ConnectorParams: map[string]interface{}{"operation": "GET /x"}}
	post := &flow.FromConfig{Connector: "api", ConnectorParams: map[string]interface{}{"operation": "POST /x"}}
	step := func(params map[string]interface{}) *flow.Config {
		p := map[string]interface{}{"query": "SELECT 1"}
		for k, v := range params {
			p[k] = v
		}
		return &flow.Config{Name: "f", When: "@daily", Steps: []*flow.StepConfig{{Name: "s", Connector: "db", ConnectorParams: p}}}
	}

	cases := []struct {
		name string
		f    *flow.Config
		want []string
	}{
		{name: "a step's cel_params", f: step(map[string]interface{}{"cel_params": map[string]interface{}{"since": "now()"}})},
		{name: "a number in cel_params", f: step(map[string]interface{}{"cel_params": map[string]interface{}{"n": int64(3)}}),
			want: []string{"cel_params n", "params"}},
		{name: "a name in both", f: step(map[string]interface{}{
			"params": map[string]interface{}{"since": "x"}, "cel_params": map[string]interface{}{"since": "now()"},
		}), want: []string{"since", "both"}},
		{name: "on a read flow's destination", f: &flow.Config{Name: "f", From: get, To: &flow.ToConfig{Connector: "db",
			ConnectorParams: map[string]interface{}{"query": "SELECT 1", "cel_params": map[string]interface{}{"a": "now()"}}}}},
		{name: "on a destination that writes", f: &flow.Config{Name: "f", From: post, To: &flow.ToConfig{Connector: "db",
			ConnectorParams: map[string]interface{}{"target": "t", "cel_params": map[string]interface{}{"a": "now()"}}}},
			want: []string{"to block", "this flow writes"}},
		{name: "on one of several destinations", f: &flow.Config{Name: "f", From: post, MultiTo: []*flow.ToConfig{
			{Connector: "db", ConnectorParams: map[string]interface{}{"target": "t"}},
			{Connector: "audit", ConnectorParams: map[string]interface{}{"target": "t", "cel_params": map[string]interface{}{"a": "now()"}}},
		}}, want: []string{"to block #2"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var errs []error
			for _, err := range ValidateFlowSchemas(queryCheckConfig(conns, tc.f), reg) {
				if strings.Contains(err.Error(), "cel_params") {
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
