package runtime

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"
)

// What an HCL-first GraphQL field publishes, checked against a running
// service, so docs/connectors/graphql.md ("How arguments are inferred") states
// what the server does rather than what someone remembers (#170).

// typeRef is an introspected type reference.
type typeRef struct {
	Kind   string   `json:"kind"`
	Name   string   `json:"name"`
	OfType *typeRef `json:"ofType"`
}

func (r *typeRef) String() string {
	if r == nil {
		return "?"
	}
	switch r.Kind {
	case "NON_NULL":
		return r.OfType.String() + "!"
	case "LIST":
		return "[" + r.OfType.String() + "]"
	}
	return r.Name
}

const typeRefFields = `kind name ofType { kind name ofType { kind name ofType { kind name } } }`

// publishedFields introspects the root type and returns every field as its
// SDL signature — `search(page: String, term: String): [User!]!` — arguments
// in name order, with their defaults.
func publishedFields(t *testing.T, port int, root string) map[string]string {
	t.Helper()
	query := fmt.Sprintf(`{ __type(name: %q) { fields { name type { %s } args { name defaultValue type { %s } } } } }`,
		root, typeRefFields, typeRefFields)
	payload, _ := json.Marshal(map[string]string{"query": query})
	code, body := sharedPost(t, port, "/graphql", "application/json", string(payload))
	if code != 200 {
		t.Fatalf("introspecting %s: %d %s", root, code, body)
	}
	var out struct {
		Data struct {
			Type struct {
				Fields []struct {
					Name string   `json:"name"`
					Type *typeRef `json:"type"`
					Args []struct {
						Name         string   `json:"name"`
						DefaultValue *string  `json:"defaultValue"`
						Type         *typeRef `json:"type"`
					} `json:"args"`
				} `json:"fields"`
			} `json:"__type"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("decoding the introspection: %v: %s", err, body)
	}
	fields := map[string]string{}
	for _, f := range out.Data.Type.Fields {
		var args []string
		for _, a := range f.Args {
			s := a.Name + ": " + a.Type.String()
			if a.DefaultValue != nil {
				s += " = " + *a.DefaultValue
			}
			args = append(args, s)
		}
		sort.Strings(args)
		sig := f.Name
		if len(args) > 0 {
			sig += "(" + strings.Join(args, ", ") + ")"
		}
		fields[f.Name] = sig + ": " + f.Type.String()
	}
	return fields
}

// graphqlService starts a GraphQL server with an in-memory SQLite next to it,
// plus whatever else config holds, and returns its port.
func graphqlService(t *testing.T, config string) (int, error) {
	t.Helper()
	port := sharedPortFree(t)
	admin := sharedPortFree(t)
	full := fmt.Sprintf(`
service {
  name       = "hcl-first"
  admin_port = %d
}

connector "api" {
  type   = "graphql"
  driver = "server"
  port   = %d
}

connector "rest" {
  type = "rest"
  port = %d
}

connector "db" {
  type     = "database"
  driver   = "sqlite"
  database = ":memory:"
}
`, admin, port, port) + config
	return port, startShared(t, full, port)
}

const inferenceFlows = `
type "User" {
  id    = number
  email = string
  name  = string({ required = false })
}

flow "search" {
  from {
    connector = "api"
    operation = "Query.search"
  }
  returns = "User[]"
  step "rows" {
    connector = "db"
    query     = "SELECT 1 AS id"
    params    = { term = "lower(input.term)", page = "input.page ?? 1" }
  }
}

flow "user" {
  from {
    connector = "api"
    operation = "Query.user"
  }
  returns = "User"
  to {
    connector = "db"
    query     = "SELECT :id AS id"
  }
}

flow "users" {
  from {
    connector = "api"
    operation = "Query.users"
  }
  returns = "User[]"
  to {
    connector = "db"
    query     = "SELECT 1 AS id"
  }
}

flow "raw" {
  from {
    connector = "api"
    operation = "Query.raw"
  }
  to {
    connector = "db"
    query     = "SELECT 1 AS x"
  }
}

flow "create_user" {
  from {
    connector = "api"
    operation = "Mutation.createUser"
  }
  returns = "User"
  to {
    connector = "db"
    query     = "SELECT :email AS email"
  }
}
`

func TestHCLFirstArgumentsAreInferredAsDocumented(t *testing.T) {
	port, err := graphqlService(t, inferenceFlows)
	if err != nil {
		t.Fatalf("the service did not start: %v", err)
	}

	queries := publishedFields(t, port, "Query")
	for field, want := range map[string]string{
		// Rule 2: what the flow reads, typed by the returned type's field.
		"search": "search(page: String, term: String): [User!]!",
		"user":   "user(id: Float): User",
		// Rule 4: a returns but nothing read.
		"users": "users(input: JSON): [User!]!",
		// Rule 1: no returns.
		"raw": "raw(input: JSON): [JSON]",
	} {
		if got := queries[field]; got != want {
			t.Errorf("Query.%s is published as %q, the docs say %q", field, got, want)
		}
	}

	// Rule 3: a mutation reading nothing takes its returned type as input,
	// and the destination's placeholders add nothing.
	if got, want := publishedFields(t, port, "Mutation")["createUser"], "createUser(input: UserInput): User"; got != want {
		t.Errorf("Mutation.createUser is published as %q, the docs say %q", got, want)
	}
}
