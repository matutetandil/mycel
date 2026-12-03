package runtime

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A GraphQL server and REST routes on one port (#137).
//
// Each server connector opened its own listener, so a service could not put a
// subgraph at /graphql and an operational REST route next to it on the same
// port — the second connector failed with "address already in use". Replacing
// a service built that way meant moving its REST routes to a new address and
// reconfiguring every caller.

func sharedPortFree(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	return port
}

// startShared starts a runtime over config and returns the error Start gave,
// if it gave one before the service came up.
func startShared(t *testing.T, config string, port int) error {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "service.mycel"), []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
	rt, err := New(Options{ConfigDir: dir, Environment: "development", ShutdownTimeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan error, 1)
	go func() { started <- rt.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		_ = rt.Shutdown()
	})

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-started:
			return err
		default:
		}
		resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/health/ready", port))
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("the service on port %d did not come up", port)
	return nil
}

func sharedPost(t *testing.T, port int, path, contentType, body string) (int, string) {
	t.Helper()
	resp, err := http.Post(fmt.Sprintf("http://127.0.0.1:%d%s", port, path), contentType, strings.NewReader(body))
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(out)
}

func TestAGraphQLServerAndRESTRoutesShareAPort(t *testing.T) {
	port := sharedPortFree(t)
	admin := sharedPortFree(t)
	config := fmt.Sprintf(`
service {
  name       = "catalog"
  admin_port = %d
}

connector "api" {
  type     = "graphql"
  driver   = "server"
  port     = %d
  endpoint = "/graphql"
  federation {
    enabled = true
    version = 2
  }
}

connector "ops" {
  type = "rest"
  port = %d
}

flow "invalidate" {
  from {
    connector = "ops"
    operation = "POST /cache/invalidate"
  }
  transform {
    invalidated = "input.key"
  }
}
`, admin, port, port)

	if err := startShared(t, config, port); err != nil {
		t.Fatalf("the service did not start: %v", err)
	}

	code, body := sharedPost(t, port, "/cache/invalidate", "application/json", `{"key":"sku-1"}`)
	if code != http.StatusOK || !strings.Contains(body, `"invalidated":"sku-1"`) {
		t.Errorf("POST /cache/invalidate = %d %s", code, body)
	}

	code, body = sharedPost(t, port, "/graphql", "application/json", `{"query":"{ _service { sdl } }"}`)
	if code != http.StatusOK || !strings.Contains(body, `"_service"`) {
		t.Errorf("POST /graphql = %d %s", code, body)
	}

	// /health/ready only exists on the rest connector, which runs the
	// service's health checks: the port has to serve that one rather than
	// the graphql server's /health that checks nothing.
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/health/ready", port))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("GET /health/ready = %d", resp.StatusCode)
	}
}

func TestTwoRESTConnectorsShareAPortWithAuthOnBoth(t *testing.T) {
	// The auth endpoints are mounted on every rest connector, so two of them
	// on one port both bring /auth/login — one endpoint, not a collision.
	port := sharedPortFree(t)
	admin := sharedPortFree(t)
	config := fmt.Sprintf(`
service {
  name       = "orders"
  admin_port = %d
}

connector "public" {
  type = "rest"
  port = %d
}

connector "internal" {
  type = "rest"
  port = %d
}

auth {
  preset = "development"

  jwt {
    secret = "a-secret-long-enough-for-the-tests"
  }
}

flow "public_ping" {
  from {
    connector = "public"
    operation = "POST /ping"
  }
  transform {
    from = "'public'"
  }
}

flow "internal_ping" {
  from {
    connector = "internal"
    operation = "POST /internal/ping"
  }
  transform {
    from = "'internal'"
  }
}
`, admin, port, port)

	if err := startShared(t, config, port); err != nil {
		t.Fatalf("the service did not start: %v", err)
	}

	for path, want := range map[string]string{"/ping": "public", "/internal/ping": "internal"} {
		code, body := sharedPost(t, port, path, "application/json", `{}`)
		if code == http.StatusNotFound || !strings.Contains(body, want) {
			t.Errorf("POST %s = %d %s, want an answer from %q", path, code, body, want)
		}
	}

	if code, _ := sharedPost(t, port, "/auth/login", "application/json", `{}`); code == http.StatusNotFound {
		t.Error("POST /auth/login is not served on the shared port")
	}
}

func TestARESTRouteOnTheGraphQLEndpointIsRefusedBeforeStarting(t *testing.T) {
	// The routes of every connector on the port are known from the
	// configuration, so the collision is caught by the same checks `mycel
	// validate` runs, before anything listens.
	port := sharedPortFree(t)
	admin := sharedPortFree(t)
	config := fmt.Sprintf(`
service {
  name       = "catalog"
  admin_port = %d
}

connector "api" {
  type     = "graphql"
  driver   = "server"
  port     = %d
  endpoint = "/graphql"
}

connector "ops" {
  type = "rest"
  port = %d
}

flow "shadow" {
  from {
    connector = "ops"
    operation = "POST /graphql"
  }
  transform {
    ok = "true"
  }
}
`, admin, port, port)

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "service.mycel"), []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := New(Options{ConfigDir: dir, Environment: "development"})
	if err == nil {
		t.Fatal("a rest flow on the graphql endpoint's path was accepted")
	}
	for _, want := range []string{`"api"`, `"ops"`, `"/graphql"`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error does not name %s: %v", want, err)
		}
	}
}
