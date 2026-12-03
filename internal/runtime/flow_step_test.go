package runtime

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/matutetandil/mycel/v3/internal/flow"
	"github.com/matutetandil/mycel/v3/internal/parser"
)

// A step that calls a flow once per element of a list (#147): a batch field
// reusing the single-item flow instead of a second copy of it.

const flowStepSDL = `
type Item { id: String  name: String  extra: String }
type Query {
  item(id: String!): Item
  itemsByIds(ids: [String!]!): [Item!]!
  itemsSkipping(ids: [String!]!): [Item!]!
  itemsStrict(ids: [String!]!): [Item!]!
  itemAgain(id: String!): Item
}
`

const flowStepConfig = `
service {
  name       = "flowstep"
  admin_port = %[3]d
}

connector "api" {
  type   = "graphql"
  driver = "server"
  port   = %[1]d
  schema {
    path = "%[2]s/schema.graphql"
  }
}

connector "db" {
  type     = "database"
  driver   = "sqlite"
  database = "%[2]s/data.db"
}

connector "mem" {
  type   = "cache"
  driver = "memory"
}

# The single-item flow, unchanged: its second step only runs when extra is
# selected, and it caches per item.
flow "item" {
  from {
    connector = "api"
    operation = "Query.item"
  }
  cache {
    storage  = "mem"
    ttl      = "5m"
    key_from = "'item:' + input.id"
  }
  step "base" {
    connector = "db"
    query     = "SELECT id, name FROM items WHERE id = :id"
    params    = { id = "input.id" }
  }
  step "more" {
    connector = "db"
    query     = "SELECT extra FROM extras WHERE id = :id"
    params    = { id = "input.id" }
  }
  transform {
    id    = "step.base.id"
    name  = "step.base.name"
    extra = "has(step.more) && step.more != null ? step.more.extra : null"
  }
}

flow "items_by_ids" {
  from {
    connector = "api"
    operation = "Query.itemsByIds"
  }
  step "items" {
    flow        = "item"
    for_each    = "input.ids"
    input       = { id = "each" }
    concurrency = 4
  }
  transform {
    items = "step.items"
  }
}

flow "items_skipping" {
  from {
    connector = "api"
    operation = "Query.itemsSkipping"
  }
  step "items" {
    flow     = "item"
    for_each = "input.ids"
    input    = { id = "each" }
    on_error = "skip"
  }
  transform {
    items = "step.items"
  }
}

flow "items_strict" {
  from {
    connector = "api"
    operation = "Query.itemsStrict"
  }
  step "items" {
    flow     = "item"
    for_each = "input.ids"
    input    = { id = "each" }
  }
  transform {
    items = "step.items"
  }
}

# Without for_each: one call, and the step is its answer.
flow "item_again" {
  from {
    connector = "api"
    operation = "Query.itemAgain"
  }
  step "one" {
    flow  = "item"
    input = { id = "input.id" }
  }
  transform {
    id    = "step.one.id"
    name  = "step.one.name"
    extra = "step.one.extra"
  }
}
`

func startFlowStepService(t *testing.T) (int, *sql.DB) {
	t.Helper()
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "data.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`CREATE TABLE items(id TEXT PRIMARY KEY, name TEXT);
		CREATE TABLE extras(id TEXT PRIMARY KEY, extra TEXT);
		INSERT INTO items VALUES ('1', 'Widget'), ('2', 'Gadget');
		INSERT INTO extras VALUES ('1', 'EXTRA-DATA'), ('2', 'MORE');`); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "schema.graphql"), []byte(flowStepSDL), 0o644); err != nil {
		t.Fatal(err)
	}

	port := sharedPortFree(t)
	confDir := t.TempDir()
	config := fmt.Sprintf(flowStepConfig, port, dir, sharedPortFree(t))
	if err := os.WriteFile(filepath.Join(confDir, "service.mycel"), []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
	rt, err := New(Options{ConfigDir: confDir, Environment: "development", ShutdownTimeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = rt.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		_ = rt.Shutdown()
	})

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/health", port))
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return port, db
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("the service on port %d did not come up", port)
	return 0, nil
}

// graphQLRaw sends a query and returns data and errors as they came back.
func graphQLRaw(t *testing.T, port int, query string) (map[string]json.RawMessage, []map[string]interface{}) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"query": query})
	resp, err := http.Post(fmt.Sprintf("http://127.0.0.1:%d/graphql", port), "application/json", strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		Data   map[string]json.RawMessage `json:"data"`
		Errors []map[string]interface{}   `json:"errors"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out.Data, out.Errors
}

func itemsOf(t *testing.T, port int, query string) []map[string]interface{} {
	t.Helper()
	data, errs := graphQLRaw(t, port, query)
	if len(errs) > 0 {
		t.Fatalf("%s: %v", query, errs)
	}
	for _, raw := range data {
		var items []map[string]interface{}
		if err := json.Unmarshal(raw, &items); err != nil {
			t.Fatalf("%s: %s is not a list: %v", query, raw, err)
		}
		return items
	}
	return nil
}

func TestABatchFieldCallsTheSingleItemFlowPerElement(t *testing.T) {
	port, _ := startFlowStepService(t)

	// In input order, a duplicate repeated, with four running at once.
	got := itemsOf(t, port, `{ itemsByIds(ids: ["2", "1", "2"]) { id name extra } }`)
	want := []string{"2:Gadget:MORE", "1:Widget:EXTRA-DATA", "2:Gadget:MORE"}
	if len(got) != len(want) {
		t.Fatalf("got %d items, want %d: %v", len(got), len(want), got)
	}
	for i, item := range got {
		if s := fmt.Sprintf("%v:%v:%v", item["id"], item["name"], item["extra"]); s != want[i] {
			t.Errorf("item %d = %s, want %s", i, s, want[i])
		}
	}

	if got := itemsOf(t, port, `{ itemsByIds(ids: []) { name } }`); len(got) != 0 {
		t.Errorf("an empty list gave %v", got)
	}
}

func TestTheSelectionReachesEachCall(t *testing.T) {
	port, db := startFlowStepService(t)

	// Only step "more" reads extras. With it gone, a request that does not
	// select extra still works — the called flow skipped the step for each
	// element, as it does for the single-item field — and one that does fails.
	if _, err := db.Exec(`DROP TABLE extras`); err != nil {
		t.Fatal(err)
	}
	// The wide one first: it fails, so nothing is cached that could answer
	// the narrow one without running the called flow.
	if _, errs := graphQLRaw(t, port, `{ itemsByIds(ids: ["1"]) { name extra } }`); len(errs) == 0 {
		t.Error("a selection needing the dropped table did not run the step that reads it")
	}
	if got := itemsOf(t, port, `{ itemsByIds(ids: ["1", "2"]) { name } }`); len(got) != 2 || got[1]["name"] != "Gadget" {
		t.Errorf("the narrow selection ran the step it did not need: %v", got)
	}
}

func TestAFailedElementIsSkippedOrFailsTheStep(t *testing.T) {
	port, _ := startFlowStepService(t)

	// Item 9 does not exist: the single-item flow fails on it.
	got := itemsOf(t, port, `{ itemsSkipping(ids: ["1", "9", "2"]) { id } }`)
	if len(got) != 2 || got[0]["id"] != "1" || got[1]["id"] != "2" {
		t.Errorf("on_error = skip should drop the failed element and keep the rest in order: %v", got)
	}

	_, errs := graphQLRaw(t, port, `{ itemsStrict(ids: ["1", "9", "2"]) { id } }`)
	if len(errs) == 0 {
		t.Fatal("without on_error a failed element should fail the step")
	}
	if msg := fmt.Sprint(errs[0]["message"]); !strings.Contains(msg, "element 1") {
		t.Errorf("the error does not name the element: %s", msg)
	}
}

func TestAStepCallsAFlowOnceWithoutForEach(t *testing.T) {
	port, _ := startFlowStepService(t)
	data, errs := graphQLRaw(t, port, `{ itemAgain(id: "1") { name extra } }`)
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	var item map[string]interface{}
	_ = json.Unmarshal(data["itemAgain"], &item)
	if item["name"] != "Widget" || item["extra"] != "EXTRA-DATA" {
		t.Errorf("itemAgain = %v", item)
	}
}

func TestTheBatchSharesTheSingleItemFlowsCache(t *testing.T) {
	port, db := startFlowStepService(t)

	itemsOf(t, port, `{ itemsByIds(ids: ["1"]) { id name extra } }`)
	if _, err := db.Exec(`UPDATE items SET name = 'Changed' WHERE id = '1'`); err != nil {
		t.Fatal(err)
	}
	// The single-item field is answered from the entry the batch stored.
	data, _ := graphQLRaw(t, port, `{ item(id: "1") { id name extra } }`)
	var item map[string]interface{}
	_ = json.Unmarshal(data["item"], &item)
	if item["name"] != "Widget" {
		t.Errorf("the single-item field did not find the batch's cache entry: %v", item)
	}
}

func TestFlowStepsAreValidated(t *testing.T) {
	item := &flow.Config{Name: "item", From: &flow.FromConfig{Connector: "api"}}
	cases := []struct {
		name string
		step *flow.StepConfig
		want string // "" = accepted
	}{
		{"a flow that exists", &flow.StepConfig{Name: "s", Flow: "item", ForEach: "input.ids", Input: map[string]interface{}{"id": "each"}}, ""},
		{"a flow that does not exist", &flow.StepConfig{Name: "s", Flow: "itme"}, `calls flow "itme", which no flow block declares`},
		{"the flow it is in", &flow.StepConfig{Name: "s", Flow: "batch"}, "calls the flow it is in"},
		{"connector attributes on a flow call", &flow.StepConfig{Name: "s", Flow: "item", ConnectorParams: map[string]interface{}{"query": "SELECT 1", "params": map[string]interface{}{}}}, "sets params, query, which only a connector call reads"},
		{"for_each on a connector call", &flow.StepConfig{Name: "s", Connector: "db", ForEach: "input.ids", Concurrency: 2}, "sets for_each, concurrency, which only a step that calls a flow"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			batch := &flow.Config{Name: "batch", From: &flow.FromConfig{Connector: "api"}, Steps: []*flow.StepConfig{tc.step}}
			errs := ValidateFlowSteps(&parser.Configuration{Flows: []*flow.Config{item, batch}})
			if tc.want == "" {
				if len(errs) != 0 {
					t.Fatalf("refused: %v", errs)
				}
				return
			}
			if len(errs) != 1 || !strings.Contains(errs[0].Error(), tc.want) {
				t.Errorf("got %v, want one error containing %q", errs, tc.want)
			}
		})
	}
}
