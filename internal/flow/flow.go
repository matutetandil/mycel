// Package flow defines the core interfaces for data flows.
// Flows represent the movement of data from source to destination.
package flow

import (
	"context"
	"fmt"
)

// Flow represents a data flow from source to destination.
// Single Responsibility Principle - each flow handles ONE data movement.
type Flow interface {
	// Name returns the flow identifier as defined in HCL.
	Name() string

	// Execute runs the flow with the given input and returns output.
	Execute(ctx context.Context, input *Input) (*Output, error)
}

// Input represents the input data for a flow execution.
type Input struct {
	// Data is the primary input payload (e.g., request body).
	Data map[string]interface{}

	// Headers are HTTP headers or equivalent metadata.
	Headers map[string]string

	// Params are URL path parameters (e.g., :id).
	Params map[string]string

	// Query are query string parameters.
	Query map[string]string
}

// NewInput creates a new empty input.
func NewInput() *Input {
	return &Input{
		Data:    make(map[string]interface{}),
		Headers: make(map[string]string),
		Params:  make(map[string]string),
		Query:   make(map[string]string),
	}
}

// Output represents the output of a flow execution.
type Output struct {
	// Data is the response payload.
	Data interface{}

	// StatusCode is the HTTP status code (or equivalent).
	StatusCode int

	// Headers are response headers.
	Headers map[string]string

	// Error contains any error message.
	Error string
}

// NewOutput creates a successful output with data.
func NewOutput(data interface{}) *Output {
	return &Output{
		Data:       data,
		StatusCode: 200,
		Headers:    make(map[string]string),
	}
}

// NewErrorOutput creates an error output.
func NewErrorOutput(statusCode int, message string) *Output {
	return &Output{
		StatusCode: statusCode,
		Error:      message,
		Headers:    make(map[string]string),
	}
}

// Config holds flow configuration from HCL.
type Config struct {
	// Name is the flow identifier.
	Name string

	// SourceFile is the path to the HCL file that defined this flow.
	// Used for duplicate name detection and error reporting.
	SourceFile string

	// When defines the flow trigger schedule.
	// Values: "always" (default), cron expression, or "@every X"
	When string

	// From defines the source of the flow.
	From *FromConfig

	// Accept defines a business-level gate that runs after filter but before transform.
	// Unlike filter (which determines if a message belongs to this flow),
	// accept determines if this flow should process the message.
	// When the condition is false, on_reject controls the disposition (ack/reject/requeue).
	Accept *AcceptConfig

	// To defines the destination of the flow (single destination).
	To *ToConfig

	// MultiTo defines multiple destinations for the flow (fan-out pattern).
	// When specified, writes to all destinations (in parallel by default).
	MultiTo []*ToConfig

	// Returns specifies the GraphQL return type for this flow.
	// Used in HCL-first mode to define typed responses.
	// Supports formats: "User", "User[]", "[User!]!", "User!"
	Returns string

	// Args declares the arguments of the GraphQL field this flow serves, in
	// HCL-first mode. When present it is the field's whole argument list:
	// nothing is inferred from steps or queries. Sorted by name.
	Args []*ArgConfig

	// Lock defines mutex locking for this flow.
	Lock *LockConfig

	// Semaphore defines concurrency limiting for this flow.
	Semaphore *SemaphoreConfig

	// Coordinate defines signal/wait coordination for this flow.
	Coordinate *CoordinateConfig

	// SequenceGuard rejects messages whose sequence number is not strictly
	// greater than the last one observed for the same key. Used to prevent
	// out-of-order delivery from regressing per-resource state (e.g. an old
	// product update overwriting a newer one).
	SequenceGuard *SequenceGuardConfig

	// Cache defines caching behavior for this flow.
	Cache *CacheConfig

	// Validate defines validation rules.
	Validate *ValidateConfig

	// Steps are intermediate connector calls executed before transform.
	// Results are available as step.<name>.* in transform expressions.
	Steps []*StepConfig

	// Enrichments are data lookups from other connectors (flow-level).
	// These are executed before transform and results are available as enriched.*
	Enrichments []*EnrichConfig

	// Transform defines transformation rules applied to input BEFORE sending to destination.
	Transform *TransformConfig

	// Response defines transformation rules applied to the result AFTER receiving from destination.
	// Available variables: input (original request), output (destination result).
	// For echo flows (no "to" block), only input is available.
	Response map[string]string

	// ResponseOrder lists the Response keys in the order they were declared,
	// for the same reason as TransformConfig.Order.
	ResponseOrder []string

	// ResponseUse, when set, names a top-level reusable response block whose
	// mappings form the base for Response. The flow's own Response entries (if
	// any) override the named base key by key, same as transform. It is a
	// parse-time marker resolved by the parser's ResolveReferences pass into a
	// fully materialized Response map; the runtime only ever reads Response and
	// ignores this field. Kept after resolution for tracing/debugging.
	ResponseUse string

	// Require defines authorization requirements.
	Require *RequireConfig

	// After defines post-execution actions (cache invalidation, notifications, etc.)
	After *AfterConfig

	// ErrorHandling defines error handling behavior.
	ErrorHandling *ErrorHandlingConfig

	// Dedupe defines deduplication behavior for the flow.
	Dedupe *DedupeConfig

	// Entity marks this flow as a federated entity resolver.
	// The value is the entity type name (e.g., "Product").
	// When set, this flow resolves _entities queries for the given type.
	Entity string

	// Batch defines batch processing configuration for chunked data operations.
	// When set, the flow reads from the source in pages and writes to a target.
	Batch *BatchConfig

	// StateTransition triggers a state machine transition during flow execution.
	StateTransition *StateTransitionConfig

	// Idempotency defines idempotency key configuration.
	// When set, duplicate requests with the same key return the cached result.
	Idempotency *IdempotencyConfig

	// Async makes the flow return 202 Accepted immediately.
	// The flow executes in the background and stores the result.
	// A status endpoint is auto-registered at GET /jobs/:job_id.
	Async *AsyncConfig
}

// StateTransitionConfig defines a state machine transition within a flow.
type StateTransitionConfig struct {
	// Machine is the state machine name to use.
	Machine string

	// Entity is the table/entity name where state is stored.
	Entity string

	// ID is a CEL expression that resolves to the entity ID.
	ID string

	// Event is a CEL expression that resolves to the event name.
	Event string

	// Data is a CEL expression that resolves to additional transition data.
	Data string

	// Connector holds the entity whose state this is.
	//
	// Without it the engine tried every connector in turn and used the first
	// that did not fail, which in a service with more than one is decided by
	// map iteration order — a state has been written to a message queue that
	// happily accepted it. When this is empty the flow's own destination is
	// used, which is what the entity is read from and written to anyway.
	Connector string
}

// StepConfig defines an intermediate connector call within a flow.
// Steps allow calling connectors and using their results in subsequent
// steps or transforms.
type StepConfig struct {
	// Name is the step identifier (used as step.<name> in expressions).
	Name string

	// Connector is the connector to call. A step calls a connector or a flow.
	Connector string

	// Flow is the flow to call instead of a connector (#147). It runs as if it
	// had been requested directly, with Input as its input.
	Flow string

	// ForEach is a CEL list: the flow is called once per element, with the
	// element bound to `each` and its index to `each_index`, and the step's
	// value is the list of answers in input order. Empty calls it once.
	ForEach string

	// Input is the called flow's input, as CEL expressions evaluated with
	// input, step, each and each_index in scope.
	Input map[string]interface{}

	// Concurrency is how many elements of ForEach run at once; 0 means 1.
	Concurrency int

	// When is a CEL expression that determines if this step should execute.
	// If empty or evaluates to true, the step executes.
	// Example: "input.include_prices == true"
	When string

	// Timeout is the maximum time to wait for this step (e.g., "30s").
	Timeout string

	// OnError defines what to do if this step fails: "fail", "skip", "default".
	OnError string

	// Default is the default value to use if OnError is "default".
	Default interface{}

	// Envelope wraps the outgoing payload under a single root key before it
	// reaches the connector. Same semantics as ToConfig.Envelope. Empty means
	// no wrapping.
	Envelope string

	// ConnectorParams holds all connector-specific parameters.
	// Populated by the parser from the HCL block attributes.
	// Access via getter methods (GetOperation, GetTarget, etc.).
	ConnectorParams map[string]interface{}
}

// GetOperation returns the operation from ConnectorParams.
func (s *StepConfig) GetOperation() string {
	return getStringParam(s.ConnectorParams, "operation", "")
}

// GetFormat returns the format from ConnectorParams.
func (s *StepConfig) GetFormat() string {
	return getStringParam(s.ConnectorParams, "format", "")
}

// GetTarget returns the target from ConnectorParams.
func (s *StepConfig) GetTarget() string {
	return getStringParam(s.ConnectorParams, "target", "")
}

// GetQuery returns the query from ConnectorParams.
func (s *StepConfig) GetQuery() string {
	return getStringParam(s.ConnectorParams, "query", "")
}

// GetBody returns the body from ConnectorParams.
func (s *StepConfig) GetBody() map[string]interface{} {
	return getMapParam(s.ConnectorParams, "body", nil)
}

// GetParams returns the params from ConnectorParams.
func (s *StepConfig) GetParams() map[string]interface{} {
	return getMapParam(s.ConnectorParams, "params", nil)
}

// GetHeaders returns the request headers the step declares, as written: the
// values are CEL expressions or constants, evaluated per request.
func (s *StepConfig) GetHeaders() map[string]interface{} {
	return getMapParam(s.ConnectorParams, "headers", nil)
}

// GetCELParams returns the step's cel_params (#191): named values that are
// always CEL expressions, evaluated per request and bound keeping their type,
// beside params, whose strings are expressions only when they mention input.
// or step.
func (s *StepConfig) GetCELParams() map[string]interface{} {
	return getMapParam(s.ConnectorParams, "cel_params", nil)
}

// GetPipeline returns the aggregation pipeline the step runs (#190), as
// written: a list of single-key stage maps, or nil when there is none.
func (s *StepConfig) GetPipeline() interface{} {
	if s == nil || s.ConnectorParams == nil {
		return nil
	}
	return s.ConnectorParams["pipeline"]
}

// FromConfig defines the flow source.
type FromConfig struct {
	// Connector is the source connector name.
	Connector string

	// Filter is a CEL expression to filter incoming requests/messages (legacy string syntax).
	// If the expression evaluates to false, the request is skipped.
	// Example: "input.metadata.origin != 'internal'"
	Filter string

	// FilterConfig holds the extended filter configuration (block syntax).
	// When set, takes precedence over Filter string.
	FilterConfig *FilterConfig

	// ConnectorParams holds all connector-specific parameters.
	// Populated by the parser from the HCL block attributes.
	// Access via getter methods (GetOperation, GetFormat).
	ConnectorParams map[string]interface{}
}

// A scheduled flow has no from block at all, so every one of these answers for
// a nil receiver rather than crashing the service that reads it. The runtime
// asked a scheduled flow what it was triggered by in three separate places, and
// each one took the process down.

// GetOperation returns the operation from ConnectorParams.
func (f *FromConfig) GetOperation() string {
	if f == nil {
		return ""
	}
	return getStringParam(f.ConnectorParams, "operation", "")
}

// GetSelection returns the fields a GraphQL subscription source asks the
// remote server for (the `selection` attribute), or "".
func (f *FromConfig) GetSelection() string {
	if f == nil {
		return ""
	}
	return getStringParam(f.ConnectorParams, "selection", "")
}

// GetFormat returns the format from ConnectorParams.
func (f *FromConfig) GetFormat() string {
	if f == nil {
		return ""
	}
	return getStringParam(f.ConnectorParams, "format", "")
}

// GetConnector returns the source connector name, or "" for a flow that has no
// source.
func (f *FromConfig) GetConnector() string {
	if f == nil {
		return ""
	}
	return f.Connector
}

// GetConnectorParams returns the source's connector-specific parameters, or
// nil for a flow that has no from block at all.
func (f *FromConfig) GetConnectorParams() map[string]interface{} {
	if f == nil {
		return nil
	}
	return f.ConnectorParams
}

// GetFilterConfig returns the extended filter configuration, or nil for a flow
// that has no from block at all.
func (f *FromConfig) GetFilterConfig() *FilterConfig {
	if f == nil {
		return nil
	}
	return f.FilterConfig
}

// FilterCondition returns the active filter condition expression.
// Returns empty string if no filter is configured.
func (f *FromConfig) FilterCondition() string {
	if f == nil {
		return ""
	}
	if f.FilterConfig != nil {
		return f.FilterConfig.Condition
	}
	return f.Filter
}

// AcceptConfig holds the accept gate configuration.
// ResponseConfig is a top-level, reusable response mapping. Only the named
// form uses this struct; an inline flow-level `response {}` is still parsed
// straight into Flow.Config.Response (a map). A flow references one via
// `response { use = "response.<name>" }`, and the parser folds Mappings into
// the flow's Response map (inline entries override key by key, like transform).
type ResponseConfig struct {
	// Reusable carries the Name/Use fields. Use is unused on the named form.
	Reusable

	// Mappings holds the field = "<celExpr>" pairs, same shape as a flow's
	// inline response block.
	Mappings map[string]string

	// Order lists the Mappings keys in declaration order. See
	// TransformConfig.Order.
	Order []string
}

// Accept runs after filter but before transform, for business-level decisions.
// Example: "this message is my type, but is it specifically for me?"
type AcceptConfig struct {
	// Reusable carries the Name/Use fields. A named accept is referenced from
	// a flow-level accept block via use = "accept.<name>".
	Reusable

	// When is the CEL expression to evaluate. Must return true to proceed.
	When string

	// OnReject defines what to do with messages that don't pass the accept gate.
	// Values: "ack" (default), "reject", "requeue"
	OnReject string
}

// FilterConfig holds extended filter configuration with rejection policy.
type FilterConfig struct {
	// Condition is the CEL expression to evaluate.
	Condition string

	// OnReject defines what to do with messages that don't match the filter.
	// Values: "ack" (default), "reject", "requeue"
	OnReject string

	// IDField is a CEL expression to extract a message ID for requeue deduplication.
	// Example: "input.properties.message_id"
	IDField string

	// MaxRequeue is the maximum number of requeue attempts before giving up.
	// Default: 3
	MaxRequeue int
}

// WrapPayload nests payload under a single root key when key is non-empty.
// Used by ToConfig.Envelope and StepConfig.Envelope to satisfy SOAP-derived
// REST frameworks (Magento webapi, Spring @RequestBody) that expect bodies
// shaped like `{ "<paramName>": { ...body... } }`.
//
// A nil payload becomes `{ "<key>": nil }` rather than being passed through —
// the framework on the other end is the one that knows whether nil is OK,
// and our job is to be predictable about the wrapper.
func WrapPayload(payload map[string]interface{}, key string) map[string]interface{} {
	if key == "" {
		return payload
	}
	return map[string]interface{}{key: payload}
}

// FilteredResultWithPolicy is returned when a message is filtered out,
// carrying the rejection policy so MQ consumers can handle it appropriately.
type FilteredResultWithPolicy struct {
	Filtered   bool
	Policy     string // "ack", "reject", "requeue"
	MessageID  string
	MaxRequeue int

	// Reason names the gate that produced the drop. Surfaced to
	// `on_drop` aspects via the `drop.reason` CEL binding so a single
	// alerter can route per-disposition without writing one aspect per
	// gate. Stable values:
	//   - "filter"             — from { filter { } } rejected
	//   - "accept"             — accept { } rejected
	//   - "coordinate_timeout" — coordinate { on_timeout = "ack" } fired
	//   - "sequence_older"     — sequence_guard { } saw current <= stored
	//   - "dedupe_match"       — dedupe { } saw this fingerprint already
	Reason string

	// Detail names the specific configuration that decided the drop — the CEL
	// expression that rejected, the fingerprint that matched, the sequence
	// numbers compared. Reason says which gate; Detail says why that gate said
	// no, which is what you need to go and fix it. Logged with the drop; not
	// exposed to CEL.
	Detail string

	// PendingOnDrop is the deferred dispatcher for the flow's on_drop
	// aspects. The flow handler attaches this closure instead of firing
	// the aspect inline so that fan-out aggregation gets a chance to
	// suppress it: when sibling flows on the same MQ source share a
	// queue and only one passes its filter, the rejecting siblings'
	// drops are intra-container routing, not real drops, and their
	// closures are simply never invoked.
	//
	// The owning consumer is responsible for calling FireDropAspect on
	// the *winning* result exactly once, after fan-out aggregation has
	// chosen the aggregate. nil means there are no on_drop aspects to
	// fire (no aspects registered for this flow). Not serialized.
	PendingOnDrop func(ctx context.Context) `json:"-"`
}

// FireDropAspect invokes the result's PendingOnDrop closure if present
// and clears it so a stray double-fire is impossible. It accepts an
// arbitrary value so consumers can pass either a *FilteredResultWithPolicy
// or any handler return value without inspecting the type themselves.
// Safe on nil. Returns true if a closure was fired.
func FireDropAspect(ctx context.Context, result interface{}) bool {
	filtered, ok := result.(*FilteredResultWithPolicy)
	if !ok || filtered == nil || filtered.PendingOnDrop == nil {
		return false
	}
	fn := filtered.PendingOnDrop
	filtered.PendingOnDrop = nil
	fn(ctx)
	return true
}

// FilteredDropError wraps a FilteredResultWithPolicy when the value crosses
// a layer (the aspect executor) that wants to short-circuit aspect dispatch
// for it. The sentinel makes the disposition look like an error to layers
// that gate on errors, while still carrying the original FilteredResultWithPolicy
// for the layers that need it (the MQ consumer's ack/nack/requeue branch).
//
// Used for filter/accept rejections AND coordinate.on_timeout="ack". In
// both cases the flow body did not run its main path; firing
// after/on_error aspects would produce misleading notifications.
type FilteredDropError struct {
	Result *FilteredResultWithPolicy
}

// Error makes FilteredDropError satisfy the error interface.
func (e *FilteredDropError) Error() string {
	if e == nil || e.Result == nil {
		return "filtered drop"
	}
	return "filtered drop (policy=" + e.Result.Policy + ")"
}

// ToConfig defines the flow destination.
type ToConfig struct {
	// Connector is the destination connector name.
	Connector string

	// When is a CEL expression that determines if this destination should be written to.
	// If empty or evaluates to true, the write executes.
	// Example: "output.total > 1000"
	When string

	// Transform is an optional per-destination transformation.
	// If specified, this transform is applied instead of the flow's main transform.
	Transform map[string]string

	// TransformOrder lists the Transform keys in declaration order. See
	// TransformConfig.Order.
	TransformOrder []string

	// Facet names the dedupe facet this destination satisfies.
	//
	// It does two things at once, which is why it is one attribute rather
	// than a `when` plus some bookkeeping: the destination is skipped when
	// its facet did not change, and the facet is committed only once every
	// destination naming it has succeeded. A destination with no facet runs
	// whenever the message is not dropped, which is what every existing flow
	// does.
	Facet string

	// Parallel indicates if this destination should be written in parallel with others.
	// Default is true. Set to false for sequential writes.
	Parallel bool

	// Required makes this destination decide the flow's outcome. A flow with
	// several destinations otherwise fails only when all of them fail; a
	// required one runs before the others, and if it fails the flow fails and
	// the others do not run.
	Required bool

	// Envelope wraps the outgoing payload under a single root key before it
	// reaches the connector. Required by Magento webapi, Spring's
	// @RequestBody, and other SOAP-derived REST frameworks that expect
	// `{ "<paramName>": { ...body... } }`. Empty means no wrapping.
	Envelope string

	// Transaction, when set, makes this destination a transactional,
	// multi-statement, iterative write over a pinned database connection.
	// Mutually exclusive with query/target/operation/envelope (the parser
	// rejects the combination); the connector must be of type "database".
	Transaction *TransactionConfig

	// ConnectorParams holds all connector-specific parameters.
	// Populated by the parser from the HCL block attributes.
	// Access via getter methods (GetTarget, GetOperation, etc.).
	ConnectorParams map[string]interface{}
}

// GetTarget returns the target from ConnectorParams.
func (t *ToConfig) GetTarget() string {
	return getStringParam(t.ConnectorParams, "target", "")
}

// GetOperation returns the operation from ConnectorParams.
func (t *ToConfig) GetOperation() string {
	return getStringParam(t.ConnectorParams, "operation", "")
}

// GetFormat returns the format from ConnectorParams.
func (t *ToConfig) GetFormat() string {
	return getStringParam(t.ConnectorParams, "format", "")
}

// GetFilter returns the filter from ConnectorParams.
func (t *ToConfig) GetFilter() string {
	return getStringParam(t.ConnectorParams, "filter", "")
}

// GetQuery returns the query from ConnectorParams.
func (t *ToConfig) GetQuery() string {
	return getStringParam(t.ConnectorParams, "query", "")
}

// GetQueryFilter returns the query_filter from ConnectorParams.
func (t *ToConfig) GetQueryFilter() map[string]interface{} {
	return getMapParam(t.ConnectorParams, "query_filter", nil)
}

// GetUpdate returns the update from ConnectorParams.
func (t *ToConfig) GetUpdate() map[string]interface{} {
	return getMapParam(t.ConnectorParams, "update", nil)
}

// GetParams returns the params from ConnectorParams.
func (t *ToConfig) GetParams() map[string]interface{} {
	return getMapParam(t.ConnectorParams, "params", nil)
}

// GetConflictKey returns the fields that identify the record this destination
// writes, written either as one name or as a list.
func (t *ToConfig) GetConflictKey() []string {
	return stringOrStrings(t.ConnectorParams, "conflict_key")
}

// GetOnConflict returns what to do when the destination already holds the
// record named by conflict_key.
func (t *ToConfig) GetOnConflict() string {
	return getStringParam(t.ConnectorParams, "on_conflict", "")
}

// GetTTL returns how long a written record stays, as a duration string
// ("30d", "12h"). The destination's store does the expiring.
func (t *ToConfig) GetTTL() string {
	return getStringParam(t.ConnectorParams, "ttl", "")
}

// GetHeaders returns the request headers the destination declares, as
// written: the values are CEL expressions or constants, evaluated per write.
func (t *ToConfig) GetHeaders() map[string]interface{} {
	return getMapParam(t.ConnectorParams, "headers", nil)
}

// GetCELParams returns the destination's cel_params (#191), as written:
// every value is a CEL expression.
func (t *ToConfig) GetCELParams() map[string]interface{} {
	return getMapParam(t.ConnectorParams, "cel_params", nil)
}

// GetBody returns the destination's body, as written. On a read it is the
// query the connector sends (an Elasticsearch search or aggregation).
func (t *ToConfig) GetBody() map[string]interface{} {
	return getMapParam(t.ConnectorParams, "body", nil)
}

// GetPipeline returns the aggregation pipeline the destination runs (#190),
// as written, or nil when there is none. A destination with one is read.
func (t *ToConfig) GetPipeline() interface{} {
	if t == nil || t.ConnectorParams == nil {
		return nil
	}
	return t.ConnectorParams["pipeline"]
}

// ValidateConfig holds validation configuration.
type ValidateConfig struct {
	// Input is the type name for input validation.
	Input string

	// Output is the type name for output validation.
	Output string
}

// TransformConfig holds transformation configuration.
type TransformConfig struct {
	// Use is a reference to a named transform (or list of transforms).
	Use string

	// Mappings are inline transformation rules.
	// Keys are output field paths, values are expressions.
	Mappings map[string]string

	// Order lists the Mappings keys in the order they were declared in the
	// source file. Expressions are evaluated in this order and each result is
	// visible to the ones below it as `output.<field>`, so a map alone would
	// make a backward reference resolve at random. Empty for configs built in
	// code, which fall back to sorted order.
	Order []string

	// Enrichments are data lookups from other connectors.
	// These are executed before mappings and results are available as enriched.*
	Enrichments []*EnrichConfig
}

// EnrichConfig holds configuration for enriching data from external sources.
type EnrichConfig struct {
	// Name is the identifier for this enrichment (used as enriched.<name>).
	Name string

	// Connector is the connector to use for the lookup.
	Connector string

	// Params are the parameters to pass to the operation.
	// Keys are parameter names, values are CEL expressions.
	Params map[string]string

	// ConnectorParams holds all connector-specific parameters.
	// Populated by the parser from the HCL block attributes.
	// Access via getter methods (GetOperation).
	ConnectorParams map[string]interface{}
}

// GetOperation returns the operation from ConnectorParams.
func (e *EnrichConfig) GetOperation() string {
	return getStringParam(e.ConnectorParams, "operation", "")
}

// GetHeaders returns the request headers the enrichment declares, as
// written: the values are CEL expressions or constants, evaluated per lookup.
func (e *EnrichConfig) GetHeaders() map[string]interface{} {
	return getMapParam(e.ConnectorParams, "headers", nil)
}

// RequireConfig holds authorization requirements.
type RequireConfig struct {
	// Roles are required roles.
	Roles []string

	// Permissions are required permissions.
	Permissions []string
}

// ErrorHandlingConfig holds error handling settings.
type ErrorHandlingConfig struct {
	// Reusable carries the Name/Use fields. A named error_handling block is
	// referenced from a flow via use = "error_handling.<name>". Inline
	// sub-blocks (retry/fallback/error_response/on_timeout/on_error) replace
	// the named base's wholesale. A retry pulled in this way that itself
	// carries use = "retry.<name>" is resolved afterwards (error_handling is
	// resolved before retry — see the reusableKinds registry).
	Reusable

	// Retry settings for automatic retries on failure.
	Retry *RetryConfig

	// Fallback defines where to send failed messages (DLQ).
	Fallback *FallbackConfig

	// ErrorResponse defines a custom error response for HTTP connectors.
	ErrorResponse *ErrorResponseConfig

	// OnTimeout, when set, decides the broker disposition for timeout /
	// context-deadline-exceeded failures, overriding the default
	// transient-retry behavior for that class. The driving case: a POST that
	// the local client abandons on timeout while the remote keeps processing
	// — retrying would trigger a concurrent duplicate, so `action = "ack"`
	// drops it instead.
	OnTimeout *ErrorClassHandler

	// OnError, when set, decides the broker disposition for transient,
	// non-timeout, non-permanent failures. Permanent errors (HTTP 4xx) keep
	// their existing ack-and-drop behavior and are not routed here.
	OnError *ErrorClassHandler
}

// ErrorClassHandler maps a class of failure to a broker disposition action.
// Used by the optional on_timeout / on_error blocks inside error_handling.
type ErrorClassHandler struct {
	// Action is the disposition to apply: one of "ack" (acknowledge/drop),
	// "retry" (use the retry {} budget), "requeue" (nack with requeue), or
	// "reject" (nack without requeue → DLQ).
	Action string
}

// ErrorResponseConfig defines a custom HTTP error response.
type ErrorResponseConfig struct {
	// Status is the HTTP status code (e.g., 422, 503).
	Status int

	// Headers are custom response headers.
	Headers map[string]string

	// Body is a map of CEL expressions that build the response body.
	Body map[string]string

	// BodyOrder lists the Body keys in declaration order. See
	// TransformConfig.Order.
	BodyOrder []string
}

// RetryConfig holds retry settings.
type RetryConfig struct {
	// Reusable carries the Name/Use fields. A named retry is referenced from
	// an error_handling.retry block via use = "retry.<name>".
	Reusable

	// Attempts is the maximum number of retry attempts.
	Attempts int

	// Delay is the initial delay between retries (e.g., "1s", "500ms").
	Delay string

	// MaxDelay is the maximum delay between retries (e.g., "30s").
	// Used with exponential backoff to cap the delay.
	MaxDelay string

	// Backoff is the backoff strategy: "linear", "exponential", or "constant".
	Backoff string
}

// FallbackConfig holds fallback/DLQ settings.
type FallbackConfig struct {
	// Connector is the fallback connector name (e.g., a queue for DLQ).
	Connector string

	// Target is the destination (exchange, topic, table, etc.).
	Target string

	// IncludeError indicates whether to include error details in the fallback message.
	IncludeError bool

	// Transform is an optional transformation to apply before sending to fallback.
	Transform map[string]string

	// TransformOrder lists the Transform keys in declaration order. See
	// TransformConfig.Order.
	TransformOrder []string
}

// FlowError wraps an error with custom response configuration.
// When a flow has error_response configured and the flow fails,
// the error is wrapped in FlowError so HTTP connectors can use it.
type FlowError struct {
	// Err is the original error.
	Err error

	// Status is the HTTP status code to return.
	Status int

	// Body is the custom response body.
	Body map[string]interface{}

	// Headers are custom response headers.
	Headers map[string]string
}

func (e *FlowError) Error() string {
	return e.Err.Error()
}

func (e *FlowError) Unwrap() error {
	return e.Err
}

// NewFlowError creates a FlowError with the given status, body, and headers.
func NewFlowError(err error, status int, body map[string]interface{}, headers map[string]string) *FlowError {
	if status == 0 {
		status = 500
	}
	return &FlowError{
		Err:     fmt.Errorf("%w", err),
		Status:  status,
		Body:    body,
		Headers: headers,
	}
}

// Reusable is embedded in config structs (dedupe, retry, lock, semaphore,
// sequence_guard, ...) that can be declared top-level with a name and then
// referenced from a flow via use = "<kind>.<name>". It holds the two
// cross-cutting fields the parser registers on and the reference-resolution
// pass folds against; embedding keeps them identical across every kind.
type Reusable struct {
	// Name is set when the block is declared top-level (e.g.
	// `dedupe "standard" { ... }`) and registered as reusable. Empty for
	// inline blocks defined directly inside a flow.
	Name string

	// Use names a top-level block of the same kind whose fields are pulled
	// in as the base. Inline fields on the referencing block override the
	// corresponding fields of the named base, attribute by attribute. Empty
	// when no reuse is requested.
	Use string
}

// DedupeConfig holds content-based, biphasic deduplication for a flow.
//
// Semantics (since v2.1.0):
//
//   - Phase A (before `to`): compute a canonical fingerprint over the named
//     projection (Fingerprint map), GET the previously-stored fingerprint
//     for Key, and compare byte-for-byte. If equal, the message is dropped
//     according to OnDuplicate without invoking `to`.
//
//   - Phase B (after `to` ONLY on success): SET the new fingerprint for
//     Key with TTL. Writing earlier would let a failed+retried message
//     self-discard and lose a real change.
//
// The primitive is self-locking on Key for the duration of Phase A + `to`
// + Phase B, so concurrent workers cannot both pass Phase A with the same
// fingerprint and double-call the downstream.
//
// The projection must contain every field the flow persists downstream —
// omitting a persisted field would silently drop real changes. The author
// is the only one who knows which fields actually count; the primitive
// cannot infer it.
type DedupeConfig struct {
	// Reusable carries the Name/Use fields shared by every nameable +
	// referenceable inline block. See the Reusable type doc.
	Reusable

	// Cache is the name of a cache-typed connector used to store
	// fingerprints. Driver-agnostic: works with "memory" (unit tests) or
	// "redis" (production). The connector's pool is initialized once at
	// service start; the dedupe hot path does not reconnect per message.
	Cache string

	// Key is a CEL expression for the per-resource fingerprint key.
	// Evaluated against `input.*`. Example:
	//   "'sku_fp:' + input.body.payload.productItemId"
	Key string

	// Fingerprint is a map of named CEL expressions whose results form the
	// projection. Both `input.*` and `output.*` (transform result) are in
	// scope. Order of keys in HCL is irrelevant — the runtime serializes
	// with sorted keys for canonicalization.
	Fingerprint map[string]string

	// Facets splits the projection into independently-tracked parts.
	//
	// A plain Fingerprint answers one question — did anything change — and
	// its only verb is to drop the message. That is the wrong shape when one
	// message carries work of different weights: a product's data and its
	// images travel together, the images take minutes because the far side
	// downloads them, and re-sending both because a name changed is what
	// makes the cheap half wait for the expensive one.
	//
	// Each facet is fingerprinted, stored and committed on its own, and a
	// `to` naming a facet runs only when that facet changed. The message is
	// dropped only when no facet did. Empty means the block behaves exactly
	// as it always has.
	//
	// Whether the facets are genuinely independent is the author's to decide.
	// Two facets whose destinations write the same thing will race, and
	// nothing here will say so.
	Facets []DedupeFacet

	// TTL is how long to keep the stored fingerprint after the last update
	// (e.g., "30d"). Empty means no expiry. Long-tail keys can leak, so a
	// 30-day TTL is the recommended baseline.
	TTL string

	// OnDuplicate selects what to do when the current fingerprint matches
	// the stored one: "ack" (default), "reject", or "requeue". Matches the
	// sequence_guard vocabulary so MQ consumers handle it uniformly.
	OnDuplicate string

	// CompareWhen optionally gates the comparison — and only the comparison.
	// When set and it evaluates false, the stored fingerprint is not consulted
	// and the message can never be dropped as a duplicate; the new fingerprint
	// is still committed after a successful write, so the NEXT message can be.
	// Evaluated against `input.*` and `output.*`, the same scope as
	// Fingerprint. Empty means always compare, which is the default.
	//
	// Use it when "already seen" and "already applied" can diverge — when the
	// downstream record can disappear by a path this flow cannot observe (a
	// manual delete, a restore, a data fix) and nothing clears the fingerprint:
	//
	//	compare_when = "output.row_exists == 1"
	//
	// Put that existence check HERE, never in Fingerprint. A projection field
	// is symmetric: it also fires when the record APPEARS, which permanently
	// breaks suppression on a create. The fingerprint committed after a write
	// is the one computed BEFORE it, so on a create the stored reading of
	// "does this exist" is always 0 while every later message computes 1 —
	// duplicates stop being suppressed, and the deletion the field was added
	// to catch still matches and still gets dropped. Both directions land
	// backwards.
	CompareWhen string
}

// DedupeFacet is one independently-tracked projection inside a dedupe block.
//
// Its fingerprint is stored under its own key, so committing one facet says
// nothing about the others: when a flow writes its data and fails to enqueue
// its images, the data facet is committed and the images facet is not, and
// the retry re-sends only what did not land. Committing them together would
// lose the images for as long as the entry lives, which is the failure the
// biphasic commit exists to prevent.
type DedupeFacet struct {
	// Name identifies the facet and is what a `to` block refers to. It is
	// also part of the storage key, so renaming a facet resets it.
	Name string

	// Fingerprint is the facet's projection, in the same form and scope as
	// DedupeConfig.Fingerprint.
	Fingerprint map[string]string
}

// AsyncConfig defines async execution for a flow.
type AsyncConfig struct {
	// Storage is the cache connector for storing job results (e.g., "redis", "memory_cache").
	Storage string

	// TTL is how long to keep job results (e.g., "1h", "24h").
	TTL string
}

// IdempotencyConfig defines idempotency key behavior for a flow.
// Unlike dedupe (which discards duplicates), idempotency returns the cached result.
type IdempotencyConfig struct {
	// Storage is the cache connector name (e.g., "redis", "memory_cache").
	Storage string

	// Key is a CEL expression that extracts the idempotency key from input.
	// Example: "input.headers['X-Idempotency-Key']"
	Key string

	// TTL is how long to keep cached results (e.g., "24h").
	// After TTL expires, the same key triggers a new execution.
	TTL string
}

// DuplicateResult is returned when a message is identified as duplicate.
var DuplicateResult = &struct {
	Duplicate bool   `json:"duplicate"`
	Reason    string `json:"reason"`
}{Duplicate: true, Reason: "duplicate message"}

// CacheConfig holds caching configuration for a flow.
type CacheConfig struct {
	// Storage is the cache connector name (e.g., "redis_cache", "memory_cache").
	Storage string

	// TTL is the time-to-live for cached entries (e.g., "5m", "1h").
	TTL string

	// Key is the cache key template with variable interpolation.
	// Supports ${input.params.id}, ${input.query.page}, etc.
	Key string

	// KeyFrom is a CEL expression yielding the key, evaluated against the
	// message before the lookup. It is for the requests a template of
	// scalars cannot identify — a list or a map that has to be sorted,
	// joined or hashed into a string first. Mutually exclusive with Key.
	KeyFrom string

	// InvalidateOn is a list of event patterns that invalidate this cache entry.
	// Example: ["products:updated:${input.params.id}"]
	InvalidateOn []string

	// Use references a named cache definition (cache.name).
	Use string

	// Encoding is how entries are written and read, applied left to right on
	// the way out and reversed on the way in. Empty means ["json"], which is
	// what every cache did before this existed.
	//
	// It is here so a Mycel service can share a namespace with one that is not
	// Mycel — the normal state of affairs during a migration, and the case
	// where getting it wrong is not incompatibility but mutual destruction.
	// See EncodeCacheValue.
	Encoding []string
}

// AfterConfig holds post-execution actions.
type AfterConfig struct {
	// Invalidate defines cache invalidation rules to run after the flow.
	Invalidate *InvalidateConfig
}

// InvalidateConfig holds cache invalidation settings.
type InvalidateConfig struct {
	// Storage is the cache connector name.
	Storage string

	// Keys are specific keys to invalidate.
	// Supports variable interpolation: ${input.params.id}
	Keys []string

	// Patterns are key patterns to invalidate (with * wildcards).
	// Example: ["products:*", "categories:${input.data.category_id}:*"]
	Patterns []string

	// KeysFrom is a CEL expression yielding a list of keys, for a set whose
	// SIZE is only known once the flow has run. Keys above is one key out per
	// template in, fixed when the configuration is parsed, so a flow that has
	// to drop N entries — every store view of a product, every rewrite path a
	// product has had — could not be written at all. Aiming a template at a
	// list did not fan out either; it rendered Go syntax into the key.
	//
	// A wildcard is not a substitute when the members diverge: one broad
	// enough to catch them all also deletes unrelated entries, and one narrow
	// enough to be safe misses exactly the ones that matter.
	//
	// Evaluated against `input.*`, `output.*` and `step.*`, because the list
	// almost always comes from a query the flow just ran. Unioned with Keys,
	// so a fixed key and a computed set can be named together.
	KeysFrom string

	// PatternsFrom is KeysFrom for patterns.
	PatternsFrom string
}

// NamedCacheConfig holds a reusable cache definition.
type NamedCacheConfig struct {
	// Name is the cache definition name.
	Name string

	// Storage is the cache connector name.
	Storage string

	// TTL is the default TTL for this cache.
	TTL string

	// Prefix is prepended to all cache keys.
	Prefix string

	// InvalidateOn is a list of events that invalidate entries in this cache.
	InvalidateOn []string

	// Encoding is the wire format for entries in this cache. A flow that
	// references this definition inherits it unless it declares its own.
	Encoding []string
}

// SyncStorageConfig defines inline storage configuration for sync primitives.
type SyncStorageConfig struct {
	// Driver is the storage backend: "redis" or "memory".
	Driver string

	// URL is the full Redis connection URL (e.g., "redis://localhost:6379/0").
	URL string

	// Host is the Redis host (used if URL is empty).
	Host string

	// Port is the Redis port (used if URL is empty, default 6379).
	Port int

	// Password is the Redis password.
	Password string

	// DB is the Redis database number.
	DB int
}

// LockConfig holds mutex lock configuration for a flow.
type LockConfig struct {
	// Reusable carries the Name/Use fields. A named lock is referenced from a
	// flow-level lock block via use = "lock.<name>". When overriding, an
	// inline storage block replaces the named base's storage wholesale (no
	// deep merge) — see mergeLock.
	Reusable

	// Storage defines the storage backend for this lock.
	Storage *SyncStorageConfig

	// Key is a CEL expression for the lock key.
	// Example: "'user:' + input.body.user_id"
	Key string

	// Timeout is the maximum time to hold the lock (e.g., "30s").
	Timeout string

	// Wait indicates whether to wait for the lock or fail immediately.
	Wait bool

	// Retry is the interval between retry attempts (e.g., "100ms").
	Retry string
}

// SemaphoreConfig holds semaphore configuration for a flow.
type SemaphoreConfig struct {
	// Reusable carries the Name/Use fields. A named semaphore is referenced
	// from a flow-level semaphore block via use = "semaphore.<name>". An
	// inline storage block replaces the named base's storage wholesale.
	Reusable

	// Storage defines the storage backend for this semaphore.
	Storage *SyncStorageConfig

	// Key is a CEL expression for the semaphore key.
	// Example: "'external_api'"
	Key string

	// MaxPermits is the maximum number of concurrent permits.
	MaxPermits int

	// Timeout is the maximum time to wait for a permit (e.g., "30s").
	Timeout string

	// Lease is the maximum time to hold a permit before auto-release (e.g., "60s").
	Lease string
}

// SequenceGuardConfig holds monotonic sequence-number deduplication for a
// flow. When a message arrives, the runtime reads the last sequence stored
// for the resolved key and only proceeds when the current sequence is
// strictly greater. Older or equal sequences are rejected with the
// configured policy. After a successful flow execution the stored sequence
// is bumped to the current value.
//
// Designed to compose with Lock — wrap the same key in both blocks and the
// outer lock guarantees the read-decide-write pattern is atomic across
// concurrent workers without explicit CAS.
type SequenceGuardConfig struct {
	// Reusable carries the Name/Use fields. A named sequence_guard is
	// referenced from a flow-level sequence_guard block via
	// use = "sequence_guard.<name>". An inline storage block replaces the
	// named base's storage wholesale.
	Reusable

	// Storage defines the storage backend (Redis or in-memory). Same shape
	// as LockConfig / CoordinateConfig — accepts either a `url` or
	// `host`/`port`/`password`/`db`.
	Storage *SyncStorageConfig

	// Key is a CEL expression for the sequence key (per-resource scope).
	// Example: "'sku:' + input.body.payload.styleNumber"
	Key string

	// Sequence is a CEL expression yielding the current monotonic value.
	// Must evaluate to a number. Example: "input.body.payload.jobId"
	Sequence string

	// OnOlder defines what to do when the current sequence is <= the stored
	// sequence: "ack", "reject", or "requeue". Defaults to "ack" — the
	// most common case (older message superseded by a newer one already
	// processed).
	OnOlder string

	// TTL is how long to keep the stored sequence after the last update
	// (e.g., "30d"). Empty means no expiry. Long-tail keys can leak; a
	// 30-day TTL is the recommended baseline.
	TTL string
}

// CoordinateConfig holds coordination configuration for a flow.
type CoordinateConfig struct {
	// Reusable carries the Name/Use fields. A named coordinate is referenced
	// from a flow-level coordinate block via use = "coordinate.<name>".
	// Inline sub-blocks (storage/wait/signal/preflight) replace the named
	// base's wholesale; scalars override individually.
	Reusable

	// Storage defines the storage backend for this coordinator.
	Storage *SyncStorageConfig

	// Wait defines when and what to wait for.
	Wait *WaitConfig

	// Signal defines when and what to signal.
	Signal *SignalConfig

	// Preflight defines a check to run before waiting.
	Preflight *PreflightConfig

	// Timeout is the maximum time to wait (e.g., "60s").
	Timeout string

	// OnTimeout defines what to do on timeout: "fail", "retry", "skip", "pass".
	OnTimeout string

	// MaxRetries is the maximum number of retries when OnTimeout is "retry".
	MaxRetries int

	// MaxConcurrentWaits limits the number of simultaneous waits (0 = unlimited).
	MaxConcurrentWaits int
}

// WaitConfig defines when and what to wait for.
type WaitConfig struct {
	// When is a CEL expression that determines if this flow should wait.
	// Example: "input.headers.type == 'child'"
	When string

	// For is a CEL expression for the signal to wait for.
	// Example: "'parent:' + input.headers.parent_id + ':ready'"
	For string
}

// SignalConfig defines when and what to signal.
type SignalConfig struct {
	// When is a CEL expression that determines if this flow should emit a signal.
	// Example: "input.headers.type == 'parent'"
	When string

	// Emit is a CEL expression for the signal to emit.
	// Example: "'parent:' + input.body.id + ':ready'"
	Emit string

	// TTL is the signal's time-to-live (e.g., "5m").
	TTL string
}

// PreflightConfig defines a check to run before waiting.
type PreflightConfig struct {
	// Connector is the connector name for the preflight check.
	Connector string

	// Query is the query to execute (e.g., "SELECT 1 FROM entities WHERE id = :parent_id").
	Query string

	// Params are the parameters for the query.
	// Keys are parameter names, values are CEL expressions.
	Params map[string]string

	// IfExists defines what to do if the query returns results: "pass" or "fail".
	IfExists string
}

// BatchConfig defines batch processing configuration.
// When configured, the flow reads from a source connector in chunks,
// optionally applies a per-item transform, and writes each chunk to a target.
type BatchConfig struct {
	// Source is the name of the source connector to read from.
	Source string

	// Query is the SQL query or operation to read data.
	Query string

	// Params are query parameters (values can be CEL expressions).
	Params map[string]interface{}

	// ChunkSize is the number of records per chunk (default 100).
	ChunkSize int

	// OnError defines behavior on chunk failure: "continue" or "stop" (default "stop").
	OnError string

	// Transform is an optional per-item transformation.
	Transform *TransformConfig

	// To defines the target connector and operation for each chunk.
	To *ToConfig
}

// BatchResult holds the outcome of a batch processing operation.
type BatchResult struct {
	// Processed is the total number of records successfully processed.
	Processed int `json:"processed"`

	// Failed is the number of records that failed.
	Failed int `json:"failed"`

	// Chunks is the number of chunks processed.
	Chunks int `json:"chunks"`

	// Errors contains error messages from failed chunks.
	Errors []string `json:"errors,omitempty"`
}

// Context holds runtime context for flow execution.
type Context struct {
	// FlowName is the name of the executing flow.
	FlowName string

	// UserID is the authenticated user ID (from auth context).
	UserID string

	// Roles are the user's roles.
	Roles []string

	// TenantID is the tenant identifier for multi-tenant systems.
	TenantID string

	// TraceID is the distributed tracing ID.
	TraceID string

	// RequestID is a unique identifier for this request.
	RequestID string

	// Values holds arbitrary context values.
	Values map[string]interface{}
}

// NewContext creates a new flow context.
func NewContext(flowName string) *Context {
	return &Context{
		FlowName: flowName,
		Values:   make(map[string]interface{}),
	}
}

// Set stores a value in the context.
func (c *Context) Set(key string, value interface{}) {
	c.Values[key] = value
}

// Get retrieves a value from the context.
func (c *Context) Get(key string) (interface{}, bool) {
	v, ok := c.Values[key]
	return v, ok
}

// getStringParam reads a string from ConnectorParams, falling back to the typed field.
func getStringParam(params map[string]interface{}, key string, fallback string) string {
	if params != nil {
		if v, ok := params[key]; ok {
			if s, ok := v.(string); ok {
				return s
			}
		}
	}
	return fallback
}

// stringOrStrings reads an attribute that may be written as one name or as a
// list of them: `conflict_key = "sku"` and `conflict_key = ["store", "sku"]`
// both name the identity of a record, and a composite key is the less common
// case rather than a different attribute.
func stringOrStrings(params map[string]interface{}, key string) []string {
	if params == nil {
		return nil
	}
	switch v := params[key].(type) {
	case string:
		if v == "" {
			return nil
		}
		return []string{v}
	case []string:
		return v
	case []interface{}:
		var out []string
		for _, item := range v {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// getMapParam reads a map from ConnectorParams, falling back to the typed field.
func getMapParam(params map[string]interface{}, key string, fallback map[string]interface{}) map[string]interface{} {
	if params != nil {
		if v, ok := params[key]; ok {
			if m, ok := v.(map[string]interface{}); ok {
				return m
			}
		}
	}
	return fallback
}

// ArgConfig is one argument a flow declares in its args block.
type ArgConfig struct {
	// Name is the argument's name.
	Name string

	// Type is written the way returns is: a scalar (string, number, int,
	// float, boolean, id, json, or their GraphQL names) or a declared type,
	// with "[]" for a list and "!" for required — "Event[]", "[Event!]",
	// "string!".
	Type string

	// Default is the value used when the caller leaves the argument out.
	// HasDefault tells a declared default of null-like zero apart from none.
	Default    interface{}
	HasDefault bool

	// Description is published with the argument.
	Description string
}
