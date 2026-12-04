package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/matutetandil/mycel/v3/internal/parser"
)

// A server connector's write timeout (#154): fixed at 15s (rest) and 30s
// (graphql), and past it the connection was closed without an answer, the
// flow running on for nobody. Now the limits are attributes, and a request
// that runs out of time is answered and its flow cancelled.

const serverTimeoutConfig = `
service {
  name       = "servertimeout"
  admin_port = %[4]d
}

connector "api" {
  type          = "rest"
  port          = %[1]d
  write_timeout = "600ms"
}

connector "gql" {
  type          = "graphql"
  driver        = "server"
  port          = %[2]d
  write_timeout = "600ms"
  schema {
    path = "%[5]s/schema.graphql"
  }
}

connector "slow" {
  type     = "http"
  base_url = "%[3]s"
}

flow "rest_slow" {
  from {
    connector = "api"
    operation = "GET /slow"
  }
  step "call" {
    connector = "slow"
    operation = "GET /slow"
  }
  transform {
    answer = "step.call.answer"
  }
}

flow "gql_slow" {
  from {
    connector = "gql"
    operation = "Query.slow"
  }
  step "call" {
    connector = "slow"
    operation = "GET /slow"
  }
  transform {
    answer = "step.call.answer"
  }
}

flow "rest_fast" {
  from {
    connector = "api"
    operation = "GET /fast"
  }
  response {
    answer = "'quick'"
  }
}
`

func TestARequestPastAServersWriteTimeoutIsAnsweredAndItsFlowCancelled(t *testing.T) {
	cancelled := make(chan string, 4)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/slow" {
			// The http connector's health check: answered at once.
			return
		}
		select {
		case <-r.Context().Done():
			select {
			case cancelled <- r.URL.Path:
			default:
			}
			return
		case <-time.After(5 * time.Second):
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"answer":"late"}`)
	}))
	defer upstream.Close()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "schema.graphql"),
		[]byte("type Answer { answer: String }\ntype Query { slow: Answer }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	restPort, gqlPort := sharedPortFree(t), sharedPortFree(t)
	config := fmt.Sprintf(serverTimeoutConfig, restPort, gqlPort, upstream.URL, sharedPortFree(t), dir)
	confDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(confDir, "service.mycel"), []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
	rt, err := New(Options{ConfigDir: confDir, Environment: "development", ShutdownTimeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan error, 1)
	go func() { started <- rt.Start(ctx) }()
	defer func() {
		cancel()
		_ = rt.Shutdown()
	}()
	select {
	case err := <-started:
		t.Fatalf("the service did not start: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
	waitHealthy(t, restPort)
	waitHealthy(t, gqlPort)

	t.Run("rest", func(t *testing.T) {
		start := time.Now()
		resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/slow", restPort))
		if err != nil {
			t.Fatalf("the connection was dropped instead of answered: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if elapsed := time.Since(start); elapsed >= 600*time.Millisecond {
			t.Errorf("answered after %v", elapsed)
		}
		if resp.StatusCode != http.StatusGatewayTimeout || !strings.Contains(string(body), "request timed out") {
			t.Errorf("got %d %s, want 504 request timed out", resp.StatusCode, body)
		}
		expectCancelled(t, cancelled)
	})

	t.Run("graphql", func(t *testing.T) {
		resp, err := http.Post(fmt.Sprintf("http://127.0.0.1:%d/graphql", gqlPort), "application/json",
			strings.NewReader(`{"query":"{ slow { answer } }"}`))
		if err != nil {
			t.Fatalf("the connection was dropped instead of answered: %v", err)
		}
		defer resp.Body.Close()
		var out struct {
			Errors []struct {
				Message    string                 `json:"message"`
				Extensions map[string]interface{} `json:"extensions"`
			} `json:"errors"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusOK || len(out.Errors) != 1 || out.Errors[0].Extensions["code"] != "TIMEOUT" {
			t.Errorf("got %d %+v, want a GraphQL error with code TIMEOUT", resp.StatusCode, out)
		}
		expectCancelled(t, cancelled)
	})

	t.Run("a fast request is untouched", func(t *testing.T) {
		resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/fast", restPort))
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || !strings.Contains(string(body), "quick") {
			t.Errorf("got %d %s", resp.StatusCode, body)
		}
	})
}

func expectCancelled(t *testing.T, cancelled chan string) {
	t.Helper()
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Error("the flow's call upstream was not cancelled; it ran on for a client that had its answer")
	}
}

func waitHealthy(t *testing.T, port int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/health", port))
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("the service on port %d did not come up", port)
}

func TestServerTimeoutsAreValidated(t *testing.T) {
	for name, c := range map[string]struct{ config, want string }{
		"not a duration": {`
connector "api" {
  type          = "rest"
  port          = 3000
  write_timeout = "forever"
}`, `write_timeout = "forever"`},
		"negative": {`
connector "gql" {
  type         = "graphql"
  driver       = "server"
  port         = 4000
  read_timeout = "-1s"
}`, `read_timeout = "-1s"`},
		"idle differs on a shared port": {`
connector "api" {
  type         = "rest"
  port         = 3000
  idle_timeout = "120s"
}
connector "gql" {
  type   = "graphql"
  driver = "server"
  port   = 3000
}`, "idle_timeout"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "service.mycel"), []byte(c.config), 0o644); err != nil {
				t.Fatal(err)
			}
			parsed, err := parser.NewHCLParser().Parse(context.Background(), dir)
			if err != nil {
				t.Fatal(err)
			}
			errs := ValidateServerPorts(parsed)
			found := false
			for _, err := range errs {
				if strings.Contains(err.Error(), c.want) {
					found = true
				}
			}
			if !found {
				t.Errorf("validate did not refuse it naming %q: %v", c.want, errs)
			}
		})
	}
}
