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

// gqlRequest posts a GraphQL request and returns the decoded body.
func gqlRequest(t *testing.T, port int, query string) map[string]interface{} {
	t.Helper()
	payload, _ := json.Marshal(map[string]string{"query": query})
	_, body := sharedPost(t, port, "/graphql", "application/json", string(payload))
	var out map[string]interface{}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("decoding %s: %v", body, err)
	}
	return out
}

const argsFlows = `
type "Event" {
  event_id = string
  sku      = string({ required = false })
}

# Cart refers to Address, declared after it.
type "Cart" {
  sku     = string
  address = Address
}

type "Address" {
  city = string
}

type "Order" {
  id = string
}

flow "ingest" {
  from {
    connector = "api"
    operation = "Mutation.ingest"
  }
  args {
    events = "Event[]"
    source = "string"
    limit  = { type = "int", default = 25, description = "Page size" }
  }
  returns = "JSON"
  transform {
    count  = "size(input.events)"
    first  = "input.events[0].event_id"
    source = "has(input.source) ? input.source : 'none'"
    limit  = "input.limit"
  }
}

flow "acknowledge" {
  from {
    connector = "api"
    operation = "Mutation.acknowledge"
  }
  args {
    id = "id!"
  }
  returns = "boolean"
  transform {
    affected = "1"
  }
}

flow "create_order" {
  from {
    connector = "api"
    operation = "Mutation.createOrder"
  }
  args {
    input = "Cart!"
  }
  returns = "Order"
  transform {
    id = "input.sku + '@' + input.address.city"
  }
}

flow "ping" {
  from {
    connector = "api"
    operation = "Query.ping"
  }
  args {}
  returns = "string"
  transform {
    value = "'pong'"
  }
}

flow "lookup" {
  from {
    connector = "api"
    operation = "Query.lookup"
  }
  args {
    tags = "[string]"
  }
  transform {
    tags = "input.tags"
  }
}
`

func TestAnArgsBlockIsTheFieldsArgumentList(t *testing.T) {
	port, err := graphqlService(t, argsFlows)
	if err != nil {
		t.Fatalf("the service did not start: %v", err)
	}

	mutations := publishedFields(t, port, "Mutation")
	for field, want := range map[string]string{
		// The issue's example: a name of its own, a list of an input object,
		// a default, and a return type that is not the input's shape.
		"ingest":      "ingest(events: [EventInput!]!, limit: Int = 25, source: String): JSON",
		"acknowledge": "acknowledge(id: ID!): Boolean",
		"createOrder": "createOrder(input: CartInput!): Order",
	} {
		if got := mutations[field]; got != want {
			t.Errorf("Mutation.%s is published as %q, want %q", field, got, want)
		}
	}
	queries := publishedFields(t, port, "Query")
	if got, want := queries["ping"], "ping: String"; got != want {
		t.Errorf("an empty args block publishes %q, want a field with no arguments: %q", got, want)
	}
	if got, want := queries["lookup"], "lookup(tags: [String]): [JSON]"; got != want {
		t.Errorf("args without returns publishes %q, want %q", got, want)
	}

	// The flow sees the arguments under input, the default filled in.
	out := gqlRequest(t, port, `mutation { ingest(events: [{event_id: "e1"}, {event_id: "e2", sku: "S"}]) }`)
	got, _ := json.Marshal(out["data"])
	if want := `{"ingest":{"count":2,"first":"e1","limit":25,"source":"none"}}`; string(got) != want {
		t.Errorf("ingest answered %s, want %s (errors: %v)", got, want, out["errors"])
	}

	// GraphQL itself refuses what does not fit the declared input.
	for _, bad := range []string{
		`mutation { ingest(events: [{event_id: "e1", colour: "red"}]) }`,
		`mutation { ingest(events: [{event_id: 7}], limit: "x") }`,
		`mutation { acknowledge }`,
	} {
		if out := gqlRequest(t, port, bad); out["errors"] == nil {
			t.Errorf("%s was accepted; the declared arguments should refuse it", bad)
		}
	}

	// A nested declared type becomes its input, whatever order the types
	// were converted in.
	out = gqlRequest(t, port, `mutation { createOrder(input: {sku: "S1", address: {city: "Auckland"}}) { id } }`)
	got, _ = json.Marshal(out["data"])
	if want := `{"createOrder":{"id":"S1@Auckland"}}`; string(got) != want {
		t.Errorf("createOrder answered %s, want %s (errors: %v)", got, want, out["errors"])
	}

	out = gqlRequest(t, port, `{ __type(name: "CartInput") { inputFields { name type { name } } } }`)
	got, _ = json.Marshal(out["data"])
	if !strings.Contains(string(got), `{"name":"address","type":{"name":"AddressInput"}}`) {
		t.Errorf("CartInput.address is not AddressInput: %s", got)
	}

	if out := gqlRequest(t, port, `mutation { acknowledge(id: "7") }`); fmt.Sprint(out["data"]) != "map[acknowledge:true]" {
		t.Errorf(`returns = "boolean" answered %v, want true`, out)
	}

	// The published contract says the same.
	out = gqlRequest(t, port, `{ _service { sdl } }`)
	sdl, _ := out["data"].(map[string]interface{})["_service"].(map[string]interface{})["sdl"].(string)
	for _, want := range []string{
		"ingest(events: [EventInput!]!, limit: Int = 25, source: String): JSON",
		"acknowledge(id: ID!): Boolean",
		"ping: String",
	} {
		if !strings.Contains(sdl, want) {
			t.Errorf("_service { sdl } does not publish %q:\n%s", want, sdl)
		}
	}
}

// A field a schema file declares keeps the arguments it declares. A flow with
// returns had the arguments inferred from it replace them, so the field ran
// with `item(sku: String)` while `_service { sdl }` published
// `item(code: String!, limit: Int = 5)` — and a client following the
// contract was told "Unknown argument code".
func TestAFieldTheSchemaFileDeclaresKeepsItsArguments(t *testing.T) {
	port := sharedPortFree(t)
	admin := sharedPortFree(t)
	dir := t.TempDir()
	sdlPath := dir + "/schema.graphql"
	writeFile(t, sdlPath, `
type Item {
  sku: String!
  name: String
}

type Query {
  item(code: String!, limit: Int = 5): Item
}

type Subscription {
  itemChanged(store: String! = "main"): Item
}
`)
	config := fmt.Sprintf(`
service {
  name       = "sdl-args"
  admin_port = %d
}

connector "api" {
  type   = "graphql"
  driver = "server"
  port   = %d
  schema {
    path = %q
  }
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

flow "item" {
  from {
    connector = "api"
    operation = "Query.item"
  }
  returns = "Item"
  step "x" {
    connector = "db"
    query     = "SELECT :sku AS sku"
    params    = { sku = "input.sku" }
  }
  transform {
    sku  = "input.code"
    name = "string(input.limit)"
  }
}

flow "item_changed" {
  from {
    connector = "api"
    operation = "Subscription.itemChanged"
  }
  returns = "Item"
  step "x" {
    connector = "db"
    query     = "SELECT :other AS sku"
    params    = { other = "input.other" }
  }
}
`, admin, port, sdlPath, port)
	if err := startShared(t, config, port); err != nil {
		t.Fatalf("the service did not start: %v", err)
	}

	if got, want := publishedFields(t, port, "Query")["item"], `item(code: String!, limit: Int = 5): Item`; got != want {
		t.Errorf("Query.item runs as %q, the schema file declares %q", got, want)
	}
	if got, want := publishedFields(t, port, "Subscription")["itemChanged"], `itemChanged(store: String! = "main"): Item`; got != want {
		t.Errorf("Subscription.itemChanged runs as %q, the schema file declares %q", got, want)
	}

	out := gqlRequest(t, port, `{ item(code: "A1") { sku name } }`)
	got, _ := json.Marshal(out["data"])
	if want := `{"item":{"name":"5","sku":"A1"}}`; string(got) != want {
		t.Errorf("item answered %s, want %s (errors: %v)", got, want, out["errors"])
	}
}

// The published SDL holds the types the schema serves and nothing else. A type
// declared only for validation, named UserInput next to a User, was printed as
// an object type with the name of the input generated for User — two types
// with one name, which a federation router refuses.
func TestThePublishedSchemaHoldsOnlyTheTypesItServes(t *testing.T) {
	port, err := graphqlService(t, inferenceFlows+`
type "UserInput" {
  email = string
}

type "Unused" {
  x = string
}
`)
	if err != nil {
		t.Fatalf("the service did not start: %v", err)
	}
	out := gqlRequest(t, port, `{ _service { sdl } }`)
	sdl, _ := out["data"].(map[string]interface{})["_service"].(map[string]interface{})["sdl"].(string)

	if n := strings.Count(sdl, " UserInput {"); n != 1 || !strings.Contains(sdl, "input UserInput {") {
		t.Errorf("the SDL defines UserInput %d times (want once, as the input createUser takes):\n%s", n, sdl)
	}
	if strings.Contains(sdl, "Unused") {
		t.Errorf("the SDL publishes a type no field uses:\n%s", sdl)
	}
	if !strings.Contains(sdl, "type User {") {
		t.Errorf("the SDL lost a type the fields return:\n%s", sdl)
	}
}
