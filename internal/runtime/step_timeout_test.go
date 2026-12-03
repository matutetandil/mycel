package runtime

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/matutetandil/mycel/v3/internal/flow"
	"github.com/matutetandil/mycel/v3/internal/parser"
)

// A step's timeout (#149): parsed, documented, and never applied.

const stepTimeoutConfig = `
service {
  name       = "steptimeout"
  admin_port = %[3]d
}

connector "api" {
  type = "rest"
  port = %[1]d
}

connector "slow" {
  type     = "http"
  base_url = "%[2]s"
}

flow "strict" {
  from {
    connector = "api"
    operation = "GET /strict"
  }
  step "call" {
    connector = "slow"
    operation = "GET /slow"
    timeout   = "200ms"
  }
  transform {
    answer = "step.call.answer"
  }
}

flow "skipping" {
  from {
    connector = "api"
    operation = "GET /skipping"
  }
  step "call" {
    connector = "slow"
    operation = "GET /slow"
    timeout   = "200ms"
    on_error  = "default"
    default   = { answer = "fallback" }
  }
  transform {
    answer = "step.call.answer"
  }
}

flow "patient" {
  from {
    connector = "api"
    operation = "GET /patient"
  }
  step "call" {
    connector = "slow"
    operation = "GET /slow"
    timeout   = "5s"
  }
  transform {
    answer = "step.call.answer"
  }
}
`

func startStepTimeoutService(t *testing.T, upstream string) int {
	t.Helper()
	port := sharedPortFree(t)
	dir := t.TempDir()
	config := fmt.Sprintf(stepTimeoutConfig, port, upstream, sharedPortFree(t))
	if err := os.WriteFile(filepath.Join(dir, "service.mycel"), []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
	rt, err := New(Options{ConfigDir: dir, Environment: "development", ShutdownTimeout: 5 * time.Second})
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
				return port
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("the service on port %d did not come up", port)
	return 0
}

func TestAStepTimeoutIsApplied(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(600 * time.Millisecond):
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"answer":"slow"}`)
		case <-r.Context().Done():
		}
	}))
	defer upstream.Close()
	port := startStepTimeoutService(t, upstream.URL)

	ask := func(path string) (int, string, time.Duration) {
		start := time.Now()
		resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d%s", port, path))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body), time.Since(start)
	}

	t.Run("without on_error the step fails, naming the timeout", func(t *testing.T) {
		status, body, took := ask("/strict")
		if took >= 550*time.Millisecond {
			t.Errorf("the request took %v: the 200ms timeout was not applied", took)
		}
		if status < 500 || !strings.Contains(body, "timed out after 200ms") {
			t.Errorf("status %d, body %s", status, body)
		}
	})

	t.Run("on_error absorbs the timeout", func(t *testing.T) {
		status, body, took := ask("/skipping")
		if took >= 550*time.Millisecond {
			t.Errorf("the request took %v: the 200ms timeout was not applied", took)
		}
		if status != http.StatusOK || !strings.Contains(body, "fallback") {
			t.Errorf("status %d, body %s", status, body)
		}
	})

	t.Run("a timeout longer than the call changes nothing", func(t *testing.T) {
		status, body, _ := ask("/patient")
		if status != http.StatusOK || !strings.Contains(body, `"slow"`) {
			t.Errorf("status %d, body %s", status, body)
		}
	})
}

func TestStepTimeoutsAreValidated(t *testing.T) {
	for value, ok := range map[string]bool{"200ms": true, "2m": true, "ten seconds": false, "0s": false, "-1s": false} {
		cfg := &parser.Configuration{Flows: []*flow.Config{{
			Name:  "f",
			Steps: []*flow.StepConfig{{Name: "s", Connector: "db", Timeout: value}},
		}}}
		errs := ValidateStepTimeouts(cfg)
		if ok && len(errs) != 0 {
			t.Errorf("%q refused: %v", value, errs)
		}
		if !ok && (len(errs) != 1 || !strings.Contains(errs[0].Error(), "not a positive duration")) {
			t.Errorf("%q: got %v", value, errs)
		}
	}
}
