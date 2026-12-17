package connector

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// An optional connector — the destination of side effects — used to count as
// much as the one serving the data: a failed connection aborted startup, so an
// outage of an event store took down the service that only wrote to it in the
// background.

// flakyConnector fails to connect until failures runs out.
type flakyConnector struct {
	name     string
	failures int32
	attempts atomic.Int32
	closed   atomic.Bool
}

func (f *flakyConnector) Name() string { return f.name }
func (f *flakyConnector) Type() string { return "flaky" }
func (f *flakyConnector) Connect(context.Context) error {
	if f.attempts.Add(1) <= f.failures {
		return errors.New("server selection error")
	}
	return nil
}
func (f *flakyConnector) Health(context.Context) error { return nil }
func (f *flakyConnector) Close(context.Context) error  { f.closed.Store(true); return nil }

func fastRetries(t *testing.T) {
	t.Helper()
	min, max := optionalRetryMin, optionalRetryMax
	optionalRetryMin, optionalRetryMax = 5*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { optionalRetryMin, optionalRetryMax = min, max })
}

func flakyRegistry(t *testing.T, conn *flakyConnector, optional bool) *Registry {
	t.Helper()
	r := registryWith(stubFactory{connType: "flaky", build: func(*Config) Connector { return conn }})
	if err := r.Register(context.Background(), &Config{Name: conn.name, Type: "flaky", Optional: optional}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	return r
}

func TestARequiredConnectorThatCannotConnectStillStopsStartup(t *testing.T) {
	r := flakyRegistry(t, &flakyConnector{name: "db", failures: 1000}, false)
	if err := r.ConnectAll(context.Background()); err == nil {
		t.Fatal("a required connector that cannot connect did not fail startup")
	}
}

func TestAnOptionalConnectorThatCannotConnectIsRetriedInTheBackground(t *testing.T) {
	fastRetries(t)
	conn := &flakyConnector{name: "events_db", failures: 3}
	r := flakyRegistry(t, conn, true)

	var mu sync.Mutex
	var connected []string
	r.OnAvailable(func(name string) {
		mu.Lock()
		connected = append(connected, name)
		mu.Unlock()
	})

	if err := r.ConnectAll(context.Background()); err != nil {
		t.Fatalf("an optional connector that cannot connect stopped startup: %v", err)
	}

	// Down: every use fails at once, saying why.
	if err := r.Available("events_db"); !errors.Is(err, ErrUnavailable) {
		t.Errorf("Available = %v, want ErrUnavailable", err)
	}
	if _, err := r.Use("events_db"); !errors.Is(err, ErrUnavailable) {
		t.Errorf("Use = %v, want ErrUnavailable", err)
	}
	if _, err := r.Get("events_db"); err != nil {
		t.Errorf("Get, which registration uses, refused it: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for r.Available("events_db") != nil && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if err := r.Available("events_db"); err != nil {
		t.Fatalf("still unavailable after the background retries: %v", err)
	}
	time.Sleep(10 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if len(connected) != 1 || connected[0] != "events_db" {
		t.Errorf("OnAvailable called with %v, want once for events_db", connected)
	}
	if got := conn.attempts.Load(); got != 4 {
		t.Errorf("%d connect attempts, want 4 (three failures, then success)", got)
	}
}

func TestClosingStopsTheRetriesAndLeavesANeverConnectedConnectorAlone(t *testing.T) {
	fastRetries(t)
	conn := &flakyConnector{name: "events_db", failures: 1 << 30}
	r := flakyRegistry(t, conn, true)
	if err := r.ConnectAll(context.Background()); err != nil {
		t.Fatalf("ConnectAll: %v", err)
	}
	time.Sleep(30 * time.Millisecond)

	if err := r.CloseAll(context.Background()); err != nil {
		t.Fatalf("CloseAll: %v", err)
	}
	after := conn.attempts.Load()
	time.Sleep(60 * time.Millisecond)
	if conn.attempts.Load() != after {
		t.Error("the background retries went on after CloseAll")
	}
	if conn.closed.Load() {
		t.Error("Close was called on a connector that never connected")
	}
}
