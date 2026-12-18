package aspect

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/matutetandil/mycel/v3/internal/circuitbreaker"
	"github.com/matutetandil/mycel/v3/internal/connector"
	"github.com/matutetandil/mycel/v3/internal/connector/cache"
	gqlconn "github.com/matutetandil/mycel/v3/internal/connector/graphql"
	httpconn "github.com/matutetandil/mycel/v3/internal/connector/http"
	"github.com/matutetandil/mycel/v3/internal/flow"
	"github.com/matutetandil/mycel/v3/internal/ratelimit"
	"github.com/matutetandil/mycel/v3/internal/transform"
	myerrors "github.com/matutetandil/mycel/v3/pkg/errors"
)

// FlowFunc is a function that executes a flow and returns the result.
type FlowFunc func(ctx context.Context, input map[string]interface{}) (*connector.Result, error)

// FlowInvoker allows the aspect executor to invoke flows by name.
type FlowInvoker interface {
	// InvokeFlow executes a flow by name with the given input.
	InvokeFlow(ctx context.Context, flowName string, input map[string]interface{}) (interface{}, error)
}

// Executor executes aspects around flows.
type Executor struct {
	registry   *Registry
	cel        *transform.CELTransformer
	connectors *connector.Registry
	flows      FlowInvoker

	// Rate limiters by config key (rps:burst)
	rateLimiters   map[string]*ratelimit.Limiter
	rateLimitersMu sync.RWMutex

	// Circuit breakers by name
	circuitBreakers   map[string]*circuitbreaker.Breaker
	circuitBreakersMu sync.RWMutex

	// async runs the aspects marked async = true, off the request path.
	async *asyncPool
}

// NewExecutor creates a new aspect executor.
func NewExecutor(registry *Registry, connectors *connector.Registry) (*Executor, error) {
	cel, err := transform.NewCELTransformer()
	if err != nil {
		return nil, fmt.Errorf("creating CEL transformer for aspects: %w", err)
	}

	return &Executor{
		registry:        registry,
		cel:             cel,
		connectors:      connectors,
		rateLimiters:    make(map[string]*ratelimit.Limiter),
		circuitBreakers: make(map[string]*circuitbreaker.Breaker),
		async:           newAsyncPool(),
	}, nil
}

// SetFlowInvoker sets the flow invoker for executing flows from aspect actions.
// Called after the flow registry is populated (avoids circular dependency).
func (e *Executor) SetFlowInvoker(invoker FlowInvoker) {
	e.flows = invoker
}

// Execute executes a flow with all matching aspects applied.
// flowName is the flow identifier used to match aspects (e.g., "create_user")
// operation is the operation being performed (e.g., "POST /users")
// target is the target connector/table
func (e *Executor) Execute(
	ctx context.Context,
	flowName string,
	operation string,
	target string,
	input map[string]interface{},
	flowFn FlowFunc,
) (*connector.Result, error) {
	// Get matching aspects by flow name
	beforeAspects := e.registry.GetBefore(flowName)
	aroundAspects := e.registry.GetAround(flowName)
	afterAspects := e.registry.GetAfter(flowName)
	onErrorAspects := e.registry.GetOnError(flowName)
	onDropAspects := e.registry.GetOnDrop(flowName)

	// Add metadata to input
	enrichedInput := e.enrichInput(input, flowName, operation, target)

	// Execute before aspects
	var err error
	enrichedInput, err = e.executeBefore(ctx, beforeAspects, enrichedInput)
	if err != nil {
		return nil, fmt.Errorf("before aspect error: %w", err)
	}

	// Build the execution chain with around aspects
	execFn := flowFn
	for i := len(aroundAspects) - 1; i >= 0; i-- {
		aspect := aroundAspects[i]
		execFn = e.wrapAround(ctx, aspect, enrichedInput, execFn)
	}

	// Strip aspect metadata before passing to the flow core — these fields
	// are only for aspect expressions, not for the downstream connector.
	flowInput := make(map[string]interface{}, len(enrichedInput))
	for k, v := range enrichedInput {
		if k == "_flow" || k == "_operation" || k == "_target" || k == "_timestamp" {
			continue
		}
		flowInput[k] = v
	}

	// Execute the flow (with around wrappers)
	result, flowErr := execFn(ctx, flowInput)

	// FilteredDropError signals "the flow body emitted a documented
	// disposition (filter / accept rejection, coordinate on_timeout=ack,
	// sequence_guard older-than-stored) rather than running its main
	// path". Skip both after AND on_error — the message was deflected,
	// not succeeded or failed. Run on_drop aspects so operators can
	// notify on orphans / drops without writing one aspect per gate;
	// `drop.reason` and `drop.policy` are bound for routing.
	var dropErr *flow.FilteredDropError
	if errors.As(flowErr, &dropErr) {
		if len(onDropAspects) > 0 {
			if onDropErr := e.executeOnDrop(ctx, onDropAspects, enrichedInput, dropErr.Result); onDropErr != nil {
				slog.Warn("on_drop aspect error",
					"flow", flowName,
					"error", onDropErr)
			}
		}
		return result, flowErr
	}

	// Execute after aspects only when the flow succeeded. Per the
	// documented contract (`docs/guides/extending.md` — "after: Run after
	// the flow succeeds"), `after` is for success notifications / cache
	// writes / response enrichment. Failures take the on_error branch
	// instead.
	if flowErr == nil {
		var afterErr error
		result, afterErr = e.executeAfter(ctx, afterAspects, enrichedInput, result, flowErr)
		if afterErr != nil {
			slog.Warn("after aspect error",
				"flow", flowName,
				"error", afterErr)
		}
	}

	// Execute on_error aspects (only when flow failed)
	if flowErr != nil && len(onErrorAspects) > 0 {
		onErrErr := e.executeOnError(ctx, onErrorAspects, enrichedInput, result, flowErr)
		if onErrErr != nil {
			slog.Warn("on_error aspect error",
				"flow", flowName,
				"error", onErrErr)
		}
	}

	return result, flowErr
}

// enrichInput adds metadata to the input for use in aspect expressions.
func (e *Executor) enrichInput(input map[string]interface{}, flowName, operation, target string) map[string]interface{} {
	enriched := make(map[string]interface{})
	for k, v := range input {
		enriched[k] = v
	}

	// Add flow metadata
	enriched["_flow"] = flowName
	enriched["_operation"] = operation
	enriched["_target"] = target
	enriched["_timestamp"] = time.Now().Unix()

	return enriched
}

// executeBefore executes all before aspects.
// Returns the potentially modified input.
func (e *Executor) executeBefore(ctx context.Context, aspects []*Config, input map[string]interface{}) (map[string]interface{}, error) {
	current := input

	for _, aspect := range aspects {
		// Check condition
		if !e.evaluateCondition(ctx, aspect, current, nil, nil, nil) {
			continue
		}

		slog.Debug("executing before aspect",
			"aspect", aspect.Name,
			"flow", input["_flow"])

		// Execute action if present
		if aspect.Action != nil {
			if err := e.executeAction(ctx, aspect.Action, current, nil); err != nil {
				return nil, fmt.Errorf("aspect %s action error: %w", aspect.Name, err)
			}
		}

		// Execute rate limit if present
		if aspect.RateLimit != nil {
			if err := e.executeRateLimit(ctx, aspect.Name, aspect.RateLimit, current); err != nil {
				return nil, fmt.Errorf("aspect %s rate limit error: %w", aspect.Name, err)
			}
		}
	}

	return current, nil
}

// wrapAround creates a wrapper function for around aspects.
func (e *Executor) wrapAround(ctx context.Context, aspect *Config, input map[string]interface{}, next FlowFunc) FlowFunc {
	return func(execCtx context.Context, execInput map[string]interface{}) (*connector.Result, error) {
		// Check condition
		if !e.evaluateCondition(execCtx, aspect, execInput, nil, nil, nil) {
			return next(execCtx, execInput)
		}

		slog.Debug("executing around aspect",
			"aspect", aspect.Name,
			"flow", execInput["_flow"])

		// Handle cache aspect
		if aspect.Cache != nil {
			return e.executeCache(execCtx, aspect.Cache, execInput, next)
		}

		// Handle circuit breaker aspect
		if aspect.CircuitBreaker != nil {
			return e.executeCircuitBreaker(execCtx, aspect.Name, aspect.CircuitBreaker, execInput, next)
		}

		// Default: just execute next
		return next(execCtx, execInput)
	}
}

// executeAfter executes all after aspects.
func (e *Executor) executeAfter(ctx context.Context, aspects []*Config, input map[string]interface{}, result *connector.Result, flowErr error) (*connector.Result, error) {
	// Reverse order for after aspects
	for i := len(aspects) - 1; i >= 0; i-- {
		asp := aspects[i]

		if asp.Async {
			// The condition is decided here, on data already in memory: a run
			// that would do nothing must not be copied, take a queue slot or
			// count as a run.
			if !e.evaluateCondition(ctx, asp, input, result, flowErr, nil) {
				continue
			}
			// Copied now: the rows are the ones later aspects enrich and the
			// caller shapes, and the run happens after both.
			in, res := snapshotInput(input), snapshotResult(result)
			e.submitAsync(ctx, asp, in, func(runCtx context.Context) error {
				return e.afterSideEffects(runCtx, asp, in, res)
			})
			continue
		}

		// Check condition
		if !e.evaluateCondition(ctx, asp, input, result, flowErr, nil) {
			continue
		}

		_ = e.afterSideEffects(ctx, asp, input, result)

		// Apply response enrichment if present
		if asp.Response != nil {
			result = e.applyResponseEnrichment(ctx, asp, input, result)
		}
	}

	return result, nil
}

// afterSideEffects runs what an after aspect does besides shaping the
// response: its action and its invalidation. Failures are logged here and
// returned only so an async run can be counted as failed.
func (e *Executor) afterSideEffects(ctx context.Context, asp *Config, input map[string]interface{}, result *connector.Result) error {
	slog.Debug("executing after aspect",
		"aspect", asp.Name,
		"flow", input["_flow"],
		"async", asp.Async)

	var errs []error
	if asp.Action != nil {
		if err := e.executeAction(ctx, asp.Action, input, result); err != nil {
			slog.Warn("after aspect action error",
				"aspect", asp.Name,
				"async", asp.Async,
				"error", err)
			errs = append(errs, err)
		}
	}
	if asp.Invalidate != nil {
		if err := e.executeInvalidate(ctx, asp.Invalidate, input, result); err != nil {
			slog.Warn("after aspect invalidate error",
				"aspect", asp.Name,
				"async", asp.Async,
				"error", err)
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// submitAsync hands one run of an async aspect to the executor's pool.
func (e *Executor) submitAsync(ctx context.Context, asp *Config, input map[string]interface{}, run func(context.Context) error) {
	flowName, _ := input["_flow"].(string)
	e.async.submit(asp, flowName, ctx, run)
}

// Drain stops accepting async aspect runs and waits for the pending ones, up
// to ctx's deadline; what is still running then is cancelled. The runtime
// calls it before closing the connectors those runs write to — on shutdown,
// and for the configuration a reload replaces.
func (e *Executor) Drain(ctx context.Context) error {
	if e == nil || e.async == nil {
		return nil
	}
	return e.async.drain(ctx)
}

// Drained reports whether Drain has been called: the executor no longer takes
// async runs.
func (e *Executor) Drained() bool {
	if e == nil || e.async == nil {
		return false
	}
	e.async.mu.Lock()
	defer e.async.mu.Unlock()
	return e.async.closed
}

// executeOnError executes all on_error aspects when a flow fails.
func (e *Executor) executeOnError(ctx context.Context, aspects []*Config, input map[string]interface{}, result *connector.Result, flowErr error) error {
	// Build structured error info once for all aspects
	errorInfo := buildErrorInfo(flowErr)

	for _, aspect := range aspects {
		if aspect.Async {
			asp := aspect
			if !e.evaluateCondition(ctx, asp, input, result, flowErr, nil) {
				continue
			}
			in, res := snapshotInput(input), snapshotResult(result)
			info := snapshotInput(errorInfo)
			e.submitAsync(ctx, asp, in, func(runCtx context.Context) error {
				return e.onErrorAction(runCtx, asp, in, res, info)
			})
			continue
		}

		// Check condition (error is always available for on_error aspects)
		if !e.evaluateCondition(ctx, aspect, input, result, flowErr, nil) {
			continue
		}

		slog.Debug("executing on_error aspect",
			"aspect", aspect.Name,
			"flow", input["_flow"],
			"error", flowErr)

		_ = e.onErrorAction(ctx, aspect, input, result, errorInfo)
	}

	return nil
}

// onErrorAction runs an on_error aspect's action with the error bound.
func (e *Executor) onErrorAction(ctx context.Context, aspect *Config, input map[string]interface{}, result *connector.Result, errorInfo map[string]interface{}) error {
	if aspect.Action == nil {
		return nil
	}
	// Add error info to input for transform expressions
	errorInput := make(map[string]interface{}, len(input)+1)
	for k, v := range input {
		errorInput[k] = v
	}
	errorInput["error"] = errorInfo

	if err := e.executeAction(ctx, aspect.Action, errorInput, result); err != nil {
		slog.Warn("on_error aspect action error",
			"aspect", aspect.Name,
			"async", aspect.Async,
			"error", err)
		return err
	}
	return nil
}

// executeOnDrop runs all on_drop aspects when the flow body emitted a
// documented filter disposition. The aspect's transform / `if` sees the
// `drop` variable with `.reason` (e.g. "coordinate_timeout",
// "sequence_older", "filter", "accept") and `.policy` ("ack", "reject",
// "requeue"); the connector + payload of the action come from the
// aspect's own `action { connector = ... transform { ... } }` block, same
// as `on_error`. Errors from individual aspect actions are logged and
// swallowed — a broken alerter shouldn't make the disposition worse.
func (e *Executor) executeOnDrop(ctx context.Context, aspects []*Config, input map[string]interface{}, dropResult *flow.FilteredResultWithPolicy) error {
	dropInfo := buildDropInfo(dropResult)

	for _, aspect := range aspects {
		if aspect.Async {
			asp := aspect
			if !e.evaluateCondition(ctx, asp, input, nil, nil, dropInfo) {
				continue
			}
			in, info := snapshotInput(input), snapshotInput(dropInfo)
			e.submitAsync(ctx, asp, in, func(runCtx context.Context) error {
				return e.onDropAction(runCtx, asp, in, info)
			})
			continue
		}

		if !e.evaluateCondition(ctx, aspect, input, nil, nil, dropInfo) {
			continue
		}

		slog.Debug("executing on_drop aspect",
			"aspect", aspect.Name,
			"flow", input["_flow"],
			"reason", dropInfo["reason"],
			"policy", dropInfo["policy"])

		_ = e.onDropAction(ctx, aspect, input, dropInfo)
	}

	return nil
}

// onDropAction runs an on_drop aspect's action with the drop bound.
func (e *Executor) onDropAction(ctx context.Context, aspect *Config, input map[string]interface{}, dropInfo map[string]interface{}) error {
	if aspect.Action == nil {
		return nil
	}
	dropInput := make(map[string]interface{}, len(input)+1)
	for k, v := range input {
		dropInput[k] = v
	}
	dropInput["drop"] = dropInfo

	if err := e.executeAction(ctx, aspect.Action, dropInput, nil); err != nil {
		slog.Warn("on_drop aspect action error",
			"aspect", aspect.Name,
			"async", aspect.Async,
			"error", err)
		return err
	}
	return nil
}

// buildDropInfo converts a FilteredResultWithPolicy into the map shape
// `on_drop` aspects use as the `drop` CEL binding.
func buildDropInfo(result *flow.FilteredResultWithPolicy) map[string]interface{} {
	info := map[string]interface{}{
		"reason":     "",
		"policy":     "",
		"message_id": "",
	}
	if result == nil {
		return info
	}
	info["reason"] = result.Reason
	info["policy"] = result.Policy
	info["message_id"] = result.MessageID
	return info
}

// buildErrorInfo extracts structured error information from an error.
// Returns a map with: message (string), code (int), type (string).
func buildErrorInfo(err error) map[string]interface{} {
	info := map[string]interface{}{
		"message": err.Error(),
		"code":    int64(0),
		"type":    "unknown",
	}

	// Check for HTTP errors (from HTTP client connector)
	var httpErr *httpconn.HTTPError
	if errors.As(err, &httpErr) {
		info["code"] = int64(httpErr.StatusCode)
		info["type"] = "http"
		info["body"] = httpErr.Body
		return info
	}

	// Check for GraphQL HTTP errors
	var gqlErr *gqlconn.HTTPError
	if errors.As(err, &gqlErr) {
		info["code"] = int64(gqlErr.StatusCode)
		info["type"] = "http"
		info["body"] = gqlErr.Body
		return info
	}

	// Check for FlowError (from error_response block)
	var flowErr *flow.FlowError
	if errors.As(err, &flowErr) {
		info["code"] = int64(flowErr.Status)
		info["type"] = "flow"
		if flowErr.Err != nil {
			info["message"] = flowErr.Err.Error()
		}
		return info
	}

	// Check for validation errors. This used to test for a concrete type from
	// pkg/errors that nothing ever produced, so the branch never ran and a
	// rejected payload reached an aspect with no code and no type at all — the
	// heuristic below has no case for one.
	var valErr myerrors.Validation
	if errors.As(err, &valErr) {
		info["code"] = int64(400)
		info["type"] = "validation"
		info["fields"] = valErr.ValidationFields()
		return info
	}

	// Heuristic: check for common error patterns in the message
	msg := err.Error()
	switch {
	case strings.Contains(msg, "not found"):
		info["code"] = int64(404)
		info["type"] = "not_found"
	case strings.Contains(msg, "connection refused") || strings.Contains(msg, "connection reset"):
		info["code"] = int64(503)
		info["type"] = "connection"
	case strings.Contains(msg, "timeout") || strings.Contains(msg, "timed out"):
		info["code"] = int64(504)
		info["type"] = "timeout"
	case strings.Contains(msg, "permission denied") || strings.Contains(msg, "unauthorized"):
		info["code"] = int64(403)
		info["type"] = "auth"
	}

	return info
}

// resultBinding is what `result` means to an aspect: the rows the flow
// affected, the rows it answered with, and what a `transaction` captured.
//
// It is built in one place because it used to be built in four — the `if`
// condition, `action`, `invalidate` and `response` — each with its own copy of
// the same two fields, and a value the flow produced reached none of them:
// an `after` aspect that should only run when the write changed something had
// no way to know, so it ran on every message or not at all.
//
// `captured` is always a map, empty when the flow captured nothing, so that
// `has(result.captured.x)` is false rather than an evaluation error.
func resultBinding(result *connector.Result) map[string]interface{} {
	captured := map[string]interface{}{}
	if result == nil {
		return map[string]interface{}{"captured": captured}
	}
	if c, ok := result.Metadata["captured"].(map[string]interface{}); ok && c != nil {
		captured = c
	}
	return map[string]interface{}{
		"affected": result.Affected,
		"data":     result.Rows,
		"captured": captured,
	}
}

// evaluateCondition evaluates the aspect's if condition.
func (e *Executor) evaluateCondition(ctx context.Context, aspect *Config, input map[string]interface{}, result *connector.Result, flowErr error, drop map[string]interface{}) bool {
	if aspect.If == "" {
		return true
	}

	// Build the activation directly rather than handing a wrapper map to
	// EvaluateExpression, which binds whatever it is given as `input`. Doing
	// that put the flow input at input.input.field, so the natural
	// `input.field` resolved against a map without that key and the condition
	// silently evaluated false — no error, no log, the aspect just never ran.
	activation := map[string]interface{}{
		"input": input,

		// Declared in the CEL environment, so they have to be present or the
		// expression fails to resolve them. Empty is the honest value here:
		// an aspect condition runs around a flow, not inside its transform.
		"output":   map[string]interface{}{},
		"ctx":      map[string]interface{}{},
		"enriched": map[string]interface{}{},
		"step":     map[string]interface{}{},
	}

	// An absent variable is an evaluation error, which reads as false and is
	// indistinguishable from "did not match" — so `result` is bound even when
	// there is none. A condition has always seen `data` only when there were
	// rows, so that `has(result.data)` tells a read from a write.
	resultMap := resultBinding(result)
	if result == nil || len(result.Rows) == 0 {
		delete(resultMap, "data")
	}
	activation["result"] = resultMap

	if flowErr != nil {
		activation["error"] = buildErrorInfo(flowErr)
	} else {
		activation["error"] = map[string]interface{}{
			"message": "",
			"code":    int64(0),
			"type":    "",
		}
	}

	// The drop information belongs to on_drop aspects; every other path binds
	// the empty shape so that `drop.reason` resolves rather than erroring.
	if drop != nil {
		activation["drop"] = drop
	} else {
		activation["drop"] = buildDropInfo(nil)
	}

	// Flow metadata, read out of the enriched input.
	activation["_flow"] = getStringValue(input, "_flow")
	activation["_operation"] = getStringValue(input, "_operation")
	activation["_target"] = getStringValue(input, "_target")
	activation["_timestamp"] = getIntValue(input, "_timestamp")

	val, err := e.cel.EvaluateWith(ctx, aspect.If, activation)
	if err != nil {
		slog.Warn("aspect condition evaluation error",
			"aspect", aspect.Name,
			"condition", aspect.If,
			"error", err)
		return false
	}

	if boolVal, ok := val.(bool); ok {
		return boolVal
	}

	return false
}

// getStringValue safely extracts a string value from a map.
func getStringValue(m map[string]interface{}, key string) string {
	if v, ok := m[key]; ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

// getIntValue safely extracts an int64 value from a map.
func getIntValue(m map[string]interface{}, key string) int64 {
	if v, ok := m[key]; ok {
		switch n := v.(type) {
		case int64:
			return n
		case int:
			return int64(n)
		case float64:
			return int64(n)
		}
	}
	return 0
}

// applyResponseEnrichment evaluates CEL expressions in the response block
// and merges the results into each row of the connector.Result.
// Headers are stored in a special _response_headers field for connectors to pick up.
func (e *Executor) applyResponseEnrichment(ctx context.Context, asp *Config, input map[string]interface{}, result *connector.Result) *connector.Result {
	if result == nil {
		result = &connector.Result{}
	}

	resp := asp.Response

	// Build evaluation context with result data
	evalInput := make(map[string]interface{})
	for k, v := range input {
		evalInput[k] = v
	}
	evalInput["result"] = resultBinding(result)

	// Evaluate each response field (CEL expressions)
	enriched := make(map[string]interface{})
	for field, expr := range resp.Fields {
		val, err := e.cel.EvaluateExpression(ctx, evalInput, nil, expr)
		if err != nil {
			slog.Warn("response enrichment field error",
				"aspect", asp.Name,
				"field", field,
				"error", err)
			continue
		}
		enriched[field] = val
	}

	// Add response headers as a special field for connectors
	if len(resp.Headers) > 0 {
		// Merge with any existing response headers from other aspects
		existing := make(map[string]string)
		if result.Metadata == nil {
			result.Metadata = make(map[string]interface{})
		}
		if prev, ok := result.Metadata["_response_headers"].(map[string]string); ok {
			for k, v := range prev {
				existing[k] = v
			}
		}
		for k, v := range resp.Headers {
			existing[k] = v
		}
		result.Metadata["_response_headers"] = existing
	}

	if len(enriched) == 0 {
		return result
	}

	// Merge enriched fields into each row
	if len(result.Rows) > 0 {
		for i, row := range result.Rows {
			newRow := make(map[string]interface{})
			for k, v := range row {
				newRow[k] = v
			}
			for k, v := range enriched {
				newRow[k] = v
			}
			result.Rows[i] = newRow
		}
	} else {
		// No rows — create a single row with the enriched fields
		result.Rows = []map[string]interface{}{enriched}
	}

	return result
}

// executeAction executes an aspect action (connector write or flow invocation).
func (e *Executor) executeAction(ctx context.Context, action *ActionConfig, input map[string]interface{}, result *connector.Result) error {
	// Build data from transform
	data := make(map[string]interface{})

	// Add result to context for transform evaluation
	evalInput := make(map[string]interface{})
	for k, v := range input {
		evalInput[k] = v
	}
	evalInput["result"] = resultBinding(result)

	// Apply transform
	if action.Transform != nil {
		for field, expr := range action.Transform {
			val, err := e.cel.EvaluateExpression(ctx, evalInput, nil, expr)
			if err != nil {
				return fmt.Errorf("transform field %s error: %w", field, err)
			}
			data[field] = val
		}
	}

	// Route to flow or connector
	if action.Flow != "" {
		return e.executeFlowAction(ctx, action.Flow, data)
	}

	return e.executeConnectorAction(ctx, action, data)
}

// executeFlowAction invokes a flow by name with the transformed data as input.
func (e *Executor) executeFlowAction(ctx context.Context, flowName string, data map[string]interface{}) error {
	if e.flows == nil {
		return fmt.Errorf("flow invocation not available (no flow invoker configured)")
	}

	slog.Debug("aspect invoking flow", "flow", flowName)

	_, err := e.flows.InvokeFlow(ctx, flowName, data)
	if err != nil {
		return fmt.Errorf("flow %s invocation error: %w", flowName, err)
	}

	return nil
}

// executeConnectorAction writes data to a connector.
func (e *Executor) executeConnectorAction(ctx context.Context, action *ActionConfig, data map[string]interface{}) error {
	// Get connector
	conn, err := e.connectors.Use(action.Connector)
	if err != nil {
		return fmt.Errorf("aspect action on connector %s: %w", action.Connector, err)
	}

	// Write to connector
	writer, ok := conn.(connector.Writer)
	if !ok {
		return fmt.Errorf("connector %s does not support write operations", action.Connector)
	}

	// Default operation is INSERT for aspect actions (e.g., audit logs)
	operation := "INSERT"
	if action.Operation != "" {
		operation = action.Operation
	}

	write := &connector.Data{
		Target:    action.Target,
		Operation: operation,
		Payload:   data,
	}

	// What the action says about the record it writes: which fields identify
	// it, what to do when the destination already holds it, how long it stays.
	// An aspect is where a payload archive is written from, and "the last one
	// per SKU, kept for a month" is the whole of what such an aspect wants to
	// say.
	write.ConflictKey = action.ConflictKey
	write.OnConflict = action.OnConflict
	if action.TTL != "" {
		ttl, err := flow.ParseDuration(action.TTL)
		if err != nil {
			return fmt.Errorf("action ttl %q: %w", action.TTL, err)
		}
		write.TTL = ttl
	}

	_, writeErr := writer.Write(ctx, write)

	return writeErr
}

// executeCache executes cache lookup/store around a flow.
func (e *Executor) executeCache(ctx context.Context, cache *CacheConfig, input map[string]interface{}, next FlowFunc) (*connector.Result, error) {
	// Build cache key
	key, err := e.cacheKey(ctx, cache, input)
	if err != nil {
		if cache.KeyFrom != "" {
			// A key_from that yields nothing usable is a configuration error
			// that will repeat on every request; caching under an empty or
			// literal key and reporting success would hide it.
			return nil, err
		}
		slog.Warn("cache key interpolation error", "error", err)
		// Continue without cache
		return next(ctx, input)
	}

	// The cache's own contract, not Reader and Writer.
	//
	// A cache connector has Get, Set and Delete; it is not a Reader and not a
	// Writer, so asking it to be one found nothing — an aspect's cache block
	// read nothing, stored nothing and invalidated nothing, quietly, while
	// looking exactly like the flow-level cache that does work. Both use the
	// same interface now.
	store, ok := e.cacheOf(cache.Storage)
	if !ok {
		return next(ctx, input)
	}

	// A GraphQL request's answer depends on what it selected, so it is read
	// and stored per selection under the key (#146), as the flow cache does.
	selection := selectionOf(input)
	if held, found, err := cacheGetFor(ctx, store, key, selection); err == nil && found {
		var rows []map[string]interface{}
		if err := json.Unmarshal(held, &rows); err == nil {
			slog.Debug("cache hit", "key", key)
			return &connector.Result{Rows: rows, Affected: int64(len(rows))}, nil
		}
		slog.Warn("cached entry could not be read back", "key", key, "error", err)
	}

	// Execute flow
	result, err := next(ctx, input)
	if err != nil {
		return result, err
	}

	if result != nil && len(result.Rows) > 0 {
		encoded, encodeErr := json.Marshal(result.Rows)
		if encodeErr != nil {
			slog.Warn("cache write error", "key", key, "error", encodeErr)
			return result, nil
		}
		if writeErr := cacheSetFor(ctx, store, key, selection, encoded, parseDuration(cache.TTL)); writeErr != nil {
			slog.Warn("cache write error", "key", key, "error", writeErr)
		} else {
			slog.Debug("cache store", "key", key, "ttl", cache.TTL)
		}
	}

	return result, nil
}

// The cache package's selection helpers, named here because executeCache's
// parameter shadows the package name.
var (
	selectionOf = cache.Selection
	cacheGetFor = cache.GetFor
	cacheSetFor = cache.SetFor
)

// cacheOf looks a cache connector up by name.
func (e *Executor) cacheOf(name string) (cache.Cache, bool) {
	conn, err := e.connectors.Get(name)
	if err != nil {
		slog.Warn("cache connector not found", "storage", name, "error", err)
		return nil, false
	}
	store, ok := conn.(cache.Cache)
	if !ok {
		slog.Warn("connector is not a cache", "storage", name, "type", conn.Type())
		return nil, false
	}
	return store, true
}

// executeInvalidate invalidates cache entries.
func (e *Executor) executeInvalidate(ctx context.Context, invalidate *InvalidateConfig, input map[string]interface{}, result *connector.Result) error {
	store, ok := e.cacheOf(invalidate.Storage)
	if !ok {
		return fmt.Errorf("cache connector %s is not usable", invalidate.Storage)
	}

	// Add result to context
	evalInput := make(map[string]interface{})
	for k, v := range input {
		evalInput[k] = v
	}
	evalInput["result"] = resultBinding(result)

	// Invalidate specific keys
	for _, keyTemplate := range invalidate.Keys {
		key, err := e.interpolateString(ctx, keyTemplate, evalInput)
		if err != nil {
			slog.Warn("invalidate key interpolation error", "template", keyTemplate, "error", err)
			continue
		}

		if err := store.Delete(ctx, key); err != nil {
			slog.Warn("cache invalidate error", "key", key, "error", err)
		} else {
			slog.Debug("cache invalidated", "key", key)
		}
	}

	// Invalidate patterns
	for _, patternTemplate := range invalidate.Patterns {
		pattern, err := e.interpolateString(ctx, patternTemplate, evalInput)
		if err != nil {
			slog.Warn("invalidate pattern interpolation error", "template", patternTemplate, "error", err)
			continue
		}

		if err := store.DeletePattern(ctx, pattern); err != nil {
			slog.Warn("cache pattern invalidate error", "pattern", pattern, "error", err)
		} else {
			slog.Debug("cache pattern invalidated", "pattern", pattern)
		}
	}

	return nil
}

// executeRateLimit checks rate limit before flow execution.
func (e *Executor) executeRateLimit(ctx context.Context, aspectName string, rl *RateLimitConfig, input map[string]interface{}) error {
	// Evaluate key expression to get the rate limit key
	key, err := e.interpolateString(ctx, rl.Key, input)
	if err != nil {
		slog.Warn("rate limit key evaluation error", "error", err)
		// Continue without rate limiting on key error
		return nil
	}

	// Get or create rate limiter for this config
	limiter := e.getOrCreateRateLimiter(aspectName, rl)

	// Check if request is allowed
	if !limiter.AllowKey(key) {
		slog.Debug("rate limit exceeded",
			"key", key,
			"rps", rl.RequestsPerSecond)
		return ratelimit.ErrRateLimited
	}

	slog.Debug("rate limit allowed",
		"key", key,
		"rps", rl.RequestsPerSecond)
	return nil
}

// getOrCreateRateLimiter gets or creates the rate limiter belonging to an
// aspect.
//
// The budget belongs to the aspect that declared it. Keying it on the numbers
// alone meant two separately named aspects that happen to allow the same rate
// shared one budget, so a caller allowed ten requests a second by each of them
// got ten between the two — an allowance quietly halved by an unrelated aspect
// written elsewhere in the configuration.
func (e *Executor) getOrCreateRateLimiter(aspectName string, rl *RateLimitConfig) *ratelimit.Limiter {
	configKey := fmt.Sprintf("%s:%.2f:%d", aspectName, rl.RequestsPerSecond, rl.Burst)

	e.rateLimitersMu.RLock()
	limiter, exists := e.rateLimiters[configKey]
	e.rateLimitersMu.RUnlock()

	if exists {
		return limiter
	}

	e.rateLimitersMu.Lock()
	defer e.rateLimitersMu.Unlock()

	// Double-check after acquiring write lock
	if limiter, exists = e.rateLimiters[configKey]; exists {
		return limiter
	}

	// Create new limiter
	burst := rl.Burst
	if burst == 0 {
		burst = int(rl.RequestsPerSecond * 2) // Default burst is 2x RPS
	}

	limiter = ratelimit.New(&ratelimit.Config{
		Enabled:           true,
		RequestsPerSecond: rl.RequestsPerSecond,
		Burst:             burst,
		KeyExtractor:      "custom", // We handle key extraction ourselves
	})

	e.rateLimiters[configKey] = limiter
	return limiter
}

// executeCircuitBreaker wraps flow with circuit breaker.
func (e *Executor) executeCircuitBreaker(ctx context.Context, aspectName string, cb *CircuitBreakerConfig, input map[string]interface{}, next FlowFunc) (*connector.Result, error) {
	breaker := e.getOrCreateCircuitBreaker(aspectName, cb)

	name := cb.Name
	if name == "" {
		name = aspectName
	}

	// Execute through circuit breaker
	result, err := breaker.ExecuteWithResult(ctx, func() (interface{}, error) {
		return next(ctx, input)
	})

	if err != nil {
		// Check if it's a circuit breaker error
		if err == circuitbreaker.ErrCircuitOpen {
			slog.Debug("circuit breaker open",
				"name", name,
				"state", breaker.State().String())
			return nil, fmt.Errorf("circuit breaker %s is open: %w", name, err)
		}
		return nil, err
	}

	if connResult, ok := result.(*connector.Result); ok {
		return connResult, nil
	}

	return nil, nil
}

// getOrCreateCircuitBreaker gets or creates a circuit breaker.
//
// A breaker is shared by every aspect naming it, which is what the name is for:
// several flows calling one dependency should trip together. Without a name it
// belongs to the aspect that declared it — sharing every unnamed breaker under
// the empty name meant one failing dependency opened the circuit on unrelated
// flows that had never called it.
func (e *Executor) getOrCreateCircuitBreaker(aspectName string, cb *CircuitBreakerConfig) *circuitbreaker.Breaker {
	name := cb.Name
	if name == "" {
		name = aspectName
	}

	e.circuitBreakersMu.RLock()
	breaker, exists := e.circuitBreakers[name]
	e.circuitBreakersMu.RUnlock()

	if exists {
		return breaker
	}

	e.circuitBreakersMu.Lock()
	defer e.circuitBreakersMu.Unlock()

	// Double-check after acquiring write lock
	if breaker, exists = e.circuitBreakers[name]; exists {
		return breaker
	}

	// Create new circuit breaker
	timeout := parseDuration(cb.Timeout)
	if timeout == 0 {
		timeout = 30 * time.Second
	}

	failureThreshold := cb.FailureThreshold
	if failureThreshold == 0 {
		failureThreshold = 5
	}

	successThreshold := cb.SuccessThreshold
	if successThreshold == 0 {
		successThreshold = 2
	}

	breaker = circuitbreaker.New(&circuitbreaker.Config{
		Name:             name,
		FailureThreshold: failureThreshold,
		SuccessThreshold: successThreshold,
		Timeout:          timeout,
		OnStateChange: func(name string, from, to circuitbreaker.State) {
			slog.Info("circuit breaker state change",
				"name", name,
				"from", from.String(),
				"to", to.String())
		},
	})

	e.circuitBreakers[name] = breaker
	return breaker
}

// interpolateString interpolates ${...} expressions in a string.
// cacheKey is the key an aspect caches under: a `key_from` evaluated as CEL,
// which has to yield a non-empty string, or the `key` template.
func (e *Executor) cacheKey(ctx context.Context, cache *CacheConfig, input map[string]interface{}) (string, error) {
	if cache.KeyFrom == "" {
		return e.interpolateString(ctx, cache.Key, input)
	}
	value, err := e.cel.EvaluateExpression(ctx, input, nil, cache.KeyFrom)
	if err != nil {
		return "", fmt.Errorf("aspect cache key_from: %w", err)
	}
	key, isText := value.(string)
	if !isText || key == "" {
		return "", fmt.Errorf("aspect cache key_from must evaluate to a non-empty string, got %T (%v)", value, value)
	}
	return key, nil
}

func (e *Executor) interpolateString(ctx context.Context, template string, input map[string]interface{}) (string, error) {
	result := template

	// Find all ${...} patterns
	for {
		start := strings.Index(result, "${")
		if start < 0 {
			break
		}

		end := strings.Index(result[start:], "}")
		if end < 0 {
			break
		}

		expr := result[start+2 : start+end]
		val, err := e.cel.EvaluateExpression(ctx, input, nil, expr)
		if err != nil {
			return "", fmt.Errorf("interpolation error for %s: %w", expr, err)
		}

		result = result[:start] + fmt.Sprintf("%v", val) + result[start+end+1:]
	}

	return result, nil
}

// parseDuration parses a duration string.
func parseDuration(s string) time.Duration {
	d, err := time.ParseDuration(s)
	if err != nil {
		return 5 * time.Minute // default
	}
	return d
}
