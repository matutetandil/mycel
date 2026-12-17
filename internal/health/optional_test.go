package health

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// An optional connector — one the service does not depend on — that is down
// used to make readiness 503, so in Kubernetes the pods left the Service and
// the API stopped receiving traffic because a side-effect destination was out.

type probe struct {
	name     string
	err      error
	optional bool
}

func (p probe) Name() string                     { return p.name }
func (p probe) Health(ctx context.Context) error { return p.err }
func (p probe) Optional() bool                   { return p.optional }

func serve(t *testing.T, h http.HandlerFunc) (int, Response) {
	t.Helper()
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	var resp Response
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decoding: %v", err)
	}
	return rec.Code, resp
}

func TestAnOptionalComponentDownLeavesTheServiceReadyAndDegraded(t *testing.T) {
	m := NewManager("test")
	m.SetDetailedMode(true)
	m.SetReady(true)
	m.SetCheckers([]Checker{
		probe{name: "db"},
		probe{name: "events_db", err: errors.New("server selection error"), optional: true},
	})

	code, resp := serve(t, m.ReadyHandler())
	if code != http.StatusOK {
		t.Errorf("ready = %d (%s), want 200: an optional connector is not part of readiness", code, resp.Status)
	}
	for _, c := range resp.Components {
		if c.Name == "events_db" {
			t.Error("readiness checked the optional connector")
		}
	}

	code, resp = serve(t, m.HealthHandler())
	if code != http.StatusOK || resp.Status != "degraded" {
		t.Errorf("health = %d %q, want 200 degraded", code, resp.Status)
	}
	var seen bool
	for _, c := range resp.Components {
		if c.Name == "events_db" {
			seen = true
			if c.Status != "degraded" {
				t.Errorf("events_db = %q, want degraded", c.Status)
			}
		}
	}
	if !seen {
		t.Error("/health does not show the optional connector, so its outage is invisible")
	}
}

func TestARequiredComponentDownStillMakesTheServiceNotReady(t *testing.T) {
	m := NewManager("test")
	m.SetReady(true)
	m.SetCheckers([]Checker{
		probe{name: "db", err: errors.New("down")},
		probe{name: "events_db", optional: true},
	})
	if code, _ := serve(t, m.ReadyHandler()); code != http.StatusServiceUnavailable {
		t.Errorf("ready = %d, want 503", code)
	}
	if code, resp := serve(t, m.HealthHandler()); code != http.StatusServiceUnavailable || resp.Status != "unhealthy" {
		t.Errorf("health = %d %q, want 503 unhealthy", code, resp.Status)
	}
}
