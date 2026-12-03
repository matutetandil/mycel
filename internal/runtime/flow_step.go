package runtime

import (
	"context"
	"fmt"
	"regexp"
	"sync"

	"github.com/google/cel-go/cel"

	"github.com/matutetandil/mycel/v3/internal/flow"
	"github.com/matutetandil/mycel/v3/internal/identity"
	"github.com/matutetandil/mycel/v3/internal/transform"
)

// A step that calls another flow, once or once per element of a list (#147).
//
// A batch field next to a single-item one (itemsByIds beside item) could not
// reuse the single-item flow: every step had to be rewritten as a set query
// and the transform as a filter per row, a second copy of the whole flow to
// keep in sync. Now the batch calls the single-item flow per element, and the
// called flow runs as if it had been requested directly — its own cache,
// steps, transform and aspects — through the same entry point aspects use,
// which refuses a loop instead of hanging.

// runFlowStep calls the step's flow and returns the step's value: what the
// flow answered, or with for_each the list of answers in input order.
func (h *FlowHandler) runFlowStep(ctx context.Context, step *flow.StepConfig, input, stepResults map[string]interface{}) (interface{}, error) {
	if h.Flows == nil {
		return nil, fmt.Errorf("flow %q is not available to call from here", step.Flow)
	}
	eval, err := h.flowStepEvaluator()
	if err != nil {
		return nil, err
	}

	scope := map[string]interface{}{
		"input":    input,
		"output":   map[string]interface{}{},
		"ctx":      map[string]interface{}{},
		"enriched": map[string]interface{}{},
		"step":     stepResults,
		"auth":     identity.Activation(ctx),
	}

	if step.ForEach == "" {
		childInput, err := h.flowStepInput(ctx, eval, step, scope, nil, 0, input)
		if err != nil {
			return nil, err
		}
		return h.Flows.InvokeFlow(ctx, step.Flow, childInput)
	}

	// An absent list loops over nothing, as a transaction's each does; a
	// value that is not a list is a mistake and says so.
	listVal, err := eval.EvaluateWith(ctx, step.ForEach+" ?? []", scope)
	if err != nil {
		return nil, fmt.Errorf("for_each %q: %w", step.ForEach, err)
	}
	list, ok := toList(listVal)
	if !ok {
		return nil, fmt.Errorf("for_each %q: expected a list, got %T", step.ForEach, listVal)
	}

	answers := make([]interface{}, len(list))
	failures := make([]error, len(list))

	workers := step.Concurrency
	if workers < 1 {
		workers = 1
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	failFast := step.OnError != "skip" && step.OnError != "default"

	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	for i, item := range list {
		if runCtx.Err() != nil {
			failures[i] = runCtx.Err()
			continue
		}
		sem <- struct{}{}
		wg.Add(1)
		go func(i int, item interface{}) {
			defer wg.Done()
			defer func() { <-sem }()
			childInput, err := h.flowStepInput(runCtx, eval, step, scope, item, i, input)
			if err == nil {
				answers[i], err = h.Flows.InvokeFlow(runCtx, step.Flow, childInput)
			}
			if err != nil {
				failures[i] = err
				if failFast {
					cancel()
				}
			}
		}(i, item)
	}
	wg.Wait()

	// The first failure in input order is the one reported, whatever order
	// the elements finished in.
	out := make([]interface{}, 0, len(list))
	for i := range list {
		if failures[i] == nil {
			out = append(out, answers[i])
			continue
		}
		elementErr := fmt.Errorf("element %d: %w", i, failures[i])
		switch {
		case step.OnError == "skip":
			h.absorbStepError(ctx, step, "flow call failed", elementErr)
		case step.OnError == "default" && step.Default != nil:
			h.absorbStepError(ctx, step, "flow call failed", elementErr)
			out = append(out, step.Default)
		default:
			return nil, elementErr
		}
	}
	return out, nil
}

// flowStepInput builds the called flow's input for one call. A request's
// GraphQL selection is passed on, so the called flow skips steps and narrows
// reads for what was asked: for a list field the selection names the
// element's fields, which is exactly the called flow's.
func (h *FlowHandler) flowStepInput(
	ctx context.Context,
	eval *transform.CELTransformer,
	step *flow.StepConfig,
	scope map[string]interface{},
	each interface{},
	index int,
	input map[string]interface{},
) (map[string]interface{}, error) {
	local := make(map[string]interface{}, len(scope)+2)
	for k, v := range scope {
		local[k] = v
	}
	local["each"] = each
	local["each_index"] = int64(index)

	out := make(map[string]interface{}, len(step.Input)+3)
	for key, value := range step.Input {
		text, isText := value.(string)
		if !isText || !celReference.MatchString(text) {
			out[key] = value
			continue
		}
		v, err := eval.EvaluateWith(ctx, text, local)
		if err != nil {
			return nil, fmt.Errorf("input %s: %w", key, err)
		}
		out[key] = v
	}
	for key, value := range input {
		if isInternalField(key) {
			if _, set := out[key]; !set {
				out[key] = value
			}
		}
	}
	return out, nil
}

// celReference tells an expression from a literal in a step's input: a value
// that names input, step, each or each_index is CEL, anything else is used as
// written — the rule params already follow, with each added.
var celReference = regexp.MustCompile(`\b(input|step)\.|\beach(_index)?\b`)

// flowStepEvaluator returns the CEL environment flow steps evaluate in: the
// standard one plus each and each_index.
func (h *FlowHandler) flowStepEvaluator() (*transform.CELTransformer, error) {
	h.flowStepEvalOnce.Do(func() {
		opts := transform.CreateWASMFunctionOptions(h.FunctionsRegistry)
		opts = append(opts,
			cel.Variable("each", cel.DynType),
			cel.Variable("each_index", cel.IntType),
		)
		h.flowStepEval, h.flowStepEvalErr = transform.NewCELTransformerWithOptions(opts...)
	})
	return h.flowStepEval, h.flowStepEvalErr
}
