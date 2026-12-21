package graphql

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/graphql-go/graphql"
	"github.com/matutetandil/mycel/v3/internal/connector"
	"github.com/matutetandil/mycel/v3/internal/validate"
)

// SchemaMode defines how the schema is built.
type SchemaMode string

const (
	// SchemaModeAuto automatically detects based on what's loaded.
	SchemaModeAuto SchemaMode = "auto"

	// SchemaModeSDL builds schema from SDL file (schema-first).
	SchemaModeSDL SchemaMode = "sdl"

	// SchemaModeHCL builds schema from HCL types (HCL-first).
	SchemaModeHCL SchemaMode = "hcl"

	// SchemaModeHybrid combines SDL and HCL types.
	SchemaModeHybrid SchemaMode = "hybrid"

	// SchemaModeDynamic creates fields dynamically as handlers register.
	SchemaModeDynamic SchemaMode = "dynamic"
)

// SchemaBuilder builds GraphQL schemas from SDL files, HCL types, or dynamically.
type SchemaBuilder struct {
	mu sync.RWMutex

	// mode determines how the schema is built.
	mode SchemaMode

	// Dynamic mode fields
	queryFields        graphql.Fields
	mutationFields     graphql.Fields
	subscriptionFields graphql.Fields
	types              map[string]*graphql.Object

	// PubSub for subscription field resolvers
	pubsub *PubSub

	// subscriptionFilters stores CEL filter expressions per subscription field
	subscriptionFilters map[string]string

	// Schema-first mode fields
	parsedSchema *ParsedSchema
	sdlConverter *SDLConverter

	// HCL-first mode fields
	hclConverter *HCLConverter

	// Handlers map "Type.field" to their handlers
	handlers map[string]HandlerFunc

	// Federation support
	federation *FederationSupport

	// Raw SDL for reference
	rawSDL string
}

// NewSchemaBuilder creates a new schema builder.
func NewSchemaBuilder() *SchemaBuilder {
	return &SchemaBuilder{
		mode:                SchemaModeAuto,
		queryFields:         make(graphql.Fields),
		mutationFields:      make(graphql.Fields),
		subscriptionFields:  make(graphql.Fields),
		types:               make(map[string]*graphql.Object),
		handlers:            make(map[string]HandlerFunc),
		pubsub:              NewPubSub(),
		subscriptionFilters: make(map[string]string),
	}
}

// SetMode sets the schema building mode.
func (b *SchemaBuilder) SetMode(mode SchemaMode) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.mode = mode
}

// GetMode returns the current schema mode.
func (b *SchemaBuilder) GetMode() SchemaMode {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.mode
}

// LoadSDL loads and parses a GraphQL SDL file.
// This enables schema-first mode where types are defined in SDL.
func (b *SchemaBuilder) LoadSDL(path string) error {
	content, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("failed to read SDL file: %w", err)
	}

	return b.ParseSDL(string(content))
}

// ParseSDL parses GraphQL SDL and builds types from it.
// After parsing, fields defined in SDL will use proper types.
func (b *SchemaBuilder) ParseSDL(sdl string) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	// Use the new AST parser
	parsed, err := ParseSDLComplete(sdl)
	if err != nil {
		return fmt.Errorf("failed to parse SDL: %w", err)
	}

	b.parsedSchema = parsed
	b.rawSDL = sdl

	// Convert to graphql-go types
	b.sdlConverter = NewSDLConverter()
	if err := b.sdlConverter.Convert(parsed); err != nil {
		return fmt.Errorf("failed to convert SDL: %w", err)
	}

	// Store converted types
	for name, gqlType := range b.sdlConverter.AllTypes() {
		b.types[name] = gqlType
	}

	// Create Query fields from SDL with proper types (but no resolvers yet)
	if parsed.Query != nil {
		for fieldName, fieldDef := range parsed.Query.Fields {
			b.queryFields[fieldName] = b.createFieldFromParsed("Query", fieldName, fieldDef)
		}
	}

	// Create Mutation fields from SDL with proper types (but no resolvers yet)
	if parsed.Mutation != nil {
		for fieldName, fieldDef := range parsed.Mutation.Fields {
			b.mutationFields[fieldName] = b.createFieldFromParsed("Mutation", fieldName, fieldDef)
		}
	}

	// Create Subscription fields from SDL with proper types (but no resolvers
	// yet). Nothing read the Subscription type a schema declares: the field a
	// flow registered was built from scratch and stored over it, so a field
	// declared to return an object arrived as JSON — `subscription {
	// orderPlaced { id } }` was refused for selecting subfields on a scalar —
	// and the arguments it declared were gone, while `_service { sdl }` went
	// on publishing the declaration. The published contract and the running
	// schema disagreed.
	if parsed.Subscription != nil {
		for fieldName, fieldDef := range parsed.Subscription.Fields {
			b.subscriptionFields[fieldName] = b.createFieldFromParsed("Subscription", fieldName, fieldDef)
		}
	}

	// Set mode to SDL if not already set
	if b.mode == SchemaModeAuto {
		b.mode = SchemaModeSDL
	}

	return nil
}

// LoadHCLTypes loads type schemas from HCL and converts them to GraphQL types.
// This enables HCL-first mode where types are defined in HCL configuration.
func (b *SchemaBuilder) LoadHCLTypes(types map[string]*validate.TypeSchema) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	if len(types) == 0 {
		return nil
	}

	// Create HCL converter if not exists
	if b.hclConverter == nil {
		b.hclConverter = NewHCLConverter()
	}

	// Load type schemas
	b.hclConverter.LoadTypeSchemas(types)

	// Convert to GraphQL types
	if err := b.hclConverter.Convert(); err != nil {
		return fmt.Errorf("failed to convert HCL types: %w", err)
	}

	// Store converted types
	for name, gqlType := range b.hclConverter.AllTypes() {
		b.types[name] = gqlType
	}

	// Set mode to HCL if not already set to SDL
	if b.mode == SchemaModeAuto {
		b.mode = SchemaModeHCL
	} else if b.mode == SchemaModeSDL {
		b.mode = SchemaModeHybrid
	}

	return nil
}

// GetHCLConverter returns the HCL converter.
func (b *SchemaBuilder) GetHCLConverter() *HCLConverter {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.hclConverter
}

// createFieldFromParsed creates a graphql.Field from a ParsedField definition.
func (b *SchemaBuilder) createFieldFromParsed(typeName, fieldName string, def *ParsedField) *graphql.Field {
	field := &graphql.Field{
		Description: def.Description,
	}

	// Resolve the return type
	if b.sdlConverter != nil {
		field.Type = b.sdlConverter.resolveOutputType(def.Type)
	} else {
		// Fallback to JSON if no converter
		field.Type = JSONScalar
	}

	// Set deprecation if present
	if def.DeprecationReason != "" {
		field.DeprecationReason = def.DeprecationReason
	}

	// Convert arguments
	if len(def.Args) > 0 {
		field.Args = graphql.FieldConfigArgument{}
		for argName, argDef := range def.Args {
			var argType graphql.Input = graphql.String // Default
			if b.sdlConverter != nil {
				argType = b.sdlConverter.resolveInputType(argDef.Type)
			}
			field.Args[argName] = &graphql.ArgumentConfig{
				Type:         argType,
				Description:  argDef.Description,
				DefaultValue: argDef.DefaultValue,
			}
		}
	}

	// Set a default resolver that returns an error (will be overwritten when handler registers)
	operation := fmt.Sprintf("%s.%s", typeName, fieldName)
	field.Resolve = func(p graphql.ResolveParams) (interface{}, error) {
		return nil, fmt.Errorf("no handler registered for %s", operation)
	}

	return field
}

// RegisterHandler registers a handler for a GraphQL operation.
// In SDL mode, this connects a handler to an existing field and uses smart resolving.
// In dynamic mode, this creates the field with generic JSON types.
func (b *SchemaBuilder) RegisterHandler(operation string, handler HandlerFunc) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	parts := strings.SplitN(operation, ".", 2)
	if len(parts) != 2 {
		return fmt.Errorf("invalid operation format: %s (expected Type.field)", operation)
	}

	typeName := parts[0]
	fieldName := parts[1]

	// Fan-out: if a handler already exists for this operation, chain them
	if existing, ok := b.handlers[operation]; ok {
		b.handlers[operation] = HandlerFunc(connector.ChainRequestResponse(
			connector.HandlerFunc(existing),
			connector.HandlerFunc(handler),
			nil,
		))
		return nil // Field already registered
	}

	// Store the handler
	b.handlers[operation] = handler

	// Handle subscription fields separately
	if strings.ToLower(typeName) == "subscription" {
		return b.registerSubscriptionField(fieldName, handler, "", nil)
	}

	// Check if we're in SDL mode and the field already exists
	var fields graphql.Fields
	switch strings.ToLower(typeName) {
	case "query":
		fields = b.queryFields
	case "mutation":
		fields = b.mutationFields
	default:
		return fmt.Errorf("unsupported type: %s (expected Query, Mutation, or Subscription)", typeName)
	}

	// If field already exists (from SDL), use smart resolver that auto-detects return type
	if existingField, exists := fields[fieldName]; exists {
		// Use smart resolver that automatically unwraps single results for non-list types
		existingField.Resolve = CreateSmartResolver(handler)
		return nil
	}

	// Field doesn't exist - create it dynamically (dynamic mode)
	// Use basic resolver since we don't have type info
	resolver := CreateResolver(handler)

	var returnType graphql.Output
	switch strings.ToLower(typeName) {
	case "query":
		returnType = graphql.NewList(JSONScalar)
	case "mutation":
		returnType = JSONScalar
	}

	field := &graphql.Field{
		Type:        returnType,
		Description: fmt.Sprintf("Handler for %s", operation),
		Args: graphql.FieldConfigArgument{
			"input": &graphql.ArgumentConfig{
				Type:        JSONScalar,
				Description: "Input arguments as JSON",
			},
		},
		Resolve: resolver,
	}

	fields[fieldName] = field

	// Update mode if needed
	if b.mode == SchemaModeAuto && b.parsedSchema == nil {
		b.mode = SchemaModeDynamic
	}

	return nil
}

// ArgDef defines an argument for a GraphQL field.
type ArgDef struct {
	Name        string
	Type        string // string, number, boolean, id, or custom type name
	Required    bool
	Default     interface{}
	Description string
}

// RegisterHandlerWithReturnType registers a handler with a specific return type.
// Use this when the return type is defined in HCL types.
func (b *SchemaBuilder) RegisterHandlerWithReturnType(operation string, handler HandlerFunc, returnType string) error {
	return b.RegisterHandlerWithArgs(operation, handler, returnType, nil)
}

// RegisterHandlerWithArgs registers a handler with return type and typed arguments.
// If args is nil or empty, falls back to generic JSON input argument.
func (b *SchemaBuilder) RegisterHandlerWithArgs(operation string, handler HandlerFunc, returnType string, args []*ArgDef) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	parts := strings.SplitN(operation, ".", 2)
	if len(parts) != 2 {
		return fmt.Errorf("invalid operation format: %s (expected Type.field)", operation)
	}

	typeName := parts[0]
	fieldName := parts[1]

	// Fan-out: if a handler already exists for this operation, chain them
	if existing, ok := b.handlers[operation]; ok {
		b.handlers[operation] = HandlerFunc(connector.ChainRequestResponse(
			connector.HandlerFunc(existing),
			connector.HandlerFunc(handler),
			nil,
		))
		return nil // Field already registered
	}

	b.handlers[operation] = handler

	// Handle subscription fields separately
	if strings.ToLower(typeName) == "subscription" {
		return b.registerSubscriptionField(fieldName, handler, returnType, args)
	}

	// Use smart resolver to automatically unwrap single results for non-list types
	resolver := CreateSmartResolver(handler)

	// Resolve the return type
	gqlType := b.resolveReturnType(returnType)

	// A field the schema file declares keeps the arguments it declares: the
	// arguments inferred from the flow (or declared in its args block, which
	// validate refuses there) used to replace them, so the running field took
	// different arguments from the ones `_service { sdl }` published. The
	// flow's returns still decides the type, as it does for a subscription.
	if declared := b.declaredField(typeName, fieldName); declared != nil {
		declared.Type = gqlType
		declared.Resolve = resolver
		return nil
	}

	// Build arguments
	gqlArgs := b.buildArgs(args)

	field := &graphql.Field{
		Type:        gqlType,
		Description: fmt.Sprintf("Handler for %s", operation),
		Args:        gqlArgs,
		Resolve:     resolver,
	}

	switch strings.ToLower(typeName) {
	case "query":
		b.queryFields[fieldName] = field
	case "mutation":
		b.mutationFields[fieldName] = field
	default:
		return fmt.Errorf("unsupported type: %s", typeName)
	}

	return nil
}

// declaredField returns the Query or Mutation field the schema file declared,
// or nil. A field registered by an earlier flow never reaches here: that case
// is a fan-out and returns before.
func (b *SchemaBuilder) declaredField(typeName, fieldName string) *graphql.Field {
	switch strings.ToLower(typeName) {
	case "query":
		return b.queryFields[fieldName]
	case "mutation":
		return b.mutationFields[fieldName]
	}
	return nil
}

// buildArgs builds GraphQL arguments from ArgDef slice.
// If args is nil — nothing declared and nothing inferred — the field takes a
// generic JSON input; an empty, non-nil list is a field with no arguments.
func (b *SchemaBuilder) buildArgs(args []*ArgDef) graphql.FieldConfigArgument {
	if args != nil && len(args) == 0 {
		return graphql.FieldConfigArgument{}
	}
	// Default to generic JSON input if no args defined
	if len(args) == 0 {
		return graphql.FieldConfigArgument{
			"input": &graphql.ArgumentConfig{
				Type:        JSONScalar,
				Description: "Input arguments as JSON",
			},
		}
	}

	// Build typed arguments
	gqlArgs := graphql.FieldConfigArgument{}
	for _, arg := range args {
		argType := b.resolveInputType(arg.Type)
		if _, nonNull := argType.(*graphql.NonNull); arg.Required && !nonNull {
			argType = graphql.NewNonNull(argType)
		}

		gqlArgs[arg.Name] = &graphql.ArgumentConfig{
			Type:         argType,
			Description:  arg.Description,
			DefaultValue: coerceDefault(argType, arg.Default),
		}
	}

	return gqlArgs
}

// resolveInputType reads an argument's type the way resolveReturnType reads a
// field's: "Event[]" (a required list of required elements, as for returns),
// "[Event!]", "[Event]!", "Event!", or a bare name.
func (b *SchemaBuilder) resolveInputType(spec string) graphql.Input {
	spec = normalizeListShorthand(strings.TrimSpace(spec))

	if strings.HasSuffix(spec, "[]") {
		inner := b.mapArgType(strings.TrimSuffix(spec, "[]"))
		return graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(inner)))
	}
	if strings.HasPrefix(spec, "[") {
		rest := strings.TrimPrefix(spec, "[")
		listNonNull := strings.HasSuffix(rest, "]!")
		rest = strings.TrimSuffix(strings.TrimSuffix(rest, "!"), "]")
		var list graphql.Input = graphql.NewList(b.resolveInputType(rest))
		if listNonNull {
			list = graphql.NewNonNull(list)
		}
		return list
	}
	if strings.HasSuffix(spec, "!") {
		return graphql.NewNonNull(b.mapArgType(strings.TrimSuffix(spec, "!")))
	}
	return b.mapArgType(spec)
}

// normalizeListShorthand reads "Type[]!" as "Type[]": the shorthand already
// means a required list, so the extra mark changes nothing.
func normalizeListShorthand(spec string) string {
	return strings.Replace(spec, "[]!", "[]", 1)
}

// coerceDefault turns a default written in HCL into the Go value the
// argument's type expects: HCL has one number type, GraphQL tells Int from
// Float.
func coerceDefault(t graphql.Input, v interface{}) interface{} {
	if v == nil {
		return nil
	}
	if nn, ok := t.(*graphql.NonNull); ok {
		t = nn.OfType
	}
	switch t {
	case graphql.Int:
		switch n := v.(type) {
		case float64:
			return int(n)
		case int64:
			return int(n)
		}
	case graphql.Float:
		switch n := v.(type) {
		case int:
			return float64(n)
		case int64:
			return float64(n)
		}
	}
	return v
}

// mapArgType maps a type string to a GraphQL input type.
func (b *SchemaBuilder) mapArgType(typeName string) graphql.Input {
	switch strings.ToLower(typeName) {
	case "string":
		return graphql.String
	case "number", "float":
		return graphql.Float
	case "int", "integer":
		return graphql.Int
	case "boolean", "bool":
		return graphql.Boolean
	case "id":
		return graphql.ID
	case "json":
		return JSONScalar
	case "datetime":
		return DateTimeScalar
	case "date":
		return DateScalar
	case "time":
		return TimeScalar
	default:
		// Check if it's a known input type
		if b.hclConverter != nil {
			if input := b.hclConverter.GetInput(typeName + "Input"); input != nil {
				return input
			}
			if input := b.hclConverter.GetInput(typeName); input != nil {
				return input
			}
		}
		// Fallback to JSON for unknown types
		return JSONScalar
	}
}

// resolveReturnType parses a return type string and returns the graphql.Output.
// Supports formats like: "User", "User[]", "[User]", "[User!]!", "User!"
func (b *SchemaBuilder) resolveReturnType(returnType string) graphql.Output {
	returnType = normalizeListShorthand(strings.TrimSpace(returnType))

	// Check for list syntax
	isList := false
	listNonNull := false
	elementNonNull := false

	// Handle "Type[]" syntax (simple list)
	if strings.HasSuffix(returnType, "[]") {
		isList = true
		listNonNull = true
		elementNonNull = true
		returnType = strings.TrimSuffix(returnType, "[]")
	}

	// Handle "[Type!]!" syntax
	if strings.HasPrefix(returnType, "[") {
		isList = true
		// Remove outer brackets
		returnType = strings.TrimPrefix(returnType, "[")

		if strings.HasSuffix(returnType, "]!") {
			listNonNull = true
			returnType = strings.TrimSuffix(returnType, "]!")
		} else if strings.HasSuffix(returnType, "]") {
			returnType = strings.TrimSuffix(returnType, "]")
		}

		// Check for element non-null
		if strings.HasSuffix(returnType, "!") {
			elementNonNull = true
			returnType = strings.TrimSuffix(returnType, "!")
		}
	}

	// Check for non-null on base type
	baseNonNull := false
	if strings.HasSuffix(returnType, "!") {
		baseNonNull = true
		returnType = strings.TrimSuffix(returnType, "!")
	}

	// Resolve base type. The scalars are also accepted as HCL spells them —
	// `returns = "boolean"` used to be published as JSON, since only the
	// GraphQL names were recognised and anything else fell through.
	var baseType graphql.Output
	switch canonicalScalar(returnType) {
	case "ID":
		baseType = graphql.ID
	case "String":
		baseType = graphql.String
	case "Int":
		baseType = graphql.Int
	case "Float":
		baseType = graphql.Float
	case "Boolean":
		baseType = graphql.Boolean
	case "JSON":
		baseType = JSONScalar
	case "DateTime":
		baseType = DateTimeScalar
	case "Date":
		baseType = DateScalar
	case "Time":
		baseType = TimeScalar
	default:
		// Check custom types
		if t, exists := b.types[returnType]; exists {
			baseType = t
		} else if b.sdlConverter != nil {
			if t := b.sdlConverter.GetType(returnType); t != nil {
				baseType = t
			} else if e := b.sdlConverter.GetEnum(returnType); e != nil {
				baseType = e
			}
		}
		if baseType == nil {
			baseType = JSONScalar // Fallback
		}
	}

	// Apply modifiers
	if isList {
		var listType graphql.Output = baseType
		if elementNonNull {
			listType = graphql.NewNonNull(listType)
		}
		listType = graphql.NewList(listType)
		if listNonNull {
			listType = graphql.NewNonNull(listType)
		}
		return listType
	}

	if baseNonNull {
		return graphql.NewNonNull(baseType)
	}

	return baseType
}

// canonicalScalar returns the GraphQL name of a scalar written the HCL way
// (string, number, int, boolean...), and anything else unchanged.
func canonicalScalar(name string) string {
	switch strings.ToLower(name) {
	case "string":
		return "String"
	case "int", "integer":
		return "Int"
	case "float", "number":
		return "Float"
	case "boolean", "bool":
		return "Boolean"
	case "id":
		return "ID"
	case "json":
		return "JSON"
	case "datetime":
		return "DateTime"
	case "date":
		return "Date"
	case "time":
		return "Time"
	}
	return name
}

// Build creates the GraphQL schema from all registered sources.
func (b *SchemaBuilder) Build() (*graphql.Schema, error) {
	b.mu.RLock()
	defer b.mu.RUnlock()

	config := graphql.SchemaConfig{}

	// Copy query fields to avoid modifying the original
	queryFields := make(graphql.Fields)
	for k, v := range b.queryFields {
		queryFields[k] = v
	}

	// Add Federation fields if enabled
	if b.federation != nil {
		queryFields["_service"] = b.federation.CreateServiceField()
		queryFields["_entities"] = b.federation.CreateEntitiesField()

		// Generate and set the SDL
		sdl := b.generateSDL()
		b.federation.SetSDL(sdl)
	}

	// Create Query type
	if len(queryFields) > 0 {
		config.Query = graphql.NewObject(graphql.ObjectConfig{
			Name:   "Query",
			Fields: queryFields,
		})
	} else {
		config.Query = graphql.NewObject(graphql.ObjectConfig{
			Name: "Query",
			Fields: graphql.Fields{
				"_empty": &graphql.Field{
					Type: graphql.String,
					Resolve: func(p graphql.ResolveParams) (interface{}, error) {
						return nil, nil
					},
				},
			},
		})
	}

	// Create Mutation type
	if len(b.mutationFields) > 0 {
		config.Mutation = graphql.NewObject(graphql.ObjectConfig{
			Name:   "Mutation",
			Fields: b.mutationFields,
		})
	}

	// Create Subscription type
	if len(b.subscriptionFields) > 0 {
		config.Subscription = graphql.NewObject(graphql.ObjectConfig{
			Name:   "Subscription",
			Fields: b.subscriptionFields,
		})
	}

	schema, err := graphql.NewSchema(config)
	if err != nil {
		return nil, err
	}
	return &schema, nil
}

// registerSubscriptionField registers a subscription field backed by PubSub.
// The Subscribe function returns a channel that receives published data.
// The Resolve function transforms each published payload before delivery.
func (b *SchemaBuilder) registerSubscriptionField(fieldName string, handler HandlerFunc, returnType string, args []*ArgDef) error {
	// A field the SDL declares keeps what it declares — its type, its
	// arguments, its description — and only gains the two functions that make
	// it a subscription. A flow that names a return type still decides it, the
	// way it does for a query field, and a field nobody declared is JSON.
	field, declared := b.subscriptionFields[fieldName]
	if !declared {
		field = &graphql.Field{
			Description: fmt.Sprintf("Subscription for %s events", fieldName),
		}
	}
	if returnType != "" {
		field.Type = b.resolveReturnType(returnType)
	} else if field.Type == nil {
		field.Type = JSONScalar
	}
	if len(args) > 0 && !declared {
		field.Args = b.buildArgs(args)
	}

	topic := fieldName
	pubsub := b.pubsub

	// Subscribe returns a channel fed by PubSub
	field.Subscribe = func(p graphql.ResolveParams) (interface{}, error) {
		ch := pubsub.SubscribeWithFilter(topic, b.subscriberFilter(topic, p.Context))

		// Wrap in a context-aware goroutine to unsubscribe on cancel
		out := make(chan interface{}, 10)
		go func() {
			defer close(out)
			defer pubsub.Unsubscribe(topic, ch)
			for {
				select {
				case <-p.Context.Done():
					return
				case data, ok := <-ch:
					if !ok {
						return
					}
					out <- data
				}
			}
		}()

		return out, nil
	}

	// Resolve fits each published event to the field's declared type, the way
	// a query field's answer is: a scalar field fed a map would otherwise
	// reach the client as `map[value:3]`.
	field.Resolve = func(p graphql.ResolveParams) (interface{}, error) {
		return shapeForReturnType(p, p.Source)
	}

	b.subscriptionFields[fieldName] = field
	return nil
}

// SetSubscriptionFilter sets a CEL filter expression for a subscription field.
// The filter is evaluated for each subscriber when data is published.
// Available variables: input (published data), context.auth (subscriber's connection params).
func (b *SchemaBuilder) SetSubscriptionFilter(fieldName string, filter string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.subscriptionFilters[fieldName] = filter
}

// GetPubSub returns the PubSub instance for publishing subscription events.
func (b *SchemaBuilder) GetPubSub() *PubSub {
	return b.pubsub
}

// EnableFederation enables Federation support.
func (b *SchemaBuilder) EnableFederation(version int) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if version == 0 {
		version = 2
	}
	b.federation = NewFederationSupport(version)
}

// IsFederationEnabled returns true if Federation is enabled.
func (b *SchemaBuilder) IsFederationEnabled() bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.federation != nil
}

// GetFederation returns the Federation support instance.
func (b *SchemaBuilder) GetFederation() *FederationSupport {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.federation
}

// RegisterEntity registers a federated entity type.
func (b *SchemaBuilder) RegisterEntity(typeName string, keys []EntityKey, resolver EntityResolver) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.federation == nil {
		return
	}

	gqlType := b.getOrCreateEntityType(typeName)
	b.federation.RegisterEntity(typeName, keys, resolver, gqlType)
}

// getOrCreateEntityType gets or creates a GraphQL type for an entity.
func (b *SchemaBuilder) getOrCreateEntityType(typeName string) *graphql.Object {
	// First check if we have it from SDL
	if t, exists := b.types[typeName]; exists {
		return t
	}

	// Check SDL converter
	if b.sdlConverter != nil {
		if t := b.sdlConverter.GetType(typeName); t != nil {
			b.types[typeName] = t
			return t
		}
	}

	// Create a generic type
	t := graphql.NewObject(graphql.ObjectConfig{
		Name: typeName,
		Fields: graphql.Fields{
			"_json": &graphql.Field{
				Type:        JSONScalar,
				Description: "Entity data as JSON",
				Resolve: func(p graphql.ResolveParams) (interface{}, error) {
					return p.Source, nil
				},
			},
		},
	})

	b.types[typeName] = t
	return t
}

// RegisterType registers a custom GraphQL object type.
func (b *SchemaBuilder) RegisterType(name string, gqlType *graphql.Object) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.types[name] = gqlType
}

// GetType returns a registered type by name.
func (b *SchemaBuilder) GetType(name string) *graphql.Object {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.types[name]
}

// GetParsedSchema returns the parsed SDL schema.
func (b *SchemaBuilder) GetParsedSchema() *ParsedSchema {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.parsedSchema
}

// GetSDLConverter returns the SDL converter.
func (b *SchemaBuilder) GetSDLConverter() *SDLConverter {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.sdlConverter
}

// SetRawSDL sets the raw SDL string.
func (b *SchemaBuilder) SetRawSDL(sdl string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.rawSDL = sdl
}

// GetRawSDL returns the raw SDL string.
func (b *SchemaBuilder) GetRawSDL() string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.rawSDL
}

// UpdateResolver updates the resolver for an existing field.
func (b *SchemaBuilder) UpdateResolver(operation string, handler HandlerFunc) {
	b.mu.Lock()
	defer b.mu.Unlock()

	parts := strings.SplitN(operation, ".", 2)
	if len(parts) != 2 {
		return
	}

	typeName := parts[0]
	fieldName := parts[1]
	b.handlers[operation] = handler

	var fields graphql.Fields
	switch strings.ToLower(typeName) {
	case "query":
		fields = b.queryFields
	case "mutation":
		fields = b.mutationFields
	default:
		return
	}

	if field, ok := fields[fieldName]; ok {
		field.Resolve = CreateResolver(handler)
	}
}

// HasField checks if a field exists.
func (b *SchemaBuilder) HasField(operation string) bool {
	b.mu.RLock()
	defer b.mu.RUnlock()

	parts := strings.SplitN(operation, ".", 2)
	if len(parts) != 2 {
		return false
	}

	typeName := parts[0]
	fieldName := parts[1]

	switch strings.ToLower(typeName) {
	case "query":
		_, exists := b.queryFields[fieldName]
		return exists
	case "mutation":
		_, exists := b.mutationFields[fieldName]
		return exists
	case "subscription":
		_, exists := b.subscriptionFields[fieldName]
		return exists
	}

	return false
}

// generateSDL generates the SDL a federated service publishes through
// `_service { sdl }`. It is printed from the schema the service serves — the
// root fields and every type they or an entity reach, by identity — so the
// contract a router composes is the one the server answers:
//
//   - a declared type is printed with its own fields and its federation
//     directives (`_key`, `_shareable`, `external`, `requires`, …), entities
//     included;
//   - with a schema file, the file is published as written, followed by what
//     the service serves beyond it: root fields the file does not declare
//     (as `extend type Query { … }` when the file has that root) and the
//     types only they use;
//   - everything in name order, so the text is the same on every start, and
//     a root type with no fields is left out, as GraphQL requires.
func (b *SchemaBuilder) generateSDL() string {
	var sb strings.Builder

	// Add Federation directives if enabled
	if b.federation != nil {
		sb.WriteString(GetFederationDirectives(b.federation.version))
		sb.WriteString("\n")
	}

	// What the schema file already says, if there is one: its root fields
	// and its named types are published as written, not again.
	declared := map[string]bool{}
	declaredRoot := map[string]map[string]bool{}
	fileHasRoot := map[string]bool{}
	if b.rawSDL != "" {
		sb.WriteString(strings.TrimRight(b.rawSDL, "\n") + "\n\n")
		if p := b.parsedSchema; p != nil {
			for name := range p.Types {
				declared[name] = true
			}
			for name := range p.Enums {
				declared[name] = true
			}
			for name := range p.Inputs {
				declared[name] = true
			}
			for name := range p.Interfaces {
				declared[name] = true
			}
			for name := range p.Unions {
				declared[name] = true
			}
			for _, name := range p.Scalars {
				declared[name] = true
			}
			for root, typ := range map[string]*ParsedType{"Query": p.Query, "Mutation": p.Mutation, "Subscription": p.Subscription} {
				if typ == nil {
					continue
				}
				fileHasRoot[root] = true
				declared[root] = true
				declaredRoot[root] = map[string]bool{}
				for field := range typ.Fields {
					declaredRoot[root][field] = true
				}
			}
		}
	}

	// The root fields to print: in name order, without the two the
	// federation protocol adds, and without what the file declares.
	var starts []graphql.Type
	writeRoot := func(name string, fields graphql.Fields) {
		var names []string
		for _, fieldName := range sortedFieldNames(fields, "_service", "_entities") {
			if !declaredRoot[name][fieldName] {
				names = append(names, fieldName)
			}
		}
		if len(names) == 0 {
			// A type with no fields is not GraphQL. A subgraph that serves
			// no queries says nothing about Query, as for the other roots;
			// the federation fields are the router's to add.
			return
		}
		keyword := "type "
		if fileHasRoot[name] {
			keyword = "extend type "
		}
		sb.WriteString(keyword + name + " {\n")
		for _, fieldName := range names {
			field := fields[fieldName]
			starts = append(starts, field.Type)
			for _, a := range field.Args {
				starts = append(starts, a.Type)
			}
			sb.WriteString("  " + fieldName + formatArgs(field.Args))
			sb.WriteString(fmt.Sprintf(": %s\n", formatGraphQLType(field.Type)))
		}
		sb.WriteString("}\n\n")
	}
	writeRoot("Query", b.queryFields)
	writeRoot("Mutation", b.mutationFields)
	writeRoot("Subscription", b.subscriptionFields)

	// An entity is served through `_entities` whether or not a root field
	// returns it, so it is published either way.
	if b.federation != nil {
		for _, name := range b.federation.GetEntityNames() {
			if t, ok := b.types[name]; ok {
				starts = append(starts, t)
			}
		}
	}

	objects := map[string]*graphql.Object{}
	inputs := map[string]*graphql.InputObject{}
	enums := map[string]*graphql.Enum{}
	scalars := map[string]bool{}
	for t := range reachableFrom(starts) {
		switch typ := t.(type) {
		case *graphql.Object:
			if !declared[typ.Name()] {
				objects[typ.Name()] = typ
			}
		case *graphql.InputObject:
			if !declared[typ.Name()] {
				inputs[typ.Name()] = typ
			}
		case *graphql.Enum:
			if !declared[typ.Name()] {
				enums[typ.Name()] = typ
			}
		case *graphql.Scalar:
			if !declared[typ.Name()] && !isBuiltinScalar(typ.Name()) {
				scalars[typ.Name()] = true
			}
		}
	}

	for _, name := range sortedKeys(objects) {
		b.writeObjectSDL(&sb, objects[name])
	}
	for _, name := range sortedKeys(inputs) {
		fields := inputs[name].Fields()
		sb.WriteString("input " + name + " {\n")
		for _, fieldName := range sortedKeys(fields) {
			sb.WriteString(fmt.Sprintf("  %s: %s\n", fieldName, formatGraphQLType(fields[fieldName].Type)))
		}
		sb.WriteString("}\n\n")
	}
	for _, name := range sortedKeys(enums) {
		values := make([]string, 0, len(enums[name].Values()))
		for _, v := range enums[name].Values() {
			values = append(values, v.Name)
		}
		sort.Strings(values)
		sb.WriteString("enum " + name + " {\n")
		for _, v := range values {
			sb.WriteString("  " + v + "\n")
		}
		sb.WriteString("}\n\n")
	}

	// Scalars: without a schema file, the four Mycel always serves; then any
	// other custom scalar a printed field uses and nothing declares.
	if b.rawSDL == "" {
		for _, name := range alwaysDeclaredScalars {
			sb.WriteString("scalar " + name + "\n")
			delete(scalars, name)
		}
	}
	for _, name := range sortedKeys(scalars) {
		sb.WriteString("scalar " + name + "\n")
	}

	return strings.TrimRight(sb.String(), "\n") + "\n"
}

// alwaysDeclaredScalars are the custom scalars an HCL-first schema declares
// whether or not a field uses them.
var alwaysDeclaredScalars = []string{"JSON", "DateTime", "Date", "Time"}

// writeObjectSDL prints an object type. A type declared in HCL carries its
// federation directives, on the type and on its fields; an entity registered
// without a declared type keeps the generic shape it is served with.
func (b *SchemaBuilder) writeObjectSDL(sb *strings.Builder, obj *graphql.Object) {
	name := obj.Name()
	var schema *validate.TypeSchema
	if b.hclConverter != nil && b.hclConverter.GetType(name) == obj {
		schema = b.hclConverter.TypeSchema(name)
	}

	header := "type " + name
	switch {
	case schema != nil:
		// A keyed type nothing resolves is a reference to an entity another
		// subgraph owns: published as resolvable, the router would send its
		// lookups here and get nulls back.
		resolvable := b.federation != nil && len(b.federation.EntityKeys(name)) > 0
		if d := typeDirectivesSDL(schema, resolvable); d != "" {
			header += " " + d
		}
	case b.federation != nil:
		for _, key := range b.federation.EntityKeys(name) {
			header += fmt.Sprintf(" @key(fields: %q)", key.Fields)
		}
	}
	sb.WriteString(header + " {\n")

	fields := obj.Fields()
	if schema == nil && b.federation != nil && len(b.federation.EntityKeys(name)) > 0 {
		// The generic entity type has only `_json`; the key it is resolved
		// by still has to be a field for a router to compose it.
		sb.WriteString("  id: ID!\n")
	}
	for _, fieldName := range sortedKeys(fields) {
		line := fmt.Sprintf("  %s: %s", fieldName, formatGraphQLType(fields[fieldName].Type))
		if schema != nil {
			for i := range schema.Fields {
				if schema.Fields[i].Name == fieldName {
					line += b.hclConverter.fieldDirectivesToSDL(&schema.Fields[i])
					break
				}
			}
		}
		sb.WriteString(line + "\n")
	}
	sb.WriteString("}\n\n")
}

// typeDirectivesSDL prints a declared type's federation directives; a key
// is published as not resolvable when nothing here resolves the entity. An
// `_implements` list is not printed: nothing in HCL declares an interface,
// and naming one the schema does not declare is a reference a router cannot
// resolve.
func typeDirectivesSDL(schema *validate.TypeSchema, resolvable bool) string {
	var directives []string
	for _, key := range schema.Keys {
		if resolvable {
			directives = append(directives, fmt.Sprintf("@key(fields: %q)", key))
		} else {
			directives = append(directives, fmt.Sprintf("@key(fields: %q, resolvable: false)", key))
		}
	}
	if schema.Shareable {
		directives = append(directives, "@shareable")
	}
	if schema.Inaccessible {
		directives = append(directives, "@inaccessible")
	}
	return strings.Join(directives, " ")
}

// isBuiltinScalar reports whether a scalar is one GraphQL defines itself,
// which a schema must not declare again.
func isBuiltinScalar(name string) bool {
	switch name {
	case "String", "Int", "Float", "Boolean", "ID":
		return true
	}
	return false
}

// reachableFrom returns every named type the given types reach — their
// fields, their fields' arguments, and what those contain — by identity, not
// by name: an object and an input can share a name, and only the one that is
// served counts.
func reachableFrom(starts []graphql.Type) map[graphql.Type]bool {
	seen := map[graphql.Type]bool{}
	var visit func(t graphql.Type)
	visit = func(t graphql.Type) {
		switch typ := t.(type) {
		case *graphql.NonNull:
			visit(typ.OfType)
		case *graphql.List:
			visit(typ.OfType)
		case *graphql.Object:
			if seen[typ] {
				return
			}
			seen[typ] = true
			for _, f := range typ.Fields() {
				visit(f.Type)
				for _, a := range f.Args {
					visit(a.Type)
				}
			}
		case *graphql.InputObject:
			if seen[typ] {
				return
			}
			seen[typ] = true
			for _, f := range typ.Fields() {
				visit(f.Type)
			}
		case nil:
		default:
			seen[typ] = true
		}
	}
	for _, t := range starts {
		visit(t)
	}
	return seen
}

// sortedKeys returns a map's keys in order.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// sortedFieldNames returns a field map's names in order, without skip.
func sortedFieldNames(fields graphql.Fields, skip ...string) []string {
	names := make([]string, 0, len(fields))
	for name := range fields {
		if !slices.Contains(skip, name) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// formatArgs prints a field's arguments, "(a: Int = 3, b: String)", or
// nothing for a field without any.
func formatArgs(args graphql.FieldConfigArgument) string {
	if len(args) == 0 {
		return ""
	}
	names := make([]string, 0, len(args))
	for name := range args {
		names = append(names, name)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, name := range names {
		arg := args[name]
		part := fmt.Sprintf("%s: %s", name, formatGraphQLType(arg.Type))
		if arg.DefaultValue != nil {
			part += " = " + formatGraphQLValue(arg.DefaultValue)
		}
		parts = append(parts, part)
	}
	return "(" + strings.Join(parts, ", ") + ")"
}

// formatGraphQLValue prints a default as a GraphQL literal.
func formatGraphQLValue(v interface{}) string {
	switch val := v.(type) {
	case string:
		b, _ := json.Marshal(val)
		return string(b)
	case []interface{}:
		parts := make([]string, len(val))
		for i, e := range val {
			parts[i] = formatGraphQLValue(e)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case map[string]interface{}:
		keys := make([]string, 0, len(val))
		for k := range val {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, len(keys))
		for i, k := range keys {
			parts[i] = k + ": " + formatGraphQLValue(val[k])
		}
		return "{" + strings.Join(parts, ", ") + "}"
	default:
		return fmt.Sprint(val)
	}
}

func formatGraphQLType(t graphql.Type) string {
	switch typ := t.(type) {
	case *graphql.NonNull:
		return fmt.Sprintf("%s!", formatGraphQLType(typ.OfType))
	case *graphql.List:
		return fmt.Sprintf("[%s]", formatGraphQLType(typ.OfType))
	case *graphql.Object:
		return typ.Name()
	case *graphql.Scalar:
		return typ.Name()
	case *graphql.Enum:
		return typ.Name()
	case *graphql.InputObject:
		return typ.Name()
	case *graphql.Interface:
		return typ.Name()
	case *graphql.Union:
		return typ.Name()
	default:
		return "JSON"
	}
}
