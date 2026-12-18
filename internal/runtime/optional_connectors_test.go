package runtime

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/matutetandil/mycel/v3/internal/connector"
)

// connector { optional = true }: a side-effect destination whose server is
// down. Before, startup failed with "failed to connect events: ..." and the
// process exited, though nothing the service answers depended on it.

const optionalEventsConfig = `
connector "db" {
  type     = "database"
  driver   = "sqlite"
  database = ":memory:"
}

connector "api" {
  type = "rest"
  port = 18291
}

connector "events" {
  type     = "database"
  driver   = "postgres"
  host     = "127.0.0.1"
  port     = 1
  database = "events"
  user     = "nobody"
  optional = true
}

flow "list_items" {
  from {
    connector = "api"
    operation = "GET /items"
  }
  to {
    connector = "db"
    target    = "items"
  }
}

aspect "item_listed" {
  when  = "after"
  on    = ["list_*"]
  async = true
  action {
    connector = "events"
    target    = "events"
    transform {
      flow = "input._flow"
    }
  }
}
`

func TestAServiceStartsWithAnOptionalConnectorDown(t *testing.T) {
	r, _ := reloadableRuntime(t, optionalEventsConfig)

	if err := r.connectors.Available("events"); !errors.Is(err, connector.ErrUnavailable) {
		t.Fatalf("Available(events) = %v, want it reported unavailable", err)
	}
	if err := r.connectors.Available("db"); err != nil {
		t.Errorf("the required connector is unavailable: %v", err)
	}

	// The REST server is not started here, so readiness has its own reason to
	// say no; what matters is that the optional connector is not part of it.
	r.health.SetReady(true)
	r.health.SetDetailedMode(true)
	rec := httptest.NewRecorder()
	r.health.ReadyHandler()(rec, httptest.NewRequest(http.MethodGet, "/health/ready", nil))
	if strings.Contains(rec.Body.String(), `"events"`) {
		t.Errorf("/health/ready checked the optional connector: %s", rec.Body)
	}
	rec = httptest.NewRecorder()
	r.health.HealthHandler()(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if !strings.Contains(rec.Body.String(), `{"name":"events","status":"degraded"`) {
		t.Errorf("/health does not report the optional connector degraded: %s", rec.Body)
	}
}

func TestARequiredConnectorDownStillStopsTheService(t *testing.T) {
	dir := t.TempDir()
	config := strings.Replace(optionalEventsConfig, "  optional = true\n", "", 1)
	if err := os.WriteFile(filepath.Join(dir, "config.mycel"), []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := New(Options{ConfigDir: dir, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	err = r.initConnectors(context.Background())
	t.Cleanup(func() { _ = r.connectors.CloseAll(context.Background()) })
	if err == nil || !strings.Contains(err.Error(), "events") {
		t.Errorf("initConnectors = %v, want the failure naming the connector", err)
	}
}

func TestAnOptionalConnectorSourceStartsWhenItConnects(t *testing.T) {
	r, _ := reloadableRuntime(t, optionalEventsConfig)
	started := make(chan struct{}, 1)
	starter := starterFunc(func(context.Context) error { started <- struct{}{}; return nil })

	if !r.deferUntilAvailable("events", starter) {
		t.Fatal("the source of an unavailable optional connector was not deferred")
	}
	if r.deferUntilAvailable("db", starter) {
		t.Error("the source of a connected connector was deferred")
	}

	r.optionalConnected(r.connectors, "events")
	select {
	case <-started:
	default:
		t.Error("the deferred source was not started when its connector connected")
	}
}

func TestValidateNamesRequestsThatDependOnAnOptionalConnector(t *testing.T) {
	config := optionalEventsConfig + `
flow "record" {
  from {
    connector = "api"
    operation = "POST /events"
  }
  to {
    connector = "events"
    target    = "events"
  }
}
`
	r, _ := reloadableRuntime(t, config)
	warnings := OptionalConnectorUses(r.config)
	if len(warnings) != 1 || !strings.Contains(warnings[0], `"record"`) || !strings.Contains(warnings[0], `"events"`) {
		t.Errorf("warnings = %v, want one naming flow record and connector events", warnings)
	}
}

type starterFunc func(context.Context) error

func (f starterFunc) Start(ctx context.Context) error { return f(ctx) }
