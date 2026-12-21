package graphql

import (
	"fmt"
	"sort"
	"strings"

	"github.com/graphql-go/graphql"
	"github.com/matutetandil/mycel/v3/internal/validate"
)

// SDLGenerator generates GraphQL SDL from various sources.
type SDLGenerator struct {
	// parsedSchema contains types from SDL parsing.
	parsedSchema *ParsedSchema

	// hclConverter contains types from HCL conversion.
	hclConverter *HCLConverter

	// sdlConverter contains types from SDL conversion.
	sdlConverter *SDLConverter

	// queryFields are the Query type fields.
	queryFields graphql.Fields

	// mutationFields are the Mutation type fields.
	mutationFields graphql.Fields

	// subscriptionFields are the Subscription type fields.
	subscriptionFields graphql.Fields

	// federation support configuration.
	federation *FederationSupport

	// customScalars lists custom scalar names to include.
	customScalars []string

	// includeDescriptions includes field/type descriptions in SDL.
	includeDescriptions bool
}

// NewSDLGenerator creates a new SDL generator.
func NewSDLGenerator() *SDLGenerator {
	return &SDLGenerator{
		queryFields:         make(graphql.Fields),
		mutationFields:      make(graphql.Fields),
		subscriptionFields:  make(graphql.Fields),
		customScalars:       []string{},
		includeDescriptions: true,
	}
}

// GenerateFromTypeSchemas generates SDL directly from TypeSchemas.
func (g *SDLGenerator) GenerateFromTypeSchemas(schemas map[string]*validate.TypeSchema) string {
	var sb strings.Builder

	// Default scalars
	sb.WriteString("scalar JSON\n")
	sb.WriteString("scalar DateTime\n")
	sb.WriteString("scalar Date\n")
	sb.WriteString("scalar Time\n\n")

	// Sort type names for deterministic output
	typeNames := make([]string, 0, len(schemas))
	for name := range schemas {
		typeNames = append(typeNames, name)
	}
	sort.Strings(typeNames)

	// The enums the fields name: a field with an enum constraint is typed by
	// one, and the schema has to declare it.
	enumValues := map[string][]string{}
	for _, name := range typeNames {
		for _, field := range schemas[name].Fields {
			for _, constraint := range field.Constraints {
				if ec, ok := constraint.(*validate.EnumConstraint); ok {
					enumName := toPascalCase(field.Name) + "Enum"
					if _, seen := enumValues[enumName]; seen {
						continue
					}
					var values []string
					for _, v := range ec.Values {
						values = append(values, toEnumValue(v))
					}
					sort.Strings(values)
					enumValues[enumName] = values
				}
			}
		}
	}
	enumNames := make([]string, 0, len(enumValues))
	for name := range enumValues {
		enumNames = append(enumNames, name)
	}
	sort.Strings(enumNames)
	for _, name := range enumNames {
		sb.WriteString("enum " + name + " {\n")
		for _, v := range enumValues[name] {
			sb.WriteString("  " + v + "\n")
		}
		sb.WriteString("}\n\n")
	}

	// Generate type and input for each schema
	for _, name := range typeNames {
		schema := schemas[name]

		// Generate object type
		sb.WriteString(fmt.Sprintf("type %s {\n", name))
		for _, field := range schema.Fields {
			gqlType := g.mapFieldTypeToSDL(&field)
			if field.Required {
				gqlType += "!"
			}
			sb.WriteString(fmt.Sprintf("  %s: %s\n", field.Name, gqlType))
		}
		sb.WriteString("}\n\n")

		// Generate input type
		// The same input the server serves: optional fields, unless the
		// type keeps its required ones with _input_required.
		sb.WriteString(fmt.Sprintf("input %sInput {\n", name))
		for _, field := range schema.Fields {
			gqlType := inputTypeSDL(g.mapFieldTypeToSDL(&field), &field, schemas)
			if schema.InputRequired && field.Required && !field.External {
				gqlType += "!"
			}
			sb.WriteString(fmt.Sprintf("  %s: %s\n", field.Name, gqlType))
		}
		sb.WriteString("}\n\n")
	}

	return sb.String()
}

// inputTypeSDL is a field's type inside an input: a declared type, or a list
// of one, names that type's input. An input field cannot have an object
// type, and the exported input named the object.
func inputTypeSDL(output string, field *validate.FieldSchema, schemas map[string]*validate.TypeSchema) string {
	if _, ok := schemas[field.Type]; ok {
		return field.Type + "Input"
	}
	if field.Type == "array" {
		if _, ok := schemas[field.Items]; ok {
			return "[" + field.Items + "Input!]"
		}
	}
	return output
}

// mapFieldTypeToSDL maps a FieldSchema type to SDL.
func (g *SDLGenerator) mapFieldTypeToSDL(field *validate.FieldSchema) string {
	// Check for enum constraint
	for _, constraint := range field.Constraints {
		if _, ok := constraint.(*validate.EnumConstraint); ok {
			return toPascalCase(field.Name) + "Enum"
		}
	}

	// Check for format constraint
	for _, constraint := range field.Constraints {
		if fc, ok := constraint.(*validate.FormatConstraint); ok {
			switch fc.Format {
			case "email":
				return "String" // Email is typically just a String with validation
			case "url":
				return "String"
			case "uuid":
				return "ID"
			case "date":
				return "Date"
			case "datetime":
				return "DateTime"
			}
		}
	}

	// Map base types
	switch field.Type {
	case "string":
		return "String"
	case "number":
		// Check if it's an integer
		for _, constraint := range field.Constraints {
			switch constraint.(type) {
			case *validate.MinConstraint, *validate.MaxConstraint:
				return "Int" // Assume integer if has min/max
			}
		}
		return "Float"
	case "boolean":
		return "Boolean"
	case "id":
		return "ID"
	case "array":
		if field.Items != "" {
			return "[" + g.mapFieldTypeToSDL(&validate.FieldSchema{Name: field.Name, Type: field.Items}) + "!]"
		}
		return "[JSON]"
	case "object":
		return "JSON"
	default:
		return field.Type // Might be a reference to another type
	}
}
