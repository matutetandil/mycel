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
)

// A cached GraphQL answer and what the request selected (#146).
//
// The answer to a GraphQL request is computed for its selection: steps nobody
// asked for are skipped, and a read asks only for the requested columns. That
// answer was cached under the entity's key, so the next request for more
// fields was served the first one's partial answer, the missing fields null,
// with no error and nothing in the log.

const cacheSelectionSDL = `
type Item { id: String  name: String  extra: String }
type Query {
  item(id: String!): Item
  plain(id: String!): Item
  bydefault(id: String!): Item
}
type Mutation { rename(id: String!, name: String!): Item }
`

const cacheSelectionConfig = `
service {
  name       = "selection"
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

# The issue's flow: the second step only runs when extra is selected.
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
    query     = "SELECT extra FROM items WHERE id = :id"
    params    = { id = "input.id" }
  }
  transform {
    id    = "step.base.id"
    name  = "step.base.name"
    extra = "has(step.more) && step.more != null ? step.more.extra : null"
  }
}

# No steps: the read itself is narrowed to the selected columns.
flow "plain" {
  from {
    connector = "api"
    operation = "Query.plain"
  }
  cache {
    storage = "mem"
    ttl     = "5m"
    key     = "plain:${input.id}"
  }
  to {
    connector = "db"
    query     = "SELECT * FROM items WHERE id = :id"
  }
}

# No key at all: the default one.
flow "bydefault" {
  from {
    connector = "api"
    operation = "Query.bydefault"
  }
  cache {
    storage = "mem"
    ttl     = "5m"
  }
  to {
    connector = "db"
    query     = "SELECT * FROM items WHERE id = :id"
  }
}

flow "rename" {
  from {
    connector = "api"
    operation = "Mutation.rename"
  }
  to {
    connector = "db"
    query     = "UPDATE items SET name = :name WHERE id = :id"
  }
  after {
    invalidate {
      storage = "mem"
      keys    = ["item:${input.id}", "bydefault:id=${input.id}"]
    }
  }
}
`

func startSelectionService(t *testing.T) (port int, db *sql.DB) {
	t.Helper()
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "data.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`CREATE TABLE items(id TEXT PRIMARY KEY, name TEXT, extra TEXT);
		INSERT INTO items VALUES ('1', 'Widget', 'EXTRA-DATA'), ('2', 'Gadget', 'MORE');`); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "schema.graphql"), []byte(cacheSelectionSDL), 0o644); err != nil {
		t.Fatal(err)
	}

	port = sharedPortFree(t)
	config := fmt.Sprintf(cacheSelectionConfig, port, dir, sharedPortFree(t))
	confDir := t.TempDir()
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

// askGraphQL sends a query and returns data.<field>.
func askGraphQL(t *testing.T, port int, query string) map[string]interface{} {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"query": query})
	resp, err := http.Post(fmt.Sprintf("http://127.0.0.1:%d/graphql", port), "application/json", strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		Data   map[string]map[string]interface{} `json:"data"`
		Errors []interface{}                     `json:"errors"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if len(out.Errors) > 0 {
		t.Fatalf("%s: %v", query, out.Errors)
	}
	for _, v := range out.Data {
		return v
	}
	return nil
}

func TestAWiderSelectionIsNotServedANarrowerCachedAnswer(t *testing.T) {
	port, db := startSelectionService(t)

	for _, field := range []string{"item", "plain", "bydefault"} {
		t.Run(field, func(t *testing.T) {
			if got := askGraphQL(t, port, fmt.Sprintf(`{ %s(id: "1") { name } }`, field)); got["name"] != "Widget" {
				t.Fatalf("narrow selection: %v", got)
			}
			got := askGraphQL(t, port, fmt.Sprintf(`{ %s(id: "1") { name extra } }`, field))
			if got["extra"] != "EXTRA-DATA" {
				t.Fatalf("the wider selection was served the narrower answer: %v", got)
			}
		})
	}

	// Each selection is still cached: changed underneath, both keep the
	// answer they were stored with.
	if _, err := db.Exec(`UPDATE items SET extra = 'CHANGED' WHERE id = '1'`); err != nil {
		t.Fatal(err)
	}
	if got := askGraphQL(t, port, `{ item(id: "1") { name extra } }`); got["extra"] != "EXTRA-DATA" {
		t.Errorf("the wide selection was not served from the cache: %v", got)
	}
	if got := askGraphQL(t, port, `{ item(id: "1") { name } }`); got["name"] != "Widget" {
		t.Errorf("the narrow selection was not served from the cache: %v", got)
	}
}

func TestInvalidatingTheKeyDropsEverySelection(t *testing.T) {
	port, db := startSelectionService(t)

	for _, field := range []string{"item", "bydefault"} {
		askGraphQL(t, port, fmt.Sprintf(`{ %s(id: "1") { name } }`, field))
		askGraphQL(t, port, fmt.Sprintf(`{ %s(id: "1") { name extra } }`, field))
	}
	if _, err := db.Exec(`UPDATE items SET extra = 'CHANGED' WHERE id = '1'`); err != nil {
		t.Fatal(err)
	}

	// One key in after { invalidate }, written as the author wrote the cache
	// key: no pattern, no SCAN.
	askGraphQL(t, port, `mutation { rename(id: "1", name: "Renamed") { id } }`)

	for _, field := range []string{"item", "bydefault"} {
		if got := askGraphQL(t, port, fmt.Sprintf(`{ %s(id: "1") { name } }`, field)); got["name"] != "Renamed" {
			t.Errorf("%s: the narrow selection survived the invalidation: %v", field, got)
		}
		got := askGraphQL(t, port, fmt.Sprintf(`{ %s(id: "1") { name extra } }`, field))
		if got["name"] != "Renamed" || got["extra"] != "CHANGED" {
			t.Errorf("%s: the wide selection survived the invalidation: %v", field, got)
		}
	}
}

// The default key is the entity's: the selection is not rendered into it, so
// an invalidation can name it.
func TestTheDefaultKeyLeavesTheSelectionOut(t *testing.T) {
	h := &FlowHandler{Config: &flow.Config{Name: "bydefault", Cache: &flow.CacheConfig{Storage: "mem"}}}
	got := h.buildCacheKey(map[string]interface{}{
		"id":                     "1",
		"__requested_fields":     []string{"name"},
		"__requested_top_fields": []string{"name"},
		"__requested_columns":    []string{"name"},
	})
	if got != "bydefault:id=1" {
		t.Errorf("default key = %q, want bydefault:id=1", got)
	}
}
