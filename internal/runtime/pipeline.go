package runtime

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/matutetandil/mycel/v3/internal/connector"
	"github.com/matutetandil/mycel/v3/internal/flow"
)

// An aggregation pipeline on a step or on the destination of a read flow
// (#190). MongoDB runs it; the runtime checks its shape, evaluates its
// params and binds them where the pipeline names them as ":name".

// pipelineStages checks a pipeline as the configuration wrote it and returns
// its stages: a non-empty list of maps with one key each, every key an
// operator ($match, $group, …), and $merge or $out only as the last stage.
func pipelineStages(raw interface{}) ([]map[string]interface{}, error) {
	list, ok := raw.([]interface{})
	if !ok {
		return nil, fmt.Errorf("pipeline must be a list of stages, like [{ \"$match\" = { … } }, { \"$group\" = { … } }]")
	}
	if len(list) == 0 {
		return nil, fmt.Errorf("pipeline has no stages")
	}

	stages := make([]map[string]interface{}, 0, len(list))
	for i, item := range list {
		stage, ok := item.(map[string]interface{})
		if !ok {
			return nil, fmt.Errorf("pipeline stage %d is not a map; write each stage as { \"$operator\" = { … } }", i+1)
		}
		if len(stage) != 1 {
			keys := make([]string, 0, len(stage))
			for key := range stage {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			return nil, fmt.Errorf("pipeline stage %d has %d keys (%s); a stage holds exactly one operator — split them into stages of their own",
				i+1, len(stage), strings.Join(keys, ", "))
		}
		for key, value := range stage {
			if !strings.HasPrefix(key, "$") {
				return nil, fmt.Errorf("pipeline stage %d is %q; a stage operator starts with $ — write it quoted, as \"$match\"", i+1, key)
			}
			if (key == "$merge" || key == "$out") && i != len(list)-1 {
				return nil, fmt.Errorf("pipeline stage %d is %s, which can only be the last stage", i+1, key)
			}
			if key == "$sort" {
				if m, isMap := value.(map[string]interface{}); isMap && len(m) > 1 {
					return nil, fmt.Errorf("pipeline stage %d sorts on several fields as a map, which has no order; write it as a list: \"$sort\" = [{ a = 1 }, { b = -1 }]", i+1)
				}
			}
		}
		stages = append(stages, stage)
	}
	return stages, nil
}

// pipelinePlaceholders lists the ":name" parameters a pipeline refers to,
// sorted. A placeholder is a whole string value starting with ':' followed by
// a name — "$field" references and "$$NOW" variables are left alone.
func pipelinePlaceholders(stages []map[string]interface{}) []string {
	seen := map[string]bool{}
	var walk func(v interface{})
	walk = func(v interface{}) {
		switch typed := v.(type) {
		case map[string]interface{}:
			for _, item := range typed {
				walk(item)
			}
		case []interface{}:
			for _, item := range typed {
				walk(item)
			}
		case string:
			if name, ok := placeholderName(typed); ok {
				seen[name] = true
			}
		}
	}
	for _, stage := range stages {
		walk(stage)
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func placeholderName(s string) (string, bool) {
	if len(s) < 2 || s[0] != ':' {
		return "", false
	}
	name := s[1:]
	for i, r := range name {
		letter := r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
		digit := r >= '0' && r <= '9'
		if !letter && !(digit && i > 0) {
			return "", false
		}
	}
	return name, true
}

// bindPipeline returns a copy of the stages with every ":name" replaced by
// its value, keeping the value's type: a timestamp stays a time and reaches
// MongoDB as a date, where its text would never match a date field.
//
// A name is looked up in params first, then in the input (a read flow's path
// parameter, say). A name found in neither is an error rather than the text
// ":name" sent to the server, which would match nothing and say nothing.
func bindPipeline(stages []map[string]interface{}, params, input map[string]interface{}) ([]map[string]interface{}, error) {
	var bind func(v interface{}) (interface{}, error)
	bind = func(v interface{}) (interface{}, error) {
		switch typed := v.(type) {
		case map[string]interface{}:
			out := make(map[string]interface{}, len(typed))
			for key, item := range typed {
				bound, err := bind(item)
				if err != nil {
					return nil, err
				}
				out[key] = bound
			}
			return out, nil
		case []interface{}:
			out := make([]interface{}, len(typed))
			for i, item := range typed {
				bound, err := bind(item)
				if err != nil {
					return nil, err
				}
				out[i] = bound
			}
			return out, nil
		case string:
			name, ok := placeholderName(typed)
			if !ok {
				return typed, nil
			}
			if value, found := params[name]; found {
				return value, nil
			}
			if value, found := input[name]; found {
				return value, nil
			}
			return nil, fmt.Errorf("pipeline refers to %s, which no param defines", typed)
		}
		return v, nil
	}

	out := make([]map[string]interface{}, len(stages))
	for i, stage := range stages {
		bound, err := bind(stage)
		if err != nil {
			return nil, err
		}
		out[i] = bound.(map[string]interface{})
	}
	return out, nil
}

// evaluateCELParams evaluates the params of a block that runs a
// pipeline. Every string is a CEL expression — a literal is written in single
// quotes — because these are values computed for the query: a scheduled
// rollup has no input to mention, and its window comes from now(). Other
// values (numbers, booleans) are taken as written.
func (h *FlowHandler) evaluateCELParams(
	ctx context.Context,
	where string,
	params map[string]interface{},
	input map[string]interface{},
	stepResults map[string]interface{},
) (map[string]interface{}, error) {
	if len(params) == 0 {
		return map[string]interface{}{}, nil
	}
	if err := h.ensureTransformer(); err != nil {
		return nil, err
	}
	out := make(map[string]interface{}, len(params))
	for key, val := range params {
		text, isText := val.(string)
		if !isText {
			out[key] = val
			continue
		}
		result, err := h.Transformer.EvaluateExpressionWithSteps(ctx, input, stepResults, text)
		if err != nil {
			return nil, fmt.Errorf("%s: param %s: %w", where, key, err)
		}
		out[key] = result
	}
	return out, nil
}

// pipelineQuery checks, evaluates and binds a block's pipeline.
func (h *FlowHandler) pipelineQuery(
	ctx context.Context,
	where string,
	raw interface{},
	params map[string]interface{},
	input map[string]interface{},
	stepResults map[string]interface{},
) ([]map[string]interface{}, error) {
	stages, err := pipelineStages(raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", where, err)
	}
	values, err := h.evaluateCELParams(ctx, where, params, input, stepResults)
	if err != nil {
		return nil, err
	}
	bound, err := bindPipeline(stages, values, input)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", where, err)
	}
	return bound, nil
}

// runPipelineStep runs a step's pipeline and returns what the step leaves
// behind: the rows, read the way any step read is (one row is that row, none
// is nothing), or nothing when the pipeline wrote its result in place.
func (h *FlowHandler) runPipelineStep(
	ctx context.Context,
	step *flow.StepConfig,
	conn connector.Connector,
	input map[string]interface{},
	stepResults map[string]interface{},
) (interface{}, error) {
	reader, ok := conn.(connector.Reader)
	if !ok {
		return nil, fmt.Errorf("connector %s cannot run a pipeline", step.Connector)
	}
	where := fmt.Sprintf("step %s", step.Name)
	stages, err := h.pipelineQuery(ctx, where, step.GetPipeline(), mergeRaw(step.GetParams(), step.GetCELParams()), input, stepResults)
	if err != nil {
		return nil, err
	}
	result, err := meteredRead(ctx, reader, connector.Query{
		Target:    step.GetTarget(),
		Operation: "AGGREGATE",
		Pipeline:  stages,
	})
	if err != nil {
		return nil, err
	}
	return stepRows(step, result.Rows), nil
}
