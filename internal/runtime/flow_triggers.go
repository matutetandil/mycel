package runtime

import (
	"fmt"

	"github.com/matutetandil/mycel/v3/internal/auth"
	"github.com/matutetandil/mycel/v3/internal/flow"
	"github.com/matutetandil/mycel/v3/internal/parser"
)

// What can trigger a flow (#153).
//
// A source triggers it, and so does a schedule. So does any other flow or
// block that calls it by name: a step with `flow =`, an aspect's action and an
// auth hook all go through InvokeFlow. A flow with none of these would never
// run, and saying so beats starting a service that silently does nothing; but
// a flow with no from and no when that something calls is an internal flow,
// the documented way to share one body between several operations.

// calledFlows returns the names of the flows something in the configuration
// invokes by name.
func calledFlows(config *parser.Configuration) map[string]bool {
	called := map[string]bool{}
	if config == nil {
		return called
	}
	for _, f := range config.Flows {
		if f == nil {
			continue
		}
		for _, step := range f.Steps {
			if step != nil && step.Flow != "" {
				called[step.Flow] = true
			}
		}
	}
	for _, a := range config.Aspects {
		if a != nil && a.Action != nil && a.Action.Flow != "" {
			called[a.Action.Flow] = true
		}
	}
	if config.Auth != nil && config.Auth.Hooks != nil {
		for _, event := range auth.HookEvents {
			if hook := config.Auth.Hooks.HookFor(event); hook != nil && hook.Flow != "" {
				called[hook.Flow] = true
			}
		}
	}
	return called
}

// untriggerable says why nothing could ever run cfg, or returns nil.
func untriggerable(cfg *flow.Config, called map[string]bool) error {
	if cfg == nil || (cfg.From != nil && cfg.From.GetConnector() != "") || cfg.When != "" || called[cfg.Name] {
		return nil
	}
	return fmt.Errorf("flow %q has no from block and no when schedule, and no step, aspect or auth hook calls it, so nothing can trigger it", cfg.Name)
}

// ValidateFlowTriggers refuses a flow nothing can trigger. The runtime refuses
// the same flow when it starts; this is what lets `mycel validate` say so first.
func ValidateFlowTriggers(config *parser.Configuration) []error {
	if config == nil {
		return nil
	}
	called := calledFlows(config)
	var errs []error
	for _, f := range config.Flows {
		if err := untriggerable(f, called); err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}
