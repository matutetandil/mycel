package connector

import (
	"context"
	"errors"
	"strings"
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

// An optional connector's first attempt could hold up startup for as long as
// its driver took to give up — 30s for MongoDB, whose connect waits for a
// server — because it was made inline, before anything else started (#172).

// slowConnector's first Connect blocks until release is closed (or, unless
// ignoreCtx, its context ends), then returns firstErr. Later ones succeed.
type slowConnector struct {
	name      string
	release   chan struct{}
	ignoreCtx bool
	firstErr  error
	attempts  atomic.Int32
	inFlight  atomic.Int32
	overlap   atomic.Bool
}

func (s *slowConnector) Name() string { return s.name }
func (s *slowConnector) Type() string { return "slow" }
func (s *slowConnector) Connect(ctx context.Context) error {
	if s.inFlight.Add(1) > 1 {
		s.overlap.Store(true)
	}
	defer s.inFlight.Add(-1)
	if s.attempts.Add(1) > 1 {
		return nil
	}
	if s.ignoreCtx {
		<-s.release
		return s.firstErr
	}
	select {
	case <-s.release:
		return s.firstErr
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (s *slowConnector) Health(context.Context) error { return nil }
func (s *slowConnector) Close(context.Context) error  { return nil }

func shortStartupWait(t *testing.T) {
	t.Helper()
	wait := optionalStartupWait
	optionalStartupWait = 50 * time.Millisecond
	t.Cleanup(func() { optionalStartupWait = wait })
}

func slowRegistry(t *testing.T, conns ...*slowConnector) *Registry {
	t.Helper()
	byName := map[string]*slowConnector{}
	for _, c := range conns {
		byName[c.name] = c
	}
	r := registryWith(stubFactory{connType: "slow", build: func(cfg *Config) Connector { return byName[cfg.Name] }})
	for _, c := range conns {
		if err := r.Register(context.Background(), &Config{Name: c.name, Type: "slow", Optional: true}); err != nil {
			t.Fatalf("Register: %v", err)
		}
	}
	return r
}

func waitAvailable(t *testing.T, r *Registry, name string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for r.Available(name) != nil {
		if time.Now().After(deadline) {
			t.Fatalf("%s never became available: %v", name, r.Available(name))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestASlowOptionalConnectorDoesNotHoldUpStartup(t *testing.T) {
	for _, ignoreCtx := range []bool{false, true} {
		name := "honours its context"
		if ignoreCtx {
			name = "ignores its context"
		}
		t.Run(name, func(t *testing.T) {
			shortStartupWait(t)
			conn := &slowConnector{name: "events_db", release: make(chan struct{}), ignoreCtx: ignoreCtx}
			r := slowRegistry(t, conn)
			var available atomic.Int32
			r.OnAvailable(func(string) { available.Add(1) })

			start := time.Now()
			if err := r.ConnectAll(context.Background()); err != nil {
				t.Fatalf("ConnectAll: %v", err)
			}
			if took := time.Since(start); took > time.Second {
				t.Fatalf("startup waited %s for an optional connector", took)
			}
			if err := r.Available("events_db"); !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "still connecting") {
				t.Fatalf("Available = %v, want unavailable while it is still connecting", err)
			}

			// The attempt still running is the one that connects it: no second
			// attempt was started alongside it.
			close(conn.release)
			waitAvailable(t, r, "events_db")
			if got := conn.attempts.Load(); got != 1 {
				t.Errorf("%d connect attempts, want the first one only", got)
			}
			if got := available.Load(); got != 1 {
				t.Errorf("OnAvailable called %d times, want once", got)
			}
			if err := r.CloseAll(context.Background()); err != nil {
				t.Errorf("CloseAll: %v", err)
			}
		})
	}
}

func TestSeveralSlowOptionalConnectorsCostOneWait(t *testing.T) {
	shortStartupWait(t)
	var conns []*slowConnector
	for _, name := range []string{"a", "b", "c", "d"} {
		conns = append(conns, &slowConnector{name: name, release: make(chan struct{})})
	}
	r := slowRegistry(t, conns...)
	start := time.Now()
	if err := r.ConnectAll(context.Background()); err != nil {
		t.Fatalf("ConnectAll: %v", err)
	}
	if took := time.Since(start); took > 150*time.Millisecond {
		t.Errorf("four slow optional connectors held startup for %s, want about one wait (50ms)", took)
	}
	if err := r.CloseAll(context.Background()); err != nil {
		t.Errorf("CloseAll: %v", err)
	}
}

func TestASlowFirstAttemptThatFailsIsRetried(t *testing.T) {
	shortStartupWait(t)
	fastRetries(t)
	conn := &slowConnector{name: "events_db", release: make(chan struct{}), firstErr: errors.New("server selection timeout")}
	r := slowRegistry(t, conn)
	if err := r.ConnectAll(context.Background()); err != nil {
		t.Fatalf("ConnectAll: %v", err)
	}
	close(conn.release)
	waitAvailable(t, r, "events_db")
	if got := conn.attempts.Load(); got != 2 {
		t.Errorf("%d connect attempts, want the failed first one and one retry", got)
	}
	if conn.overlap.Load() {
		t.Error("two connection attempts ran at once")
	}
}

func TestClosingDuringAFirstAttemptEndsIt(t *testing.T) {
	shortStartupWait(t)
	conn := &slowConnector{name: "events_db", release: make(chan struct{})}
	r := slowRegistry(t, conn)
	if err := r.ConnectAll(context.Background()); err != nil {
		t.Fatalf("ConnectAll: %v", err)
	}
	done := make(chan struct{})
	go func() { _ = r.CloseAll(context.Background()); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("CloseAll waited on an attempt it should have cancelled")
	}
	if r.Available("events_db") == nil {
		t.Error("a connector whose first attempt was cancelled reads as available")
	}
}
