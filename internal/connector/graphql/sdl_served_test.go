package graphql

import (
	"context"
	"strings"
	"testing"

	"github.com/graphql-go/graphql"

	"github.com/matutetandil/mycel/v3/internal/validate"
)

// The SDL a federated service publishes is printed from what it serves. An
// entity is published with the fields and directives its type declares, and
// with a schema file, what the service serves beyond the file is published
// after it.

func noop(context.Context, map[string]interface{}) (interface{}, error) { return nil, nil }

// registerEntities registers every declared type with a key as an entity, as
// the runtime does.
func registerEntities(b *SchemaBuilder, types map[string]*validate.TypeSchema) {
	for name, ts := range types {
		if len(ts.Keys) == 0 {
			continue
		}
		keys := make([]EntityKey, 0, len(ts.Keys))
		for _, k := range ts.Keys {
			keys = append(keys, EntityKey{Fields: k, Resolvable: true})
		}
		b.RegisterEntity(name, keys, nil)
	}
}

func TestAnEntityIsPublishedWithTheFieldsAndDirectivesItsTypeDeclares(t *testing.T) {
	b := federatedBuilder(t)
	types := map[string]*validate.TypeSchema{
		"Product": {
			Name:      "Product",
			Keys:      []string{"sku", "region sku"},
			Shareable: true,
			Fields: []validate.FieldSchema{
				{Name: "sku", Type: "string", Required: true},
				{Name: "region", Type: "string", Required: true},
				{Name: "name", Type: "string"},
				{Name: "weight", Type: "number", External: true},
				{Name: "shipping", Type: "number", Requires: "weight"},
				{Name: "legacy", Type: "string", Inaccessible: true},
			},
		},
	}
	if err := b.LoadHCLTypes(types); err != nil {
		t.Fatalf("LoadHCLTypes: %v", err)
	}
	// No root field returns Product: it is reached through _entities only,
	// and has to be published all the same.
	if err := b.RegisterHandlerWithArgs("Query.ping", noop, "", nil); err != nil {
		t.Fatalf("register: %v", err)
	}
	registerEntities(b, types)

	sdl := serviceSDL(t, b)
	for _, want := range []string{
		`type Product @key(fields: "sku") @key(fields: "region sku") @shareable {`,
		"  sku: String!\n",
		"  region: String!\n",
		"  name: String\n",
		"  weight: Float @external\n",
		`  shipping: Float @requires(fields: "weight")` + "\n",
		"  legacy: String @inaccessible\n",
	} {
		if !strings.Contains(sdl, want) {
			t.Errorf("the published entity is missing %q:\n%s", want, sdl)
		}
	}
	for _, made := range []string{"_json", "id: ID!"} {
		if strings.Contains(sdl, made) {
			t.Errorf("the published entity has a field its type does not declare (%s):\n%s", made, sdl)
		}
	}
	if missing := undeclaredTypes(t, sdl); len(missing) > 0 {
		t.Errorf("the published schema uses types it never declares: %v\n%s", missing, sdl)
	}
}

func TestADirectiveOnATypeAFieldReturnsIsPublished(t *testing.T) {
	// Not only entities: a shareable value type returned by a query carries
	// its directive too.
	b := federatedBuilder(t)
	if err := b.LoadHCLTypes(map[string]*validate.TypeSchema{
		"Money": {Name: "Money", Shareable: true, Fields: []validate.FieldSchema{
			{Name: "amount", Type: "number", Required: true},
			{Name: "currency", Type: "string", Required: true, Shareable: true},
		}},
	}); err != nil {
		t.Fatalf("LoadHCLTypes: %v", err)
	}
	if err := b.RegisterHandlerWithArgs("Query.balance", noop, "Money", nil); err != nil {
		t.Fatalf("register: %v", err)
	}
	sdl := serviceSDL(t, b)
	for _, want := range []string{"type Money @shareable {", "  currency: String! @shareable\n"} {
		if !strings.Contains(sdl, want) {
			t.Errorf("missing %q:\n%s", want, sdl)
		}
	}
}

func TestASchemaFileIsPublishedWithTheFieldsHCLServesBeyondIt(t *testing.T) {
	b := federatedBuilder(t)
	const file = `type Customer @key(fields: "id") {
  id: ID!
  name: String
}

type Query {
  customer(id: ID!): Customer
}
`
	if err := b.ParseSDL(file); err != nil {
		t.Fatalf("ParseSDL: %v", err)
	}
	if err := b.LoadHCLTypes(map[string]*validate.TypeSchema{
		"Order": {Name: "Order", Fields: []validate.FieldSchema{
			{Name: "id", Type: "string", Required: true},
			{Name: "total", Type: "number"},
		}},
	}); err != nil {
		t.Fatalf("LoadHCLTypes: %v", err)
	}
	for _, reg := range []struct {
		op, returns string
		args        []*ArgDef
	}{
		{"Query.customer", "", nil}, // the file's own field, served by a flow
		{"Query.order", "Order", []*ArgDef{{Name: "id", Type: "string", Required: true}}},
		{"Mutation.placeOrder", "Order", []*ArgDef{{Name: "order", Type: "Order"}}},
	} {
		if err := b.RegisterHandlerWithArgs(reg.op, noop, reg.returns, reg.args); err != nil {
			t.Fatalf("register %s: %v", reg.op, err)
		}
	}

	sdl := serviceSDL(t, b)
	if !strings.Contains(sdl, file) {
		t.Errorf("the schema file is not published as written:\n%s", sdl)
	}
	for _, want := range []string{
		"extend type Query {\n  order(id: String!): Order\n}",
		"type Mutation {\n  placeOrder(order: OrderInput): Order\n}",
		"type Order {",
		"input OrderInput {",
	} {
		if !strings.Contains(sdl, want) {
			t.Errorf("what HCL serves beyond the file is missing %q:\n%s", want, sdl)
		}
	}
	// What the file declares is not declared twice.
	for _, once := range []string{"type Customer ", "customer(id: ID!)"} {
		if n := strings.Count(sdl, once); n != 1 {
			t.Errorf("%q is published %d times:\n%s", once, n, sdl)
		}
	}
	if _, err := ParseSDLComplete(sdl); err != nil {
		t.Fatalf("the published schema does not parse: %v\n%s", err, sdl)
	}
}

func TestASchemaFileThatCoversEverythingIsPublishedAlone(t *testing.T) {
	b := federatedBuilder(t)
	const file = "type Query {\n  ping: String\n}\n"
	if err := b.ParseSDL(file); err != nil {
		t.Fatalf("ParseSDL: %v", err)
	}
	if err := b.RegisterHandlerWithArgs("Query.ping", noop, "", nil); err != nil {
		t.Fatalf("register: %v", err)
	}
	sdl := serviceSDL(t, b)
	if !strings.HasSuffix(sdl, file) {
		t.Errorf("a file that covers every served field should be the end of the published schema:\n%s", sdl)
	}
}

func TestAKeyedTypeNothingResolvesIsPublishedAsAReference(t *testing.T) {
	// An order refers to a product another subgraph owns: the product type
	// here is a stub with its key, and the router must not route product
	// lookups to this service.
	b := federatedBuilder(t)
	types := map[string]*validate.TypeSchema{
		"Product": {Name: "Product", Keys: []string{"sku"}, Fields: []validate.FieldSchema{
			{Name: "sku", Type: "string", Required: true},
		}},
		"Order": {Name: "Order", Keys: []string{"id"}, Fields: []validate.FieldSchema{
			{Name: "id", Type: "string", Required: true},
			{Name: "product", Type: "Product"},
		}},
	}
	if err := b.LoadHCLTypes(types); err != nil {
		t.Fatalf("LoadHCLTypes: %v", err)
	}
	if err := b.RegisterHandlerWithArgs("Query.order", noop, "Order", nil); err != nil {
		t.Fatalf("register: %v", err)
	}
	// Only Order has a resolver, as the runtime registers it.
	b.RegisterEntity("Order", []EntityKey{{Fields: "id", Resolvable: true}}, nil)

	sdl := serviceSDL(t, b)
	for _, want := range []string{
		`type Order @key(fields: "id") {`,
		`type Product @key(fields: "sku", resolvable: false) {`,
	} {
		if !strings.Contains(sdl, want) {
			t.Errorf("missing %q:\n%s", want, sdl)
		}
	}
}

func TestAListFieldIsPublishedWithItsElementType(t *testing.T) {
	b := federatedBuilder(t)
	if err := b.LoadHCLTypes(map[string]*validate.TypeSchema{
		"OrderItem": {Name: "OrderItem", Fields: []validate.FieldSchema{
			{Name: "sku", Type: "string", Required: true},
		}},
		"Order": {Name: "Order", Fields: []validate.FieldSchema{
			{Name: "items", Type: "array", Items: "OrderItem", Required: true},
			{Name: "tags", Type: "array", Items: "string"},
			{Name: "codes", Type: "array", Items: "id", Required: true},
			{Name: "raw", Type: "array"},
		}},
	}); err != nil {
		t.Fatalf("LoadHCLTypes: %v", err)
	}
	if err := b.RegisterHandlerWithArgs("Mutation.placeOrder", noop, "Order", []*ArgDef{{Name: "order", Type: "Order"}}); err != nil {
		t.Fatalf("register: %v", err)
	}
	sdl := serviceSDL(t, b)
	for _, want := range []string{
		"type Order {\n  codes: [ID!]!\n  items: [OrderItem!]!\n  raw: [JSON]\n  tags: [String!]\n}",
		"input OrderInput {\n  codes: [ID!]\n  items: [OrderItemInput!]\n  raw: [JSON]\n  tags: [String!]\n}",
		"input OrderItemInput {",
		"type OrderItem {",
	} {
		if !strings.Contains(sdl, want) {
			t.Errorf("missing %q:\n%s", want, sdl)
		}
	}
	if missing := undeclaredTypes(t, sdl); len(missing) > 0 {
		t.Errorf("undeclared: %v\n%s", missing, sdl)
	}
}

func TestAListFieldIsExportedWithItsElementType(t *testing.T) {
	sdl := ExportSDL([]*validate.TypeSchema{
		{Name: "OrderItem", Fields: []validate.FieldSchema{{Name: "sku", Type: "string", Required: true}}},
		{Name: "Order", Fields: []validate.FieldSchema{
			{Name: "items", Type: "array", Items: "OrderItem", Required: true},
			{Name: "tags", Type: "array", Items: "string"},
		}},
	}, nil)
	for _, want := range []string{"items: [OrderItem!]!", "tags: [String!]"} {
		if !strings.Contains(sdl, want) {
			t.Errorf("missing %q:\n%s", want, sdl)
		}
	}
}

func TestTheExportedSchemaDeclaresWhatItUsesAndItsInputsNameInputs(t *testing.T) {
	sdl := ExportSDL([]*validate.TypeSchema{
		{Name: "Customer", Fields: []validate.FieldSchema{
			{Name: "email", Type: "string", Required: true, Constraints: []validate.Constraint{&validate.FormatConstraint{Format: "email"}}},
			{Name: "tier", Type: "string", Constraints: []validate.Constraint{&validate.EnumConstraint{Values: []string{"gold", "silver"}}}},
		}},
		{Name: "Order", Fields: []validate.FieldSchema{
			{Name: "customer", Type: "Customer", Required: true},
			{Name: "lines", Type: "array", Items: "Customer"},
		}},
	}, nil)
	for _, want := range []string{"  customer: CustomerInput\n", "  lines: [CustomerInput!]\n"} {
		if !strings.Contains(sdl[strings.Index(sdl, "input OrderInput"):], want) {
			t.Errorf("the exported OrderInput is missing %q:\n%s", want, sdl)
		}
	}
	if missing := undeclaredTypes(t, sdl); len(missing) > 0 {
		t.Errorf("the exported schema uses types it never declares: %v\n%s", missing, sdl)
	}
}

func cartTypes(inputRequired bool) map[string]*validate.TypeSchema {
	return map[string]*validate.TypeSchema{
		"Cart": {Name: "Cart", InputRequired: inputRequired, Fields: []validate.FieldSchema{
			{Name: "sku", Type: "string", Required: true},
			{Name: "note", Type: "string"},
			{Name: "price", Type: "number", Required: true, External: true},
		}},
	}
}

func TestAnInputCanKeepTheRequiredFieldsOfItsType(t *testing.T) {
	b := federatedBuilder(t)
	if err := b.LoadHCLTypes(cartTypes(true)); err != nil {
		t.Fatalf("LoadHCLTypes: %v", err)
	}
	if err := b.RegisterHandlerWithArgs("Mutation.saveCart", noop, "Cart", []*ArgDef{{Name: "cart", Type: "Cart", Required: true}}); err != nil {
		t.Fatalf("register: %v", err)
	}
	sdl := serviceSDL(t, b)
	// An external field belongs to another subgraph: the input never
	// requires it.
	if want := "input CartInput {\n  note: String\n  price: Float\n  sku: String!\n}"; !strings.Contains(sdl, want) {
		t.Errorf("missing %q:\n%s", want, sdl)
	}

	schema, err := b.Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	res := graphql.Do(graphql.Params{Schema: *schema, RequestString: `mutation { saveCart(cart: { note: "x" }) { sku } }`})
	if len(res.Errors) == 0 {
		t.Error("an input without its required sku was accepted")
	}
}

func TestWithoutTheFlagAnInputIsAllOptional(t *testing.T) {
	b := federatedBuilder(t)
	if err := b.LoadHCLTypes(cartTypes(false)); err != nil {
		t.Fatalf("LoadHCLTypes: %v", err)
	}
	if err := b.RegisterHandlerWithArgs("Mutation.saveCart", noop, "Cart", []*ArgDef{{Name: "cart", Type: "Cart"}}); err != nil {
		t.Fatalf("register: %v", err)
	}
	sdl := serviceSDL(t, b)
	if want := "input CartInput {\n  note: String\n  price: Float\n  sku: String\n}"; !strings.Contains(sdl, want) {
		t.Errorf("missing %q:\n%s", want, sdl)
	}
}

func TestTheExportedInputFollowsTheSameRule(t *testing.T) {
	strict := ExportSDL([]*validate.TypeSchema{cartTypes(true)["Cart"]}, nil)
	if !strings.Contains(strict, "input CartInput {\n  sku: String!\n  note: String\n  price: Float\n}") {
		t.Errorf("exported strict input:\n%s", strict)
	}
	loose := ExportSDL([]*validate.TypeSchema{cartTypes(false)["Cart"]}, nil)
	if !strings.Contains(loose, "input CartInput {\n  sku: String\n  note: String\n  price: Float\n}") {
		t.Errorf("exported input should be all optional, as served:\n%s", loose)
	}
}
