package runtime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/matutetandil/mycel/v3/internal/parser"
)

// What validate (and start) say about a flow's args block (#171).

const argsConnectors = `
connector "api" {
  type   = "graphql"
  driver = "server"
  port   = 4000
}

connector "web" {
  type = "rest"
  port = 3000
}

type "Event" {
  sku = string
}
`

// parseArgs parses a configuration through the real parser.
func parseArgs(t *testing.T, files map[string]string) (*parser.Configuration, error) {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return parser.NewHCLParser().Parse(context.Background(), dir)
}

func argsErrors(t *testing.T, flows string) []error {
	t.Helper()
	cfg, err := parseArgs(t, map[string]string{"service.mycel": argsConnectors + flows})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return ValidateFlowArgs(cfg)
}

func TestAnArgsBlockWithKnownTypesIsAccepted(t *testing.T) {
	errs := argsErrors(t, `
flow "ingest" {
  from {
    connector = "api"
    operation = "Mutation.ingest"
  }
  args {
    events = "Event[]"
    tags   = "[string!]"
    since  = "datetime"
    limit  = { type = "int", default = 25 }
    ratio  = { type = "number", default = 1 }
    loud   = { type = "boolean!", default = false }
    store  = { type = "String", default = "main", description = "Store code" }
    ids    = { type = "id[]", default = ["a"] }
  }
  returns = "boolean"
}
`)
	if len(errs) != 0 {
		t.Fatalf("a valid args block was refused: %v", errs)
	}
}

func TestAnArgsBlockThatCannotBePublishedIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name, flow, want string
	}{
		{"a type nothing declares", `
flow "f" {
  from {
    connector = "api"
    operation = "Mutation.f"
  }
  args {
    when = "Moment"
  }
}`, `"Moment" is neither a scalar`},
		{"a source that is not a GraphQL server", `
flow "f" {
  from {
    connector = "web"
    operation = "GET /f"
  }
  args {
    id = "id"
  }
}`, `"web" is not a GraphQL server`},
		{"an operation that names no field", `
flow "f" {
  from {
    connector = "api"
    operation = "f"
  }
  args {
    id = "id"
  }
}`, `not "f"`},
		{"a whole-number default for an int that is not one", `
flow "f" {
  from {
    connector = "api"
    operation = "Query.f"
  }
  args {
    limit = { type = "int", default = 2.5 }
  }
}`, "limit is Int"},
		{"a string default for a boolean", `
flow "f" {
  from {
    connector = "api"
    operation = "Query.f"
  }
  args {
    loud = { type = "boolean", default = "yes" }
  }
}`, "loud is Boolean"},
		{"a scalar default for a list", `
flow "f" {
  from {
    connector = "api"
    operation = "Query.f"
  }
  args {
    tags = { type = "string[]", default = "a" }
  }
}`, "tags is a list"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			errs := argsErrors(t, tc.flow)
			if len(errs) != 1 || !strings.Contains(errs[0].Error(), tc.want) {
				t.Fatalf("want one error saying %q, got %v", tc.want, errs)
			}
		})
	}
}

// One source of truth per field: a field the schema file declares has its
// arguments there.
func TestArgsOnAFieldTheSchemaFileDeclaresIsRefused(t *testing.T) {
	dir := t.TempDir()
	sdl := filepath.Join(dir, "schema.graphql")
	if err := os.WriteFile(sdl, []byte("type Query { item(code: String!): String }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := parseArgs(t, map[string]string{"service.mycel": `
connector "api" {
  type   = "graphql"
  driver = "server"
  port   = 4000
  schema {
    path = "` + sdl + `"
  }
}

flow "item" {
  from {
    connector = "api"
    operation = "Query.item"
  }
  args {
    code = "string"
  }
}

flow "other" {
  from {
    connector = "api"
    operation = "Query.other"
  }
  args {
    code = "string"
  }
}
`})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	errs := ValidateFlowArgs(cfg)
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), `"item"`) || !strings.Contains(errs[0].Error(), "Query.item is declared in") {
		t.Fatalf("want one error for the declared field only, got %v", errs)
	}
}

func TestAnArgsBlockTheParserCannotReadSaysWhy(t *testing.T) {
	for _, tc := range []struct{ name, args, want string }{
		{"a number for a type", `limit = 25`, "not a number"},
		{"an object without a type", `limit = { default = 25 }`, "needs a type"},
		{"an unknown key", `limit = { type = "int", defualt = 25 }`, `unknown key "defualt"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseArgs(t, map[string]string{"service.mycel": argsConnectors + `
flow "f" {
  from {
    connector = "api"
    operation = "Query.f"
  }
  args {
    ` + tc.args + `
  }
}
`})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want a parse error saying %q, got %v", tc.want, err)
			}
		})
	}
}
