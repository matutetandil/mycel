package runtime

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/matutetandil/mycel/v3/internal/connector"
	"github.com/matutetandil/mycel/v3/internal/flow"
	"github.com/matutetandil/mycel/v3/internal/metrics"
	"github.com/matutetandil/mycel/v3/internal/saga"
)

// A step failure that on_error absorbs is said and counted (#139).
//
// skip and default turn a failure into a value and let the flow succeed. They
// left no trace at all: no log line at any level and no metric, so a step that
// failed on every request — wrong credentials, an untrusted certificate, a
// malformed query — answered null fields with a fast, successful-looking
// request log, indistinguishable from a step that legitimately found nothing.

var errBackendDown = errors.New("backend refused: x509: certificate signed by unknown authority")

// failingCaller is a connector reached through Call.
type failingCaller struct{}

func (failingCaller) Name() string                  { return "remote" }
func (failingCaller) Type() string                  { return "graphql" }
func (failingCaller) Connect(context.Context) error { return nil }
func (failingCaller) Close(context.Context) error   { return nil }
func (failingCaller) Health(context.Context) error  { return nil }
func (failingCaller) Call(context.Context, string, map[string]interface{}) (interface{}, error) {
	return nil, errBackendDown
}

// failingStore is a connector reached through Read and Write.
type failingStore struct{}

func (failingStore) Name() string                  { return "remote" }
func (failingStore) Type() string                  { return "database" }
func (failingStore) Connect(context.Context) error { return nil }
func (failingStore) Close(context.Context) error   { return nil }
func (failingStore) Health(context.Context) error  { return nil }
func (failingStore) Read(context.Context, connector.Query) (*connector.Result, error) {
	return nil, errBackendDown
}
func (failingStore) Write(context.Context, *connector.Data) (*connector.Result, error) {
	return nil, errBackendDown
}

// withCapturedLogs points the handler's logger at a buffer and gives the test
// a fresh metrics registry, restoring the default afterwards.
func withCapturedLogs(t *testing.T, h *FlowHandler) (*bytes.Buffer, *metrics.Registry) {
	t.Helper()
	var buf bytes.Buffer
	h.Logger = slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	prev := metrics.Default()
	reg := metrics.NewRegistry("test", "0.0.0", "test", "test")
	metrics.SetDefault(reg)
	t.Cleanup(func() { metrics.SetDefault(prev) })
	return &buf, reg
}

func TestAnAbsorbedStepFailureIsLoggedAndCounted(t *testing.T) {
	paths := []struct {
		name   string
		conn   connector.Connector
		params map[string]interface{}
		stage  string
	}{
		{"call", failingCaller{}, map[string]interface{}{"operation": "query { thing }"}, "call failed"},
		{"query", failingStore{}, map[string]interface{}{"query": "SELECT 1"}, "query failed"},
		{"read by operation", failingStore{}, map[string]interface{}{"operation": "SELECT", "target": "things"}, "read failed"},
		{"write", failingStore{}, map[string]interface{}{"operation": "INSERT", "target": "things"}, "write failed"},
		{"read by target", failingStore{}, map[string]interface{}{"target": "things"}, "read failed"},
	}

	for _, p := range paths {
		for _, onError := range []string{"skip", "default"} {
			t.Run(p.name+"/"+onError, func(t *testing.T) {
				step := &flow.StepConfig{Name: "enrich", Connector: "db", OnError: onError, ConnectorParams: p.params}
				if onError == "default" {
					step.Default = map[string]interface{}{"name": "unknown"}
				}
				h := writingHandler(t, []*flow.StepConfig{step}, p.conn)
				logs, reg := withCapturedLogs(t, h)

				results, err := h.executeSteps(context.Background(), map[string]interface{}{})
				if err != nil {
					t.Fatalf("on_error = %q failed the flow: %v", onError, err)
				}
				if onError == "default" {
					if got, _ := results["enrich"].(map[string]interface{}); got["name"] != "unknown" {
						t.Errorf("the step took %v, want its default", results["enrich"])
					}
				} else if results["enrich"] != nil {
					t.Errorf("a skipped step took %v, want null", results["enrich"])
				}

				out := logs.String()
				if strings.Count(out, "level=WARN") != 1 {
					t.Fatalf("want exactly one WARN line, got:\n%s", out)
				}
				for _, want := range []string{"flow=save", "step=enrich", "connector=db", "on_error=" + onError, p.stage, "x509"} {
					if !strings.Contains(out, want) {
						t.Errorf("the log line does not carry %q:\n%s", want, out)
					}
				}
				if got := testutil.ToFloat64(reg.StepErrorsAbsorbed.WithLabelValues("save", "enrich", "db", onError)); got != 1 {
					t.Errorf("mycel_step_errors_skipped_total = %v, want 1", got)
				}
			})
		}
	}
}

func TestAStepWhoseConnectorIsMissingIsLoggedWhenSkipped(t *testing.T) {
	h := writingHandler(t, []*flow.StepConfig{{
		Name: "enrich", Connector: "nobody", OnError: "skip",
		ConnectorParams: map[string]interface{}{"operation": "GET /x"},
	}}, failingStore{})
	logs, reg := withCapturedLogs(t, h)

	if _, err := h.executeSteps(context.Background(), map[string]interface{}{}); err != nil {
		t.Fatalf("executeSteps: %v", err)
	}
	if !strings.Contains(logs.String(), "connector not found") {
		t.Errorf("the skipped failure was not logged:\n%s", logs)
	}
	if got := testutil.ToFloat64(reg.StepErrorsAbsorbed.WithLabelValues("save", "enrich", "nobody", "skip")); got != 1 {
		t.Errorf("counter = %v, want 1", got)
	}
}

func TestAStepConditionThatCannotBeEvaluatedIsLoggedWhenSkipped(t *testing.T) {
	h := writingHandler(t, []*flow.StepConfig{{
		Name: "enrich", Connector: "db", OnError: "skip",
		When:            "input.missing.deeper == 1",
		ConnectorParams: map[string]interface{}{"operation": "GET /x"},
	}}, failingCaller{})
	logs, _ := withCapturedLogs(t, h)

	results, err := h.executeSteps(context.Background(), map[string]interface{}{})
	if err != nil {
		t.Fatalf("executeSteps: %v", err)
	}
	if results["enrich"] != nil {
		t.Errorf("the step took %v, want null", results["enrich"])
	}
	if !strings.Contains(logs.String(), "failed to evaluate condition") {
		t.Errorf("the skipped condition failure was not logged:\n%s", logs)
	}
}

func TestAFailingStepWithoutOnErrorFailsAndIsNotCountedAsSkipped(t *testing.T) {
	h := writingHandler(t, []*flow.StepConfig{{
		Name: "enrich", Connector: "db",
		ConnectorParams: map[string]interface{}{"operation": "query { thing }"},
	}}, failingCaller{})
	logs, reg := withCapturedLogs(t, h)

	if _, err := h.executeSteps(context.Background(), map[string]interface{}{}); err == nil {
		t.Fatal("a failing step with no on_error did not fail the flow")
	}
	if strings.Contains(logs.String(), "on_error let the flow continue") {
		t.Errorf("a failure that failed the flow was reported as absorbed:\n%s", logs)
	}
	if got := testutil.ToFloat64(reg.StepErrorsAbsorbed.WithLabelValues("save", "enrich", "db", "")); got != 0 {
		t.Errorf("counter = %v, want 0", got)
	}
}

func TestOnErrorDefaultWithoutADefaultStillFails(t *testing.T) {
	// default with nothing to fall back on is not absorbed — unchanged.
	h := writingHandler(t, []*flow.StepConfig{{
		Name: "enrich", Connector: "db", OnError: "default",
		ConnectorParams: map[string]interface{}{"operation": "query { thing }"},
	}}, failingCaller{})
	withCapturedLogs(t, h)

	if _, err := h.executeSteps(context.Background(), map[string]interface{}{}); err == nil {
		t.Fatal("on_error = default with no default absorbed the failure")
	}
}

func TestASuccessfulStepLogsNothingNew(t *testing.T) {
	db := &readWriteConnector{name: "db"}
	h := writingHandler(t, []*flow.StepConfig{{
		Name: "enrich", Connector: "db", OnError: "skip",
		ConnectorParams: map[string]interface{}{"target": "things"},
	}}, db)
	logs, _ := withCapturedLogs(t, h)

	if _, err := h.executeSteps(context.Background(), map[string]interface{}{}); err != nil {
		t.Fatalf("executeSteps: %v", err)
	}
	if strings.Contains(logs.String(), "level=WARN") {
		t.Errorf("a step that worked logged a warning:\n%s", logs)
	}
}

func TestASkippedSagaStepIsLoggedAndCounted(t *testing.T) {
	// The saga executor had its own copy of skip, silent the same way.
	registry := connector.NewRegistry()
	registry.Replace("remote", failingCaller{})

	var buf bytes.Buffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })
	prev := metrics.Default()
	reg := metrics.NewRegistry("test", "0.0.0", "test", "test")
	metrics.SetDefault(reg)
	t.Cleanup(func() { metrics.SetDefault(prev) })

	result, err := saga.NewExecutor(registry).Execute(context.Background(), &saga.Config{
		Name: "checkout",
		Steps: []*saga.StepConfig{{
			Name:    "loyalty",
			OnError: "skip",
			Action:  &saga.ActionConfig{Connector: "remote", Operation: "POST /points"},
		}},
	}, map[string]interface{}{})
	if err != nil || result.Status != "completed" {
		t.Fatalf("the saga did not complete: %v / %+v", err, result)
	}
	out := buf.String()
	for _, want := range []string{"level=WARN", "saga=checkout", "step=loyalty", "connector=remote", "x509"} {
		if !strings.Contains(out, want) {
			t.Errorf("the log line does not carry %q:\n%s", want, out)
		}
	}
	if got := testutil.ToFloat64(reg.StepErrorsAbsorbed.WithLabelValues("saga:checkout", "loyalty", "remote", "skip")); got != 1 {
		t.Errorf("counter = %v, want 1", got)
	}
}
