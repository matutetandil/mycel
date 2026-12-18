package graphql

import (
	"testing"

	"github.com/graphql-go/graphql"

	"github.com/matutetandil/mycel/v3/internal/validate"
)

// A generated input whose field is typed with another declared type takes that
// type's input, whichever of the two is converted first. The types are
// converted in map order, so resolving the fields when the input was created
// made `address: AddressInput` or `address: JSON` a coin toss.
func TestANestedInputIsTypedWhicheverTypeIsConvertedFirst(t *testing.T) {
	for i := 0; i < 50; i++ {
		c := NewHCLConverter()
		c.LoadTypeSchemas(map[string]*validate.TypeSchema{
			"Cart": {Name: "Cart", Fields: []validate.FieldSchema{
				{Name: "sku", Type: "string", Required: true},
				{Name: "address", Type: "Address", Required: true},
			}},
			"Address": {Name: "Address", Fields: []validate.FieldSchema{
				{Name: "city", Type: "string", Required: true},
			}},
		})
		if err := c.Convert(); err != nil {
			t.Fatal(err)
		}
		field := c.GetInput("CartInput").Fields()["address"]
		if in, ok := field.Type.(*graphql.InputObject); !ok || in.Name() != "AddressInput" {
			t.Fatalf("run %d: CartInput.address is %v, want AddressInput", i, field.Type)
		}
	}
}

// Types in returns and args are written the same way, and the scalars are
// accepted as HCL spells them: `returns = "boolean"` used to publish JSON.
func TestTypesAreReadTheSameWayInReturnsAndArgs(t *testing.T) {
	b := NewSchemaBuilder()
	for spec, want := range map[string]string{
		"boolean":    "Boolean",
		"string!":    "String!",
		"int":        "Int",
		"number":     "Float",
		"id[]":       "[ID!]!",
		"id[]!":      "[ID!]!",
		"[string]":   "[String]",
		"[string!]!": "[String!]!",
		"Boolean":    "Boolean",
	} {
		if got := formatGraphQLType(b.resolveReturnType(spec)); got != want {
			t.Errorf("returns %q publishes %s, want %s", spec, got, want)
		}
		if got := formatGraphQLType(b.resolveInputType(spec)); got != want {
			t.Errorf("an argument of type %q publishes %s, want %s", spec, got, want)
		}
	}
}
