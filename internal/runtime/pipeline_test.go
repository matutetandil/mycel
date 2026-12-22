package runtime

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/matutetandil/mycel/v3/internal/connector"
	"github.com/matutetandil/mycel/v3/internal/flow"
	"github.com/matutetandil/mycel/v3/internal/parser"
	"github.com/matutetandil/mycel/v3/internal/transform"
	"github.com/matutetandil/mycel/v3/pkg/connectors"
	"github.com/matutetandil/mycel/v3/pkg/schema"
)

// An aggregation pipeline from a flow (#190): a step or a read flow's
// destination hands a MongoDB connector its stages, with the params — all CEL
// — bound where the stages name them as ":name", keeping their type.

// pipelineReader records the queries it is asked and answers with rows.
type pipelineReader struct {
	rows []map[string]interface{}

	mu      sync.Mutex
	queries []connector.Query
}

func (p *pipelineReader) Name() string                  { return "events_db" }
func (p *pipelineReader) Type() string                  { return "database" }
func (p *pipelineReader) Connect(context.Context) error { return nil }
func (p *pipelineReader) Close(context.Context) error   { return nil }
func (p *pipelineReader) Health(context.Context) error  { return nil }

func (p *pipelineReader) Read(_ context.Context, q connector.Query) (*connector.Result, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.queries = append(p.queries, q)
	return &connector.Result{Rows: p.rows}, nil
}

func (p *pipelineReader) asked() []connector.Query {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]connector.Query(nil), p.queries...)
}

func pipelineHandler(t *testing.T, db *pipelineReader) *FlowHandler {
	t.Helper()
	registry := connector.NewRegistry()
	registry.Replace("events_db", db)
	tr, err := transform.NewCELTransformer()
	if err != nil {
		t.Fatalf("NewCELTransformer: %v", err)
	}
	return &FlowHandler{
		Config:      &flow.Config{Name: "daily_rollup"},
		Connectors:  registry,
		Transformer: tr,
		Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

// The issue's pipeline: yesterday's events, grouped, merged into daily_stats.
func rollupPipeline() []interface{} {
	return []interface{}{
		map[string]interface{}{"$match": map[string]interface{}{
			"received_at": map[string]interface{}{"$gte": ":since", "$lt": ":until"},
		}},
		map[string]interface{}{"$group": map[string]interface{}{
			"_id": map[string]interface{}{"store": "$store", "event": "$event"},
			"n":   map[string]interface{}{"$sum": int64(1)},
		}},
		map[string]interface{}{"$merge": map[string]interface{}{
			"into": "daily_stats", "on": "_id", "whenMatched": "replace",
		}},
	}
}

func TestAStepRunsItsPipelineWithTypedParams(t *testing.T) {
	db := &pipelineReader{}
	h := pipelineHandler(t, db)
	h.Config.Steps = []*flow.StepConfig{{
		Name: "rollup", Connector: "events_db",
		ConnectorParams: map[string]interface{}{
			"target":   "client_events",
			"pipeline": rollupPipeline(),
			"params": map[string]interface{}{
				// No input. or step. here: under the params rule these
				// would be the text they are.
				"since": "timestamp('2026-12-21T00:00:00Z')",
				"until": "timestamp('2026-12-21T00:00:00Z') + duration('24h')",
			},
		},
	}}

	results, err := h.executeSteps(context.Background(), map[string]interface{}{})
	if err != nil {
		t.Fatalf("steps failed: %v", err)
	}

	asked := db.asked()
	if len(asked) != 1 {
		t.Fatalf("the connector was asked %d times, want once", len(asked))
	}
	q := asked[0]
	if q.Target != "client_events" || len(q.Pipeline) != 3 {
		t.Fatalf("asked %q with %d stages, want client_events with 3", q.Target, len(q.Pipeline))
	}
	window := q.Pipeline[0]["$match"].(map[string]interface{})["received_at"].(map[string]interface{})
	since, ok := window["$gte"].(time.Time)
	if !ok {
		t.Fatalf(":since bound as %T (%v), want a time — a string never matches a date field", window["$gte"], window["$gte"])
	}
	until, ok := window["$lt"].(time.Time)
	if !ok || until.Sub(since) != 24*time.Hour {
		t.Errorf(":until = %#v, want a day after :since", window["$lt"])
	}
	if got := q.Pipeline[1]["$group"].(map[string]interface{})["_id"].(map[string]interface{})["store"]; got != "$store" {
		t.Errorf("a field reference was rewritten to %#v", got)
	}
	if v, present := results["rollup"]; !present || v != nil {
		t.Errorf("step.rollup = %#v, want nothing: the pipeline wrote in place", v)
	}
}

func TestAStepPipelineWithoutMergeLeavesTheRows(t *testing.T) {
	db := &pipelineReader{rows: []map[string]interface{}{
		{"_id": "auckland", "n": int64(2)},
		{"_id": "wellington", "n": int64(1)},
	}}
	h := pipelineHandler(t, db)
	h.Config.Steps = []*flow.StepConfig{{
		Name: "totals", Connector: "events_db",
		ConnectorParams: map[string]interface{}{
			"target": "client_events",
			"pipeline": []interface{}{
				map[string]interface{}{"$match": map[string]interface{}{"store": ":store"}},
				map[string]interface{}{"$group": map[string]interface{}{"_id": "$store", "n": map[string]interface{}{"$sum": int64(1)}}},
			},
			"params": map[string]interface{}{"store": "input.store"},
		},
	}}

	results, err := h.executeSteps(context.Background(), map[string]interface{}{"store": "auckland"})
	if err != nil {
		t.Fatalf("steps failed: %v", err)
	}
	if got := db.asked()[0].Pipeline[0]["$match"].(map[string]interface{})["store"]; got != "auckland" {
		t.Errorf(":store bound to %#v, want the input's store", got)
	}
	rows, ok := results["totals"].([]map[string]interface{})
	if !ok || len(rows) != 2 {
		t.Errorf("step.totals = %#v, want the two rows", results["totals"])
	}
}

func TestAStepPipelineParamThatIsALiteralIsQuoted(t *testing.T) {
	db := &pipelineReader{}
	h := pipelineHandler(t, db)
	h.Config.Steps = []*flow.StepConfig{{
		Name: "s", Connector: "events_db",
		ConnectorParams: map[string]interface{}{
			"target":   "client_events",
			"pipeline": []interface{}{map[string]interface{}{"$match": map[string]interface{}{"event": ":event", "n": ":n"}}},
			"params":   map[string]interface{}{"event": "'page_view'", "n": int64(3)},
		},
	}}
	if _, err := h.executeSteps(context.Background(), map[string]interface{}{}); err != nil {
		t.Fatalf("steps failed: %v", err)
	}
	match := db.asked()[0].Pipeline[0]["$match"].(map[string]interface{})
	if match["event"] != "page_view" || match["n"] != int64(3) {
		t.Errorf("$match = %#v, want the quoted literal as text and the number as written", match)
	}
}

func TestAPipelineNameNoParamDefinesFailsTheStep(t *testing.T) {
	db := &pipelineReader{}
	h := pipelineHandler(t, db)
	h.Config.Steps = []*flow.StepConfig{{
		Name: "s", Connector: "events_db",
		ConnectorParams: map[string]interface{}{
			"target":   "client_events",
			"pipeline": []interface{}{map[string]interface{}{"$match": map[string]interface{}{"store": ":stroe"}}},
		},
	}}
	_, err := h.executeSteps(context.Background(), map[string]interface{}{})
	if err == nil || !strings.Contains(err.Error(), ":stroe") {
		t.Fatalf("err = %v, want one naming :stroe", err)
	}
	if len(db.asked()) != 0 {
		t.Error("the pipeline went to the server with the placeholder unbound")
	}
}

func TestAReadFlowDestinationRunsItsPipeline(t *testing.T) {
	db := &pipelineReader{rows: []map[string]interface{}{{"_id": "home", "n": int64(7)}}}
	h := pipelineHandler(t, db)
	h.Dest = db
	h.SourceType = "rest"
	h.Config.From = &flow.FromConfig{Connector: "api", ConnectorParams: map[string]interface{}{"operation": "GET /stats/:store"}}
	h.Config.To = &flow.ToConfig{Connector: "events_db", ConnectorParams: map[string]interface{}{
		"target": "client_events",
		"pipeline": []interface{}{
			map[string]interface{}{"$match": map[string]interface{}{"store": ":store", "received_at": map[string]interface{}{"$gte": ":since"}}},
			map[string]interface{}{"$group": map[string]interface{}{"_id": "$page", "n": map[string]interface{}{"$sum": int64(1)}}},
		},
		"params": map[string]interface{}{"since": "timestamp(now()) - duration('168h')"},
	}}

	result, err := h.executeFlowCoreInternal(context.Background(), map[string]interface{}{"store": "nz"})
	if err != nil {
		t.Fatalf("flow failed: %v", err)
	}
	asked := db.asked()
	if len(asked) != 1 || len(asked[0].Pipeline) != 2 {
		t.Fatalf("asked %#v, want one pipeline of two stages", asked)
	}
	match := asked[0].Pipeline[0]["$match"].(map[string]interface{})
	if match["store"] != "nz" {
		t.Errorf(":store = %#v, want the path parameter", match["store"])
	}
	if _, ok := match["received_at"].(map[string]interface{})["$gte"].(time.Time); !ok {
		t.Errorf(":since = %#v, want a time", match["received_at"])
	}
	if len(asked[0].Filters) != 0 {
		t.Errorf("filters %#v went along with the pipeline", asked[0].Filters)
	}
	rows, ok := result.([]map[string]interface{})
	if !ok || len(rows) != 1 {
		t.Errorf("answered %#v, want the pipeline's rows", result)
	}
}

func TestAScheduledFlowWithAPipelineDestinationReads(t *testing.T) {
	// A scheduled flow's destination is written to; one that runs a
	// pipeline is not — its $merge does the writing, on the server.
	cfg := &flow.Config{
		Name: "daily_rollup", When: "@daily",
		To: &flow.ToConfig{Connector: "events_db", ConnectorParams: map[string]interface{}{
			"target": "client_events", "pipeline": rollupPipeline(),
		}},
	}
	if op := resolveIntent(cfg, ""); !op.IsRead() {
		t.Errorf("intent = %s, want a read", op.Method)
	}
	cfg.To.ConnectorParams = map[string]interface{}{"target": "client_events"}
	if op := resolveIntent(cfg, ""); op.IsRead() {
		t.Error("a scheduled flow without a pipeline stopped writing")
	}
}

func TestPipelineShapeIsChecked(t *testing.T) {
	stage := func(k string, v interface{}) map[string]interface{} { return map[string]interface{}{k: v} }
	cases := []struct {
		name string
		raw  interface{}
		want string // "" = accepted
	}{
		{"the issue's pipeline", rollupPipeline(), ""},
		{"not a list", map[string]interface{}{"$match": map[string]interface{}{}}, "list of stages"},
		{"empty", []interface{}{}, "no stages"},
		{"a stage that is not a map", []interface{}{"$match"}, "not a map"},
		{"two operators in one stage", []interface{}{map[string]interface{}{"$match": 1, "$limit": 1}}, "$limit, $match"},
		{"no $", []interface{}{stage("match", map[string]interface{}{})}, `"match"`},
		{"$merge before the end", []interface{}{stage("$merge", "x"), stage("$limit", 1)}, "last stage"},
		{"$out at the end", []interface{}{stage("$match", map[string]interface{}{}), stage("$out", "x")}, ""},
		{"$sort on several fields as a map", []interface{}{stage("$sort", map[string]interface{}{"a": 1, "b": -1})}, "as a list"},
		{"$sort as a list", []interface{}{stage("$sort", []interface{}{map[string]interface{}{"a": 1}, map[string]interface{}{"b": -1}})}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := pipelineStages(tc.raw)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one mentioning %s", err, tc.want)
			}
		})
	}
}

func TestPipelinePlaceholdersAreWholeNames(t *testing.T) {
	stages, err := pipelineStages([]interface{}{
		map[string]interface{}{"$match": map[string]interface{}{
			"a":    ":since",
			"b":    "$field",
			"c":    "$$NOW",
			"d":    "12:30",
			"e":    ":",
			"f":    []interface{}{":until", ":1x"},
			"time": "::x",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(pipelinePlaceholders(stages), ",")
	if got != "since,until" {
		t.Errorf("placeholders = %s, want since,until", got)
	}
}

func TestValidateChecksPipelines(t *testing.T) {
	reg := schema.NewRegistryWith(connectors.RegisterAll)
	conns := []*connector.Config{
		{Name: "api", Type: "rest", Properties: map[string]interface{}{"port": 3000}},
		{Name: "events_db", Type: "database", Driver: "mongodb", Properties: map[string]interface{}{}},
		{Name: "pg", Type: "database", Driver: "postgres", Properties: map[string]interface{}{}},
		{Name: "audit", Type: "database", Driver: "mongodb", Properties: map[string]interface{}{}},
	}
	from := &flow.FromConfig{Connector: "api", ConnectorParams: map[string]interface{}{"operation": "GET /x"}}
	step := func(conn string, params map[string]interface{}) *flow.Config {
		p := map[string]interface{}{"target": "client_events", "pipeline": rollupPipeline()}
		for k, v := range params {
			p[k] = v
		}
		return &flow.Config{Name: "f", When: "@daily", Steps: []*flow.StepConfig{{Name: "rollup", Connector: conn, ConnectorParams: p}}}
	}
	both := map[string]interface{}{"params": map[string]interface{}{"since": "now()", "until": "now()"}}

	cases := []struct {
		name string
		f    *flow.Config
		want []string // nil = accepted
	}{
		{name: "the issue's step", f: step("events_db", both)},
		{name: "a param the pipeline names is missing", f: step("events_db", map[string]interface{}{"params": map[string]interface{}{"since": "now()"}}),
			want: []string{`step "rollup"`, ":until"}},
		{name: "a connector that does not run pipelines", f: step("pg", both),
			want: []string{`"pg"`, "aggregation pipelines"}},
		{name: "pipeline beside query_filter", f: step("events_db", map[string]interface{}{"params": both["params"], "query_filter": map[string]interface{}{}}),
			want: []string{`"query_filter"`}},
		{name: "a bad stage", f: &flow.Config{Name: "f", From: from, To: &flow.ToConfig{Connector: "events_db", ConnectorParams: map[string]interface{}{
			"target": "x", "pipeline": []interface{}{map[string]interface{}{"group": 1}},
		}}}, want: []string{"to block", `"group"`}},
		{name: "a destination's name can come from the request", f: &flow.Config{Name: "f", From: from, To: &flow.ToConfig{Connector: "events_db", ConnectorParams: map[string]interface{}{
			"target": "x", "pipeline": []interface{}{map[string]interface{}{"$match": map[string]interface{}{"store": ":store"}}},
		}}}},
		{name: "a pipeline on one of several destinations", f: &flow.Config{Name: "f", From: from, MultiTo: []*flow.ToConfig{
			{Connector: "audit", ConnectorParams: map[string]interface{}{"target": "a"}},
			{Connector: "events_db", ConnectorParams: map[string]interface{}{"target": "x", "pipeline": rollupPipeline()}},
		}}, want: []string{"to block #2", "in a step"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var errs []error
			for _, err := range ValidateFlowSchemas(queryCheckConfig(conns, tc.f), reg) {
				if strings.Contains(err.Error(), "pipeline") {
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

func TestAPipelineWrittenInHCLParsesAndValidates(t *testing.T) {
	// The form the documentation shows, through the real parser: operators
	// as quoted keys, a list of stages, an ordered $sort.
	cfg, err := parser.NewHCLParser().ParseSources(context.Background(), map[string][]byte{
		"config.mycel": []byte(`
connector "events_db" {
  type     = "database"
  driver   = "mongodb"
  uri      = "mongodb://localhost:27017"
  database = "app"
}

flow "daily_rollup" {
  when = "@daily"

  step "rollup" {
    connector = "events_db"
    target    = "client_events"
    pipeline = [
      { "$match" = { received_at = { "$gte" = ":since", "$lt" = ":until" } } },
      { "$group" = { _id = { store = "$store", event = "$event" }, n = { "$sum" = 1 } } },
      { "$sort" = [{ n = -1 }, { _id = 1 }] },
      { "$merge" = { into = "daily_stats", on = "_id", whenMatched = "replace" } },
    ]
    params = {
      since = "timestamp(now()) - duration('24h')"
      until = "timestamp(now())"
    }
  }
}
`),
	})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	reg := schema.NewRegistryWith(connectors.RegisterAll)
	for _, err := range ValidateFlowSchemas(cfg, reg) {
		t.Errorf("validate: %v", err)
	}
	stages, err := pipelineStages(cfg.Flows[0].Steps[0].GetPipeline())
	if err != nil {
		t.Fatalf("stages: %v", err)
	}
	if len(stages) != 4 {
		t.Fatalf("%d stages, want 4", len(stages))
	}
	if n := stages[1]["$group"].(map[string]interface{})["n"].(map[string]interface{})["$sum"]; n != int64(1) {
		t.Errorf("$sum = %#v, want the integer 1 (a double would count as 1.0)", n)
	}
}
