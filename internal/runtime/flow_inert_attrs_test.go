package runtime

import (
	"strings"
	"testing"

	"github.com/matutetandil/mycel/v3/internal/flow"
	"github.com/matutetandil/mycel/v3/internal/parser"
	"github.com/matutetandil/mycel/v3/internal/validate"
)

// `params` on a destination was reported here as inert, and the warning was
// only ever half true: a flow with several destinations honoured them and a
// flow with one did not. Both paths read them now, so there is nothing to warn
// about — and a warning that says an attribute does nothing, about an
// attribute that does something, sends people to rewrite working config.
func TestParamsOnADestinationIsNotReportedAsInert(t *testing.T) {
	cfg := &parser.Configuration{
		Flows: []*flow.Config{
			{
				Name: "write_order",
				To: &flow.ToConfig{
					Connector: "db",
					ConnectorParams: map[string]interface{}{
						"target": "orders",
						"params": map[string]interface{}{"id": "input.id"},
					},
				},
			},
			{
				Name: "fanout",
				MultiTo: []*flow.ToConfig{
					{Connector: "db", ConnectorParams: map[string]interface{}{"target": "orders"}},
					{Connector: "api", ConnectorParams: map[string]interface{}{
						"params": map[string]interface{}{"id": "input.id"},
					}},
				},
			},
		},
	}

	if warnings := InertFlowAttrs(cfg); len(warnings) != 0 {
		t.Fatalf("params on a destination is read, and was reported as doing nothing: %v", warnings)
	}
}

// params is a real attribute on step and inside transaction { exec }; only the
// to block ignores it. Nothing else should trip the warning.
func TestInertFlowAttrs_CleanFlowIsSilent(t *testing.T) {
	cfg := &parser.Configuration{
		Flows: []*flow.Config{{
			Name: "clean",
			From: &flow.FromConfig{Connector: "queue"},
			Steps: []*flow.StepConfig{{
				Connector: "db",
				ConnectorParams: map[string]interface{}{
					"query":  "SELECT * FROM t WHERE id = :id",
					"params": map[string]interface{}{"id": "input.id"},
				},
			}},
			To: &flow.ToConfig{
				Connector:       "db",
				ConnectorParams: map[string]interface{}{"target": "orders"},
			},
		}},
	}

	if warnings := InertFlowAttrs(cfg); len(warnings) != 0 {
		t.Fatalf("expected no warnings, got: %v", warnings)
	}
}

func TestInertFlowAttrs_NilSafe(t *testing.T) {
	if warnings := InertFlowAttrs(nil); warnings != nil {
		t.Fatalf("expected nil for nil config, got: %v", warnings)
	}

	cfg := &parser.Configuration{Flows: []*flow.Config{nil, {Name: "no_to"}}}
	if warnings := InertFlowAttrs(cfg); len(warnings) != 0 {
		t.Fatalf("expected no warnings, got: %v", warnings)
	}
}

func TestATransformWithNowhereToSendItIsReported(t *testing.T) {
	// A flow with no destination answers its caller directly, and what it
	// answers with is the response block. A transform there is read by nothing:
	// the caller gets the raw request back, headers and all, while the file
	// says the fields were reshaped. Found by an integration test that asked
	// for a field the transform built and got the request instead.
	warnings := InertFlowAttrs(&parser.Configuration{
		Flows: []*flow.Config{{
			Name: "echo_it",
			From: &flow.FromConfig{Connector: "api"},
			Transform: &flow.TransformConfig{
				Mappings: map[string]string{"greeting": "'hello ' + input.name"},
			},
		}},
	})

	if len(warnings) != 1 {
		t.Fatalf("warnings = %v, want the one about the transform", warnings)
	}
	for _, want := range []string{"echo_it", "transform", "response"} {
		if !strings.Contains(warnings[0], want) {
			t.Errorf("warning = %q, want it to mention %q", warnings[0], want)
		}
	}
}

func TestATransformThatHasSomewhereToGoIsFine(t *testing.T) {
	for name, cfg := range map[string]*flow.Config{
		"with a destination": {
			Name: "write", From: &flow.FromConfig{Connector: "api"},
			To:        &flow.ToConfig{Connector: "db"},
			Transform: &flow.TransformConfig{Mappings: map[string]string{"a": "input.a"}},
		},
		"with steps": {
			Name: "gather", From: &flow.FromConfig{Connector: "api"},
			Steps:     []*flow.StepConfig{{Name: "one", Connector: "db"}},
			Transform: &flow.TransformConfig{Mappings: map[string]string{"a": "step.one.a"}},
		},
		"with several destinations": {
			Name: "fan", From: &flow.FromConfig{Connector: "api"},
			MultiTo:   []*flow.ToConfig{{Connector: "db"}},
			Transform: &flow.TransformConfig{Mappings: map[string]string{"a": "input.a"}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			if warnings := InertFlowAttrs(&parser.Configuration{Flows: []*flow.Config{cfg}}); len(warnings) != 0 {
				t.Errorf("warnings = %v, want none", warnings)
			}
		})
	}
}

func TestImplementsOnATypeIsReportedAsInert(t *testing.T) {
	warnings := InertFlowAttrs(&parser.Configuration{Types: []*validate.TypeSchema{
		{Name: "Product", InterfaceNames: []string{"Node", "Priced"}},
		{Name: "Order"},
	}})
	if len(warnings) != 1 || !strings.Contains(warnings[0], `type "Product"`) || !strings.Contains(warnings[0], "Node, Priced") {
		t.Fatalf("warnings = %v, want one naming Product and its interfaces", warnings)
	}
}
