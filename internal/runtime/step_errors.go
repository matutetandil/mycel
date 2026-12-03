package runtime

import (
	"fmt"
	"sort"
	"strings"

	"github.com/matutetandil/mycel/v3/internal/parser"
)

// What a step does when its call fails.
//
// Three words are implemented — fail, skip and default — and anything else
// falls through to failing. So `on_error = "ignore"`, which is what somebody
// writing from memory reaches for, means the opposite of what it says: the
// step's failure takes the whole flow down.
//
// `default` with nothing to default to falls through the same way, which is a
// setting that reads as handled and behaves as unhandled.

// stepErrorWords are the dispositions a step understands.
var stepErrorWords = map[string]bool{"fail": true, "skip": true, "default": true}

// ValidateStepErrorHandling reports a step whose on_error cannot do what it
// says.
func ValidateStepErrorHandling(config *parser.Configuration) []error {
	if config == nil {
		return nil
	}

	var errs []error
	for _, f := range config.Flows {
		if f == nil {
			continue
		}
		for i, step := range f.Steps {
			if step == nil {
				continue
			}
			name := step.Name
			if name == "" {
				name = fmt.Sprintf("%d", i)
			}

			word := strings.TrimSpace(step.OnError)
			if word != "" && !stepErrorWords[word] {
				errs = append(errs, fmt.Errorf(
					"flow %q: step %q has on_error = %q, which is not one of %s — anything else fails the flow",
					f.Name, name, step.OnError, wordList(stepErrorWords)))
				continue
			}
			if word == "default" && step.Default == nil {
				errs = append(errs, fmt.Errorf(
					`flow %q: step %q asks for on_error = "default" and gives no default, `+
						`so a failure takes the flow down as if it said "fail"`,
					f.Name, name))
			}
		}
	}
	return errs
}

func wordList(words map[string]bool) string {
	out := make([]string, 0, len(words))
	for w := range words {
		out = append(out, w)
	}
	sort.Strings(out)
	return strings.Join(out, ", ")
}

// ValidateFlowSteps reports a step that calls a flow (#147) and cannot do what
// it says: the flow does not exist, the step calls the flow it is in, or it
// carries the other kind of step's attributes — connector attributes on a flow
// call go nowhere, and for_each, input or concurrency on a connector call are
// read by nothing.
func ValidateFlowSteps(config *parser.Configuration) []error {
	if config == nil {
		return nil
	}

	declared := make(map[string]string, len(config.Flows))
	for _, f := range config.Flows {
		if f != nil {
			declared[f.Name] = f.Name
		}
	}

	var errs []error
	for _, f := range config.Flows {
		if f == nil {
			continue
		}
		for i, step := range f.Steps {
			if step == nil {
				continue
			}
			name := step.Name
			if name == "" {
				name = fmt.Sprintf("%d", i)
			}

			if step.Flow == "" {
				var stray []string
				if step.ForEach != "" {
					stray = append(stray, "for_each")
				}
				if step.Input != nil {
					stray = append(stray, "input")
				}
				if step.Concurrency != 0 {
					stray = append(stray, "concurrency")
				}
				if len(stray) > 0 {
					errs = append(errs, fmt.Errorf(
						"flow %q: step %q sets %s, which only a step that calls a flow (flow = ...) reads",
						f.Name, name, strings.Join(stray, ", ")))
				}
				continue
			}

			if _, exists := declared[step.Flow]; !exists {
				errs = append(errs, fmt.Errorf("flow %q: step %q calls flow %q, which no flow block declares%s",
					f.Name, name, step.Flow, nearestName(step.Flow, declared)))
			}
			if step.Flow == f.Name {
				errs = append(errs, fmt.Errorf("flow %q: step %q calls the flow it is in", f.Name, name))
			}

			var stray []string
			for key := range step.ConnectorParams {
				stray = append(stray, key)
			}
			if step.Envelope != "" {
				stray = append(stray, "envelope")
			}
			if len(stray) > 0 {
				sort.Strings(stray)
				errs = append(errs, fmt.Errorf(
					"flow %q: step %q calls flow %q and sets %s, which only a connector call reads — "+
						"the called flow's input goes in input = { ... }",
					f.Name, name, step.Flow, strings.Join(stray, ", ")))
			}
		}
	}
	return errs
}
