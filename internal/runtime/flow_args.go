package runtime

import (
	"fmt"
	"os"
	"strings"

	"github.com/matutetandil/mycel/v3/internal/connector"
	"github.com/matutetandil/mycel/v3/internal/connector/graphql"
	"github.com/matutetandil/mycel/v3/internal/flow"
	"github.com/matutetandil/mycel/v3/internal/parser"
)

// A flow's args block declares the arguments of the GraphQL field it serves
// (#171). Without it, HCL-first inferred them, and several common shapes —
// an argument with a name of its own, a list, an input object that is not the
// return type, a required argument or one with a default — needed a schema
// file even when the rest of the service was HCL.

// ValidateFlowArgs refuses an args block the server could not publish as
// written: on a flow that is not served by a GraphQL server, with a type
// nothing declares, with a default that does not fit its type, or on a field
// a schema file already declares (one source of truth per field).
func ValidateFlowArgs(config *parser.Configuration) []error {
	if config == nil {
		return nil
	}

	servers := map[string]*connector.Config{}
	for _, c := range config.Connectors {
		if c != nil && c.Type == "graphql" && (c.Driver == "" || c.Driver == "server") {
			servers[c.Name] = c
		}
	}

	declaredTypes := map[string]bool{}
	for _, t := range config.Types {
		if t != nil {
			declaredTypes[t.Name] = true
		}
	}

	var errs []error

	sdlFields := map[string]map[string]bool{}

	for _, f := range config.Flows {
		if f == nil || f.Args == nil {
			continue
		}
		owner := fmt.Sprintf("flow %q", f.Name)

		server, ok := servers[f.From.GetConnector()]
		if !ok {
			errs = append(errs, fmt.Errorf(
				"%s: args declares a GraphQL field's arguments, and the flow's source %q is not a GraphQL server",
				owner, f.From.GetConnector()))
			continue
		}

		op := f.From.GetOperation()
		root, field, _ := strings.Cut(op, ".")
		if field == "" || (root != "Query" && root != "Mutation" && root != "Subscription") {
			errs = append(errs, fmt.Errorf(
				"%s: args needs an operation naming a field — Query.<name>, Mutation.<name> or Subscription.<name> — not %q",
				owner, op))
			continue
		}

		if declared, ok := sdlFields[server.Name]; ok || schemaPath(server) != "" {
			if !ok {
				declared = fieldsInSchemaFile(schemaPath(server))
				sdlFields[server.Name] = declared
			}
			if declared[op] {
				errs = append(errs, fmt.Errorf(
					"%s: %s is declared in %s, which gives the field its arguments — remove the args block, or the field from the schema file",
					owner, op, schemaPath(server)))
				continue
			}
		}

		for _, arg := range f.Args {
			if err := checkArg(arg, declaredTypes); err != nil {
				errs = append(errs, fmt.Errorf("%s: args: %w", owner, err))
			}
		}
	}

	return errs
}

func schemaPath(c *connector.Config) string {
	if m, ok := c.Properties["schema"].(map[string]interface{}); ok {
		if p, ok := m["path"].(string); ok {
			return p
		}
	}
	return ""
}

// fieldsInSchemaFile returns the root fields a schema file declares, as
// "Query.name". A file that cannot be read or parsed declares nothing here:
// the server reports that itself when it starts.
func fieldsInSchemaFile(path string) map[string]bool {
	out := map[string]bool{}
	body, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	parsed, err := graphql.ParseSDLComplete(string(body))
	if err != nil {
		return out
	}
	for root, t := range map[string]*graphql.ParsedType{
		"Query": parsed.Query, "Mutation": parsed.Mutation, "Subscription": parsed.Subscription,
	} {
		if t == nil {
			continue
		}
		for name := range t.Fields {
			out[root+"."+name] = true
		}
	}
	return out
}

// argScalars are the scalars an argument can be written with, HCL's spelling
// and GraphQL's, mapped to the GraphQL name.
var argScalars = map[string]string{
	"string": "String", "String": "String",
	"number": "Float", "float": "Float", "Float": "Float",
	"int": "Int", "integer": "Int", "Int": "Int",
	"boolean": "Boolean", "bool": "Boolean", "Boolean": "Boolean",
	"id": "ID", "ID": "ID",
	"json": "JSON", "JSON": "JSON",
	"date": "Date", "Date": "Date",
	"datetime": "DateTime", "DateTime": "DateTime",
	"time": "Time", "Time": "Time",
}

// argBase strips the list and required marks off a type: "[Event!]!",
// "Event[]" and "Event!" are all Event. list says whether it was a list.
func argBase(spec string) (base string, list bool) {
	s := strings.TrimSpace(spec)
	if strings.HasSuffix(s, "[]!") || strings.HasSuffix(s, "[]") {
		return strings.TrimSuffix(strings.TrimSuffix(s, "!"), "[]"), true
	}
	if strings.HasPrefix(s, "[") {
		s = strings.TrimSuffix(strings.TrimPrefix(s, "["), "!")
		s = strings.TrimSuffix(s, "]")
		inner, _ := argBase(s)
		return inner, true
	}
	return strings.TrimSuffix(s, "!"), false
}

func checkArg(arg *flow.ArgConfig, declaredTypes map[string]bool) error {
	base, list := argBase(arg.Type)
	scalar, isScalar := argScalars[base]
	if !isScalar && !declaredTypes[base] {
		return fmt.Errorf("%s has type %q, and %q is neither a scalar (string, int, number, boolean, id, json, date, datetime, time) nor a declared type",
			arg.Name, arg.Type, base)
	}
	if !arg.HasDefault {
		return nil
	}
	if list {
		if _, ok := arg.Default.([]interface{}); !ok {
			return fmt.Errorf("%s is a list and its default %v is not", arg.Name, arg.Default)
		}
		return nil
	}
	if !isScalar {
		if _, ok := arg.Default.(map[string]interface{}); !ok {
			return fmt.Errorf("%s takes a %s and its default %v is not an object", arg.Name, base, arg.Default)
		}
		return nil
	}
	ok := true
	switch scalar {
	case "Int":
		n, isNum := toFloat(arg.Default)
		ok = isNum && n == float64(int64(n))
	case "Float":
		_, ok = toFloat(arg.Default)
	case "Boolean":
		_, ok = arg.Default.(bool)
	case "String", "ID", "Date", "DateTime", "Time":
		_, ok = arg.Default.(string)
	}
	if !ok {
		return fmt.Errorf("%s is %s and its default %v (%T) is not", arg.Name, scalar, arg.Default, arg.Default)
	}
	return nil
}

func toFloat(v interface{}) (float64, bool) {
	switch n := v.(type) {
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case float64:
		return n, true
	}
	return 0, false
}
