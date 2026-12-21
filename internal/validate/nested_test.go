package validate

import (
	"context"
	"strings"
	"testing"
)

// A field can be typed by another declared type, or be a list of one. The
// validator checks what they hold against that type, and names an error by
// where it is.

func orderTypes() map[string]*TypeSchema {
	return map[string]*TypeSchema{
		"Consent": {Name: "Consent", Fields: []FieldSchema{
			{Name: "marketing", Type: "boolean", Required: true},
		}},
		"OrderItem": {Name: "OrderItem", Fields: []FieldSchema{
			{Name: "sku", Type: "string", Required: true},
			{Name: "qty", Type: "number", Required: true, Constraints: []Constraint{&MinConstraint{Min: 1}}},
		}},
		"Order": {Name: "Order", Fields: []FieldSchema{
			{Name: "consent", Type: "Consent", Required: false},
			{Name: "items", Type: "array", Items: "OrderItem", Required: true},
			{Name: "tags", Type: "array", Items: "string", Required: false},
		}},
	}
}

func validateOrder(data map[string]interface{}) *Result {
	types := orderTypes()
	v := NewTypeValidator(NewConstraintRegistry()).WithTypes(types)
	return v.Validate(context.Background(), data, types["Order"])
}

func errorsOf(r *Result) string {
	var parts []string
	for _, e := range r.Errors {
		parts = append(parts, e.Field+": "+e.Message)
	}
	return strings.Join(parts, "; ")
}

func TestAValueOfADeclaredTypeIsCheckedAgainstThatType(t *testing.T) {
	ok := validateOrder(map[string]interface{}{
		"consent": map[string]interface{}{"marketing": true},
		"items":   []interface{}{map[string]interface{}{"sku": "A", "qty": 2}},
		"tags":    []interface{}{"x", "y"},
	})
	if !ok.Valid {
		t.Fatalf("a valid order was refused: %s", errorsOf(ok))
	}

	bad := validateOrder(map[string]interface{}{
		"consent": map[string]interface{}{},
		"items": []interface{}{
			map[string]interface{}{"sku": "A", "qty": 2},
			map[string]interface{}{"qty": 0},
			"not an item",
			nil,
		},
		"tags": []interface{}{"x", 3},
	})
	got := errorsOf(bad)
	for _, want := range []string{
		"consent.marketing: field is required",
		"items[1].sku: field is required",
		"items[1].qty:",
		"items[2]: expected OrderItem",
		"items[3]: element is null",
		"tags[1]: expected string",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in: %s", want, got)
		}
	}
	if strings.Contains(got, "items[0]") {
		t.Errorf("a valid element was reported: %s", got)
	}
}

func TestANestedTypeIsNotAnUnknownType(t *testing.T) {
	// Before, any value in a field typed by another declared type was
	// refused as "unknown type", whatever it held.
	r := validateOrder(map[string]interface{}{
		"consent": map[string]interface{}{"marketing": false},
		"items":   []interface{}{},
	})
	if !r.Valid {
		t.Fatalf("refused: %s", errorsOf(r))
	}
}

func TestAnUntypedArrayStillTakesAnything(t *testing.T) {
	v := NewTypeValidator(NewConstraintRegistry())
	s := &TypeSchema{Name: "Bag", Fields: []FieldSchema{{Name: "things", Type: "array", Required: true}}}
	r := v.Validate(context.Background(), map[string]interface{}{"things": []interface{}{1, "a", nil}}, s)
	if !r.Valid {
		t.Fatalf("refused: %s", errorsOf(r))
	}
}
