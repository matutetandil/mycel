package parser

import (
	"fmt"
	"sort"

	"github.com/hashicorp/hcl/v2"
	"github.com/zclconf/go-cty/cty"

	"github.com/matutetandil/mycel/v3/internal/flow"
)

// parseArgsBlock reads a flow's args block: one attribute per argument, its
// value either a type — `events = "Event[]"` — or an object with the type and,
// optionally, a default and a description:
//
//	limit = { type = "int", default = 25, description = "Page size" }
func parseArgsBlock(block *hcl.Block, ctx *hcl.EvalContext) ([]*flow.ArgConfig, error) {
	attrs, diags := block.Body.JustAttributes()
	if diags.HasErrors() {
		return nil, fmt.Errorf("%s", diags.Error())
	}

	args := make([]*flow.ArgConfig, 0, len(attrs))
	for name, attr := range attrs {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("argument %q: %s", name, diags.Error())
		}
		arg, err := argFromValue(name, val)
		if err != nil {
			return nil, err
		}
		args = append(args, arg)
	}

	// Published in a schema, so in a stable order.
	sort.Slice(args, func(i, j int) bool { return args[i].Name < args[j].Name })
	return args, nil
}

func argFromValue(name string, val cty.Value) (*flow.ArgConfig, error) {
	arg := &flow.ArgConfig{Name: name}

	switch {
	case val.IsNull():
		return nil, fmt.Errorf("argument %q: needs a type", name)

	case val.Type() == cty.String:
		arg.Type = val.AsString()

	case val.Type().IsObjectType() || val.Type().IsMapType():
		for it := val.ElementIterator(); it.Next(); {
			k, v := it.Element()
			switch key := k.AsString(); key {
			case "type":
				if v.IsNull() || v.Type() != cty.String {
					return nil, fmt.Errorf("argument %q: type must be a string such as \"string\" or \"Event[]\"", name)
				}
				arg.Type = v.AsString()
			case "default":
				arg.Default = ctyValueToGo(v)
				arg.HasDefault = !v.IsNull()
			case "description":
				if v.IsNull() || v.Type() != cty.String {
					return nil, fmt.Errorf("argument %q: description must be a string", name)
				}
				arg.Description = v.AsString()
			default:
				return nil, fmt.Errorf("argument %q: unknown key %q (takes type, default and description)", name, key)
			}
		}

	default:
		return nil, fmt.Errorf("argument %q: write a type (\"string\", \"Event[]\") or { type = ..., default = ... }, not a %s",
			name, val.Type().FriendlyName())
	}

	if arg.Type == "" {
		return nil, fmt.Errorf("argument %q: needs a type", name)
	}
	return arg, nil
}
