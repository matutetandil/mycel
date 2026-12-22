package runtime

import (
	"context"
	"fmt"
	"strings"

	"github.com/matutetandil/mycel/v3/internal/connector"
)

// cel_params (#191): named values that are always CEL, beside params.
//
// A step's params are evaluated only when they mention input. or step.; any
// other string is the literal it looks like. That rule keeps a constant a
// constant, and it is why a scheduled rollup could not compute its window:
// "timestamp(now()) - duration('24h')" was sent as text, and a scheduled flow
// has no input to mention. cel_params says the other thing explicitly — every
// value there is an expression — without changing what params means for the
// configurations already written.

// mergeCELParams evaluates cel_params and lays them over params. A name in
// both is refused by validate; if one gets here anyway, cel_params wins.
func (h *FlowHandler) mergeCELParams(
	ctx context.Context,
	where string,
	params map[string]interface{},
	celParams map[string]interface{},
	input map[string]interface{},
	stepResults map[string]interface{},
) (map[string]interface{}, error) {
	if len(celParams) == 0 {
		return params, nil
	}
	evaluated, err := h.evaluateCELParams(ctx, where, celParams, input, stepResults)
	if err != nil {
		return nil, err
	}
	out := make(map[string]interface{}, len(params)+len(evaluated))
	for key, val := range params {
		out[key] = val
	}
	for key, val := range evaluated {
		out[key] = val
	}
	return out, nil
}

// mergeRaw lays two maps as written over each other, for the pipeline, whose
// params and cel_params are both evaluated as CEL.
func mergeRaw(a, b map[string]interface{}) map[string]interface{} {
	if len(b) == 0 {
		return a
	}
	out := make(map[string]interface{}, len(a)+len(b))
	for key, val := range a {
		out[key] = val
	}
	for key, val := range b {
		out[key] = val
	}
	return out
}

// resolveQueryBody resolves a query body that a connector sends as written —
// an Elasticsearch search or aggregation — at every depth.
//
// A whole string ":name" is the param of that name, keeping its type, or else
// the request field of that name. A string mentioning input. or step. is a
// CEL expression. Anything else is the literal it looks like. Nested values
// are resolved too: a search body is a document, and the value a flow wants
// to put in it — the text to match, the start of a date range — sits several
// levels down, where only the top level used to be looked at.
func (h *FlowHandler) resolveQueryBody(
	ctx context.Context,
	where string,
	body map[string]interface{},
	params map[string]interface{},
	input map[string]interface{},
	stepResults map[string]interface{},
) (map[string]interface{}, error) {
	if err := h.ensureTransformer(); err != nil {
		return nil, err
	}

	var resolve func(path string, v interface{}) (interface{}, error)
	resolve = func(path string, v interface{}) (interface{}, error) {
		switch typed := v.(type) {
		case map[string]interface{}:
			out := make(map[string]interface{}, len(typed))
			for key, item := range typed {
				resolved, err := resolve(path+"."+key, item)
				if err != nil {
					return nil, err
				}
				out[key] = resolved
			}
			return out, nil
		case []interface{}:
			out := make([]interface{}, len(typed))
			for i, item := range typed {
				resolved, err := resolve(fmt.Sprintf("%s[%d]", path, i), item)
				if err != nil {
					return nil, err
				}
				out[i] = resolved
			}
			return out, nil
		case string:
			if name, ok := placeholderName(typed); ok {
				if value, found := params[name]; found {
					return value, nil
				}
				if value, found := input[name]; found {
					return value, nil
				}
				return nil, fmt.Errorf("%s: body%s refers to %s, which no param defines", where, path, typed)
			}
			if !strings.Contains(typed, "input.") && !strings.Contains(typed, "step.") {
				return typed, nil
			}
			result, err := h.Transformer.EvaluateExpressionWithSteps(ctx, input, stepResults, typed)
			if err != nil {
				return nil, fmt.Errorf("%s: body%s: %w", where, path, err)
			}
			return result, nil
		}
		return v, nil
	}

	resolved, err := resolve("", body)
	if err != nil {
		return nil, err
	}
	return resolved.(map[string]interface{}), nil
}

// readsBody reports whether a connector takes a read's body as its query.
func readsBody(conn connector.Connector) bool {
	reader, ok := conn.(connector.BodyQueryReader)
	return ok && reader.QueriesWithBody()
}
