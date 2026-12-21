package graphql

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/graphql-go/graphql"
	"github.com/graphql-go/graphql/language/ast"

	"github.com/matutetandil/mycel/v3/internal/flow"
	"github.com/matutetandil/mycel/v3/internal/graphql/analyzer"
	"github.com/matutetandil/mycel/v3/internal/graphql/pruner"
)

// contextKey is a type for context keys in this package.
type contextKey string

// RequestedFieldsKey is the context key for requested fields.
const RequestedFieldsKey contextKey = "requested_fields"

// GetRequestedFields retrieves the RequestedFields from context.
func GetRequestedFields(ctx context.Context) *analyzer.RequestedFields {
	if rf, ok := ctx.Value(RequestedFieldsKey).(*analyzer.RequestedFields); ok {
		return rf
	}
	return nil
}

// WithRequestedFields adds RequestedFields to the context.
func WithRequestedFields(ctx context.Context, rf *analyzer.RequestedFields) context.Context {
	return context.WithValue(ctx, RequestedFieldsKey, rf)
}

// ResolverOptions configures how the resolver transforms results.
type ResolverOptions struct {
	// UnwrapSingleResult unwraps single-element arrays to a single object.
	// Use when the schema expects a single object but the handler returns an array.
	UnwrapSingleResult bool

	// ReturnCreatedObject indicates this is a create mutation that should
	// return the created object instead of {id, affected}.
	ReturnCreatedObject bool
}

// CreateResolver wraps a flow handler as a GraphQL resolver function.
func CreateResolver(handler HandlerFunc) graphql.FieldResolveFn {
	return CreateResolverWithOptions(handler, ResolverOptions{})
}

// CreateOptimizedResolver creates a resolver with automatic field extraction and result pruning.
// This enables query optimization by making requested fields available to the handler
// and ensuring only requested fields are returned.
func CreateOptimizedResolver(handler HandlerFunc) graphql.FieldResolveFn {
	return CreateOptimizedResolverWithOptions(handler, ResolverOptions{})
}

// CreateOptimizedResolverWithOptions creates an optimized resolver with custom options.
func CreateOptimizedResolverWithOptions(handler HandlerFunc, opts ResolverOptions) graphql.FieldResolveFn {
	return func(p graphql.ResolveParams) (interface{}, error) {
		// Extract requested fields from GraphQL AST
		fields := analyzer.ExtractFields(p)

		// Add requested fields to context for use in flow execution
		ctx := p.Context
		if ctx == nil {
			ctx = context.Background()
		}
		ctx = WithRequestedFields(ctx, fields)

		// Build input from GraphQL arguments
		input := MapArgsToInput(p)

		// Add requested fields info to input for use in transforms/steps
		input["__requested_fields"] = fields.ListFlat()
		input["__requested_top_fields"] = fields.List()
		// The ones that name a column: a field with a selection inside it is
		// another entity, and asking a database for it is asking for a column
		// that does not exist.
		input["__requested_columns"] = fields.Leaves()

		thunk := startResolution(ctx, p, input, handler)

		return func() (interface{}, error) {
			result, err := thunk()
			// Fire deferred on_drop closure (no-op on success).
			flow.FireDropAspect(ctx, result)
			if err != nil {
				return nil, err
			}

			// Convert result to GraphQL-compatible format
			converted := MapResultToGraphQL(result)

			// Apply options
			if opts.UnwrapSingleResult {
				converted = unwrapSingleResult(converted)
			} else if !isListType(p.Info.ReturnType) {
				// Smart unwrap if not explicitly disabled
				converted = unwrapSingleResult(converted)
			}

			// Shape the answer to the declared type before pruning: a list
			// field answered as {items: [...]} would lose `items` to a pruner
			// that only knows the fields of an Item.
			converted, err = shapeForReturnType(p, converted)
			if err != nil {
				return nil, err
			}

			// Prune result to only include requested fields
			converted = pruner.Prune(converted, fields)

			return asReturnType(p, converted), nil
		}, nil
	}
}

// CreateResolverWithOptions wraps a flow handler with custom options.
func CreateResolverWithOptions(handler HandlerFunc, opts ResolverOptions) graphql.FieldResolveFn {
	return func(p graphql.ResolveParams) (interface{}, error) {
		// Build input from GraphQL arguments
		input := MapArgsToInput(p)

		ctx := p.Context
		if ctx == nil {
			ctx = context.Background()
		}

		thunk := startResolution(ctx, p, input, handler)

		return func() (interface{}, error) {
			result, err := thunk()
			// Fire deferred on_drop closure (no-op on success).
			flow.FireDropAspect(ctx, result)
			if err != nil {
				return nil, err
			}

			// Convert result to GraphQL-compatible format
			converted := MapResultToGraphQL(result)

			// Apply options
			if opts.UnwrapSingleResult {
				converted = unwrapSingleResult(converted)
			}

			converted, err = shapeForReturnType(p, converted)
			if err != nil {
				return nil, err
			}

			return asReturnType(p, converted), nil
		}, nil
	}
}

// CreateSmartResolver creates a resolver that automatically detects whether
// to unwrap results based on the GraphQL return type.
// It also includes field extraction and result pruning for query optimization.
func CreateSmartResolver(handler HandlerFunc) graphql.FieldResolveFn {
	return func(p graphql.ResolveParams) (interface{}, error) {
		// Extract requested fields from GraphQL AST for optimization
		fields := analyzer.ExtractFields(p)

		// Add requested fields to context for use in flow execution
		ctx := p.Context
		if ctx == nil {
			ctx = context.Background()
		}
		ctx = WithRequestedFields(ctx, fields)

		// Build input from GraphQL arguments
		input := MapArgsToInput(p)

		// Add requested fields info to input for use in transforms/steps
		input["__requested_fields"] = fields.ListFlat()
		input["__requested_top_fields"] = fields.List()
		// The ones that name a column: a field with a selection inside it is
		// another entity, and asking a database for it is asking for a column
		// that does not exist.
		input["__requested_columns"] = fields.Leaves()

		// Start the work and hand back a thunk. Every sibling registers before
		// any of them is asked for its value, so the flows overlap instead of
		// queueing, and two fields asking for the same thing share one run.
		thunk := startResolution(ctx, p, input, handler)

		// The value is completed later, so the shaping happens there too.
		return func() (interface{}, error) {
			result, err := thunk()
			// Fire deferred on_drop closure (no-op on success).
			flow.FireDropAspect(ctx, result)
			if err != nil {
				return nil, err
			}

			// Convert result to GraphQL-compatible format
			converted := MapResultToGraphQL(result)

			// Check if return type expects a single object (not a list)
			if !isListType(p.Info.ReturnType) {
				converted = unwrapSingleResult(converted)
			}

			// Shape the answer to the declared type before pruning: a list
			// field answered as {items: [...]} would lose `items` to a pruner
			// that only knows the fields of an Item.
			converted, err = shapeForReturnType(p, converted)
			if err != nil {
				return nil, err
			}

			// Prune result to only include requested fields (safety net)
			converted = pruner.Prune(converted, fields)

			return asReturnType(p, converted), nil
		}, nil
	}
}

// unwrapSingleResult extracts the first element from a single-element array.
func unwrapSingleResult(result interface{}) interface{} {
	switch v := result.(type) {
	case []map[string]interface{}:
		if len(v) == 1 {
			return v[0]
		}
		if len(v) == 0 {
			return nil
		}
		return v
	case []interface{}:
		if len(v) == 1 {
			return v[0]
		}
		if len(v) == 0 {
			return nil
		}
		return v
	default:
		return result
	}
}

// isListType checks if a GraphQL type is a list type.
func isListType(t graphql.Type) bool {
	// Unwrap NonNull wrapper
	if nonNull, ok := t.(*graphql.NonNull); ok {
		t = nonNull.OfType
	}

	// Check if it's a List
	_, isList := t.(*graphql.List)
	return isList
}

// MapArgsToInput converts GraphQL resolver params to a flow input map.
func MapArgsToInput(p graphql.ResolveParams) map[string]interface{} {
	input := make(map[string]interface{})

	// Copy all GraphQL arguments to input
	for key, value := range p.Args {
		// Handle the special "input" argument that may contain nested data
		if key == "input" {
			if inputMap, ok := value.(map[string]interface{}); ok {
				// Flatten input argument into the main input map
				for k, v := range inputMap {
					input[k] = v
				}
				continue
			}
		}
		input[key] = value
	}

	// Add parent value if available (for nested resolvers)
	if p.Source != nil {
		if sourceMap, ok := p.Source.(map[string]interface{}); ok {
			// Don't overwrite existing args with parent data
			for key, value := range sourceMap {
				if _, exists := input[key]; !exists {
					input["parent_"+key] = value
				}
			}
		}
	}

	// Add context variables if available (only scalar values — complex types
	// like maps are already resolved and flattened from Args above; re-adding
	// them would produce nested maps that break SQL serialization).
	if p.Info.VariableValues != nil {
		for key, value := range p.Info.VariableValues {
			if _, exists := input[key]; !exists {
				// Skip complex types (maps, slices) that are already handled via Args
				switch value.(type) {
				case map[string]interface{}, []interface{}:
					continue
				}
				input[key] = value
			}
		}
	}

	// The HTTP request's headers, as a REST flow gets them. Written last, so
	// neither an argument nor a variable named "headers" can stand in for
	// them.
	if headers := inboundHeadersFrom(p.Context); headers != nil {
		input["headers"] = headers
	}

	return input
}

type inboundHeadersKey struct{}

// withInboundHeaders carries the request's headers to the resolvers.
func withInboundHeaders(ctx context.Context, headers map[string]interface{}) context.Context {
	return context.WithValue(ctx, inboundHeadersKey{}, headers)
}

// inboundHeadersFrom returns the request's headers, or nil outside an HTTP
// request (a subscription event, a direct call). Each resolver gets its own
// copy, so a flow that changes its input cannot change a sibling's.
func inboundHeadersFrom(ctx context.Context) map[string]interface{} {
	if ctx == nil {
		return nil
	}
	headers, ok := ctx.Value(inboundHeadersKey{}).(map[string]interface{})
	if !ok {
		return nil
	}
	out := make(map[string]interface{}, len(headers))
	for k, v := range headers {
		out[k] = v
	}
	return out
}

// MapResultToGraphQL converts a flow result to GraphQL-compatible format.
// It also converts snake_case keys to camelCase for GraphQL compatibility.
func MapResultToGraphQL(result interface{}) interface{} {
	if result == nil {
		return nil
	}

	switch v := result.(type) {
	case []map[string]interface{}:
		// Array of objects - convert each map's keys to camelCase
		converted := make([]map[string]interface{}, len(v))
		for i, row := range v {
			converted[i] = convertKeysToCamelCase(row)
		}
		return converted
	case map[string]interface{}:
		// Single object - convert keys to camelCase
		return convertKeysToCamelCase(v)
	case []interface{}:
		// Generic array - check if elements are maps
		converted := make([]interface{}, len(v))
		for i, item := range v {
			if m, ok := item.(map[string]interface{}); ok {
				converted[i] = convertKeysToCamelCase(m)
			} else {
				converted[i] = item
			}
		}
		return converted
	default:
		// Wrap primitive values
		return result
	}
}

// convertKeysToCamelCase offers every snake_case key under its camelCase
// spelling as well, which is what a GraphQL schema usually calls it.
//
// Both spellings, not one. Renaming the key outright meant a field declared
// the way the database spells it — `created_at: String`, which is perfectly
// legal GraphQL and what someone mirroring their columns writes — resolved to
// null, because the only key left in the row was `createdAt`. Nothing failed;
// the field was simply empty. A field reads the one key it is named with, so
// carrying both costs nothing and answers either.
func convertKeysToCamelCase(m map[string]interface{}) map[string]interface{} {
	result := make(map[string]interface{}, len(m))

	convert := func(value interface{}) interface{} {
		if nestedMap, ok := value.(map[string]interface{}); ok {
			return convertKeysToCamelCase(nestedMap)
		}
		if nestedSlice, ok := value.([]map[string]interface{}); ok {
			converted := make([]map[string]interface{}, len(nestedSlice))
			for i, item := range nestedSlice {
				converted[i] = convertKeysToCamelCase(item)
			}
			return converted
		}
		return value
	}

	for key, value := range m {
		result[key] = convert(value)
	}

	// The camelCase spellings go in afterwards so that a key the row already
	// holds under that name is never overwritten by a converted one.
	for key, value := range m {
		camelKey := snakeToCamel(key)
		if camelKey == key {
			continue
		}
		if _, taken := m[camelKey]; taken {
			continue
		}
		result[camelKey] = convert(value)
	}

	return result
}

// snakeToCamel converts a snake_case string to camelCase.
// Examples: "external_id" -> "externalId", "created_at" -> "createdAt"
func snakeToCamel(s string) string {
	// If no underscore, return as-is
	if !containsUnderscore(s) {
		return s
	}

	result := make([]byte, 0, len(s))
	capitalizeNext := false

	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '_' {
			capitalizeNext = true
			continue
		}
		if capitalizeNext && c >= 'a' && c <= 'z' {
			result = append(result, c-32) // to uppercase
			capitalizeNext = false
		} else {
			result = append(result, c)
			capitalizeNext = false
		}
	}

	return string(result)
}

// containsUnderscore checks if a string contains an underscore.
func containsUnderscore(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == '_' {
			return true
		}
	}
	return false
}

// ExtractSelectionFields extracts the requested field names from a GraphQL query.
// This can be used to optimize database queries to only fetch requested fields.
func ExtractSelectionFields(p graphql.ResolveParams) []string {
	fields := make([]string, 0)

	// Get the selection set from the resolve info
	for _, selection := range p.Info.FieldASTs {
		if selection.SelectionSet != nil {
			for _, sel := range selection.SelectionSet.Selections {
				if field, ok := sel.(*ast.Field); ok {
					fields = append(fields, field.Name.Value)
				}
			}
		}
	}

	return fields
}

// BuildErrorResponse creates a GraphQL error response.
func BuildErrorResponse(err error) *GraphQLResponse {
	return &GraphQLResponse{
		Errors: []GraphQLError{
			{
				Message: err.Error(),
			},
		},
	}
}

// BuildDataResponse creates a GraphQL data response.
func BuildDataResponse(data interface{}) *GraphQLResponse {
	return &GraphQLResponse{
		Data: data,
	}
}

// shapeForReturnType gives a flow's answer the shape the field declares.
//
// A flow answers with whatever its last stage produced: a transform produces
// a map, a step with one row is flattened to that row, a step with none is
// null. None of that is wrong for the flow, and all of it was wrong for a
// field declared as a list or as a scalar. A list field handed a map failed
// with `internal error`, and a bare step served it correctly only when it
// happened to return two or more rows — a listing that legitimately matched
// one or zero rows was an error. A scalar field handed a map was stringified
// by the coercion as `map[value:hello]`, HTTP 200, nothing in the log, so the
// wrong value shipped.
//
// The declaration is the contract, so the answer is read against it:
//
//   - A list field answered with a map holding exactly one key whose value is
//     a list is answered with that list — `transform { items = "..." }`. A
//     single object (a flattened one-row step) is wrapped, and null is an
//     empty list.
//   - A built-in scalar or enum field answered with a map holding exactly one
//     key is answered with that key's value — `transform { value = "..." }`.
//     A map with several keys is an error that names the field, since no one
//     of them can be the value. A JSON or custom scalar is left alone: for
//     those an object is the value.
//
// Boolean keeps its own rule, in asReturnType: a write answers with whether
// it happened, which is a count, not a key.
func shapeForReturnType(p graphql.ResolveParams, converted interface{}) (interface{}, error) {
	if p.Info.ReturnType == nil {
		return converted, nil
	}
	named := graphql.GetNullable(p.Info.ReturnType)

	if _, isList := named.(*graphql.List); isList {
		switch value := converted.(type) {
		case nil:
			return []interface{}{}, nil
		case map[string]interface{}:
			if len(value) == 1 {
				for _, only := range value {
					if isSlice(only) {
						return MapResultToGraphQL(only), nil
					}
				}
			}
			return []interface{}{value}, nil
		}
		return converted, nil
	}

	if !isSingleValued(named) {
		return converted, nil
	}
	value, isMap := converted.(map[string]interface{})
	if !isMap {
		return converted, nil
	}
	if len(value) == 1 {
		for _, only := range value {
			return only, nil
		}
	}
	keys := make([]string, 0, len(value))
	for key := range value {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return nil, fmt.Errorf("field %q is declared %s but the flow answered with an object of %d fields (%s); a scalar field is answered by an object with exactly one field, or by the value itself",
		p.Info.FieldName, p.Info.ReturnType.String(), len(value), strings.Join(keys, ", "))
}

// isSingleValued reports whether a field of the type holds one value, so that
// an object answering it can only mean "the value is inside". Boolean is left
// to asReturnType; JSON and custom scalars accept an object as their value.
func isSingleValued(named graphql.Nullable) bool {
	switch t := named.(type) {
	case *graphql.Enum:
		return true
	case *graphql.Scalar:
		switch t.Name() {
		case "String", "Int", "Float", "ID", "DateTime", "Date", "Time":
			return true
		}
	}
	return false
}

func isSlice(value interface{}) bool {
	switch value.(type) {
	case []interface{}, []map[string]interface{}, []string:
		return true
	}
	return false
}

// asReturnType answers a Boolean field with whether the write happened.
//
// A mutation declared `deleteUser(id: ID!): Boolean!` is answered by a flow
// whose result is `{"affected": 1}`, and nothing turned that into a boolean:
// graphql-go coerced the map and the client was told `false` for a row that had
// just been deleted. A caller checking the answer retries, or reports a failure
// that did not happen.
func asReturnType(p graphql.ResolveParams, converted interface{}) interface{} {
	if p.Info.ReturnType == nil {
		return converted
	}
	named := graphql.GetNullable(p.Info.ReturnType)
	if scalar, ok := named.(*graphql.Scalar); !ok || scalar.Name() != "Boolean" {
		return converted
	}

	switch value := converted.(type) {
	case bool:
		return value
	case map[string]interface{}:
		if affected, present := value["affected"]; present {
			return affectedCount(affected) > 0
		}
		// A write that answered with the record rather than a count still
		// happened.
		return len(value) > 0
	case nil:
		return false
	}
	return converted
}

func affectedCount(value interface{}) int64 {
	switch n := value.(type) {
	case int:
		return int64(n)
	case int32:
		return int64(n)
	case int64:
		return n
	case float64:
		return int64(n)
	}
	return 0
}
