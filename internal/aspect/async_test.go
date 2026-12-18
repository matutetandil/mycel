package aspect

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/matutetandil/mycel/v3/internal/connector"
	"github.com/matutetandil/mycel/v3/internal/flow"
	"github.com/matutetandil/mycel/v3/internal/metrics"
)

// An after aspect only produces side effects, and its failures never change the
// answer — but its latency did: run in the request, a slow destination behind
// an audit insert made every matched request wait for it. async = true takes
// it off the request path. These tests hold the destination still and look at
// what the caller sees, then let it go and look at what was written.

// gatedWriter blocks every write until release is closed, or until the write's
// context ends.
type gatedWriter struct {
	name    string
	release chan struct{}
	started chan struct{}

	mu      sync.Mutex
	written []*connector.Data
	ctxErrs []error
}

func newGatedWriter(name string) *gatedWriter {
	return &gatedWriter{name: name, release: make(chan struct{}), started: make(chan struct{}, 64)}
}

func (w *gatedWriter) Name() string                      { return w.name }
func (w *gatedWriter) Type() string                      { return "database" }
func (w *gatedWriter) Connect(ctx context.Context) error { return nil }
func (w *gatedWriter) Close(ctx context.Context) error   { return nil }
func (w *gatedWriter) Health(ctx context.Context) error  { return nil }

func (w *gatedWriter) Write(ctx context.Context, data *connector.Data) (*connector.Result, error) {
	w.started <- struct{}{}
	select {
	case <-w.release:
	case <-ctx.Done():
		w.mu.Lock()
		w.ctxErrs = append(w.ctxErrs, ctx.Err())
		w.mu.Unlock()
		return nil, ctx.Err()
	}
	w.mu.Lock()
	w.written = append(w.written, data)
	w.mu.Unlock()
	return &connector.Result{Affected: 1}, nil
}

func (w *gatedWriter) writes() []*connector.Data {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]*connector.Data(nil), w.written...)
}

func asyncExecutor(t *testing.T, w connector.Connector, aspects ...*Config) *Executor {
	t.Helper()
	conns := connector.NewRegistry()
	conns.Replace("events_db", w)
	reg := NewRegistry()
	if err := reg.RegisterAll(aspects); err != nil {
		t.Fatalf("RegisterAll: %v", err)
	}
	e, err := NewExecutor(reg, conns)
	if err != nil {
		t.Fatalf("NewExecutor: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = e.Drain(ctx)
	})
	return e
}

func eventAspect(name string, when When) *Config {
	return &Config{
		Name:  name,
		On:    []string{"*"},
		When:  when,
		Async: true,
		Action: &ActionConfig{
			Connector: "events_db",
			Target:    "events",
			Transform: map[string]string{"flow": "input._flow"},
		},
	}
}

func okFlow(rows ...map[string]interface{}) FlowFunc {
	return func(ctx context.Context, input map[string]interface{}) (*connector.Result, error) {
		return &connector.Result{Rows: rows}, nil
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestAnAsyncAfterAspectDoesNotHoldTheResponse(t *testing.T) {
	w := newGatedWriter("events_db")
	asp := eventAspect("listing_served_nohold", After)
	asp.Action.Transform["id"] = "input.id"
	e := asyncExecutor(t, w, asp)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, err := e.Execute(ctx, "list_products", "GET /products", "products",
			map[string]interface{}{"id": "42"}, okFlow(map[string]interface{}{"id": "42"}))
		if err != nil {
			t.Errorf("Execute: %v", err)
		}
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		close(w.release)
		t.Fatal("the request waited for the async aspect's destination")
	}

	// The request is over, and its context with it — which is what happens to
	// a real one once the response is written. The run must not go with it.
	cancel()
	<-w.started
	close(w.release)

	waitFor(t, "the event to be written", func() bool { return len(w.writes()) == 1 })
	got := w.writes()[0].Payload
	if got["flow"] != "list_products" || got["id"] != "42" {
		t.Errorf("event = %v, want the flow name and the request's id", got)
	}
}

func TestASynchronousAfterAspectStillHoldsTheResponse(t *testing.T) {
	// The default does not move: an aspect that does not say async is part of
	// the request, as it always was.
	w := newGatedWriter("events_db")
	asp := eventAspect("listing_served_sync", After)
	asp.Async = false
	e := asyncExecutor(t, w, asp)

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = e.Execute(context.Background(), "list_products", "GET /products", "products",
			map[string]interface{}{"id": "1"}, okFlow())
	}()

	<-w.started
	select {
	case <-done:
		t.Fatal("a synchronous aspect let the request return before its action finished")
	case <-time.After(100 * time.Millisecond):
	}
	close(w.release)
	<-done
}

func TestAnAsyncRunSeesTheResultAsTheFlowLeftIt(t *testing.T) {
	// The run happens after the caller has the result, and callers shape what
	// they get back. The aspect reads a copy taken when the flow finished.
	w := newGatedWriter("events_db")
	asp := eventAspect("snapshot_check", After)
	asp.Action.Transform = map[string]string{"name": "result.data[0].name"}
	e := asyncExecutor(t, w, asp)

	result, err := e.Execute(context.Background(), "get_product", "GET /products/:id", "products",
		map[string]interface{}{}, okFlow(map[string]interface{}{"name": "original"}))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	result.Rows[0]["name"] = "changed by the caller"

	<-w.started
	close(w.release)
	waitFor(t, "the event", func() bool { return len(w.writes()) == 1 })
	if got := w.writes()[0].Payload["name"]; got != "original" {
		t.Errorf("the async run read %v, want the result as the flow returned it", got)
	}
}

func TestAnAsyncRunIsBoundedByItsTimeout(t *testing.T) {
	w := newGatedWriter("events_db") // never released
	asp := eventAspect("bounded_by_timeout", After)
	asp.Timeout = "50ms"
	e := asyncExecutor(t, w, asp)
	errors0 := testutil.ToFloat64(metrics.Default().AspectAsyncRuns.WithLabelValues(asp.Name, "error"))

	if _, err := e.Execute(context.Background(), "f", "GET /x", "x", map[string]interface{}{}, okFlow()); err != nil {
		t.Fatalf("Execute: %v", err)
	}

	waitFor(t, "the run to time out and be counted as an error", func() bool {
		return testutil.ToFloat64(metrics.Default().AspectAsyncRuns.WithLabelValues(asp.Name, "error")) == errors0+1
	})
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.ctxErrs) != 1 || !errors.Is(w.ctxErrs[0], context.DeadlineExceeded) {
		t.Errorf("the destination saw %v, want the run's own deadline", w.ctxErrs)
	}
}

func TestAFullQueueDropsTheRunInsteadOfWaiting(t *testing.T) {
	w := newGatedWriter("events_db")
	asp := eventAspect("queue_overflow", After)
	e := asyncExecutor(t, w, asp)
	e.async.workersPerAspect = 1
	e.async.queueSize = 1
	dropped0 := testutil.ToFloat64(metrics.Default().AspectAsyncDropped.WithLabelValues(asp.Name))

	run := func() {
		if _, err := e.Execute(context.Background(), "f", "GET /x", "x", map[string]interface{}{}, okFlow()); err != nil {
			t.Fatalf("Execute: %v", err)
		}
	}
	run()       // taken by the only worker...
	<-w.started // ...which is now blocked on the destination
	run()       // waits in the queue
	start := time.Now()
	run() // nowhere to go
	if time.Since(start) > time.Second {
		t.Error("a full queue made the request wait")
	}

	if got := testutil.ToFloat64(metrics.Default().AspectAsyncDropped.WithLabelValues(asp.Name)); got != dropped0+1 {
		t.Errorf("dropped = %v, want %v", got, dropped0+1)
	}
	close(w.release)
	waitFor(t, "the two runs that were taken", func() bool { return len(w.writes()) == 2 })
}

func TestDrainWaitsForPendingRunsAndThenRefusesNewOnes(t *testing.T) {
	w := newGatedWriter("events_db")
	asp := eventAspect("drained_on_shutdown", After)
	e := asyncExecutor(t, w, asp)

	if _, err := e.Execute(context.Background(), "f", "GET /x", "x", map[string]interface{}{"id": "last"}, okFlow()); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	<-w.started

	drained := make(chan error, 1)
	go func() { drained <- e.Drain(context.Background()) }()
	select {
	case <-drained:
		t.Fatal("Drain returned while a run was still going")
	case <-time.After(100 * time.Millisecond):
	}
	close(w.release)
	if err := <-drained; err != nil {
		t.Fatalf("Drain: %v", err)
	}
	if len(w.writes()) != 1 {
		t.Fatalf("%d writes after the drain, want the pending one", len(w.writes()))
	}

	dropped0 := testutil.ToFloat64(metrics.Default().AspectAsyncDropped.WithLabelValues(asp.Name))
	if _, err := e.Execute(context.Background(), "f", "GET /x", "x", map[string]interface{}{}, okFlow()); err != nil {
		t.Fatalf("Execute after drain: %v", err)
	}
	if got := testutil.ToFloat64(metrics.Default().AspectAsyncDropped.WithLabelValues(asp.Name)); got != dropped0+1 {
		t.Errorf("a run handed to a drained executor was not counted as dropped")
	}
}

func TestADrainThatRunsOutOfTimeCancelsWhatIsLeft(t *testing.T) {
	w := newGatedWriter("events_db") // never released
	asp := eventAspect("cancelled_on_shutdown", After)
	asp.Timeout = "1h"
	e := asyncExecutor(t, w, asp)

	if _, err := e.Execute(context.Background(), "f", "GET /x", "x", map[string]interface{}{}, okFlow()); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	<-w.started

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := e.Drain(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Drain = %v, want the deadline it ran out of", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Error("Drain waited past its deadline for a run that would not finish")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.ctxErrs) != 1 {
		t.Errorf("the stuck run was not cancelled: %v", w.ctxErrs)
	}
}

func TestOnErrorAndOnDropAspectsCanBeAsync(t *testing.T) {
	w := newGatedWriter("events_db")
	onErr := eventAspect("async_failure_alert", OnError)
	onErr.Action.Transform = map[string]string{"message": "error.message"}
	onDrop := eventAspect("async_drop_alert", OnDrop)
	onDrop.Action.Transform = map[string]string{"reason": "drop.reason"}
	e := asyncExecutor(t, w, onErr, onDrop)
	close(w.release)

	_, err := e.Execute(context.Background(), "create_order", "POST /orders", "orders", map[string]interface{}{},
		func(ctx context.Context, input map[string]interface{}) (*connector.Result, error) {
			return nil, errors.New("boom")
		})
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("Execute = %v, want the flow's own error back", err)
	}

	_, _ = e.Execute(context.Background(), "create_order", "POST /orders", "orders", map[string]interface{}{},
		func(ctx context.Context, input map[string]interface{}) (*connector.Result, error) {
			return nil, &flow.FilteredDropError{Result: &flow.FilteredResultWithPolicy{Reason: "filter", Policy: "ack"}}
		})

	waitFor(t, "both events", func() bool { return len(w.writes()) == 2 })
	seen := map[string]bool{}
	for _, d := range w.writes() {
		if d.Payload["message"] == "boom" {
			seen["on_error"] = true
		}
		if d.Payload["reason"] == "filter" {
			seen["on_drop"] = true
		}
	}
	if !seen["on_error"] || !seen["on_drop"] {
		t.Errorf("payloads %v, want one with the error and one with the drop", w.writes())
	}
}

func TestAsyncValidation(t *testing.T) {
	action := &ActionConfig{Connector: "events_db"}
	for name, tc := range map[string]struct {
		cfg  Config
		want string
	}{
		"async before": {Config{When: Before, Async: true, Action: action}, "only valid on"},
		"async around": {Config{When: Around, Async: true, Cache: &CacheConfig{Storage: "c"}}, "only valid on"},
		"async with a response block": {Config{When: After, Async: true,
			Response: &ResponseConfig{Headers: map[string]string{"X": "1"}}}, "response block"},
		"timeout without async":          {Config{When: After, Timeout: "2s", Action: action}, "not async"},
		"timeout that is not a duration": {Config{When: After, Async: true, Timeout: "soon", Action: action}, "not a duration"},
		"timeout of zero":                {Config{When: After, Async: true, Timeout: "0s", Action: action}, "longer than zero"},
	} {
		t.Run(name, func(t *testing.T) {
			tc.cfg.Name, tc.cfg.On = "a", []string{"*"}
			err := tc.cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Validate = %v, want an error mentioning %q", err, tc.want)
			}
		})
	}

	for _, when := range []When{After, OnError, OnDrop} {
		ok := Config{Name: "a", On: []string{"*"}, When: when, Async: true, Timeout: "2s", Action: action}
		if err := ok.Validate(); err != nil {
			t.Errorf("async %s aspect rejected: %v", when, err)
		}
	}
}

func TestAnAsyncConditionIsDecidedBeforeTheRunIsQueued(t *testing.T) {
	// An aspect that applies to a small fraction of the traffic used to queue
	// every matched request and decide in the worker, so the no-ops filled the
	// queue, the runs that mattered were the ones dropped, and the no-ops were
	// counted as successful runs.
	w := newGatedWriter("events_db")
	asp := eventAspect("conditional_event", After)
	asp.If = "input.id == 'yes'"
	e := asyncExecutor(t, w, asp)
	e.async.workersPerAspect = 1
	e.async.queueSize = 1
	runs := func() float64 {
		return testutil.ToFloat64(metrics.Default().AspectAsyncRuns.WithLabelValues(asp.Name, "success"))
	}
	dropped := func() float64 {
		return testutil.ToFloat64(metrics.Default().AspectAsyncDropped.WithLabelValues(asp.Name))
	}
	runs0, dropped0 := runs(), dropped()

	request := func(id string) {
		if _, err := e.Execute(context.Background(), "f", "GET /x", "x",
			map[string]interface{}{"id": id}, okFlow()); err != nil {
			t.Fatalf("Execute: %v", err)
		}
	}
	request("yes") // taken by the only worker...
	<-w.started    // ...which is now blocked on the destination
	request("yes") // waits in the queue: the queue is now full
	for i := 0; i < 5; i++ {
		request("no") // must not be queued at all
	}

	if got := dropped(); got != dropped0 {
		t.Errorf("%v runs dropped; requests whose condition is false were queued", got-dropped0)
	}

	close(w.release)
	waitFor(t, "the two matching runs", func() bool { return len(w.writes()) == 2 })
	time.Sleep(50 * time.Millisecond)
	if got := runs(); got != runs0+2 {
		t.Errorf("%v runs counted, want 2: the no-ops were counted as runs", got-runs0)
	}
}
