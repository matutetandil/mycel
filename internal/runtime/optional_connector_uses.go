package runtime

import (
	"fmt"
	"sort"

	"github.com/matutetandil/mycel/v3/internal/parser"
)

// OptionalConnectorUses names every place a flow's request path depends on a
// connector declared optional: its source, a destination or a step. Not an
// error — consuming from a broker that may be down is a legitimate choice —
// but `optional` says the service does not depend on the connector, and these
// requests do: while it is down they fail at once.
func OptionalConnectorUses(config *parser.Configuration) []string {
	if config == nil {
		return nil
	}
	optional := map[string]bool{}
	for _, c := range config.Connectors {
		if c != nil && c.Optional {
			optional[c.Name] = true
		}
	}
	if len(optional) == 0 {
		return nil
	}

	var warnings []string
	for _, f := range config.Flows {
		if f == nil {
			continue
		}
		uses := map[string][]string{}
		if f.From != nil && optional[f.From.GetConnector()] {
			uses[f.From.GetConnector()] = append(uses[f.From.GetConnector()], "from")
		}
		if f.To != nil && optional[f.To.Connector] {
			uses[f.To.Connector] = append(uses[f.To.Connector], "to")
		}
		for _, to := range f.MultiTo {
			if to != nil && optional[to.Connector] {
				uses[to.Connector] = append(uses[to.Connector], "to")
			}
		}
		for _, step := range f.Steps {
			if step != nil && optional[step.Connector] {
				uses[step.Connector] = append(uses[step.Connector], fmt.Sprintf("step %q", step.Name))
			}
		}
		names := make([]string, 0, len(uses))
		for name := range uses {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			warnings = append(warnings, fmt.Sprintf(
				"flow %q uses optional connector %q in %v: while it is not connected, these requests fail "+
					"(optional connectors are meant for side effects such as async aspects)",
				f.Name, name, uses[name]))
		}
	}
	return warnings
}
