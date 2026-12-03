package parser

import (
	"strings"
	"testing"
)

// A step that calls a flow (#147).

func flowStepDoc(step string) string {
	return `
flow "item" {
  from {
    connector = "api"
    operation = "Query.item"
  }
}
flow "batch" {
  from {
    connector = "api"
    operation = "Query.batch"
  }
  step "items" {
` + step + `
  }
}
`
}

func TestAStepCallingAFlowIsParsed(t *testing.T) {
	cfg := mustParse(t, flowStepDoc(`
    flow        = "item"
    for_each    = "input.ids"
    input       = { id = "each", store = "input.store", limit = 5 }
    concurrency = 8
    on_error    = "skip"`))
	var step = cfg.Flows[1].Steps[0]
	if step.Flow != "item" || step.ForEach != "input.ids" || step.Concurrency != 8 || step.Connector != "" {
		t.Errorf("step = %+v", step)
	}
	if step.Input["id"] != "each" || step.Input["store"] != "input.store" || step.Input["limit"] != int64(5) {
		t.Errorf("input = %#v", step.Input)
	}
	if len(step.ConnectorParams) != 0 {
		t.Errorf("flow step attributes leaked into the connector params: %v", step.ConnectorParams)
	}
}

func TestAStepCallingAFlowTakesItsInputAsABlock(t *testing.T) {
	cfg := mustParse(t, flowStepDoc(`
    flow = "item"
    input {
      id = "input.id"
    }`))
	if got := cfg.Flows[1].Steps[0].Input["id"]; got != "input.id" {
		t.Errorf("input.id = %#v", got)
	}
}

func TestAStepCallsAConnectorOrAFlow(t *testing.T) {
	cases := map[string]struct{ body, want string }{
		"both":                    {`connector = "db"` + "\n" + `flow = "item"`, "not both"},
		"neither":                 {`query = "SELECT 1"`, "set connector"},
		"concurrency zero":        {`flow = "item"` + "\n" + `concurrency = 0`, "concurrency"},
		"concurrency fractional":  {`flow = "item"` + "\n" + `concurrency = 1.5`, "concurrency"},
		"input that is not a map": {`flow = "item"` + "\n" + `input = "input.id"`, "input must be a map"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := parseString(t, flowStepDoc(tc.body))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("got %v, want an error containing %q", err, tc.want)
			}
		})
	}
}
