package runtime

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/matutetandil/mycel/v3/internal/auth"
	"github.com/matutetandil/mycel/v3/internal/parser"
)

// A flow with no from block and no schedule is internal: only other flows
// call it (#153). Starting refused it as "nothing can trigger it" while
// `mycel validate` accepted it, so the shared body of several operations had
// to be copied into each one.

const internalFlowSDL = `
type Page { n: Int  label: String }
type Query {
  a(x: String!): Page
  b(x: String!): Page
}
`

const internalFlowConfig = `
service {
  name       = "internalflow"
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

# Internal: only meant to be called by other flows.
flow "page" {
  step "rows" {
    connector = "db"
    query     = "SELECT n, label FROM pages WHERE label = :x"
    params    = { x = "input.x" }
  }
  transform {
    n     = "step.rows.n"
    label = "step.rows.label"
  }
}

flow "public_a" {
  from {
    connector = "api"
    operation = "Query.a"
  }
  step "p" {
    flow  = "page"
    input = { x = "input.x" }
  }
  transform {
    n     = "step.p.n"
    label = "step.p.label"
  }
}

flow "public_b" {
  from {
    connector = "api"
    operation = "Query.b"
  }
  step "p" {
    flow  = "page"
    input = { x = "'b-' + input.x" }
  }
  transform {
    n     = "step.p.n"
    label = "step.p.label"
  }
}
`

func TestAnInternalFlowCalledByAStepStartsAndAnswers(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "data.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE pages(n INTEGER, label TEXT);
		INSERT INTO pages VALUES (1, 'one'), (2, 'b-two');`); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "schema.graphql"), []byte(internalFlowSDL), 0o644); err != nil {
		t.Fatal(err)
	}

	port := sharedPortFree(t)
	confDir := t.TempDir()
	config := fmt.Sprintf(internalFlowConfig, port, dir, sharedPortFree(t))
	if err := os.WriteFile(filepath.Join(confDir, "service.mycel"), []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
	rt, err := New(Options{ConfigDir: confDir, Environment: "development", ShutdownTimeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	if errs := ValidateAll(rt.config, nil); len(errs) > 0 {
		t.Fatalf("validate refused the configuration: %v", errs)
	}

	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan error, 1)
	go func() { started <- rt.Start(ctx) }()
	defer func() {
		cancel()
		_ = rt.Shutdown()
	}()

	deadline := time.Now().Add(5 * time.Second)
	for {
		select {
		case err := <-started:
			t.Fatalf("the service did not start: %v", err)
		default:
		}
		resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/health", port))
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the service on port %d did not come up", port)
		}
		time.Sleep(50 * time.Millisecond)
	}

	for query, want := range map[string]map[string]interface{}{
		`{ a(x: "one") { n label } }`: {"n": float64(1), "label": "one"},
		`{ b(x: "two") { n label } }`: {"n": float64(2), "label": "b-two"},
	} {
		data, errs := graphQLRaw(t, port, query)
		if len(errs) > 0 {
			t.Fatalf("%s: %v", query, errs)
		}
		for _, raw := range data {
			var got map[string]interface{}
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatalf("%s: %s: %v", query, raw, err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("%s = %v, want %v", query, got, want)
			}
		}
	}
}

// Which flows count as called: a step's flow, an aspect's action and an auth
// hook. A flow nothing names is still refused, by validate and at start alike.
func TestAFlowNothingCanTriggerIsRefusedByValidateAndStart(t *testing.T) {
	base := `
connector "db" {
  type     = "database"
  driver   = "sqlite"
  database = "` + t.TempDir() + `/jobs.db"
}

flow "internal" {
  to {
    connector = "db"
    target    = "logs"
  }
}
`
	cases := []struct {
		name    string
		extra   string
		refused bool
	}{
		{"nothing names it", "", true},
		{"a step calls it", `
flow "caller" {
  when = "@every 1h"
  step "s" {
    flow = "internal"
  }
}`, false},
		{"an aspect invokes it", `
aspect "audit" {
  on   = ["caller"]
  when = "after"
  action {
    flow = "internal"
  }
}
flow "caller" {
  when = "@every 1h"
  to {
    connector = "db"
    target    = "other"
  }
}`, false},
		{"an auth hook invokes it", `
auth {
  preset = "development"
  jwt {
    secret = "a-secret-that-is-long-enough-for-hs256-ok"
  }
  hooks {
    on_password_reset {
      flow = "internal"
    }
  }
}`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.refused {
				// Start runs validate first, so the refusal comes from the
				// same check `mycel validate` runs.
				_, err := buildRuntime(t, base+c.extra)
				if err == nil || !strings.Contains(err.Error(), `flow "internal"`) {
					t.Fatalf("start did not refuse the flow by name: %v", err)
				}
				// And registration refuses it on its own, for a configuration
				// that reached it some other way.
				r := runtimeForConfig(t, base+`
flow "internal_caller" {
  when = "@every 1h"
  step "s" {
    flow = "internal"
  }
}`)
				r.config.Flows = r.config.Flows[:1]
				if err := r.registerFlows(); err == nil || !strings.Contains(err.Error(), `"internal"`) {
					t.Errorf("registration did not refuse it by name: %v", err)
				}
				return
			}
			r := runtimeForConfig(t, base+c.extra)
			if errs := ValidateFlowTriggers(r.config); len(errs) > 0 {
				t.Errorf("validate refused a flow that is called: %v", errs)
			}
			if err := r.registerFlows(); err != nil {
				t.Errorf("start refused a flow that is called: %v", err)
			}
		})
	}
}

// The validate check for auth hooks named every event but on_password_reset,
// so a reset hook naming a missing flow was found only when someone asked for
// a reset.
func TestEveryAuthHookIsCheckedForItsFlow(t *testing.T) {
	config := &parser.Configuration{Auth: &auth.Config{Hooks: &auth.HooksConfig{
		OnPasswordReset: &auth.HookConfig{Flow: "send_reset_mail"},
	}}}
	errs := ValidateAuthHooks(config)
	if len(errs) == 0 || !strings.Contains(errs[0].Error(), "on_password_reset") {
		t.Fatalf("an on_password_reset hook naming a missing flow was accepted: %v", errs)
	}
}

func buildRuntime(t *testing.T, config string) (*Runtime, error) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "service.mycel"), []byte(strings.TrimSpace(config)), 0o644); err != nil {
		t.Fatal(err)
	}
	return New(Options{ConfigDir: dir})
}
