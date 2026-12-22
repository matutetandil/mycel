package parser

import (
	"fmt"
	"os"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"

	"github.com/matutetandil/mycel/v3/internal/flow"
	"github.com/matutetandil/mycel/v3/internal/transform"
)

// flowBodySchema is what a flow block may contain.
//
// A function rather than a literal inside the parser so that it can be
// counted: docs/llms.txt states how many blocks and attributes a flow holds,
// and that number is checked against this one rather than believed.
func flowBodySchema() *hcl.BodySchema {
	return &hcl.BodySchema{
		Attributes: []hcl.AttributeSchema{
			{Name: "returns"}, // GraphQL return type for HCL-first mode
			{Name: "cache"},   // Reference to named cache (cache.name)
			{Name: "when"},    // Flow trigger schedule
			{Name: "entity"},  // Federation entity resolver type name
		},
		Blocks: []hcl.BlockHeaderSchema{
			{Type: "from"},
			{Type: "to"},
			{Type: "step", LabelNames: []string{"name"}}, // Intermediate connector calls
			{Type: "lock"},
			{Type: "semaphore"},
			{Type: "coordinate"},
			{Type: "sequence_guard"},
			{Type: "cache"},
			{Type: "validate"},
			{Type: "enrich", LabelNames: []string{"name"}},
			{Type: "transform"},
			{Type: "response"},
			{Type: "require"},
			{Type: "after"},
			{Type: "error_handling"},
			{Type: "dedupe"},           // Deduplication
			{Type: "idempotency"},      // Idempotency keys
			{Type: "async"},            // Async execution (202 + polling)
			{Type: "accept"},           // Accept gate (business-level filter)
			{Type: "batch"},            // Batch processing
			{Type: "state_transition"}, // State machine transition
			{Type: "args"},             // GraphQL field arguments (HCL-first mode)
		},
	}
}

// parseFlowBlock parses a flow block from HCL.
func parseFlowBlock(block *hcl.Block, ctx *hcl.EvalContext) (*flow.Config, error) {
	if len(block.Labels) < 1 {
		return nil, fmt.Errorf("flow block requires a name label")
	}

	config := &flow.Config{
		Name: block.Labels[0],
	}

	schema := flowBodySchema()

	content, diags := block.Body.Content(schema)
	if diags.HasErrors() {
		return nil, fmt.Errorf("flow content error: %s", diags.Error())
	}

	// Parse returns attribute (for GraphQL HCL-first mode)
	if attr, ok := content.Attributes["returns"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if !diags.HasErrors() {
			config.Returns = stringOrEmpty(val)
		}
	}

	// Parse cache attribute (reference to named cache)
	if attr, ok := content.Attributes["cache"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if !diags.HasErrors() {
			config.Cache = &flow.CacheConfig{
				Use: parseCacheReference(stringOrEmpty(val)),
			}
		}
	}

	// Parse when attribute (flow trigger schedule)
	if attr, ok := content.Attributes["when"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if !diags.HasErrors() {
			config.When = stringOrEmpty(val)
		}
	}

	// Parse entity attribute (Federation entity resolver)
	if attr, ok := content.Attributes["entity"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if !diags.HasErrors() {
			config.Entity = stringOrEmpty(val)
		}
	}

	// Collect all 'to' blocks first
	var toBlocks []*flow.ToConfig

	// Parse nested blocks
	for _, nestedBlock := range content.Blocks {
		switch nestedBlock.Type {
		case "from":
			from, err := parseFromBlock(nestedBlock, ctx)
			if err != nil {
				return nil, fmt.Errorf("from block error: %w", err)
			}
			config.From = from

		case "to":
			to, err := parseToBlock(nestedBlock, ctx)
			if err != nil {
				return nil, fmt.Errorf("to block error: %w", err)
			}
			toBlocks = append(toBlocks, to)

		case "accept":
			accept, err := parseAcceptBlock(nestedBlock, ctx)
			if err != nil {
				return nil, fmt.Errorf("accept block error: %w", err)
			}
			config.Accept = accept

		case "args":
			if config.Args != nil {
				return nil, fmt.Errorf("a flow takes one args block")
			}
			args, err := parseArgsBlock(nestedBlock, ctx)
			if err != nil {
				return nil, fmt.Errorf("args block error: %w", err)
			}
			config.Args = args

		case "step":
			step, err := parseStepBlock(nestedBlock, ctx)
			if err != nil {
				return nil, fmt.Errorf("step block error: %w", err)
			}
			config.Steps = append(config.Steps, step)

		case "lock":
			lock, err := parseLockBlock(nestedBlock, ctx)
			if err != nil {
				return nil, fmt.Errorf("lock block error: %w", err)
			}
			config.Lock = lock

		case "semaphore":
			sem, err := parseSemaphoreBlock(nestedBlock, ctx)
			if err != nil {
				return nil, fmt.Errorf("semaphore block error: %w", err)
			}
			config.Semaphore = sem

		case "coordinate":
			coord, err := parseCoordinateBlock(nestedBlock, ctx)
			if err != nil {
				return nil, fmt.Errorf("coordinate block error: %w", err)
			}
			config.Coordinate = coord

		case "sequence_guard":
			sg, err := parseSequenceGuardBlock(nestedBlock, ctx)
			if err != nil {
				return nil, fmt.Errorf("sequence_guard block error: %w", err)
			}
			config.SequenceGuard = sg

		case "cache":
			cache, err := parseCacheBlock(nestedBlock, ctx)
			if err != nil {
				return nil, fmt.Errorf("cache block error: %w", err)
			}
			config.Cache = cache

		case "validate":
			validate, err := parseValidateBlock(nestedBlock, ctx)
			if err != nil {
				return nil, fmt.Errorf("validate block error: %w", err)
			}
			config.Validate = validate

		case "enrich":
			enrich, err := parseEnrichBlock(nestedBlock, ctx)
			if err != nil {
				return nil, fmt.Errorf("enrich block error: %w", err)
			}
			config.Enrichments = append(config.Enrichments, enrich)

		case "transform":
			transform, err := parseTransformBlock(nestedBlock, ctx)
			if err != nil {
				return nil, fmt.Errorf("transform block error: %w", err)
			}
			config.Transform = transform

		case "response":
			mappings, order, err := parseTransformMappings(nestedBlock, ctx)
			if err != nil {
				return nil, fmt.Errorf("response block error: %w", err)
			}
			// A `use = "response.<name>"` entry turns this into a reference to a
			// top-level reusable response. Pull it out of the mappings (it is not
			// an output field) into the ResponseUse marker; the remaining entries
			// stay as inline overrides, folded over the named base by
			// ResolveReferences. Runtime only ever reads Response.
			if ref, ok := mappings["use"]; ok {
				config.ResponseUse = parseRefName("response", ref)
				delete(mappings, "use")
				order = dropName(order, "use")
			}
			config.Response = mappings
			config.ResponseOrder = order

		case "require":
			require, err := parseRequireBlock(nestedBlock, ctx)
			if err != nil {
				return nil, fmt.Errorf("require block error: %w", err)
			}
			config.Require = require

		case "after":
			after, err := parseAfterBlock(nestedBlock, ctx)
			if err != nil {
				return nil, fmt.Errorf("after block error: %w", err)
			}
			config.After = after

		case "error_handling":
			eh, err := parseErrorHandlingBlock(nestedBlock, ctx)
			if err != nil {
				return nil, fmt.Errorf("error_handling block error: %w", err)
			}
			config.ErrorHandling = eh

		case "dedupe":
			dedupe, err := parseDedupeBlock(nestedBlock, ctx)
			if err != nil {
				return nil, fmt.Errorf("dedupe block error: %w", err)
			}
			config.Dedupe = dedupe

		case "idempotency":
			idem, err := parseIdempotencyBlock(nestedBlock, ctx)
			if err != nil {
				return nil, fmt.Errorf("idempotency block error: %w", err)
			}
			config.Idempotency = idem

		case "async":
			async, err := parseAsyncBlock(nestedBlock, ctx)
			if err != nil {
				return nil, fmt.Errorf("async block error: %w", err)
			}
			config.Async = async

		case "batch":
			batch, err := parseBatchBlock(nestedBlock, ctx)
			if err != nil {
				return nil, fmt.Errorf("batch block error: %w", err)
			}
			config.Batch = batch

		case "state_transition":
			st, err := parseStateTransitionBlock(nestedBlock, ctx)
			if err != nil {
				return nil, fmt.Errorf("state_transition block error: %w", err)
			}
			config.StateTransition = st
		}
	}

	// Assign to blocks: single -> To, multiple -> MultiTo
	if len(toBlocks) == 1 {
		config.To = toBlocks[0]
	} else if len(toBlocks) > 1 {
		config.MultiTo = toBlocks
	}

	return config, nil
}

// parseFromBlock parses a from block.
// Supports format:
//
//	from {
//	  connector = "api"
//	  operation = "GET /users"
//	  filter    = "input.metadata.origin != 'internal'"
//	}
func parseFromBlock(block *hcl.Block, ctx *hcl.EvalContext) (*flow.FromConfig, error) {
	// Only flow-level attributes are declared in the schema.
	// All connector-specific attributes (operation, format, etc.) are captured dynamically.
	schema := &hcl.BodySchema{
		Attributes: []hcl.AttributeSchema{
			{Name: "connector", Required: true},
			{Name: "filter"},
		},
		Blocks: []hcl.BlockHeaderSchema{
			{Type: "filter"},
		},
	}

	content, remain, diags := block.Body.PartialContent(schema)
	if diags.HasErrors() {
		return nil, fmt.Errorf("from block content error: %s", diags.Error())
	}

	from := &flow.FromConfig{
		ConnectorParams: make(map[string]interface{}),
	}

	if attr, ok := content.Attributes["connector"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("from connector error: %s", diags.Error())
		}
		from.Connector = stringOrEmpty(val)
	}

	// Capture all connector-specific attributes from the remaining body.
	if err := extractDynamicAttrs(remain, ctx, from.ConnectorParams); err != nil {
		return nil, fmt.Errorf("from block: %w", err)
	}

	// Check for filter as string attribute (legacy syntax)
	if attr, ok := content.Attributes["filter"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("from filter error: %s", diags.Error())
		}
		filterStr := stringOrEmpty(val)
		from.Filter = filterStr
		// Also set FilterConfig for unified access
		from.FilterConfig = &flow.FilterConfig{
			Condition: filterStr,
			OnReject:  "ack",
		}
	}

	// Check for filter as block (new syntax, overrides string if both present)
	for _, filterBlock := range content.Blocks {
		if filterBlock.Type == "filter" {
			filterCfg, err := parseFilterBlock(filterBlock, ctx)
			if err != nil {
				return nil, fmt.Errorf("from filter block error: %w", err)
			}
			from.FilterConfig = filterCfg
			from.Filter = filterCfg.Condition
		}
	}

	if from.Connector == "" {
		return nil, fmt.Errorf("from block must specify a connector")
	}

	return from, nil
}

// parseFilterBlock parses a filter block with extended configuration.
func parseFilterBlock(block *hcl.Block, ctx *hcl.EvalContext) (*flow.FilterConfig, error) {
	schema := &hcl.BodySchema{
		Attributes: []hcl.AttributeSchema{
			{Name: "condition", Required: true},
			{Name: "on_reject"},
			{Name: "id_field"},
			{Name: "max_requeue"},
		},
	}

	content, diags := block.Body.Content(schema)
	if diags.HasErrors() {
		return nil, fmt.Errorf("filter block content error: %s", diags.Error())
	}

	cfg := &flow.FilterConfig{
		OnReject:   "ack",
		MaxRequeue: 3,
	}

	if attr, ok := content.Attributes["condition"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("filter condition error: %s", diags.Error())
		}
		cfg.Condition = stringOrEmpty(val)
	}

	if attr, ok := content.Attributes["on_reject"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("filter on_reject error: %s", diags.Error())
		}
		policy := stringOrEmpty(val)
		switch policy {
		case "ack", "reject", "requeue":
			cfg.OnReject = policy
		default:
			return nil, fmt.Errorf("invalid on_reject value %q: must be ack, reject, or requeue", policy)
		}
	}

	if attr, ok := content.Attributes["id_field"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("filter id_field error: %s", diags.Error())
		}
		cfg.IDField = stringOrEmpty(val)
	}

	if attr, ok := content.Attributes["max_requeue"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("filter max_requeue error: %s", diags.Error())
		}
		maxRequeue, err := coerceInt(val)
		if err != nil {
			return nil, fmt.Errorf("filter max_requeue error: %s", err)
		}
		if maxRequeue > 0 {
			cfg.MaxRequeue = maxRequeue
		}
	}

	if cfg.Condition == "" {
		return nil, fmt.Errorf("filter block must specify a condition")
	}

	return cfg, nil
}

// parseAcceptBlock parses an accept block from a flow.
// Accept is a business-level gate that runs after filter but before transform.
// parseAcceptBlock parses an inline accept gate.
//
// When `use = "accept.<name>"` is present, the block references a top-level
// reusable accept block and the other fields are optional overrides.
func parseAcceptBlock(block *hcl.Block, ctx *hcl.EvalContext) (*flow.AcceptConfig, error) {
	return parseAcceptBody(block, ctx, false)
}

// parseNamedAcceptBlock parses a top-level `accept "<name>" { ... }` block,
// registered in Configuration.NamedAccepts and referenced via
// use = "accept.<name>".
func parseNamedAcceptBlock(block *hcl.Block, ctx *hcl.EvalContext) (*flow.AcceptConfig, error) {
	if len(block.Labels) < 1 {
		return nil, fmt.Errorf("accept block requires a name label when declared at top level")
	}
	cfg, err := parseAcceptBody(block, ctx, true)
	if err != nil {
		return nil, err
	}
	cfg.Name = block.Labels[0]
	return cfg, nil
}

// parseAcceptBody is shared by inline and named accept blocks. Strict (named
// top-level) requires a `when` expression and forbids `use`. A self-contained
// inline block also requires `when`; a reference does not.
func parseAcceptBody(block *hcl.Block, ctx *hcl.EvalContext, strict bool) (*flow.AcceptConfig, error) {
	schema := &hcl.BodySchema{
		Attributes: []hcl.AttributeSchema{
			{Name: "use"},
			{Name: "when"},
			{Name: "on_reject"},
		},
	}

	content, diags := block.Body.Content(schema)
	if diags.HasErrors() {
		return nil, fmt.Errorf("accept block content error: %s", diags.Error())
	}

	cfg := &flow.AcceptConfig{}

	if attr, ok := content.Attributes["use"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("accept use error: %s", diags.Error())
		}
		cfg.Use = parseRefName("accept", stringOrEmpty(val))
	}

	if attr, ok := content.Attributes["when"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("accept when error: %s", diags.Error())
		}
		cfg.When = stringOrEmpty(val)
	}

	if attr, ok := content.Attributes["on_reject"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("accept on_reject error: %s", diags.Error())
		}
		policy := stringOrEmpty(val)
		switch policy {
		case "ack", "reject", "requeue":
			cfg.OnReject = policy
		default:
			return nil, fmt.Errorf("invalid accept on_reject value %q: must be ack, reject, or requeue", policy)
		}
	}

	if strict {
		if cfg.Use != "" {
			return nil, fmt.Errorf("top-level accept %q cannot use `use` — that's for inline references", block.Labels[0])
		}
		if cfg.When == "" {
			return nil, fmt.Errorf("top-level accept %q must specify a when expression", block.Labels[0])
		}
	} else if cfg.Use == "" && cfg.When == "" {
		return nil, fmt.Errorf("accept block must specify a when expression (or `use` a named one)")
	}

	// Default disposition for self-contained blocks. Reference-mode blocks
	// leave this empty so the named base wins unless explicitly overridden.
	if cfg.OnReject == "" && (strict || cfg.Use == "") {
		cfg.OnReject = "ack"
	}

	return cfg, nil
}

// parseNamedResponseBlock parses a top-level `response "<name>" { field = "expr" }`
// block into a ResponseConfig, registered in Configuration.NamedResponses and
// referenced from a flow via `response { use = "response.<name>" }`. It uses the
// same mapping shape as an inline response/transform; a `use` key is rejected
// because a named block has no base to reference.
func parseNamedResponseBlock(block *hcl.Block, ctx *hcl.EvalContext) (*flow.ResponseConfig, error) {
	if len(block.Labels) < 1 {
		return nil, fmt.Errorf("response block requires a name label when declared at top level")
	}
	mappings, order, err := parseTransformMappings(block, ctx)
	if err != nil {
		return nil, fmt.Errorf("response %q error: %w", block.Labels[0], err)
	}
	if _, ok := mappings["use"]; ok {
		return nil, fmt.Errorf("top-level response %q cannot use `use` — that's for inline references", block.Labels[0])
	}
	if len(mappings) == 0 {
		return nil, fmt.Errorf("top-level response %q must define at least one field mapping", block.Labels[0])
	}
	cfg := &flow.ResponseConfig{Mappings: mappings, Order: order}
	cfg.Name = block.Labels[0]
	return cfg, nil
}

// parseToBlock parses a to block.
// Supports format:
//
//	to {
//	  connector = "postgres"
//	  target    = "users"
//	  operation = "INSERT_ONE"  // optional, for specifying write operation type
//	  filter    = "user_id = ${context.user_id}"  // optional
//	  query     = "SELECT * FROM users WHERE id = :id"  // optional, for SQL
//	  query_filter = { status = "active" }  // optional, for NoSQL (MongoDB)
//	  update    = { "$set" = { status = "active" } }  // optional, for NoSQL updates
//	  when      = "output.total > 1000"  // optional, conditional write
//	  parallel  = true  // optional, parallel execution (default true)
//	  transform { ... }  // optional, per-destination transform
//	}
func parseToBlock(block *hcl.Block, ctx *hcl.EvalContext) (*flow.ToConfig, error) {
	// Only flow-level attributes are declared in the schema.
	// All connector-specific attributes (target, operation, format, filter, query, etc.)
	// are captured dynamically into ConnectorParams.
	schema := &hcl.BodySchema{
		Attributes: []hcl.AttributeSchema{
			{Name: "connector", Required: true},
			{Name: "when"},
			{Name: "parallel"},
			{Name: "required"},
			{Name: "envelope"},
			{Name: "facet"},
		},
		Blocks: []hcl.BlockHeaderSchema{
			{Type: "transform"},
			{Type: "transaction"},
		},
	}

	content, remain, diags := block.Body.PartialContent(schema)
	if diags.HasErrors() {
		return nil, fmt.Errorf("to block content error: %s", diags.Error())
	}

	to := &flow.ToConfig{
		Parallel:        true,
		ConnectorParams: make(map[string]interface{}),
	}

	if attr, ok := content.Attributes["connector"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("to connector error: %s", diags.Error())
		}
		to.Connector = stringOrEmpty(val)
	}

	if attr, ok := content.Attributes["when"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			to.When = extractExpressionText(attr.Expr)
		} else {
			to.When = stringOrEmpty(val)
		}
	}

	if attr, ok := content.Attributes["parallel"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("to parallel error: %s", diags.Error())
		}
		if val.Type() == cty.Bool {
			to.Parallel = boolOrFalse(val)
		}
	}

	if attr, ok := content.Attributes["required"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() || val.Type() != cty.Bool {
			return nil, fmt.Errorf("to required must be true or false")
		}
		to.Required = boolOrFalse(val)
	}

	// facet ties this destination to a dedupe facet: it is skipped when that
	// facet did not change, and the facet is committed only once every
	// destination naming it has succeeded.
	if attr, ok := content.Attributes["facet"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("to facet error: %s", diags.Error())
		}
		to.Facet = stringOrEmpty(val)
		if to.Facet == "" {
			return nil, fmt.Errorf("to facet must name a dedupe facet — omit the attribute for a destination that always runs")
		}
	}

	if attr, ok := content.Attributes["envelope"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("to envelope error: %s", diags.Error())
		}
		to.Envelope = stringOrEmpty(val)
	}

	// Parse nested transform / transaction blocks
	for _, nestedBlock := range content.Blocks {
		switch nestedBlock.Type {
		case "transform":
			transformMappings, order, err := parseTransformMappings(nestedBlock, ctx)
			if err != nil {
				return nil, fmt.Errorf("to transform error: %w", err)
			}
			to.Transform = transformMappings
			to.TransformOrder = order
		case "transaction":
			tx, err := parseTransactionBlock(nestedBlock, ctx)
			if err != nil {
				return nil, fmt.Errorf("to transaction error: %w", err)
			}
			to.Transaction = tx
		}
	}

	// Capture all connector-specific attributes from the remaining body.
	if err := extractDynamicAttrs(remain, ctx, to.ConnectorParams); err != nil {
		return nil, fmt.Errorf("to block: %w", err)
	}

	if to.Connector == "" {
		return nil, fmt.Errorf("to block must specify a connector")
	}

	// transaction is mutually exclusive with the single-statement write
	// attributes — they describe two different write modes.
	if to.Transaction != nil {
		for _, attr := range []string{"query", "target", "operation", "envelope"} {
			if _, clash := to.ConnectorParams[attr]; clash {
				return nil, fmt.Errorf("to block cannot combine transaction with %q (transaction is a multi-statement write; remove %q)", attr, attr)
			}
		}
		if to.Envelope != "" {
			return nil, fmt.Errorf("to block cannot combine transaction with envelope")
		}
	}

	return to, nil
}

// parseStepBlock parses a step block for intermediate connector calls.
// Example:
//
//	step "get_customer" {
//	  connector = "customers_db"
//	  operation = "query"
//	  query     = "SELECT * FROM customers WHERE id = ?"
//	  params    = [input.customer_id]
//	  when      = "input.customer_id != ''"
//	  timeout   = "5s"
//	  on_error  = "skip"
//	}
func parseStepBlock(block *hcl.Block, ctx *hcl.EvalContext) (*flow.StepConfig, error) {
	if len(block.Labels) < 1 {
		return nil, fmt.Errorf("step block requires a name label")
	}

	// Only flow-level attributes are declared in the schema.
	// All connector-specific attributes (operation, format, query, target, params, body)
	// are captured dynamically into ConnectorParams.
	schema := &hcl.BodySchema{
		Attributes: []hcl.AttributeSchema{
			{Name: "connector"},
			{Name: "flow"},
			{Name: "for_each"},
			{Name: "input"},
			{Name: "concurrency"},
			{Name: "when"},
			{Name: "timeout"},
			{Name: "on_error"},
			{Name: "default"},
			{Name: "envelope"},
		},
	}

	content, remain, diags := block.Body.PartialContent(schema)
	if diags.HasErrors() {
		return nil, fmt.Errorf("step block content error: %s", diags.Error())
	}

	// A step calls a connector or a flow (#147): one of them, never both.
	_, hasConnector := content.Attributes["connector"]
	_, hasFlow := content.Attributes["flow"]
	switch {
	case hasConnector && hasFlow:
		return nil, fmt.Errorf("step %q: set connector or flow, not both", block.Labels[0])
	case !hasConnector && !hasFlow:
		return nil, fmt.Errorf("step %q: set connector (the connector to call) or flow (the flow to call)", block.Labels[0])
	}

	step := &flow.StepConfig{
		Name:            block.Labels[0],
		ConnectorParams: make(map[string]interface{}),
	}

	if attr, ok := content.Attributes["connector"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("step connector error: %s", diags.Error())
		}
		step.Connector = parseConnectorReference(stringOrEmpty(val))
	}

	if attr, ok := content.Attributes["flow"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("step flow error: %s", diags.Error())
		}
		step.Flow = stringOrEmpty(val)
	}

	if attr, ok := content.Attributes["for_each"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("step for_each error: %s", diags.Error())
		}
		step.ForEach = stringOrEmpty(val)
	}

	if attr, ok := content.Attributes["input"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("step input error: %s", diags.Error())
		}
		values, isMap := ctyValueToInterface(val).(map[string]interface{})
		if !isMap {
			return nil, fmt.Errorf("step %q: input must be a map of the called flow's input fields", block.Labels[0])
		}
		step.Input = values
	}

	if attr, ok := content.Attributes["concurrency"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("step concurrency error: %s", diags.Error())
		}
		// A whole number comes back as int64; anything else is not one.
		n, isNumber := ctyValueToInterface(val).(int64)
		if !isNumber || n < 1 {
			return nil, fmt.Errorf("step %q: concurrency must be a whole number of at least 1", block.Labels[0])
		}
		step.Concurrency = int(n)
	}

	if attr, ok := content.Attributes["when"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("step when error: %s", diags.Error())
		}
		step.When = stringOrEmpty(val)
	}

	if attr, ok := content.Attributes["timeout"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("step timeout error: %s", diags.Error())
		}
		step.Timeout = stringOrEmpty(val)
	}

	if attr, ok := content.Attributes["on_error"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("step on_error error: %s", diags.Error())
		}
		step.OnError = stringOrEmpty(val)
	}

	if attr, ok := content.Attributes["default"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("step default error: %s", diags.Error())
		}
		step.Default = ctyValueToInterface(val)
	}

	if attr, ok := content.Attributes["envelope"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("step envelope error: %s", diags.Error())
		}
		step.Envelope = stringOrEmpty(val)
	}

	// Capture all connector-specific attributes from the remaining body.
	if err := extractDynamicAttrs(remain, ctx, step.ConnectorParams); err != nil {
		return nil, fmt.Errorf("step: %w", err)
	}

	// A step's params and body written as blocks rather than attributes.
	//
	// `enrich` declares them as blocks and a step reads them as attributes, so
	// the two siblings took opposite syntax and the wrong one was swept into
	// the connector params as nothing at all: a step written
	// `params { id = "input.id" }` — which is how the enrich block beside it
	// is written, and how the PDF page shows it — ran its query with the
	// parameter unbound. Both forms are read now, in both places.
	if body, ok := remain.(*hclsyntax.Body); ok {
		for _, nested := range body.Blocks {
			switch nested.Type {
			case "input":
				// The called flow's input written as a block.
				if step.Input != nil {
					continue
				}
				values, err := parseParamsBlock(nested.AsHCLBlock(), ctx)
				if err != nil {
					return nil, fmt.Errorf("step input error: %w", err)
				}
				step.Input = make(map[string]interface{}, len(values))
				for key, value := range values {
					step.Input[key] = value
				}
			case "params", "cel_params", "body", "headers":
				values, err := parseParamsBlock(nested.AsHCLBlock(), ctx)
				if err != nil {
					return nil, fmt.Errorf("step %s error: %w", nested.Type, err)
				}
				if len(values) == 0 {
					continue
				}
				asAny := make(map[string]interface{}, len(values))
				for key, value := range values {
					asAny[key] = value
				}
				// An attribute of the same name was written explicitly and
				// wins; this only fills a gap.
				if _, written := step.ConnectorParams[nested.Type]; !written {
					step.ConnectorParams[nested.Type] = asAny
				}
			}
		}
	}

	return step, nil
}

// parseValidateBlock parses a validate block.
func parseValidateBlock(block *hcl.Block, ctx *hcl.EvalContext) (*flow.ValidateConfig, error) {
	schema := &hcl.BodySchema{
		Attributes: []hcl.AttributeSchema{
			{Name: "input"},
			{Name: "output"},
		},
	}

	content, diags := block.Body.Content(schema)
	if diags.HasErrors() {
		return nil, fmt.Errorf("validate block content error: %s", diags.Error())
	}

	validate := &flow.ValidateConfig{}

	if attr, ok := content.Attributes["input"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("validate input error: %s", diags.Error())
		}
		// Handle type.name format
		validate.Input = parseTypeReference(stringOrEmpty(val))
	}

	if attr, ok := content.Attributes["output"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("validate output error: %s", diags.Error())
		}
		validate.Output = parseTypeReference(stringOrEmpty(val))
	}

	return validate, nil
}

// parseTypeReference parses a type reference (e.g., "type.user" -> "user").
func parseTypeReference(ref string) string {
	if strings.HasPrefix(ref, "type.") {
		return strings.TrimPrefix(ref, "type.")
	}
	return ref
}

// parseEnrichBlock parses an enrich block.
// Example:
//
//	enrich "pricing" {
//	  connector = "pricing_service"
//	  operation = "getPrice"
//	  params {
//	    product_id = "input.id"
//	  }
//	}
func parseEnrichBlock(block *hcl.Block, ctx *hcl.EvalContext) (*flow.EnrichConfig, error) {
	if len(block.Labels) < 1 {
		return nil, fmt.Errorf("enrich block requires a name label")
	}

	// Only flow-level attributes are declared in the schema.
	// All connector-specific attributes (operation, etc.) are captured dynamically.
	schema := &hcl.BodySchema{
		Attributes: []hcl.AttributeSchema{
			{Name: "connector", Required: true},
		},
		Blocks: []hcl.BlockHeaderSchema{
			{Type: "params"},
			{Type: "headers"},
		},
	}

	content, remain, diags := block.Body.PartialContent(schema)
	if diags.HasErrors() {
		return nil, fmt.Errorf("enrich block content error: %s", diags.Error())
	}

	enrich := &flow.EnrichConfig{
		Name:            block.Labels[0],
		Params:          make(map[string]string),
		ConnectorParams: make(map[string]interface{}),
	}

	// Parse connector attribute
	if attr, ok := content.Attributes["connector"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("enrich connector error: %s", diags.Error())
		}
		enrich.Connector = parseConnectorReference(stringOrEmpty(val))
	}

	// Parse params and headers blocks. Both are also accepted as attributes,
	// the way a step takes them; the block form is what the enrich page shows.
	for _, nestedBlock := range content.Blocks {
		switch nestedBlock.Type {
		case "params":
			params, err := parseParamsBlock(nestedBlock, ctx)
			if err != nil {
				return nil, fmt.Errorf("enrich params error: %w", err)
			}
			enrich.Params = params
		case "headers":
			headers, err := parseParamsBlock(nestedBlock, ctx)
			if err != nil {
				return nil, fmt.Errorf("enrich headers error: %w", err)
			}
			enrich.ConnectorParams["headers"] = stringMapAsAny(headers)
		}
	}

	// Capture all connector-specific attributes from the remaining body.
	if err := extractDynamicAttrs(remain, ctx, enrich.ConnectorParams); err != nil {
		return nil, fmt.Errorf("enrich block: %w", err)
	}

	return enrich, nil
}

// parseConnectorReference parses a connector reference (e.g., "connector.pricing" -> "pricing").
func parseConnectorReference(ref string) string {
	if strings.HasPrefix(ref, "connector.") {
		return strings.TrimPrefix(ref, "connector.")
	}
	return ref
}

// parseParamsBlock parses a params block inside enrich.
func parseParamsBlock(block *hcl.Block, ctx *hcl.EvalContext) (map[string]string, error) {
	params := make(map[string]string)

	attrs, diags := block.Body.JustAttributes()
	if diags.HasErrors() {
		return nil, fmt.Errorf("params block attributes error: %s", diags.Error())
	}

	for name, attr := range attrs {
		// Try to evaluate as a simple value (for quoted strings)
		val, diags := attr.Expr.Value(ctx)
		if !diags.HasErrors() {
			params[name] = stringOrEmpty(val)
		} else {
			// Extract raw expression text for unquoted expressions
			exprStr := extractExpressionText(attr.Expr)
			if exprStr != "" {
				params[name] = exprStr
			}
		}
	}

	return params, nil
}

// parseTransformBlock parses a transform block.
func parseTransformBlock(block *hcl.Block, ctx *hcl.EvalContext) (*flow.TransformConfig, error) {
	attrs, diags := block.Body.JustAttributes()
	if diags.HasErrors() {
		return nil, fmt.Errorf("transform block attributes error: %s", diags.Error())
	}

	transform := &flow.TransformConfig{
		Mappings: make(map[string]string),
	}

	for _, name := range attributeOrder(attrs) {
		attr := attrs[name]
		// First try to evaluate as a simple value (for quoted strings)
		val, diags := attr.Expr.Value(ctx)

		if name == "use" {
			if !diags.HasErrors() {
				transform.Use = parseTransformReference(stringOrEmpty(val))
			}
			continue
		}

		// For transform mappings:
		// - Quoted strings like email = "lower(input.email)" are evaluated by HCL
		//   and we get the string content (lower(input.email)) which we then
		//   evaluate at runtime with our transform engine
		// - Unquoted expressions are extracted as raw text
		if !diags.HasErrors() {
			// HCL evaluated it successfully - use the string value
			// This handles quoted strings: "lower(input.email)" -> lower(input.email)
			expr, err := mappingExpression(name, val)
			if err != nil {
				return nil, fmt.Errorf("transform block: %w", err)
			}
			transform.Mappings[name] = expr
		} else {
			// Try to extract raw expression for unquoted expressions
			exprStr := extractExpressionText(attr.Expr)
			if exprStr == "" {
				continue
			}
			transform.Mappings[name] = exprStr
		}
		transform.Order = append(transform.Order, name)
	}

	return transform, nil
}

// mappingExpression turns an evaluated attribute value into the CEL expression
// text stored for a mapping field.
//
// A mapping is normally a quoted string that HCL hands back verbatim. A bare
// number or boolean is unambiguous — `count = 5` means the constant 5, and its
// literal text is the CEL for it — so accept those too. Anything else has no
// expression text, and calling AsString on it panics the whole binary with a Go
// stack trace, so name the field and say what to do instead.
func mappingExpression(field string, val cty.Value) (string, error) {
	if val.IsNull() || !val.IsKnown() {
		return "", fmt.Errorf("field %q has no value", field)
	}
	switch val.Type() {
	case cty.String:
		return stringOrEmpty(val), nil
	case cty.Number:
		return val.AsBigFloat().Text('f', -1), nil
	case cty.Bool:
		if boolOrFalse(val) {
			return "true", nil
		}
		return "false", nil
	default:
		return "", fmt.Errorf("field %q must be a CEL expression in quotes, "+
			"e.g. %s = \"input.value\" — got a %s", field, field, val.Type().FriendlyName())
	}
}

// dropName removes a single name from a declaration-order list. Used for the
// `use` key, which shares the block with real field mappings but is a
// reference marker rather than an output field.
func dropName(order []string, name string) []string {
	out := order[:0]
	for _, n := range order {
		if n != name {
			out = append(out, n)
		}
	}
	return out
}

// parseTransformReference parses a transform reference like "transform.foo" → "foo".
// Kept as a thin wrapper around parseRefName for symmetry with other callers.
func parseTransformReference(ref string) string {
	return parseRefName("transform", ref)
}

// extractExpressionText extracts the raw text from an HCL expression.
func extractExpressionText(expr hcl.Expression) string {
	// Get the expression range
	rng := expr.Range()

	// For simple expressions, we can get the raw bytes from the file
	// However, since we don't have direct access to file bytes here,
	// we'll use expression traversal to reconstruct simple cases

	// If the expression is nothing but a variable reference, rebuild the path
	// from the traversal.
	//
	// The type assertion is what keeps this honest. Reconstructing from
	// expr.Variables() alone matches any expression containing exactly one
	// variable, so `upper(input.name)` and `output.total > 1000` also took this
	// branch and came back as `input.name` and `output.total` — the function
	// call and the comparison silently dropped, leaving an expression that
	// still evaluated and still produced a plausible wrong answer. Anything
	// beyond a bare traversal falls through to reading the source text, which
	// is the only reading that keeps the whole expression.
	if _, bare := expr.(*hclsyntax.ScopeTraversalExpr); bare {
		if vars := expr.Variables(); len(vars) == 1 {
			var parts []string
			for _, t := range vars[0] {
				switch tt := t.(type) {
				case hcl.TraverseRoot:
					parts = append(parts, tt.Name)
				case hcl.TraverseAttr:
					parts = append(parts, tt.Name)
				}
			}
			if len(parts) > 0 {
				return strings.Join(parts, ".")
			}
		}
	}

	// For function calls and complex expressions,
	// we need to extract from the source file
	// The filename contains the path
	filename := rng.Filename
	if filename != "" {
		content, err := readFileRange(filename, rng)
		if err == nil && content != "" {
			return content
		}
	}

	return ""
}

// readFileRange reads a specific range from a file — from the text it was
// parsed from when that is known, since the file may not be on disk at all.
func readFileRange(filename string, rng hcl.Range) (string, error) {
	content, ok := sourceOf(filename)
	if !ok {
		var err error
		content, err = os.ReadFile(filename)
		if err != nil {
			return "", err
		}
	}

	// Convert byte offsets
	start := rng.Start.Byte
	end := rng.End.Byte

	if start >= 0 && end <= len(content) && start < end {
		return string(content[start:end]), nil
	}

	return "", fmt.Errorf("invalid range")
}

// parseRequireBlock parses a require block.
func parseRequireBlock(block *hcl.Block, ctx *hcl.EvalContext) (*flow.RequireConfig, error) {
	schema := &hcl.BodySchema{
		Attributes: []hcl.AttributeSchema{
			{Name: "roles"},
			{Name: "permissions"},
		},
	}

	content, diags := block.Body.Content(schema)
	if diags.HasErrors() {
		return nil, fmt.Errorf("require block content error: %s", diags.Error())
	}

	require := &flow.RequireConfig{}

	if attr, ok := content.Attributes["roles"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("require roles error: %s", diags.Error())
		}
		require.Roles = append(require.Roles, stringList(val)...)
	}

	if attr, ok := content.Attributes["permissions"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("require permissions error: %s", diags.Error())
		}
		require.Permissions = append(require.Permissions, stringList(val)...)
	}

	return require, nil
}

// parseErrorHandlingBlock parses an error_handling block.
//
// When `use = "error_handling.<name>"` is present, the block references a
// top-level reusable error_handling block and every sub-block is an optional
// override that replaces the corresponding named sub-block wholesale.
func parseErrorHandlingBlock(block *hcl.Block, ctx *hcl.EvalContext) (*flow.ErrorHandlingConfig, error) {
	return parseErrorHandlingBody(block, ctx, false)
}

// parseNamedErrorHandlingBlock parses a top-level
// `error_handling "<name>" { ... }` block, registered in
// Configuration.NamedErrorHandlings and referenced via
// use = "error_handling.<name>".
func parseNamedErrorHandlingBlock(block *hcl.Block, ctx *hcl.EvalContext) (*flow.ErrorHandlingConfig, error) {
	if len(block.Labels) < 1 {
		return nil, fmt.Errorf("error_handling block requires a name label when declared at top level")
	}
	eh, err := parseErrorHandlingBody(block, ctx, true)
	if err != nil {
		return nil, err
	}
	eh.Name = block.Labels[0]
	return eh, nil
}

// parseErrorHandlingBody is shared by inline and named error_handling blocks.
// Strict (named top-level) requires at least one sub-block and forbids `use`.
func parseErrorHandlingBody(block *hcl.Block, ctx *hcl.EvalContext, strict bool) (*flow.ErrorHandlingConfig, error) {
	schema := &hcl.BodySchema{
		Attributes: []hcl.AttributeSchema{
			{Name: "use"},
		},
		Blocks: []hcl.BlockHeaderSchema{
			{Type: "retry"},
			{Type: "fallback"},
			{Type: "error_response"},
			{Type: "on_timeout"},
			{Type: "on_error"},
		},
	}

	content, diags := block.Body.Content(schema)
	if diags.HasErrors() {
		return nil, fmt.Errorf("error_handling block content error: %s", diags.Error())
	}

	eh := &flow.ErrorHandlingConfig{}

	if attr, ok := content.Attributes["use"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("error_handling use error: %s", diags.Error())
		}
		eh.Use = parseRefName("error_handling", stringOrEmpty(val))
	}

	for _, nestedBlock := range content.Blocks {
		switch nestedBlock.Type {
		case "retry":
			retry, err := parseRetryConfigBlock(nestedBlock, ctx)
			if err != nil {
				return nil, fmt.Errorf("retry block error: %w", err)
			}
			eh.Retry = retry
		case "fallback":
			fallback, err := parseFallbackConfigBlock(nestedBlock, ctx)
			if err != nil {
				return nil, fmt.Errorf("fallback block error: %w", err)
			}
			eh.Fallback = fallback
		case "error_response":
			errResp, err := parseErrorResponseBlock(nestedBlock, ctx)
			if err != nil {
				return nil, fmt.Errorf("error_response block error: %w", err)
			}
			eh.ErrorResponse = errResp
		case "on_timeout":
			handler, err := parseErrorClassHandlerBlock(nestedBlock, ctx)
			if err != nil {
				return nil, fmt.Errorf("on_timeout block error: %w", err)
			}
			eh.OnTimeout = handler
		case "on_error":
			handler, err := parseErrorClassHandlerBlock(nestedBlock, ctx)
			if err != nil {
				return nil, fmt.Errorf("on_error block error: %w", err)
			}
			eh.OnError = handler
		}
	}

	if strict {
		if eh.Use != "" {
			return nil, fmt.Errorf("top-level error_handling %q cannot use `use` — that's for inline references", block.Labels[0])
		}
		if eh.Retry == nil && eh.Fallback == nil && eh.ErrorResponse == nil && eh.OnTimeout == nil && eh.OnError == nil {
			return nil, fmt.Errorf("top-level error_handling %q must define at least one of retry/fallback/error_response/on_timeout/on_error", block.Labels[0])
		}
	}

	return eh, nil
}

// parseErrorClassHandlerBlock parses an on_timeout / on_error block, which maps
// a class of failure to a broker disposition action.
func parseErrorClassHandlerBlock(block *hcl.Block, ctx *hcl.EvalContext) (*flow.ErrorClassHandler, error) {
	schema := &hcl.BodySchema{
		Attributes: []hcl.AttributeSchema{
			{Name: "action", Required: true},
		},
	}

	content, diags := block.Body.Content(schema)
	if diags.HasErrors() {
		return nil, fmt.Errorf("content error: %s", diags.Error())
	}

	val, diags := content.Attributes["action"].Expr.Value(ctx)
	if diags.HasErrors() {
		return nil, fmt.Errorf("action error: %s", diags.Error())
	}

	action := stringOrEmpty(val)
	switch action {
	case "ack", "retry", "requeue", "reject":
		// valid
	default:
		return nil, fmt.Errorf("invalid action %q (must be one of: ack, retry, requeue, reject)", action)
	}

	return &flow.ErrorClassHandler{Action: action}, nil
}

// parseRetryConfigBlock parses a retry block within error_handling.
//
// When `use = "retry.<name>"` is present, the block becomes a reference to a
// top-level reusable retry block (see parseNamedRetryBlock). All other fields
// are optional in that case and act as attribute-level overrides on top of
// the named base; the reference is folded in by ResolveReferences.
func parseRetryConfigBlock(block *hcl.Block, ctx *hcl.EvalContext) (*flow.RetryConfig, error) {
	return parseRetryBody(block, ctx, false)
}

// parseNamedRetryBlock parses a top-level `retry "<name>" { ... }` block. It
// must define at least one attempt because there is no base to merge against.
// The resulting RetryConfig is registered in Configuration.NamedRetries and
// can be referenced from error_handling.retry blocks via `use = "retry.<name>"`.
func parseNamedRetryBlock(block *hcl.Block, ctx *hcl.EvalContext) (*flow.RetryConfig, error) {
	if len(block.Labels) < 1 {
		return nil, fmt.Errorf("retry block requires a name label when declared at top level")
	}
	retry, err := parseRetryBody(block, ctx, true)
	if err != nil {
		return nil, err
	}
	retry.Name = block.Labels[0]
	return retry, nil
}

// parseRetryBody is the shared implementation used by inline and named retry
// blocks. When strict is true (named top-level) the block must define at
// least one attempt and cannot carry a `use`. When strict is false (inline)
// every field is optional so the block can act as a pure reference
// (`use = "retry.foo"`) or a partial override on top of one.
func parseRetryBody(block *hcl.Block, ctx *hcl.EvalContext, strict bool) (*flow.RetryConfig, error) {
	schema := &hcl.BodySchema{
		Attributes: []hcl.AttributeSchema{
			{Name: "use"},
			{Name: "attempts"},
			{Name: "delay"},
			{Name: "max_delay"},
			{Name: "backoff"},
		},
	}

	content, diags := block.Body.Content(schema)
	if diags.HasErrors() {
		return nil, fmt.Errorf("retry block content error: %s", diags.Error())
	}

	retry := &flow.RetryConfig{}

	if attr, ok := content.Attributes["use"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("retry use error: %s", diags.Error())
		}
		retry.Use = parseRefName("retry", stringOrEmpty(val))
	}

	if attr, ok := content.Attributes["attempts"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("retry attempts error: %s", diags.Error())
		}
		attempts, err := coerceInt(val)
		if err != nil {
			return nil, fmt.Errorf("retry attempts error: %s", err)
		}
		retry.Attempts = attempts
	}

	if attr, ok := content.Attributes["delay"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("retry delay error: %s", diags.Error())
		}
		retry.Delay = stringOrEmpty(val)
	}

	if attr, ok := content.Attributes["max_delay"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("retry max_delay error: %s", diags.Error())
		}
		retry.MaxDelay = stringOrEmpty(val)
	}

	if attr, ok := content.Attributes["backoff"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("retry backoff error: %s", diags.Error())
		}
		retry.Backoff = stringOrEmpty(val)
	}

	if strict {
		if retry.Use != "" {
			return nil, fmt.Errorf("top-level retry %q cannot use `use` — that's for inline references", block.Labels[0])
		}
		if retry.Attempts <= 0 {
			return nil, fmt.Errorf("top-level retry %q must specify a positive attempts value", block.Labels[0])
		}
	}

	return retry, nil
}

// parseFallbackConfigBlock parses a fallback block within error_handling.
func parseFallbackConfigBlock(block *hcl.Block, ctx *hcl.EvalContext) (*flow.FallbackConfig, error) {
	schema := &hcl.BodySchema{
		Attributes: []hcl.AttributeSchema{
			{Name: "connector", Required: true},
			{Name: "target", Required: true},
			{Name: "include_error"},
		},
		Blocks: []hcl.BlockHeaderSchema{
			{Type: "transform"},
		},
	}

	content, diags := block.Body.Content(schema)
	if diags.HasErrors() {
		return nil, fmt.Errorf("fallback block content error: %s", diags.Error())
	}

	fallback := &flow.FallbackConfig{}

	if attr, ok := content.Attributes["connector"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("fallback connector error: %s", diags.Error())
		}
		fallback.Connector = stringOrEmpty(val)
	}

	if attr, ok := content.Attributes["target"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("fallback target error: %s", diags.Error())
		}
		fallback.Target = stringOrEmpty(val)
	}

	if attr, ok := content.Attributes["include_error"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("fallback include_error error: %s", diags.Error())
		}
		fallback.IncludeError = boolOrFalse(val)
	}

	// Parse optional transform block
	for _, nestedBlock := range content.Blocks {
		if nestedBlock.Type == "transform" {
			mappings, order, err := parseTransformMappings(nestedBlock, ctx)
			if err != nil {
				return nil, fmt.Errorf("fallback transform error: %w", err)
			}
			fallback.Transform = mappings
			fallback.TransformOrder = order
		}
	}

	return fallback, nil
}

// parseErrorResponseBlock parses an error_response block within error_handling.
func parseErrorResponseBlock(block *hcl.Block, ctx *hcl.EvalContext) (*flow.ErrorResponseConfig, error) {
	schema := &hcl.BodySchema{
		Attributes: []hcl.AttributeSchema{
			{Name: "status"},
			{Name: "headers"},
		},
		Blocks: []hcl.BlockHeaderSchema{
			{Type: "body"},
		},
	}

	content, diags := block.Body.Content(schema)
	if diags.HasErrors() {
		return nil, fmt.Errorf("error_response block content error: %s", diags.Error())
	}

	errResp := &flow.ErrorResponseConfig{}

	if attr, ok := content.Attributes["status"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("error_response status error: %s", diags.Error())
		}
		status, err := coerceInt(val)
		if err != nil {
			return nil, fmt.Errorf("error_response status error: %s", err)
		}
		errResp.Status = status
	}

	if attr, ok := content.Attributes["headers"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("error_response headers error: %s", diags.Error())
		}
		if val.Type().IsObjectType() || val.Type().IsMapType() {
			errResp.Headers = make(map[string]string)
			for k, v := range val.AsValueMap() {
				errResp.Headers[k] = stringOrEmpty(v)
			}
		}
	}

	for _, nestedBlock := range content.Blocks {
		if nestedBlock.Type == "body" {
			mappings, order, err := parseTransformMappings(nestedBlock, ctx)
			if err != nil {
				return nil, fmt.Errorf("error_response body error: %w", err)
			}
			errResp.Body = mappings
			errResp.BodyOrder = order
		}
	}

	return errResp, nil
}

// parseTransformMappings parses transform mappings as map[string]string, plus
// the order the fields were written in. The order is what lets a later
// expression reference an earlier field through `output`; see
// transform.RulesFromMappings.
func parseTransformMappings(block *hcl.Block, ctx *hcl.EvalContext) (map[string]string, []string, error) {
	attrs, diags := block.Body.JustAttributes()
	if diags.HasErrors() {
		return nil, nil, fmt.Errorf("transform attributes error: %s", diags.Error())
	}

	mappings := make(map[string]string)
	order := make([]string, 0, len(attrs))

	for _, name := range attributeOrder(attrs) {
		attr := attrs[name]
		val, diags := attr.Expr.Value(ctx)
		if !diags.HasErrors() {
			expr, err := mappingExpression(name, val)
			if err != nil {
				return nil, nil, err
			}
			mappings[name] = expr
		} else {
			// Try to extract raw expression
			exprStr := extractExpressionText(attr.Expr)
			if exprStr == "" {
				continue
			}
			mappings[name] = exprStr
		}
		order = append(order, name)
	}

	return mappings, order, nil
}

// parseDedupeBlock parses a dedupe block for deduplication configuration.
// Example:
//
//	dedupe {
//	  cache        = "redis"
//	  key          = "input.message_id"
//	  ttl          = "1h"
//	  on_duplicate = "ack"
//	  compare_when = "output.row_exists == 1"  // optional; gates the compare only
//	  fingerprint { id = "input.body.id" }
//	}
//
// When `use = "dedupe.<name>"` is present, the block becomes a reference to
// a top-level reusable dedupe block (see parseNamedDedupeBlock). All other
// fields are optional in that case and act as attribute-level overrides on
// top of the named base; runtime resolves the merge.
func parseDedupeBlock(block *hcl.Block, ctx *hcl.EvalContext) (*flow.DedupeConfig, error) {
	return parseDedupeBody(block, ctx, false)
}

// parseNamedDedupeBlock parses a top-level `dedupe "<name>" { ... }` block.
// All fields are required because there is no base to merge against. The
// resulting DedupeConfig is registered in Configuration.NamedDedupes and
// can be referenced from flow-level dedupe blocks via `use = "dedupe.<name>"`.
func parseNamedDedupeBlock(block *hcl.Block, ctx *hcl.EvalContext) (*flow.DedupeConfig, error) {
	if len(block.Labels) < 1 {
		return nil, fmt.Errorf("dedupe block requires a name label when declared at top level")
	}
	dedupe, err := parseDedupeBody(block, ctx, true)
	if err != nil {
		return nil, err
	}
	dedupe.Name = block.Labels[0]
	return dedupe, nil
}

// parseDedupeBody is the shared implementation used by inline and named
// dedupe blocks. When strict is true (named top-level), all the structural
// requirements (cache, key, fingerprint block) are enforced. When strict is
// false (inline), they are optional so the block can act as a pure reference
// (`use = "dedupe.foo"`) or a partial override on top of one.
func parseDedupeBody(block *hcl.Block, ctx *hcl.EvalContext, strict bool) (*flow.DedupeConfig, error) {
	schema := &hcl.BodySchema{
		Attributes: []hcl.AttributeSchema{
			{Name: "use"},
			{Name: "cache"},
			{Name: "key"},
			{Name: "ttl"},
			{Name: "on_duplicate"},
			{Name: "compare_when"},
		},
		Blocks: []hcl.BlockHeaderSchema{
			{Type: "fingerprint"},
			{Type: "facet", LabelNames: []string{"name"}},
		},
	}

	content, diags := block.Body.Content(schema)
	if diags.HasErrors() {
		return nil, fmt.Errorf("dedupe block content error: %s", diags.Error())
	}

	dedupe := &flow.DedupeConfig{}

	if attr, ok := content.Attributes["use"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("dedupe use error: %s", diags.Error())
		}
		dedupe.Use = parseRefName("dedupe", stringOrEmpty(val))
	}

	if attr, ok := content.Attributes["cache"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("dedupe cache error: %s", diags.Error())
		}
		dedupe.Cache = parseConnectorReference(stringOrEmpty(val))
	}

	if attr, ok := content.Attributes["key"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			// CEL expression — extract raw text
			dedupe.Key = extractExpressionText(attr.Expr)
		} else {
			dedupe.Key = stringOrEmpty(val)
		}
	}

	if attr, ok := content.Attributes["ttl"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("dedupe ttl error: %s", diags.Error())
		}
		dedupe.TTL = stringOrEmpty(val)
		// Validate the TTL string at parse time so misconfigured
		// deployments fail fast at deploy. Silent fallback to "no
		// expiry" (the symptom of catching the error at runtime) would
		// let "30days" or "5y" leak entries in Redis forever.
		if _, err := flow.ParseDuration(dedupe.TTL); err != nil {
			return nil, fmt.Errorf("dedupe ttl %q: %w", dedupe.TTL, err)
		}
	}

	if attr, ok := content.Attributes["on_duplicate"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("dedupe on_duplicate error: %s", diags.Error())
		}
		dedupe.OnDuplicate = stringOrEmpty(val)
	}

	// compare_when is a CEL predicate, so it is read the same way as `key`:
	// quoted it evaluates to a string, unquoted it fails to evaluate against
	// the HCL context and the raw source text is what the runtime needs.
	if attr, ok := content.Attributes["compare_when"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			dedupe.CompareWhen = extractExpressionText(attr.Expr)
		} else {
			dedupe.CompareWhen = stringOrEmpty(val)
		}
		if dedupe.CompareWhen == "" {
			return nil, fmt.Errorf("dedupe compare_when must not be empty — omit the attribute to always compare")
		}
	}

	// Parse the fingerprint block — named CEL expressions, same shape as a
	// transform block. Required in strict mode and when the block stands on
	// its own; optional when this block is a reference (use != "") because
	// the named base may already supply it.
	var fingerprintBlock *hcl.Block
	for _, b := range content.Blocks {
		if b.Type == "fingerprint" {
			if fingerprintBlock != nil {
				return nil, fmt.Errorf("dedupe block must contain exactly one fingerprint block")
			}
			fingerprintBlock = b
		}
	}
	if fingerprintBlock != nil {
		fpAttrs, diags := fingerprintBlock.Body.JustAttributes()
		if diags.HasErrors() {
			return nil, fmt.Errorf("dedupe fingerprint block error: %s", diags.Error())
		}
		if len(fpAttrs) == 0 {
			return nil, fmt.Errorf("dedupe fingerprint block must define at least one named expression")
		}
		dedupe.Fingerprint = make(map[string]string, len(fpAttrs))
		for name, attr := range fpAttrs {
			val, diags := attr.Expr.Value(ctx)
			if diags.HasErrors() {
				// CEL expression — extract raw text to be evaluated at runtime
				dedupe.Fingerprint[name] = extractExpressionText(attr.Expr)
				continue
			}
			// Literal values are accepted too: treat them as constant projections
			dedupe.Fingerprint[name] = stringOrEmpty(val)
		}
	}

	// Parse facet blocks. Each carries its own fingerprint and is tracked,
	// stored and committed independently of the others.
	seen := make(map[string]bool)
	for _, b := range content.Blocks {
		if b.Type != "facet" {
			continue
		}
		name := b.Labels[0]
		if name == "" {
			return nil, fmt.Errorf("dedupe facet requires a name")
		}
		if seen[name] {
			return nil, fmt.Errorf("dedupe declares facet %q twice", name)
		}
		seen[name] = true

		fingerprint, err := parseFacetFingerprint(b, ctx, name)
		if err != nil {
			return nil, err
		}
		dedupe.Facets = append(dedupe.Facets, flow.DedupeFacet{Name: name, Fingerprint: fingerprint})
	}

	// A bare fingerprint and facets answer the same question at different
	// granularities, and honouring both would mean deciding which one drops
	// the message. Refused rather than resolved.
	if len(dedupe.Fingerprint) > 0 && len(dedupe.Facets) > 0 {
		return nil, fmt.Errorf("dedupe has both a fingerprint block and facet blocks — use one or the other: " +
			"a bare fingerprint tracks the message as a whole, facets track parts of it independently")
	}

	if strict {
		if dedupe.Use != "" {
			return nil, fmt.Errorf("top-level dedupe %q cannot use `use` — that's for inline references", block.Labels[0])
		}
		if dedupe.Cache == "" {
			return nil, fmt.Errorf("dedupe block must specify a cache connector")
		}
		if dedupe.Key == "" {
			return nil, fmt.Errorf("dedupe block must specify a key expression")
		}
		if fingerprintBlock == nil && len(dedupe.Facets) == 0 {
			return nil, fmt.Errorf("dedupe block must contain a fingerprint block or at least one facet")
		}
	} else if dedupe.Use == "" {
		// Inline dedupe without `use` must be self-contained (current behavior).
		if dedupe.Cache == "" {
			return nil, fmt.Errorf("dedupe block must specify a cache connector (or `use` a named one)")
		}
		if dedupe.Key == "" {
			return nil, fmt.Errorf("dedupe block must specify a key expression (or `use` a named one)")
		}
		if fingerprintBlock == nil && len(dedupe.Facets) == 0 {
			return nil, fmt.Errorf("dedupe block must contain a fingerprint block or at least one facet (or `use` a named one)")
		}
	}

	if dedupe.OnDuplicate != "" {
		switch dedupe.OnDuplicate {
		case "ack", "reject", "requeue":
			// ok
		default:
			return nil, fmt.Errorf("dedupe on_duplicate must be 'ack', 'reject', or 'requeue', got %q", dedupe.OnDuplicate)
		}
	} else if strict || dedupe.Use == "" {
		// Default for self-contained blocks (no reference): ack.
		// Reference-mode blocks leave this empty so the named base wins.
		dedupe.OnDuplicate = "ack"
	}

	return dedupe, nil
}

// parseAsyncBlock parses an async block for background execution.
func parseAsyncBlock(block *hcl.Block, ctx *hcl.EvalContext) (*flow.AsyncConfig, error) {
	schema := &hcl.BodySchema{
		Attributes: []hcl.AttributeSchema{
			{Name: "storage", Required: true},
			{Name: "ttl"},
		},
	}

	content, diags := block.Body.Content(schema)
	if diags.HasErrors() {
		return nil, fmt.Errorf("async block content error: %s", diags.Error())
	}

	config := &flow.AsyncConfig{}

	if attr, ok := content.Attributes["storage"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("async storage error: %s", diags.Error())
		}
		config.Storage = parseConnectorReference(stringOrEmpty(val))
	}

	if attr, ok := content.Attributes["ttl"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("async ttl error: %s", diags.Error())
		}
		config.TTL = stringOrEmpty(val)
	}

	return config, nil
}

// parseIdempotencyBlock parses an idempotency block.
// Example:
//
//	idempotency {
//	  storage = "redis"
//	  key     = "input.headers['X-Idempotency-Key']"
//	  ttl     = "24h"
//	}
func parseIdempotencyBlock(block *hcl.Block, ctx *hcl.EvalContext) (*flow.IdempotencyConfig, error) {
	schema := &hcl.BodySchema{
		Attributes: []hcl.AttributeSchema{
			{Name: "storage", Required: true},
			{Name: "key", Required: true},
			{Name: "ttl"},
		},
	}

	content, diags := block.Body.Content(schema)
	if diags.HasErrors() {
		return nil, fmt.Errorf("idempotency block content error: %s", diags.Error())
	}

	config := &flow.IdempotencyConfig{}

	if attr, ok := content.Attributes["storage"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("idempotency storage error: %s", diags.Error())
		}
		config.Storage = parseConnectorReference(stringOrEmpty(val))
	}

	if attr, ok := content.Attributes["key"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			config.Key = extractExpressionText(attr.Expr)
		} else {
			config.Key = stringOrEmpty(val)
		}
	}

	if attr, ok := content.Attributes["ttl"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("idempotency ttl error: %s", diags.Error())
		}
		config.TTL = stringOrEmpty(val)
	}

	if config.Storage == "" {
		return nil, fmt.Errorf("idempotency block must specify a storage connector")
	}

	if config.Key == "" {
		return nil, fmt.Errorf("idempotency block must specify a key expression")
	}

	return config, nil
}

// parseNamedTransformBlock parses a named transform block.
// Example:
//
//	transform "user_input" {
//	  enrich "pricing" {
//	    connector = "pricing_service"
//	    operation = "getPrice"
//	    params { product_id = "input.id" }
//	  }
//
//	  id        = "uuid()"
//	  email     = "lower(trim(input.email))"
//	  price     = "enriched.pricing.value"
//	}
func parseNamedTransformBlock(block *hcl.Block, ctx *hcl.EvalContext) (*transform.Config, error) {
	if len(block.Labels) < 1 {
		return nil, fmt.Errorf("transform block requires a name label")
	}

	cfg := &transform.Config{
		Name:     block.Labels[0],
		Mappings: make(map[string]string),
	}

	// Use PartialContent to allow both attributes and enrich blocks
	schema := &hcl.BodySchema{
		Blocks: []hcl.BlockHeaderSchema{
			{Type: "enrich", LabelNames: []string{"name"}},
		},
	}

	content, remain, diags := block.Body.PartialContent(schema)
	if diags.HasErrors() {
		return nil, fmt.Errorf("transform block content error: %s", diags.Error())
	}

	// Parse enrich blocks
	for _, nestedBlock := range content.Blocks {
		if nestedBlock.Type == "enrich" {
			enrich, err := parseTransformEnrichBlock(nestedBlock, ctx)
			if err != nil {
				return nil, fmt.Errorf("enrich block error: %w", err)
			}
			cfg.Enrichments = append(cfg.Enrichments, enrich)
		}
	}

	// Parse remaining attributes as transform mappings.
	//
	// Not remain.JustAttributes(): on an hclsyntax body that rejects the whole
	// document the moment it contains any block, whatever PartialContent
	// already consumed. That made the enrich blocks parsed just above
	// unreachable — the runtime reads them (flow_registry: named transform
	// enrichments) and the docs show them, but no such file ever parsed.
	attrs, err := bodyAttributes(remain)
	if err != nil {
		return nil, fmt.Errorf("transform block attributes error: %w", err)
	}

	for _, name := range attributeOrder(attrs) {
		attr := attrs[name]
		// Try to evaluate as simple value (for quoted strings)
		val, diags := attr.Expr.Value(ctx)
		if !diags.HasErrors() {
			// HCL evaluated it - use the string value
			expr, err := mappingExpression(name, val)
			if err != nil {
				return nil, fmt.Errorf("transform %q: %w", block.Labels[0], err)
			}
			cfg.Mappings[name] = expr
		} else {
			// Extract raw expression text for unquoted expressions
			exprStr := extractExpressionText(attr.Expr)
			if exprStr == "" {
				continue
			}
			cfg.Mappings[name] = exprStr
		}
		cfg.Order = append(cfg.Order, name)
	}

	return cfg, nil
}

// parseTransformEnrichBlock parses an enrich block inside a named transform.
// Returns transform.EnrichConfig to avoid circular imports.
func parseTransformEnrichBlock(block *hcl.Block, ctx *hcl.EvalContext) (*transform.EnrichConfig, error) {
	if len(block.Labels) < 1 {
		return nil, fmt.Errorf("enrich block requires a name label")
	}

	enrich := &transform.EnrichConfig{
		Name:   block.Labels[0],
		Params: make(map[string]string),
	}

	schema := &hcl.BodySchema{
		Attributes: []hcl.AttributeSchema{
			{Name: "connector", Required: true},
			{Name: "operation"},
			{Name: "headers"},
		},
		Blocks: []hcl.BlockHeaderSchema{
			{Type: "params"},
			{Type: "headers"},
		},
	}

	content, _, diags := block.Body.PartialContent(schema)
	if diags.HasErrors() {
		return nil, fmt.Errorf("enrich block content error: %s", diags.Error())
	}

	// Parse connector attribute
	if attr, ok := content.Attributes["connector"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("enrich connector error: %s", diags.Error())
		}
		enrich.Connector = parseConnectorReference(stringOrEmpty(val))
	}

	// Parse operation attribute
	if attr, ok := content.Attributes["operation"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("enrich operation error: %s", diags.Error())
		}
		enrich.Operation = stringOrEmpty(val)
	}

	// Headers as an attribute: headers = { Store = "input.store" }.
	if attr, ok := content.Attributes["headers"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("enrich headers error: %s", diags.Error())
		}
		enrich.Headers = make(map[string]string)
		for name, value := range ctyValueToMap(val) {
			enrich.Headers[name] = fmt.Sprintf("%v", value)
		}
	}

	// Parse params and headers blocks
	for _, nestedBlock := range content.Blocks {
		switch nestedBlock.Type {
		case "params":
			params, err := parseParamsBlock(nestedBlock, ctx)
			if err != nil {
				return nil, fmt.Errorf("enrich params error: %w", err)
			}
			enrich.Params = params
		case "headers":
			headers, err := parseParamsBlock(nestedBlock, ctx)
			if err != nil {
				return nil, fmt.Errorf("enrich headers error: %w", err)
			}
			enrich.Headers = headers
		}
	}

	return enrich, nil
}

// stringMapAsAny widens a parsed block's values to the shape ConnectorParams
// holds.
func stringMapAsAny(values map[string]string) map[string]interface{} {
	out := make(map[string]interface{}, len(values))
	for key, value := range values {
		out[key] = value
	}
	return out
}

// extractDynamicAttrs extracts unknown attributes from a remaining HCL body into a map.
// Safely handles bodies that contain both attributes and blocks (JustAttributes would fail).
// Used to capture connector-specific parameters that aren't in the known schema.
// extractDynamicAttrs reads the attributes a connector will interpret.
//
// An attribute whose expression cannot be evaluated is reported rather than
// dropped. It used to be dropped, silently, which meant a typo in an `env(`
// call or a reference to something that does not exist took the whole
// attribute with it — a `to` block left with no query at all, and a flow that
// reads the entire table because the WHERE clause evaporated at parse time.
func extractDynamicAttrs(body hcl.Body, ctx *hcl.EvalContext, dest map[string]interface{}) error {
	attrs, diags := body.JustAttributes()
	if diags.HasErrors() {
		// Body has blocks — extract via hclsyntax if possible
		if syntaxBody, ok := body.(*hclsyntax.Body); ok {
			for name, attr := range syntaxBody.Attributes {
				val, valDiags := attr.Expr.Value(ctx)
				if valDiags.HasErrors() {
					return fmt.Errorf("%s: %s", name, valDiags.Error())
				}
				dest[name] = ctyValueToInterface(val)
			}
		}
		return nil
	}
	for name, attr := range attrs {
		val, valDiags := attr.Expr.Value(ctx)
		if valDiags.HasErrors() {
			return fmt.Errorf("%s: %s", name, valDiags.Error())
		}
		dest[name] = ctyValueToInterface(val)
	}
	return nil
}

// ctyValueToMap converts a cty.Value to map[string]interface{}.
// Used for parsing NoSQL query filters and update documents from HCL.
func ctyValueToMap(val cty.Value) map[string]interface{} {
	if val.IsNull() {
		return nil
	}

	// Handle object/map types
	if val.Type().IsObjectType() || val.Type().IsMapType() {
		result := make(map[string]interface{})
		for it := val.ElementIterator(); it.Next(); {
			key, v := it.Element()
			result[stringOrEmpty(key)] = ctyValueToInterface(v)
		}
		return result
	}

	return nil
}

// ctyValueToInterface converts a cty.Value to interface{}.
// Handles all cty types recursively.
func ctyValueToInterface(val cty.Value) interface{} {
	if val.IsNull() {
		return nil
	}

	valType := val.Type()

	// Handle primitives
	if valType == cty.String {
		return stringOrEmpty(val)
	}
	if valType == cty.Number {
		bf := val.AsBigFloat()
		// Try to return as int64 if it's a whole number
		if bf.IsInt() {
			i, _ := bf.Int64()
			return i
		}
		// Otherwise return as float64
		f, _ := bf.Float64()
		return f
	}
	if valType == cty.Bool {
		return boolOrFalse(val)
	}

	// Handle lists/tuples
	if valType.IsListType() || valType.IsTupleType() || valType.IsSetType() {
		var result []interface{}
		for it := val.ElementIterator(); it.Next(); {
			_, v := it.Element()
			result = append(result, ctyValueToInterface(v))
		}
		return result
	}

	// Handle objects/maps
	if valType.IsObjectType() || valType.IsMapType() {
		result := make(map[string]interface{})
		for it := val.ElementIterator(); it.Next(); {
			key, v := it.Element()
			result[stringOrEmpty(key)] = ctyValueToInterface(v)
		}
		return result
	}

	// Fallback: try to get string representation
	return val.GoString()
}

// parseCacheReference parses a cache reference (e.g., "cache.products" -> "products").
// Kept as a thin wrapper around parseRefName for symmetry with other callers.
func parseCacheReference(ref string) string {
	return parseRefName("cache", ref)
}

// parseCacheBlock parses a cache block in a flow.
// Supports format:
//
//	cache {
//	  storage = "redis_cache"
//	  ttl     = "5m"
//	  key     = "products:${input.params.id}"
//	  invalidate_on = ["products:updated:${input.params.id}"]
//	}
func parseCacheBlock(block *hcl.Block, ctx *hcl.EvalContext) (*flow.CacheConfig, error) {
	// storage is not required here, because `use` supplies it.
	//
	// It used to be, and cache was the only one of the ten reusable blocks
	// where that was so — which made it the only one whose `use` could not be
	// written: `cache { use = "cache.short" }`, the spelling the documentation
	// calls the recommended one, was refused with "the argument storage is
	// required". The example in this repository declares three named caches
	// and references none of them, writing storage out again in every flow,
	// which is what the feature not working looks like from the outside.
	schema := &hcl.BodySchema{
		Attributes: []hcl.AttributeSchema{
			{Name: "storage"},
			{Name: "ttl"},
			{Name: "key"},
			{Name: "key_from"},
			{Name: "invalidate_on"},
			{Name: "use"},
			{Name: "encoding"},
		},
	}

	content, diags := block.Body.Content(schema)
	if diags.HasErrors() {
		return nil, fmt.Errorf("cache block content error: %s", diags.Error())
	}

	cache := &flow.CacheConfig{}

	// A key_from is CEL, and CEL is an ordinary string to HCL.
	if attr, ok := content.Attributes["key_from"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("cache key_from error: %s", diags.Error())
		}
		cache.KeyFrom = stringOrEmpty(val)
	}

	if attr, ok := content.Attributes["storage"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("cache storage error: %s", diags.Error())
		}
		cache.Storage = parseConnectorReference(stringOrEmpty(val))
	}

	if attr, ok := content.Attributes["ttl"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("cache ttl error: %s", diags.Error())
		}
		cache.TTL = stringOrEmpty(val)
	}

	if attr, ok := content.Attributes["key"]; ok {
		// A cache key is a template, not an HCL expression: the runtime
		// replaces ${input.id} in it when a request arrives. HCL sees the same
		// ${...} and tries to resolve `input` as a variable it does not have,
		// so evaluating first refused the spelling the feature was built for —
		// the one the guide shows, and the one an aspect's cache key already
		// accepted through this same fallback. The two blocks are called cache
		// and behaved differently.
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			cache.Key = templateText(attr.Expr)
		} else {
			cache.Key = stringOrEmpty(val)
		}
	}

	if attr, ok := content.Attributes["invalidate_on"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			// Templates, like the key above: ${input.id} in one of these is
			// replaced when the flow runs, and HCL cannot resolve it here.
			cache.InvalidateOn = append(cache.InvalidateOn, templateList(attr.Expr)...)
		} else {
			cache.InvalidateOn = append(cache.InvalidateOn, stringList(val)...)
		}
	}

	if attr, ok := content.Attributes["use"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("cache use error: %s", diags.Error())
		}
		cache.Use = parseCacheReference(stringOrEmpty(val))
	}

	// Checked here rather than on the first cache write: a chain that could
	// never be applied is a deploy-time mistake, and finding out at runtime
	// means finding out as a stream of decode failures.
	if attr, ok := content.Attributes["encoding"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("cache encoding error: %s", diags.Error())
		}
		cache.Encoding = stringList(val)
		if err := flow.ValidateCacheEncoding(cache.Encoding); err != nil {
			return nil, fmt.Errorf("cache block: %w", err)
		}
	}

	// One or the other has to say where the cache lives. Checked here rather
	// than by the schema so that either spelling is accepted, and refused with
	// a message naming both rather than only the one that is missing.
	if cache.Storage == "" && cache.Use == "" {
		return nil, fmt.Errorf("cache block names no storage: write storage = \"<connector>\", " +
			"or use = \"cache.<name>\" to take it from a named cache")
	}

	// A key is a template and a key_from is an expression; a block with both
	// would have two answers to what the key is.
	if cache.Key != "" && cache.KeyFrom != "" {
		return nil, fmt.Errorf("cache block sets both key and key_from: keep key for a `${...}` template " +
			"of scalars, or key_from for a CEL expression that derives the key, not both")
	}

	return cache, nil
}

// parseAfterBlock parses an after block in a flow.
// Supports format:
//
//	after {
//	  invalidate {
//	    storage = "redis_cache"
//	    keys    = ["products:${input.params.id}"]
//	    patterns = ["products:list:*"]
//	  }
//	}
func parseAfterBlock(block *hcl.Block, ctx *hcl.EvalContext) (*flow.AfterConfig, error) {
	schema := &hcl.BodySchema{
		Blocks: []hcl.BlockHeaderSchema{
			{Type: "invalidate"},
		},
	}

	content, diags := block.Body.Content(schema)
	if diags.HasErrors() {
		return nil, fmt.Errorf("after block content error: %s", diags.Error())
	}

	after := &flow.AfterConfig{}

	for _, nestedBlock := range content.Blocks {
		if nestedBlock.Type == "invalidate" {
			inv, err := parseInvalidateBlock(nestedBlock, ctx)
			if err != nil {
				return nil, fmt.Errorf("invalidate block error: %w", err)
			}
			after.Invalidate = inv
		}
	}

	return after, nil
}

// parseInvalidateBlock parses an invalidate block.
// Supports format:
//
//	invalidate {
//	  storage  = "redis_cache"
//	  keys     = ["products:${input.params.id}"]
//	  patterns = ["products:list:*"]
//	}
func parseInvalidateBlock(block *hcl.Block, ctx *hcl.EvalContext) (*flow.InvalidateConfig, error) {
	schema := &hcl.BodySchema{
		Attributes: []hcl.AttributeSchema{
			{Name: "storage", Required: true},
			{Name: "keys"},
			{Name: "patterns"},
			{Name: "keys_from"},
			{Name: "patterns_from"},
		},
	}

	content, diags := block.Body.Content(schema)
	if diags.HasErrors() {
		return nil, fmt.Errorf("invalidate block content error: %s", diags.Error())
	}

	inv := &flow.InvalidateConfig{}

	if attr, ok := content.Attributes["storage"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("invalidate storage error: %s", diags.Error())
		}
		inv.Storage = parseConnectorReference(stringOrEmpty(val))
	}

	if attr, ok := content.Attributes["keys"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			// Templates, like the key above: ${input.id} in one of these is
			// replaced when the flow runs, and HCL cannot resolve it here.
			inv.Keys = append(inv.Keys, templateList(attr.Expr)...)
		} else {
			inv.Keys = append(inv.Keys, stringList(val)...)
		}
	}

	if attr, ok := content.Attributes["patterns"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			// Templates, like the key above: ${input.id} in one of these is
			// replaced when the flow runs, and HCL cannot resolve it here.
			inv.Patterns = append(inv.Patterns, templateList(attr.Expr)...)
		} else {
			inv.Patterns = append(inv.Patterns, stringList(val)...)
		}
	}

	// keys_from / patterns_from carry a CEL expression that yields a list.
	//
	// Their own attributes rather than a second accepted shape of `keys`,
	// because the two cannot be told apart once written: HCL refuses a bare
	// `step.paths.map(r, ...)` outright — method calls are not its syntax — so
	// the expression has to be quoted, and a quoted CEL expression and a
	// quoted key template are the same TemplateExpr. Guessing between them
	// with a heuristic is how a literal key like "cache(v1)" starts being
	// evaluated.
	for _, spec := range []struct {
		attr   string
		target *string
	}{
		{"keys_from", &inv.KeysFrom},
		{"patterns_from", &inv.PatternsFrom},
	} {
		attr, ok := content.Attributes[spec.attr]
		if !ok {
			continue
		}
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			*spec.target = extractExpressionText(attr.Expr)
		} else {
			*spec.target = stringOrEmpty(val)
		}
		if *spec.target == "" {
			return nil, fmt.Errorf("invalidate %s must not be empty — omit the attribute if there is nothing to compute", spec.attr)
		}
	}

	return inv, nil
}

// parseNamedCacheBlock parses a named cache block.
// Supports format:
//
//	cache "products_cache" {
//	  storage       = "redis_cache"
//	  ttl           = "10m"
//	  prefix        = "products"
//	  invalidate_on = ["product.created", "product.updated"]
//	}
func parseNamedCacheBlock(block *hcl.Block, ctx *hcl.EvalContext) (*flow.NamedCacheConfig, error) {
	if len(block.Labels) < 1 {
		return nil, fmt.Errorf("cache block requires a name label")
	}

	schema := &hcl.BodySchema{
		Attributes: []hcl.AttributeSchema{
			{Name: "storage", Required: true},
			{Name: "ttl"},
			{Name: "prefix"},
			{Name: "invalidate_on"},
			{Name: "encoding"},
		},
	}

	content, diags := block.Body.Content(schema)
	if diags.HasErrors() {
		return nil, fmt.Errorf("cache block content error: %s", diags.Error())
	}

	cache := &flow.NamedCacheConfig{
		Name: block.Labels[0],
	}

	if attr, ok := content.Attributes["storage"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("cache storage error: %s", diags.Error())
		}
		cache.Storage = parseConnectorReference(stringOrEmpty(val))
	}

	if attr, ok := content.Attributes["ttl"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("cache ttl error: %s", diags.Error())
		}
		cache.TTL = stringOrEmpty(val)
	}

	if attr, ok := content.Attributes["prefix"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("cache prefix error: %s", diags.Error())
		}
		cache.Prefix = stringOrEmpty(val)
	}

	if attr, ok := content.Attributes["invalidate_on"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			// Templates, like the key above: ${input.id} in one of these is
			// replaced when the flow runs, and HCL cannot resolve it here.
			cache.InvalidateOn = append(cache.InvalidateOn, templateList(attr.Expr)...)
		} else {
			cache.InvalidateOn = append(cache.InvalidateOn, stringList(val)...)
		}
	}

	if attr, ok := content.Attributes["encoding"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("cache encoding error: %s", diags.Error())
		}
		cache.Encoding = stringList(val)
		if err := flow.ValidateCacheEncoding(cache.Encoding); err != nil {
			return nil, fmt.Errorf("cache %q: %w", cache.Name, err)
		}
	}

	return cache, nil
}

// parseLockBlock parses a lock block in a flow.
// Supports format:
//
//	lock {
//	  storage {
//	    driver = "redis"
//	    url    = "redis://localhost:6379"
//	  }
//	  key     = "'user:' + input.body.user_id"
//	  timeout = "30s"
//	  wait    = true
//	  retry   = "100ms"
//	}
//
// When `use = "lock.<name>"` is present, the block becomes a reference to a
// top-level reusable lock block (see parseNamedLockBlock). All other fields
// are optional in that case and act as attribute-level overrides on top of
// the named base; the reference is folded in by ResolveReferences.
func parseLockBlock(block *hcl.Block, ctx *hcl.EvalContext) (*flow.LockConfig, error) {
	return parseLockBody(block, ctx, false)
}

// parseNamedLockBlock parses a top-level `lock "<name>" { ... }` block. It
// must specify a key because there is no base to merge against. The resulting
// LockConfig is registered in Configuration.NamedLocks and can be referenced
// from flow-level lock blocks via `use = "lock.<name>"`.
func parseNamedLockBlock(block *hcl.Block, ctx *hcl.EvalContext) (*flow.LockConfig, error) {
	if len(block.Labels) < 1 {
		return nil, fmt.Errorf("lock block requires a name label when declared at top level")
	}
	lock, err := parseLockBody(block, ctx, true)
	if err != nil {
		return nil, err
	}
	lock.Name = block.Labels[0]
	return lock, nil
}

// parseLockBody is the shared implementation used by inline and named lock
// blocks. When strict is true (named top-level) the block must specify a key
// and cannot carry a `use`. When strict is false (inline) the key is optional
// only when this block references a named base (`use != ""`); a self-contained
// inline lock still requires a key.
func parseLockBody(block *hcl.Block, ctx *hcl.EvalContext, strict bool) (*flow.LockConfig, error) {
	schema := &hcl.BodySchema{
		Attributes: []hcl.AttributeSchema{
			{Name: "use"},
			{Name: "key"},
			{Name: "timeout"},
			{Name: "wait"},
			{Name: "retry"},
		},
		Blocks: []hcl.BlockHeaderSchema{
			{Type: "storage"},
		},
	}

	content, diags := block.Body.Content(schema)
	if diags.HasErrors() {
		return nil, fmt.Errorf("lock block content error: %s", diags.Error())
	}

	lock := &flow.LockConfig{}

	if attr, ok := content.Attributes["use"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("lock use error: %s", diags.Error())
		}
		lock.Use = parseRefName("lock", stringOrEmpty(val))
	}

	for _, nestedBlock := range content.Blocks {
		if nestedBlock.Type == "storage" {
			storage, err := parseSyncStorageBlock(nestedBlock, ctx)
			if err != nil {
				return nil, fmt.Errorf("lock storage error: %w", err)
			}
			lock.Storage = storage
		}
	}

	if attr, ok := content.Attributes["key"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("lock key error: %s", diags.Error())
		}
		lock.Key = stringOrEmpty(val)
	}

	if attr, ok := content.Attributes["timeout"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("lock timeout error: %s", diags.Error())
		}
		lock.Timeout = stringOrEmpty(val)
	}

	if attr, ok := content.Attributes["wait"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("lock wait error: %s", diags.Error())
		}
		lock.Wait = boolOrFalse(val)
	}

	if attr, ok := content.Attributes["retry"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("lock retry error: %s", diags.Error())
		}
		lock.Retry = stringOrEmpty(val)
	}

	if strict {
		if lock.Use != "" {
			return nil, fmt.Errorf("top-level lock %q cannot use `use` — that's for inline references", block.Labels[0])
		}
		if lock.Key == "" {
			return nil, fmt.Errorf("top-level lock %q must specify a key expression", block.Labels[0])
		}
	} else if lock.Use == "" && lock.Key == "" {
		// Inline lock without `use` must be self-contained (current behavior).
		return nil, fmt.Errorf("lock block must specify a key expression (or `use` a named one)")
	}

	return lock, nil
}

// parseSequenceGuardBlock parses a sequence_guard block in a flow.
// Supports format:
//
//	sequence_guard {
//	  storage {
//	    driver = "redis"
//	    url    = "redis://localhost:6379"
//	  }
//	  key      = "'sku:' + input.body.sku"
//	  sequence = "input.body.jobId"
//	  on_older = "ack"
//	  ttl      = "30d"
//	}
//
// When `use = "sequence_guard.<name>"` is present, the block references a
// top-level reusable sequence_guard block and every other field is an optional
// override.
func parseSequenceGuardBlock(block *hcl.Block, ctx *hcl.EvalContext) (*flow.SequenceGuardConfig, error) {
	return parseSequenceGuardBody(block, ctx, false)
}

// parseNamedSequenceGuardBlock parses a top-level
// `sequence_guard "<name>" { ... }` block, registered in
// Configuration.NamedSequenceGuards and referenced via
// use = "sequence_guard.<name>".
func parseNamedSequenceGuardBlock(block *hcl.Block, ctx *hcl.EvalContext) (*flow.SequenceGuardConfig, error) {
	if len(block.Labels) < 1 {
		return nil, fmt.Errorf("sequence_guard block requires a name label when declared at top level")
	}
	sg, err := parseSequenceGuardBody(block, ctx, true)
	if err != nil {
		return nil, err
	}
	sg.Name = block.Labels[0]
	return sg, nil
}

// parseSequenceGuardBody is shared by inline and named sequence_guard blocks.
// Strict (named top-level) requires key + sequence + storage and forbids
// `use`. Inline blocks require the same unless they reference a named base.
func parseSequenceGuardBody(block *hcl.Block, ctx *hcl.EvalContext, strict bool) (*flow.SequenceGuardConfig, error) {
	schema := &hcl.BodySchema{
		Attributes: []hcl.AttributeSchema{
			{Name: "use"},
			{Name: "key"},
			{Name: "sequence"},
			{Name: "on_older"},
			{Name: "ttl"},
		},
		Blocks: []hcl.BlockHeaderSchema{
			{Type: "storage"},
		},
	}

	content, diags := block.Body.Content(schema)
	if diags.HasErrors() {
		return nil, fmt.Errorf("sequence_guard block content error: %s", diags.Error())
	}

	sg := &flow.SequenceGuardConfig{}

	if attr, ok := content.Attributes["use"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("sequence_guard use error: %s", diags.Error())
		}
		sg.Use = parseRefName("sequence_guard", stringOrEmpty(val))
	}

	for _, nestedBlock := range content.Blocks {
		if nestedBlock.Type == "storage" {
			storage, err := parseSyncStorageBlock(nestedBlock, ctx)
			if err != nil {
				return nil, fmt.Errorf("sequence_guard storage error: %w", err)
			}
			sg.Storage = storage
		}
	}

	if attr, ok := content.Attributes["key"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("sequence_guard key error: %s", diags.Error())
		}
		sg.Key = stringOrEmpty(val)
	}

	if attr, ok := content.Attributes["sequence"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("sequence_guard sequence error: %s", diags.Error())
		}
		sg.Sequence = stringOrEmpty(val)
	}

	if attr, ok := content.Attributes["on_older"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("sequence_guard on_older error: %s", diags.Error())
		}
		policy := stringOrEmpty(val)
		switch policy {
		case "", "ack", "reject", "requeue":
			sg.OnOlder = policy
		default:
			return nil, fmt.Errorf("sequence_guard on_older must be ack, reject, or requeue (got %q)", policy)
		}
	}

	if attr, ok := content.Attributes["ttl"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("sequence_guard ttl error: %s", diags.Error())
		}
		sg.TTL = stringOrEmpty(val)
	}

	if strict {
		if sg.Use != "" {
			return nil, fmt.Errorf("top-level sequence_guard %q cannot use `use` — that's for inline references", block.Labels[0])
		}
		if sg.Key == "" {
			return nil, fmt.Errorf("top-level sequence_guard %q must specify a key expression", block.Labels[0])
		}
		if sg.Sequence == "" {
			return nil, fmt.Errorf("top-level sequence_guard %q must specify a sequence expression", block.Labels[0])
		}
		if sg.Storage == nil {
			return nil, fmt.Errorf("top-level sequence_guard %q requires a storage block", block.Labels[0])
		}
	} else if sg.Use == "" {
		// Self-contained inline sequence_guard (current behavior): key +
		// sequence + storage all required.
		if sg.Key == "" {
			return nil, fmt.Errorf("sequence_guard block must specify a key expression (or `use` a named one)")
		}
		if sg.Sequence == "" {
			return nil, fmt.Errorf("sequence_guard block must specify a sequence expression (or `use` a named one)")
		}
		if sg.Storage == nil {
			return nil, fmt.Errorf("sequence_guard requires a storage block (or `use` a named one)")
		}
	}

	return sg, nil
}

// parseSemaphoreBlock parses a semaphore block in a flow.
//
// When `use = "semaphore.<name>"` is present, the block references a top-level
// reusable semaphore block and every other field is an optional override.
func parseSemaphoreBlock(block *hcl.Block, ctx *hcl.EvalContext) (*flow.SemaphoreConfig, error) {
	return parseSemaphoreBody(block, ctx, false)
}

// parseNamedSemaphoreBlock parses a top-level `semaphore "<name>" { ... }`
// block, registered in Configuration.NamedSemaphores and referenced via
// use = "semaphore.<name>".
func parseNamedSemaphoreBlock(block *hcl.Block, ctx *hcl.EvalContext) (*flow.SemaphoreConfig, error) {
	if len(block.Labels) < 1 {
		return nil, fmt.Errorf("semaphore block requires a name label when declared at top level")
	}
	sem, err := parseSemaphoreBody(block, ctx, true)
	if err != nil {
		return nil, err
	}
	sem.Name = block.Labels[0]
	return sem, nil
}

// parseSemaphoreBody is shared by inline and named semaphore blocks. Strict
// (named top-level) requires key + a positive max_permits and forbids `use`.
// Inline blocks require the same unless they reference a named base.
func parseSemaphoreBody(block *hcl.Block, ctx *hcl.EvalContext, strict bool) (*flow.SemaphoreConfig, error) {
	schema := &hcl.BodySchema{
		Attributes: []hcl.AttributeSchema{
			{Name: "use"},
			{Name: "key"},
			{Name: "max_permits"},
			// The name the reference page's example uses, beside a sentence
			// saying the two are the same setting. They were not: a semaphore
			// written the documented way was refused as an unsupported
			// argument.
			{Name: "limit"},
			{Name: "timeout"},
			{Name: "lease"},
		},
		Blocks: []hcl.BlockHeaderSchema{
			{Type: "storage"},
		},
	}

	content, diags := block.Body.Content(schema)
	if diags.HasErrors() {
		return nil, fmt.Errorf("semaphore block content error: %s", diags.Error())
	}

	sem := &flow.SemaphoreConfig{}

	if attr, ok := content.Attributes["use"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("semaphore use error: %s", diags.Error())
		}
		sem.Use = parseRefName("semaphore", stringOrEmpty(val))
	}

	for _, nestedBlock := range content.Blocks {
		if nestedBlock.Type == "storage" {
			storage, err := parseSyncStorageBlock(nestedBlock, ctx)
			if err != nil {
				return nil, fmt.Errorf("semaphore storage error: %w", err)
			}
			sem.Storage = storage
		}
	}

	if attr, ok := content.Attributes["key"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("semaphore key error: %s", diags.Error())
		}
		sem.Key = stringOrEmpty(val)
	}

	if attr, ok := content.Attributes["max_permits"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("semaphore max_permits error: %s", diags.Error())
		}
		permits, err := coerceInt(val)
		if err != nil {
			return nil, fmt.Errorf("semaphore max_permits error: %s", err)
		}
		sem.MaxPermits = permits
	}

	if attr, ok := content.Attributes["limit"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("semaphore limit error: %s", diags.Error())
		}
		permits, err := coerceInt(val)
		if err != nil {
			return nil, fmt.Errorf("semaphore limit error: %s", err)
		}
		sem.MaxPermits = permits
	}

	if attr, ok := content.Attributes["timeout"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("semaphore timeout error: %s", diags.Error())
		}
		sem.Timeout = stringOrEmpty(val)
	}

	if attr, ok := content.Attributes["lease"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("semaphore lease error: %s", diags.Error())
		}
		sem.Lease = stringOrEmpty(val)
	}

	if strict {
		if sem.Use != "" {
			return nil, fmt.Errorf("top-level semaphore %q cannot use `use` — that's for inline references", block.Labels[0])
		}
		if sem.Key == "" {
			return nil, fmt.Errorf("top-level semaphore %q must specify a key expression", block.Labels[0])
		}
		if sem.MaxPermits <= 0 {
			return nil, fmt.Errorf("top-level semaphore %q must specify a positive max_permits", block.Labels[0])
		}
	} else if sem.Use == "" {
		// Self-contained inline semaphore (current behavior): key + max_permits required.
		if sem.Key == "" {
			return nil, fmt.Errorf("semaphore block must specify a key expression (or `use` a named one)")
		}
		if sem.MaxPermits <= 0 {
			return nil, fmt.Errorf("semaphore block must specify a positive max_permits (or `use` a named one)")
		}
	}

	return sem, nil
}

// parseCoordinateBlock parses a coordinate block in a flow.
// Supports format:
//
//	coordinate {
//	  storage {
//	    driver = "redis"
//	    url    = "redis://localhost:6379"
//	  }
//	  timeout              = "60s"
//	  on_timeout           = "fail"
//	  max_retries          = 3
//	  max_concurrent_waits = 10
//
//	  wait {
//	    when = "input.headers.type == 'child'"
//	    for  = "'parent:' + input.headers.parent_id + ':ready'"
//	  }
//
//	  signal {
//	    when = "input.headers.type == 'parent'"
//	    emit = "'parent:' + input.body.id + ':ready'"
//	    ttl  = "5m"
//	  }
//
//	  preflight {
//	    connector = "postgres"
//	    query     = "SELECT 1 FROM entities WHERE id = :parent_id"
//	    params    = { parent_id = "input.headers.parent_id" }
//	    if_exists = "pass"
//	  }
//	}
func parseCoordinateBlock(block *hcl.Block, ctx *hcl.EvalContext) (*flow.CoordinateConfig, error) {
	return parseCoordinateBody(block, ctx, false)
}

// parseNamedCoordinateBlock parses a top-level `coordinate "<name>" { ... }`
// block, registered in Configuration.NamedCoordinates and referenced via
// use = "coordinate.<name>".
func parseNamedCoordinateBlock(block *hcl.Block, ctx *hcl.EvalContext) (*flow.CoordinateConfig, error) {
	if len(block.Labels) < 1 {
		return nil, fmt.Errorf("coordinate block requires a name label when declared at top level")
	}
	coord, err := parseCoordinateBody(block, ctx, true)
	if err != nil {
		return nil, err
	}
	coord.Name = block.Labels[0]
	return coord, nil
}

// parseCoordinateBody is shared by inline and named coordinate blocks. Strict
// (named top-level) requires a storage block and forbids `use`.
func parseCoordinateBody(block *hcl.Block, ctx *hcl.EvalContext, strict bool) (*flow.CoordinateConfig, error) {
	schema := &hcl.BodySchema{
		Attributes: []hcl.AttributeSchema{
			{Name: "use"},
			{Name: "timeout"},
			{Name: "on_timeout"},
			{Name: "max_retries"},
			{Name: "max_concurrent_waits"},
		},
		Blocks: []hcl.BlockHeaderSchema{
			{Type: "storage"},
			{Type: "wait"},
			{Type: "signal"},
			{Type: "preflight"},
		},
	}

	content, diags := block.Body.Content(schema)
	if diags.HasErrors() {
		return nil, fmt.Errorf("coordinate block content error: %s", diags.Error())
	}

	coord := &flow.CoordinateConfig{}

	if attr, ok := content.Attributes["use"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("coordinate use error: %s", diags.Error())
		}
		coord.Use = parseRefName("coordinate", stringOrEmpty(val))
	}

	if attr, ok := content.Attributes["timeout"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("coordinate timeout error: %s", diags.Error())
		}
		coord.Timeout = stringOrEmpty(val)
	}

	if attr, ok := content.Attributes["on_timeout"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("coordinate on_timeout error: %s", diags.Error())
		}
		coord.OnTimeout = stringOrEmpty(val)
	}

	if attr, ok := content.Attributes["max_retries"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("coordinate max_retries error: %s", diags.Error())
		}
		retries, err := coerceInt(val)
		if err != nil {
			return nil, fmt.Errorf("coordinate max_retries error: %s", err)
		}
		coord.MaxRetries = retries
	}

	if attr, ok := content.Attributes["max_concurrent_waits"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("coordinate max_concurrent_waits error: %s", diags.Error())
		}
		waits, err := coerceInt(val)
		if err != nil {
			return nil, fmt.Errorf("coordinate max_concurrent_waits error: %s", err)
		}
		coord.MaxConcurrentWaits = waits
	}

	for _, nestedBlock := range content.Blocks {
		switch nestedBlock.Type {
		case "storage":
			storage, err := parseSyncStorageBlock(nestedBlock, ctx)
			if err != nil {
				return nil, fmt.Errorf("coordinate storage error: %w", err)
			}
			coord.Storage = storage

		case "wait":
			wait, err := parseWaitBlock(nestedBlock, ctx)
			if err != nil {
				return nil, fmt.Errorf("wait block error: %w", err)
			}
			coord.Wait = wait

		case "signal":
			signal, err := parseSignalBlock(nestedBlock, ctx)
			if err != nil {
				return nil, fmt.Errorf("signal block error: %w", err)
			}
			coord.Signal = signal

		case "preflight":
			preflight, err := parsePreflightBlock(nestedBlock, ctx)
			if err != nil {
				return nil, fmt.Errorf("preflight block error: %w", err)
			}
			coord.Preflight = preflight
		}
	}

	if strict {
		if coord.Use != "" {
			return nil, fmt.Errorf("top-level coordinate %q cannot use `use` — that's for inline references", block.Labels[0])
		}
		if coord.Storage == nil {
			return nil, fmt.Errorf("top-level coordinate %q requires a storage block", block.Labels[0])
		}
	}

	return coord, nil
}

// parseSyncStorageBlock parses an inline storage block for sync primitives.
func parseSyncStorageBlock(block *hcl.Block, ctx *hcl.EvalContext) (*flow.SyncStorageConfig, error) {
	schema := &hcl.BodySchema{
		Attributes: []hcl.AttributeSchema{
			{Name: "driver", Required: true},
			{Name: "url"},
			{Name: "host"},
			{Name: "port"},
			{Name: "password"},
			{Name: "db"},
		},
	}

	content, diags := block.Body.Content(schema)
	if diags.HasErrors() {
		return nil, fmt.Errorf("storage block content error: %s", diags.Error())
	}

	cfg := &flow.SyncStorageConfig{}

	if attr, ok := content.Attributes["driver"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("storage driver error: %s", diags.Error())
		}
		cfg.Driver = stringOrEmpty(val)
	}

	if attr, ok := content.Attributes["url"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("storage url error: %s", diags.Error())
		}
		cfg.URL = stringOrEmpty(val)
	}

	if attr, ok := content.Attributes["host"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("storage host error: %s", diags.Error())
		}
		cfg.Host = stringOrEmpty(val)
	}

	if attr, ok := content.Attributes["port"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("storage port error: %s", diags.Error())
		}
		port, err := coerceInt(val)
		if err != nil {
			return nil, fmt.Errorf("storage port error: %s", err)
		}
		cfg.Port = port
	}

	if attr, ok := content.Attributes["password"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("storage password error: %s", diags.Error())
		}
		cfg.Password = stringOrEmpty(val)
	}

	if attr, ok := content.Attributes["db"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("storage db error: %s", diags.Error())
		}
		db, err := coerceInt(val)
		if err != nil {
			return nil, fmt.Errorf("storage db error: %s", err)
		}
		cfg.DB = db
	}

	return cfg, nil
}

// parseWaitBlock parses a wait block inside coordinate.
func parseWaitBlock(block *hcl.Block, ctx *hcl.EvalContext) (*flow.WaitConfig, error) {
	schema := &hcl.BodySchema{
		Attributes: []hcl.AttributeSchema{
			{Name: "when", Required: true},
			{Name: "for", Required: true},
		},
	}

	content, diags := block.Body.Content(schema)
	if diags.HasErrors() {
		return nil, fmt.Errorf("wait block content error: %s", diags.Error())
	}

	wait := &flow.WaitConfig{}

	if attr, ok := content.Attributes["when"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("wait when error: %s", diags.Error())
		}
		wait.When = stringOrEmpty(val)
	}

	if attr, ok := content.Attributes["for"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("wait for error: %s", diags.Error())
		}
		wait.For = stringOrEmpty(val)
	}

	return wait, nil
}

// parseSignalBlock parses a signal block inside coordinate.
func parseSignalBlock(block *hcl.Block, ctx *hcl.EvalContext) (*flow.SignalConfig, error) {
	schema := &hcl.BodySchema{
		Attributes: []hcl.AttributeSchema{
			{Name: "when", Required: true},
			{Name: "emit", Required: true},
			{Name: "ttl"},
		},
	}

	content, diags := block.Body.Content(schema)
	if diags.HasErrors() {
		return nil, fmt.Errorf("signal block content error: %s", diags.Error())
	}

	signal := &flow.SignalConfig{}

	if attr, ok := content.Attributes["when"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("signal when error: %s", diags.Error())
		}
		signal.When = stringOrEmpty(val)
	}

	if attr, ok := content.Attributes["emit"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("signal emit error: %s", diags.Error())
		}
		signal.Emit = stringOrEmpty(val)
	}

	if attr, ok := content.Attributes["ttl"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("signal ttl error: %s", diags.Error())
		}
		signal.TTL = stringOrEmpty(val)
	}

	return signal, nil
}

// parsePreflightBlock parses a preflight block inside coordinate.
func parsePreflightBlock(block *hcl.Block, ctx *hcl.EvalContext) (*flow.PreflightConfig, error) {
	schema := &hcl.BodySchema{
		Attributes: []hcl.AttributeSchema{
			{Name: "connector", Required: true},
			{Name: "query", Required: true},
			{Name: "params"},
			{Name: "if_exists"},
		},
	}

	content, diags := block.Body.Content(schema)
	if diags.HasErrors() {
		return nil, fmt.Errorf("preflight block content error: %s", diags.Error())
	}

	preflight := &flow.PreflightConfig{
		Params: make(map[string]string),
	}

	if attr, ok := content.Attributes["connector"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("preflight connector error: %s", diags.Error())
		}
		preflight.Connector = parseConnectorReference(stringOrEmpty(val))
	}

	if attr, ok := content.Attributes["query"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("preflight query error: %s", diags.Error())
		}
		preflight.Query = stringOrEmpty(val)
	}

	if attr, ok := content.Attributes["params"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("preflight params error: %s", diags.Error())
		}
		if val.Type().IsObjectType() || val.Type().IsMapType() {
			for it := val.ElementIterator(); it.Next(); {
				k, v := it.Element()
				preflight.Params[stringOrEmpty(k)] = stringOrEmpty(v)
			}
		}
	}

	if attr, ok := content.Attributes["if_exists"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("preflight if_exists error: %s", diags.Error())
		}
		preflight.IfExists = stringOrEmpty(val)
	}

	return preflight, nil
}

// parseBatchBlock parses a batch block for chunk-based data processing.
// Example:
//
//	batch {
//	  source     = "old_db"
//	  query      = "SELECT * FROM users ORDER BY id"
//	  chunk_size = 100
//	  on_error   = "continue"
//
//	  transform { ... }
//
//	  to {
//	    connector = "new_db"
//	    target    = "users"
//	    operation = "INSERT"
//	  }
//	}
func parseBatchBlock(block *hcl.Block, ctx *hcl.EvalContext) (*flow.BatchConfig, error) {
	batch := &flow.BatchConfig{
		ChunkSize: 100,
		OnError:   "stop",
		Params:    make(map[string]interface{}),
	}

	schema := &hcl.BodySchema{
		Attributes: []hcl.AttributeSchema{
			{Name: "source", Required: true},
			{Name: "query"},
			{Name: "params"},
			{Name: "chunk_size"},
			{Name: "on_error"},
		},
		Blocks: []hcl.BlockHeaderSchema{
			{Type: "transform"},
			{Type: "to"},
		},
	}

	content, diags := block.Body.Content(schema)
	if diags.HasErrors() {
		return nil, fmt.Errorf("batch block content error: %s", diags.Error())
	}

	// Parse source (required)
	if attr, ok := content.Attributes["source"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("batch source error: %s", diags.Error())
		}
		batch.Source = parseConnectorReference(stringOrEmpty(val))
	}

	// Parse query
	if attr, ok := content.Attributes["query"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("batch query error: %s", diags.Error())
		}
		batch.Query = stringOrEmpty(val)
	}

	// Parse params
	if attr, ok := content.Attributes["params"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("batch params error: %s", diags.Error())
		}
		batch.Params = ctyValueToMap(val)
	}

	// Parse chunk_size
	if attr, ok := content.Attributes["chunk_size"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("batch chunk_size error: %s", diags.Error())
		}
		size, err := coerceInt(val)
		if err != nil {
			return nil, fmt.Errorf("batch chunk_size error: %s", err)
		}
		batch.ChunkSize = size
	}

	// Parse on_error
	if attr, ok := content.Attributes["on_error"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("batch on_error error: %s", diags.Error())
		}
		batch.OnError = stringOrEmpty(val)
	}

	// Parse nested blocks
	for _, nestedBlock := range content.Blocks {
		switch nestedBlock.Type {
		case "transform":
			t, err := parseTransformBlock(nestedBlock, ctx)
			if err != nil {
				return nil, fmt.Errorf("batch transform error: %w", err)
			}
			batch.Transform = t

		case "to":
			to, err := parseToBlock(nestedBlock, ctx)
			if err != nil {
				return nil, fmt.Errorf("batch to error: %w", err)
			}
			batch.To = to
		}
	}

	if batch.To == nil {
		return nil, fmt.Errorf("batch block requires a to block")
	}

	return batch, nil
}

// parseStateTransitionBlock parses a state_transition block inside a flow.
func parseStateTransitionBlock(block *hcl.Block, ctx *hcl.EvalContext) (*flow.StateTransitionConfig, error) {
	schema := &hcl.BodySchema{
		Attributes: []hcl.AttributeSchema{
			{Name: "machine", Required: true},
			{Name: "entity", Required: true},
			{Name: "id", Required: true},
			{Name: "event", Required: true},
			{Name: "data"},
			{Name: "connector"},
		},
	}

	content, diags := block.Body.Content(schema)
	if diags.HasErrors() {
		return nil, fmt.Errorf("state_transition block content error: %s", diags.Error())
	}

	st := &flow.StateTransitionConfig{}

	if attr, ok := content.Attributes["machine"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("state_transition machine error: %s", diags.Error())
		}
		st.Machine = stringOrEmpty(val)
	}

	if attr, ok := content.Attributes["entity"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("state_transition entity error: %s", diags.Error())
		}
		st.Entity = stringOrEmpty(val)
	}

	if attr, ok := content.Attributes["id"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("state_transition id error: %s", diags.Error())
		}
		st.ID = stringOrEmpty(val)
	}

	if attr, ok := content.Attributes["event"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("state_transition event error: %s", diags.Error())
		}
		st.Event = stringOrEmpty(val)
	}

	if attr, ok := content.Attributes["data"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if !diags.HasErrors() {
			st.Data = stringOrEmpty(val)
		}
	}

	if attr, ok := content.Attributes["connector"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("state_transition connector error: %s", diags.Error())
		}
		st.Connector = stringOrEmpty(val)
	}

	return st, nil
}

// parseFacetFingerprint reads the fingerprint block of one dedupe facet.
// A facet without one tracks nothing and would silently never change, so it
// is refused rather than accepted as an empty projection.
func parseFacetFingerprint(block *hcl.Block, ctx *hcl.EvalContext, facet string) (map[string]string, error) {
	schema := &hcl.BodySchema{
		Blocks: []hcl.BlockHeaderSchema{{Type: "fingerprint"}},
	}
	content, diags := block.Body.Content(schema)
	if diags.HasErrors() {
		return nil, fmt.Errorf("dedupe facet %q: %s", facet, diags.Error())
	}

	var fingerprintBlock *hcl.Block
	for _, b := range content.Blocks {
		if b.Type != "fingerprint" {
			continue
		}
		if fingerprintBlock != nil {
			return nil, fmt.Errorf("dedupe facet %q must contain exactly one fingerprint block", facet)
		}
		fingerprintBlock = b
	}
	if fingerprintBlock == nil {
		return nil, fmt.Errorf("dedupe facet %q must contain a fingerprint block", facet)
	}

	attrs, diags := fingerprintBlock.Body.JustAttributes()
	if diags.HasErrors() {
		return nil, fmt.Errorf("dedupe facet %q fingerprint block error: %s", facet, diags.Error())
	}
	if len(attrs) == 0 {
		return nil, fmt.Errorf("dedupe facet %q fingerprint block must define at least one named expression", facet)
	}

	fingerprint := make(map[string]string, len(attrs))
	for name, attr := range attrs {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			fingerprint[name] = extractExpressionText(attr.Expr)
			continue
		}
		fingerprint[name] = stringOrEmpty(val)
	}
	return fingerprint, nil
}
