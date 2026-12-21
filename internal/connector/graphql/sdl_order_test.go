package graphql

import (
	"context"
	"regexp"
	"strings"
	"testing"

	"github.com/matutetandil/mycel/v3/internal/validate"
)

// The schema a federated service publishes is compared as text by the router
// and by schema registries: two replicas of the same configuration, or two
// starts of one, have to say the same thing in the same words, or every
// rollout reads as a changed subgraph.

func eventsBuilder(t *testing.T) *SchemaBuilder {
	t.Helper()
	b := federatedBuilder(t)
	handler := func(context.Context, map[string]interface{}) (interface{}, error) { return nil, nil }
	if err := b.LoadHCLTypes(map[string]*validate.TypeSchema{
		"Consent": {Name: "Consent", Fields: []validate.FieldSchema{
			{Name: "marketing", Type: "boolean"},
			{Name: "analytics", Type: "boolean"},
			{Name: "given_at", Type: "string"},
		}},
		"Event": {Name: "Event", Fields: []validate.FieldSchema{
			{Name: "event_id", Type: "string"},
			{Name: "event", Type: "string"},
			{Name: "qty", Type: "number"},
			{Name: "consent", Type: "Consent"},
			{Name: "items", Type: "array"},
			{Name: "zeta", Type: "string"},
			{Name: "alpha", Type: "string"},
		}},
	}); err != nil {
		t.Fatalf("LoadHCLTypes: %v", err)
	}
	if err := b.RegisterHandlerWithArgs("Mutation.track", handler, "Event", []*ArgDef{
		{Name: "events", Type: "Event[]"},
	}); err != nil {
		t.Fatalf("register: %v", err)
	}
	return b
}

func TestThePublishedSchemaIsTheSameTextOnEveryStart(t *testing.T) {
	first := serviceSDL(t, eventsBuilder(t))
	for i := 0; i < 30; i++ {
		if got := serviceSDL(t, eventsBuilder(t)); got != first {
			t.Fatalf("the same configuration published two different schemas:\n--- first\n%s\n--- later\n%s", first, got)
		}
	}
}

func TestTypesInputsAndTheirFieldsArePublishedInNameOrder(t *testing.T) {
	sdl := serviceSDL(t, eventsBuilder(t))

	inOrder := func(block string, names ...string) {
		t.Helper()
		start := strings.Index(sdl, block+" {")
		if start < 0 {
			t.Fatalf("%s is not in the published schema:\n%s", block, sdl)
		}
		body := sdl[start : start+strings.Index(sdl[start:], "}")]
		last := -1
		for _, name := range names {
			at := strings.Index(body, "\n  "+name+":")
			if at < 0 {
				t.Fatalf("%s has no field %s:\n%s", block, name, body)
			}
			if at < last {
				t.Fatalf("%s does not list %v in that order:\n%s", block, names, body)
			}
			last = at
		}
	}
	inOrder("type Event", "alpha", "consent", "event", "event_id", "items", "qty", "zeta")
	inOrder("input EventInput", "alpha", "consent", "event", "event_id", "items", "qty", "zeta")
	inOrder("input ConsentInput", "analytics", "given_at", "marketing")

	// And the types themselves, one after another in name order.
	order := []string{"type Consent {", "type Event {", "input ConsentInput {", "input EventInput {"}
	last := -1
	for _, decl := range order {
		at := strings.Index(sdl, decl)
		if at < last {
			t.Fatalf("type declarations are not in a fixed order, want %v:\n%s", order, sdl)
		}
		last = at
	}
}

func TestAServiceWithoutQueriesPublishesNoEmptyQueryType(t *testing.T) {
	// A type with no fields is not GraphQL, and a router is free to refuse a
	// subgraph that declares one. A subgraph that only serves mutations says
	// nothing about Query, as it says nothing about an empty Subscription.
	sdl := serviceSDL(t, eventsBuilder(t))
	if strings.Contains(sdl, "type Query") {
		t.Errorf("a service with no queries publishes a Query type:\n%s", sdl)
	}
	if !strings.Contains(sdl, "type Mutation {") {
		t.Errorf("the mutation is missing:\n%s", sdl)
	}
	if _, err := ParseSDLComplete(sdl); err != nil {
		t.Fatalf("the published schema does not parse: %v\n%s", err, sdl)
	}
}

func TestEntitiesArePublishedInNameOrder(t *testing.T) {
	names := []string{"Zone", "Customer", "Order", "Address", "Product"}
	first := ""
	for i := 0; i < 30; i++ {
		b := federatedBuilder(t)
		handler := func(context.Context, map[string]interface{}) (interface{}, error) { return nil, nil }
		if err := b.RegisterHandlerWithArgs("Query.ping", handler, "", nil); err != nil {
			t.Fatalf("register: %v", err)
		}
		for _, n := range names {
			b.RegisterEntity(n, []EntityKey{{Fields: "id", Resolvable: true}}, nil)
		}
		sdl := serviceSDL(t, b)
		if first == "" {
			first = sdl
			last := -1
			for _, n := range []string{"Address", "Customer", "Order", "Product", "Zone"} {
				at := strings.Index(sdl, "type "+n+" @key")
				if at < last {
					t.Fatalf("entities are not in name order:\n%s", sdl)
				}
				last = at
			}
		} else if sdl != first {
			t.Fatalf("the same entities published two different schemas:\n%s\n---\n%s", first, sdl)
		}
	}
}

// undeclaredTypes returns every type the schema's fields and arguments name
// that it neither declares nor gets from GraphQL itself. A router composing
// the subgraph refuses a reference it cannot resolve; ParseSDLComplete does
// not look.
func undeclaredTypes(t *testing.T, sdl string) []string {
	t.Helper()
	declared := map[string]bool{"String": true, "Int": true, "Float": true, "Boolean": true, "ID": true}
	for _, m := range regexp.MustCompile(`(?m)^(?:type|input|enum|scalar|interface|union)\s+(\w+)`).FindAllStringSubmatch(sdl, -1) {
		declared[m[1]] = true
	}
	var missing []string
	inBody := false
	for _, line := range strings.Split(sdl, "\n") {
		trimmed := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "type ") || strings.HasPrefix(line, "input "):
			inBody = true
			continue
		case trimmed == "}":
			inBody = false
			continue
		}
		if !inBody {
			continue
		}
		for _, m := range regexp.MustCompile(`:\s*\[*(\w+)`).FindAllStringSubmatch(trimmed, -1) {
			if !declared[m[1]] {
				missing = append(missing, m[1])
			}
		}
	}
	return missing
}

func TestEveryTypeAFieldUsesIsDeclaredInThePublishedSchema(t *testing.T) {
	// An enum constraint and a format constraint each give a field a type of
	// its own; the schema has to declare it, or the reference resolves to
	// nothing.
	b := federatedBuilder(t)
	handler := func(context.Context, map[string]interface{}) (interface{}, error) { return nil, nil }
	if err := b.LoadHCLTypes(map[string]*validate.TypeSchema{
		"Order": {Name: "Order", Fields: []validate.FieldSchema{
			{Name: "id", Type: "string"},
			{Name: "status", Type: "string", Constraints: []validate.Constraint{&validate.EnumConstraint{Values: []string{"open", "closed", "archived"}}}},
			{Name: "email", Type: "string", Constraints: []validate.Constraint{&validate.FormatConstraint{Format: "email"}}},
			{Name: "site", Type: "string", Constraints: []validate.Constraint{&validate.FormatConstraint{Format: "url"}}},
			{Name: "ref", Type: "string", Constraints: []validate.Constraint{&validate.FormatConstraint{Format: "uuid"}}},
		}},
	}); err != nil {
		t.Fatalf("LoadHCLTypes: %v", err)
	}
	if err := b.RegisterHandlerWithArgs("Query.order", handler, "Order", nil); err != nil {
		t.Fatalf("register: %v", err)
	}
	if err := b.RegisterHandlerWithArgs("Mutation.saveOrder", handler, "Order", []*ArgDef{{Name: "order", Type: "Order"}}); err != nil {
		t.Fatalf("register: %v", err)
	}
	sdl := serviceSDL(t, b)
	if missing := undeclaredTypes(t, sdl); len(missing) > 0 {
		t.Fatalf("the published schema uses types it never declares: %v\n%s", missing, sdl)
	}
	if !strings.Contains(sdl, "enum StatusEnum {\n  ARCHIVED\n  CLOSED\n  OPEN\n}") {
		t.Errorf("the enum is not declared with its values in order:\n%s", sdl)
	}
	if _, err := ParseSDLComplete(sdl); err != nil {
		t.Fatalf("the published schema does not parse: %v\n%s", err, sdl)
	}
}
