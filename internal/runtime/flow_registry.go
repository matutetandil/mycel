package runtime

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"errors"

	"github.com/matutetandil/mycel/v3/internal/aspect"
	"github.com/matutetandil/mycel/v3/internal/connector"
	"github.com/matutetandil/mycel/v3/internal/connector/cache"
	"github.com/matutetandil/mycel/v3/internal/debug"
	"github.com/matutetandil/mycel/v3/internal/flow"
	"github.com/matutetandil/mycel/v3/internal/functions"
	"github.com/matutetandil/mycel/v3/internal/graphql/optimizer"
	"github.com/matutetandil/mycel/v3/internal/logging"
	"github.com/matutetandil/mycel/v3/internal/metrics"
	"github.com/matutetandil/mycel/v3/internal/saga"
	"github.com/matutetandil/mycel/v3/internal/sanitize"
	"github.com/matutetandil/mycel/v3/internal/statemachine"
	msync "github.com/matutetandil/mycel/v3/internal/sync"
	"github.com/matutetandil/mycel/v3/internal/trace"
	"github.com/matutetandil/mycel/v3/internal/tracing"
	"github.com/matutetandil/mycel/v3/internal/transform"
	"github.com/matutetandil/mycel/v3/internal/validate"
	"github.com/matutetandil/mycel/v3/internal/validator"
	"github.com/matutetandil/mycel/v3/internal/workflow"
)

// FlowRegistry manages flow handlers.
type FlowRegistry struct {
	mu       sync.RWMutex
	handlers map[string]*FlowHandler
}

// NewFlowRegistry creates a new flow registry.
func NewFlowRegistry() *FlowRegistry {
	return &FlowRegistry{
		handlers: make(map[string]*FlowHandler),
	}
}

// Register adds a flow handler to the registry.
func (r *FlowRegistry) Register(name string, handler *FlowHandler) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.handlers[name] = handler
}

// Get retrieves a flow handler by name.
func (r *FlowRegistry) Get(name string) (*FlowHandler, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	h, ok := r.handlers[name]
	return h, ok
}

// InvokeFlow executes a flow by name with the given input.
// Implements aspect.FlowInvoker interface.
func (r *FlowRegistry) InvokeFlow(ctx context.Context, flowName string, input map[string]interface{}) (interface{}, error) {
	handler, ok := r.Get(flowName)
	if !ok {
		return nil, fmt.Errorf("flow %q not found", flowName)
	}
	// Refuse a configuration that closes a loop. Without this the call never
	// returns: see flow_invocation.go.
	if err := checkInvocationCycle(ctx, flowName); err != nil {
		return nil, err
	}
	return handler.HandleRequest(withInvocation(ctx, flowName), input)
}

// List returns all registered flow names.
func (r *FlowRegistry) List() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()

	names := make([]string, 0, len(r.handlers))
	for name := range r.handlers {
		names = append(names, name)
	}
	return names
}

// FlowHandler handles execution of a single flow.
type FlowHandler struct {
	// Config is the flow configuration from HCL.
	Config *flow.Config

	// Source is the source connector (where data comes from).
	Source connector.Connector

	// Dest is the destination connector (where data goes to).
	Dest connector.Connector

	// Executor is the flow pipeline executor.
	Executor *flow.Executor

	// Transformer handles data transformations for this flow (CEL-based).
	Transformer *transform.CELTransformer

	// NamedTransforms allows lookup of reusable transforms.
	NamedTransforms map[string]*transform.Config

	// Types allows lookup of type schemas for validation.
	Types map[string]*validate.TypeSchema

	// Validator handles input/output validation.
	Validator *validate.TypeValidator

	// Connectors registry for enrichment lookups.
	Connectors *connector.Registry

	// OperationResolver resolves named operations to inline format.
	OperationResolver *connector.OperationResolver

	// CacheConnector is the cache connector for this flow (if configured).
	CacheConnector cache.Cache

	// DedupeCache is the cache connector used by the dedupe primitive to
	// store fingerprints. Resolved at flow registration from
	// Config.Dedupe.Cache so the hot path does not pay a connector
	// registry lookup per message. nil when Config.Dedupe is unset.
	DedupeCache cache.Cache

	// NamedCaches allows lookup of named cache definitions.
	NamedCaches map[string]*flow.NamedCacheConfig

	// AspectExecutor handles cross-cutting concerns (AOP).
	AspectExecutor *aspect.Executor

	// FunctionsRegistry provides access to WASM functions for CEL expressions.
	FunctionsRegistry *functions.Registry

	// SyncManager provides distributed locks, semaphores, and coordination.
	SyncManager *msync.Manager

	// SagaExecutor handles saga pattern execution (distributed transactions).
	SagaExecutor *saga.Executor

	// SagaConfig holds the saga configuration when this handler wraps a saga.
	SagaConfig *saga.Config

	// WorkflowEngine handles long-running sagas with persistence.
	WorkflowEngine *workflow.Engine

	// StateMachineEngine handles state machine transitions.
	StateMachineEngine *statemachine.Engine

	// SourceType is the connector type of the source (e.g., "mq", "rest", "soap").
	// Used to determine how to interpret non-HTTP operations.
	SourceType string

	// Sanitizer is the input sanitization pipeline (always active).
	Sanitizer *sanitize.Pipeline

	// ValidatorRegistry provides access to custom validators (regex/CEL/WASM)
	// for type field validation via the `validator` attribute.
	ValidatorRegistry *validator.Registry

	// Logger for request logging.
	Logger *slog.Logger

	// VerboseFlow enables per-request trace logging via LogCollector.
	VerboseFlow bool

	// ShowPayload logs the incoming payload at debug level on entry,
	// regardless of source connector (MYCEL_PAYLOAD_SHOW).
	ShowPayload bool

	// PayloadMaxBytes caps the logged payload size before truncation
	// (MYCEL_PAYLOAD_SIZE).
	PayloadMaxBytes int

	// DebugServer provides access to the Studio debug protocol server.
	// When a debug client is connected, trace context and breakpoints are injected.
	DebugServer *debug.Server

	// transformerOnce ensures the CEL transformer is initialized only once (thread-safe).
	transformerOnce sync.Once
	transformerErr  error

	// txEvals holds the scoped CEL transformer used by each to{transaction}
	// block, which declares `captured` plus that block's each loop variables
	// on top of the standard scope. One per block, because a flow with several
	// destinations can carry more than one transaction and their loop
	// variables differ. Built on first use (it rebuilds the whole CEL env) and
	// reused across deliveries.
	txEvalMu sync.Mutex
	txEvals  map[*flow.TransactionConfig]*transform.CELTransformer

	// transformerMu guards what a handler creates or resolves on first use
	// and keeps: Transformer, Validator and CacheConnector. Concurrent first
	// requests to a flow used to race on each of them.
	transformerMu sync.Mutex

	// Flows is the registry a step with `flow = ...` calls into (#147).
	Flows *FlowRegistry

	// The CEL environment flow steps evaluate in, built on first use.
	flowStepEvalOnce sync.Once
	flowStepEval     *transform.CELTransformer
	flowStepEvalErr  error
}

// FilteredResult is returned when a request is filtered out by the from.filter expression.
// Used for backwards compatibility when no rejection policy is configured.
var FilteredResult = &struct{ Filtered bool }{Filtered: true}

// logDroppedMessage explains, at debug level, why a message was deliberately
// not processed.
//
// Every gate that can drop a message — filter, accept, dedupe, sequence_guard,
// coordinate timeout — already reports a stable Reason, but until now that only
// reached `on_drop` aspects. Anyone without one saw a message vanish with no
// error and nothing in the log: indistinguishable from a broker that never
// delivered it. This is the single place every source funnels through, so one
// line here covers them all.
//
// The reason and the deciding configuration are always logged. The payload is
// only included when MYCEL_PAYLOAD_SHOW opted in, under the same size cap as
// the incoming-payload log, because a dropped message is still customer data.
func (h *FlowHandler) logDroppedMessage(ctx context.Context, input map[string]interface{}, drop *flow.FilteredResultWithPolicy) {
	if drop == nil || !drop.Filtered || h.Logger == nil || !h.Logger.Enabled(ctx, slog.LevelDebug) {
		return
	}

	attrs := []slog.Attr{
		slog.String("flow", h.Config.Name),
		slog.String("source", h.Config.From.GetConnector()),
		slog.String("reason", drop.Reason),
		slog.String("decided_by", dropDecidedBy(drop.Reason)),
	}
	if drop.Detail != "" {
		attrs = append(attrs, slog.String("detail", drop.Detail))
	}
	if drop.Policy != "" {
		attrs = append(attrs, slog.String("disposition", drop.Policy))
	}
	if h.ShowPayload {
		attrs = append(attrs, slog.String("payload", formatPayload(input, h.PayloadMaxBytes)))
	}

	h.Logger.LogAttrs(ctx, slog.LevelDebug, "message dropped by policy", attrs...)
}

// dropDecidedBy names the HCL block behind each Reason, so the log points at
// what to go and edit rather than at an internal label.
func dropDecidedBy(reason string) string {
	switch reason {
	case "filter":
		return "from { filter }"
	case "accept":
		return "accept { }"
	case "dedupe_match":
		return "dedupe { }"
	case "sequence_older":
		return "sequence_guard { }"
	case "coordinate_timeout":
		return "coordinate { on_timeout }"
	default:
		return reason
	}
}

// logIncomingPayload emits the raw incoming payload at debug level when
// MYCEL_PAYLOAD_SHOW opted in. The Enabled() guard skips the JSON marshal
// entirely unless debug logging is actually active.
func (h *FlowHandler) logIncomingPayload(ctx context.Context, input map[string]interface{}) {
	if !h.ShowPayload || h.Logger == nil || !h.Logger.Enabled(ctx, slog.LevelDebug) {
		return
	}
	h.Logger.LogAttrs(ctx, slog.LevelDebug, "incoming payload",
		slog.String("flow", h.Config.Name),
		slog.String("source", h.Config.From.GetConnector()),
		slog.String("payload", formatPayload(input, h.PayloadMaxBytes)),
	)
}

// formatPayload renders a payload as JSON for debug logging, truncating to
// maxBytes (a non-positive maxBytes falls back to the default cap). A
// truncation marker is appended so cut payloads are obvious in the logs.
func formatPayload(payload interface{}, maxBytes int) string {
	if maxBytes <= 0 {
		maxBytes = logging.DefaultPayloadMaxBytes
	}
	b, err := json.Marshal(payload)
	if err != nil {
		b = []byte(fmt.Sprintf("%v", payload))
	}
	if len(b) > maxBytes {
		return fmt.Sprintf("%s…(truncated, %d bytes total)", b[:maxBytes], len(b))
	}
	return string(b)
}

// HandleRequest processes an incoming request through the flow.
func (h *FlowHandler) HandleRequest(ctx context.Context, input map[string]interface{}) (result interface{}, err error) {
	// A scheduled flow is triggered by the clock, so nothing hands it a
	// payload: the scheduler calls this with a nil map. Reading a nil map is
	// safe, writing to one is not, and several stages down the line add fields
	// to the input, so it becomes an empty map here rather than at each of
	// them.
	if input == nil {
		input = make(map[string]interface{})
	}

	h.Logger.Info("HandleRequest entered",
		"flow", h.Config.Name,
		"hasDebugServer", h.DebugServer != nil,
		"hasClients", h.DebugServer != nil && h.DebugServer.HasClients(),
		"isTracing", trace.IsTracing(ctx),
	)

	// Log the raw incoming payload when explicitly opted in via
	// MYCEL_PAYLOAD_SHOW. This is the single choke-point every connector's
	// payload passes through, so it works regardless of source.
	h.logIncomingPayload(ctx, input)

	// Apply the contract the source operation declares for its parameters:
	// defaults for what was not sent, then types and constraints for what was.
	// Nothing happens unless the flow's source is a named operation with param
	// blocks.
	if h.Config.From != nil {
		if op := OperationDefFor(h.Config.From.GetConnectorParams()); op != nil {
			if err := applyOperationParams(op, input); err != nil {
				return nil, err
			}
		}
	}

	// Attach Studio debug context when a debug client is connected.
	// This takes priority over verbose flow to ensure breakpoints work.
	var debugThread *debug.DebugThread
	var debugCollector *debug.StudioCollector
	if h.DebugServer != nil && h.DebugServer.HasClients() && !trace.IsTracing(ctx) {
		if session := h.DebugServer.ActiveSession(); session != nil {
			threadID := generateThreadID()
			debugThread = debug.NewDebugThread(threadID, h.Config.Name)
			session.RegisterThread(debugThread)
			defer session.UnregisterThread(threadID)

			stream := h.DebugServer.Stream()
			debugCollector = debug.NewStudioCollector(stream, threadID, h.Config.Name)

			tc := &trace.Context{
				FlowName:  h.Config.Name,
				Collector: debugCollector,
			}

			// Always attach breakpoint controller when a debugger is connected.
			// The controller checks session breakpoints dynamically on each
			// ShouldBreak call, so breakpoints set after the request starts
			// will still be honored.
			tc.Breakpoint = debug.NewStudioBreakpointController(session, debugThread, stream, debugCollector)

			ctx = trace.WithTrace(ctx, tc)

			// Always attach transform hook for per-rule debugging.
			// The hook checks session breakpoints dynamically per rule.
			hook := debug.NewStudioTransformHook(session, debugThread, stream, debugCollector, h.Config.Name, trace.StageTransform)
			ctx = transform.WithTransformHook(ctx, hook)

			h.Logger.Info("debug injection complete, broadcasting flowStart",
				"flow", h.Config.Name,
				"threadID", threadID,
				"hasStream", stream != nil,
				"streamHasSubscribers", stream.HasSubscribers(),
			)
			debugCollector.BroadcastFlowStart(input)
		} else {
			h.Logger.Warn("ActiveSession returned nil despite HasClients=true")
		}
	}

	// Attach trace context for verbose flow logging (when no trace is already active)
	// This runs after the debug block so that debug takes priority.
	if h.VerboseFlow && !trace.IsTracing(ctx) && h.Logger != nil {
		tc := &trace.Context{
			FlowName:  h.Config.Name,
			Collector: trace.NewLogCollector(h.Logger),
		}
		ctx = trace.WithTrace(ctx, tc)
	}

	// Distributed tracing: open the root span for this flow, joining any inbound
	// trace carried in the source headers (W3C traceparent). No-op unless tracing
	// is configured (see internal/tracing). Ended in the deferred block below.
	var traceHeaders map[string]interface{}
	if hdrs, ok := input["headers"].(map[string]interface{}); ok {
		traceHeaders = hdrs
	}
	ctx, span := tracing.StartFlowSpan(ctx, h.Config.Name, h.Config.From.GetConnector(), h.Config.From.GetOperation(), traceHeaders)

	start := time.Now()
	defer func() {
		duration := time.Since(start)

		// Finalize the trace span (records error/status when err != nil).
		tracing.End(span, err)

		// Broadcast flow end to debug clients
		if debugCollector != nil {
			debugCollector.BroadcastFlowEnd(result, duration, err)
		}

		// Explain a deliberate drop. Sits beside the metrics rather than at
		// each gate so every reason is reported identically, whichever
		// connector delivered the message.
		drop, dropped := result.(*flow.FilteredResultWithPolicy)
		dropped = dropped && drop.Filtered
		if dropped {
			h.logDroppedMessage(ctx, input, drop)
		}

		// Record flow execution metrics. Runs regardless of logger
		// availability so mycel_flow_* series populate for MQ-driven
		// services that have no REST connector emitting request metrics.
		//
		// A drop is its own status. Counting it as success made a consumer
		// that filters out most of its input look fully productive, and let
		// drops — which short-circuit before the transform — own the fastest
		// and average timing gauges.
		status := metrics.FlowStatusSuccess
		switch {
		case err != nil:
			status = metrics.FlowStatusError
			metrics.Default().RecordFlowError(h.Config.Name, classifyFlowError(err))
		case dropped:
			status = metrics.FlowStatusDropped
			metrics.Default().RecordFlowDrop(h.Config.Name, drop.Reason)
		}
		metrics.Default().RecordFlowExecution(h.Config.Name, status, duration)

		if h.Logger == nil {
			return
		}
		attrs := []slog.Attr{
			slog.String("flow", h.Config.Name),
			slog.String("source", h.Config.From.GetConnector()),
			slog.Duration("duration", duration),
		}
		if h.Config.From.GetOperation() != "" {
			attrs = append(attrs, slog.String("operation", h.Config.From.GetOperation()))
		}
		if err != nil {
			attrs = append(attrs, slog.String("error", err.Error()))
			h.Logger.LogAttrs(ctx, slog.LevelWarn, "request", attrs...)
		} else {
			h.Logger.LogAttrs(ctx, slog.LevelInfo, "request", attrs...)
		}
	}()

	// Record input for tracing
	trace.RecordSimple(ctx, trace.StageInput, "", input, "")

	// Sanitize input (always runs first, before any processing)
	if h.Sanitizer != nil && input != nil {
		var sanitizeErr error
		_, sanitizeErr = trace.RecordStage(ctx, trace.StageSanitize, "", input, func() (interface{}, error) {
			sanitized, err := h.Sanitizer.Sanitize(input)
			if err != nil {
				return nil, err
			}
			input = sanitized
			return input, nil
		})
		if sanitizeErr != nil {
			return nil, fmt.Errorf("input sanitization failed: %w", sanitizeErr)
		}
	}

	// Check filter condition first (before any processing)
	if h.Config.From != nil && h.Config.From.FilterCondition() != "" {
		filterResult, filterErr := trace.RecordStage(ctx, trace.StageFilter, "", input, func() (interface{}, error) {
			return h.evaluateFilter(ctx, input)
		})
		if filterErr != nil {
			return nil, fmt.Errorf("filter evaluation error: %w", filterErr)
		}
		shouldProcess, _ := filterResult.(bool)
		if !shouldProcess {
			// Return policy-aware result if FilterConfig is set
			if fc := h.Config.From.GetFilterConfig(); fc != nil {
				result := &flow.FilteredResultWithPolicy{
					Filtered:   true,
					Policy:     fc.OnReject,
					MaxRequeue: fc.MaxRequeue,
					Reason:     "filter",
					Detail:     fc.Condition,
				}
				// Evaluate ID field if configured (for requeue dedup)
				h.attachMessageID(ctx, input, result)
				return h.prepareDropResult(ctx, input, result)
			}
			return FilteredResult, nil
		}
	}

	// Check accept gate (after filter, before dedupe)
	// Unlike filter (which determines if a message belongs to this flow),
	// accept determines if this flow should process the message (business logic).
	if h.Config.Accept != nil {
		acceptResult, acceptErr := trace.RecordStage(ctx, trace.StageAccept, "", input, func() (interface{}, error) {
			return h.evaluateAccept(ctx, input)
		})
		if acceptErr != nil {
			return nil, fmt.Errorf("accept evaluation error: %w", acceptErr)
		}
		shouldAccept, _ := acceptResult.(bool)
		if !shouldAccept {
			result := &flow.FilteredResultWithPolicy{
				Filtered: true,
				Policy:   h.Config.Accept.OnReject,
				Reason:   "accept",
				Detail:   h.Config.Accept.When,
			}
			return h.prepareDropResult(ctx, input, result)
		}
	}

	// Dedupe (biphasic, content-based) runs inside the core after transform —
	// Phase A between transform and `to`, Phase B after `to` succeeds. Hook
	// wiring lands in a later checkpoint; here the config is just parsed.

	// Async execution — return 202 immediately, process in background
	if h.Config.Async != nil {
		return h.executeAsync(ctx, input)
	}

	// Idempotency check — return cached result for duplicate keys
	if h.Config.Idempotency != nil {
		cachedResult, found, err := h.checkIdempotency(ctx, input)
		if err != nil {
			slog.Warn("idempotency check error, proceeding with execution", "error", err)
		} else if found {
			return cachedResult, nil
		}
	}

	// Validate input if schema is configured
	_, valErr := trace.RecordStage(ctx, trace.StageValidateIn, "", input, func() (interface{}, error) {
		return nil, h.validateInput(ctx, input)
	})
	if valErr != nil {
		return nil, valErr
	}

	// Layered execution: aspects (outermost) → retry → flow core (innermost).
	// This order ensures `after`/`on_error` aspects fire exactly once per
	// delivery — once the retry budget is exhausted — instead of once per
	// retry attempt. Pre-fix the layering was inverted and a flow that
	// failed three times would emit three Slack notifications.
	flowExec := func() (interface{}, error) {
		return h.executeFlowCore(ctx, input)
	}
	if h.Config.ErrorHandling != nil {
		retryFn := flowExec
		flowExec = func() (interface{}, error) {
			return h.executeWithRetry(ctx, input, retryFn)
		}
	}

	var finalResult interface{}
	var finalErr error

	if h.AspectExecutor != nil && h.Config.Name != "" {
		finalResult, finalErr = h.handleRequestWithAspectsForFlow(ctx, input, flowExec)
	} else {
		finalResult, finalErr = flowExec()
	}

	if finalErr != nil && h.Config.ErrorHandling != nil {
		return finalResult, h.wrapErrorResponse(ctx, input, finalErr)
	}

	// Store result for idempotency (only on success)
	if finalErr == nil && h.Config.Idempotency != nil {
		h.storeIdempotencyResult(ctx, input, finalResult)
	}

	return finalResult, finalErr
}

// classifyFlowError maps a flow error to a low-cardinality error_type label
// for the mycel_flow_errors_total metric. Keeping the set small and bounded
// avoids label explosion from raw error strings.
func classifyFlowError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "deadline exceeded"), strings.Contains(msg, "timeout"):
		return "timeout"
	case strings.Contains(msg, "validation"), strings.Contains(msg, "invalid"):
		return "validation"
	case strings.Contains(msg, "connection"), strings.Contains(msg, "dial "), strings.Contains(msg, "refused"):
		return "connection"
	default:
		return "error"
	}
}

// errorClassAction returns the disposition action configured for the class of
// err, if a matching per-class handler is set. on_timeout matches timeout /
// deadline-exceeded errors; on_error matches transient (non-timeout,
// non-permanent) errors. Permanent errors (HTTP 4xx) are never routed here —
// they keep their existing ack-and-drop behavior. The boolean reports whether
// a handler matched.
func (h *FlowHandler) errorClassAction(err error) (string, bool) {
	eh := h.Config.ErrorHandling
	if eh == nil {
		return "", false
	}
	if connector.IsTimeoutError(err) {
		if eh.OnTimeout != nil {
			return eh.OnTimeout.Action, true
		}
		// No on_timeout handler → preserve the existing behavior for timeouts
		// (transient → retry budget → requeue). Do NOT fall through to
		// on_error: a timeout is its own class.
		return "", false
	}
	if eh.OnError != nil && !connector.IsPermanent(err) {
		return eh.OnError.Action, true
	}
	return "", false
}

// executeWithRetry executes the flow with retry and fallback handling.
func (h *FlowHandler) executeWithRetry(ctx context.Context, input map[string]interface{}, executeFn func() (interface{}, error)) (interface{}, error) {
	eh := h.Config.ErrorHandling
	maxAttempts := 1
	delay := time.Second
	maxDelay := 30 * time.Second
	backoff := "constant"

	if eh.Retry != nil {
		if eh.Retry.Attempts > 0 {
			maxAttempts = eh.Retry.Attempts
		}
		if eh.Retry.Delay != "" {
			if d, err := flow.ParseDuration(eh.Retry.Delay); err == nil {
				delay = d
			}
		}
		if eh.Retry.MaxDelay != "" {
			if d, err := flow.ParseDuration(eh.Retry.MaxDelay); err == nil {
				maxDelay = d
			}
		}
		if eh.Retry.Backoff != "" {
			backoff = eh.Retry.Backoff
		}
	}

	var lastErr error
	currentDelay := delay
	attemptsTaken := 0

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		attemptsTaken = attempt
		result, err := executeFn()
		if err == nil {
			return result, nil
		}

		lastErr = err

		// Don't retry if context is cancelled
		if ctx.Err() != nil {
			break
		}

		// Per-class failure handler (on_timeout / on_error). When a handler
		// matches the error's class, it decides the broker disposition
		// immediately and short-circuits the retry budget — except
		// action="retry", which falls through to the budget below. This is
		// what lets `on_timeout { action = "ack" }` drop a timed-out (but
		// idempotent) request instead of replaying it into a concurrent
		// duplicate on the remote side.
		if action, ok := h.errorClassAction(err); ok {
			switch action {
			case "ack":
				return nil, connector.NewDispositionError(err, connector.DispositionAck)
			case "requeue":
				return nil, connector.NewDispositionError(err, connector.DispositionRequeue)
			case "reject":
				return nil, connector.NewDispositionError(err, connector.DispositionReject)
			case "retry":
				// fall through to the retry budget
			}
		}

		// Don't retry on permanent HTTP errors. A 4xx response means the
		// request itself was rejected (validation, auth, conflict, missing
		// resource); replaying the identical bytes will produce the same
		// status. 5xx in general can be transient so we keep retrying
		// those.
		if connector.IsPermanent(err) {
			break
		}

		// Don't sleep after last attempt
		if attempt < maxAttempts {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(currentDelay):
			}

			// Calculate next delay based on backoff strategy
			switch backoff {
			case "exponential":
				currentDelay = currentDelay * 2
				if currentDelay > maxDelay {
					currentDelay = maxDelay
				}
			case "linear":
				currentDelay = currentDelay + delay
				if currentDelay > maxDelay {
					currentDelay = maxDelay
				}
				// "constant" - delay stays the same
			}
		}
	}

	// Build the failure message with the actual attempt count taken —
	// when isPermanent broke the loop early, lying about the budget being
	// exhausted (e.g. "after 3 attempts" for a single 409) makes
	// downstream debugging confusing.
	suffix := fmt.Sprintf("after %d attempt", attemptsTaken)
	if attemptsTaken != 1 {
		suffix += "s"
	}
	if connector.IsPermanent(lastErr) {
		suffix += " (permanent failure, retry skipped)"
	}

	// All retries exhausted, check for fallback
	if eh.Fallback != nil {
		if fallbackErr := h.sendToFallback(ctx, input, lastErr); fallbackErr != nil {
			return nil, fmt.Errorf("flow failed %s: %w (fallback also failed: %v)", suffix, lastErr, fallbackErr)
		}
		return nil, fmt.Errorf("flow failed %s, sent to fallback: %w", suffix, lastErr)
	}

	return nil, fmt.Errorf("flow failed %s: %w", suffix, lastErr)
}

// sendToFallback sends the failed message to the fallback connector (DLQ).
func (h *FlowHandler) sendToFallback(ctx context.Context, input map[string]interface{}, flowErr error) error {
	fb := h.Config.ErrorHandling.Fallback

	// Build fallback message
	message := make(map[string]interface{})

	// Include original input
	message["original_input"] = input

	// Include error details if configured
	if fb.IncludeError {
		message["error"] = map[string]interface{}{
			"message":   flowErr.Error(),
			"flow_name": h.Config.Name,
			"timestamp": time.Now().UTC().Format(time.RFC3339),
		}
	}

	// Apply transform if configured
	if len(fb.Transform) > 0 && h.Transformer != nil {
		rules := transform.RulesFromMappings(fb.Transform, fb.TransformOrder)
		transformed, err := h.Transformer.TransformOnError(ctx, input, flowErr, rules)
		if err == nil {
			message = transformed
		} else {
			// The message still goes to the fallback, because losing it
			// entirely is worse — but in the shape the flow did not ask for.
			// A record that lands in a dead-letter queue looking like
			// something else is one nobody can replay, so it cannot go
			// unsaid.
			h.logger().Warn("the fallback transform failed; the message was sent unshaped",
				"flow", h.Config.Name, "connector", fb.Connector, "error", err)
		}
	}

	// Get fallback connector from registry
	fallbackConn := h.getConnector(fb.Connector)
	if fallbackConn == nil {
		return fmt.Errorf("fallback connector '%s' not found", fb.Connector)
	}

	// Send to fallback
	writer, ok := fallbackConn.(connector.Writer)
	if !ok {
		return fmt.Errorf("fallback connector '%s' does not support writing", fb.Connector)
	}

	data := &connector.Data{
		Target:    fb.Target,
		Operation: "INSERT", // Default operation for DLQ
		Payload:   message,
	}

	_, err := meteredWrite(ctx, writer, data)
	return err
}

// logger is the handler's logger, or the default one when a handler was built
// without it — a warning that cannot be written is worse than a nil check.
func (h *FlowHandler) logger() *slog.Logger {
	if h.Logger != nil {
		return h.Logger
	}
	return slog.Default()
}

// getConnector gets a connector from the handler's connector registry.
func (h *FlowHandler) getConnector(name string) connector.Connector {
	if h.Connectors == nil {
		return nil
	}
	conn, err := h.Connectors.Get(name)
	if err != nil {
		return nil
	}
	return conn
}

// wrapErrorResponse wraps an error with custom response configuration if error_response is configured.
func (h *FlowHandler) wrapErrorResponse(ctx context.Context, input map[string]interface{}, err error) error {
	if h.Config.ErrorHandling == nil || h.Config.ErrorHandling.ErrorResponse == nil {
		return err
	}

	er := h.Config.ErrorHandling.ErrorResponse

	// Build response body using CEL transforms
	var body map[string]interface{}
	if len(er.Body) > 0 && h.Transformer != nil {
		rules := transform.RulesFromMappings(er.Body, er.BodyOrder)
		transformed, transformErr := h.Transformer.TransformOnError(ctx, input, err, rules)
		if transformErr == nil {
			body = transformed
		} else {
			// The caller still gets an answer, in the default shape rather
			// than the one that was written. Saying so is what stops the
			// difference being blamed on the client.
			h.logger().Warn("the error_response body failed to build; the default was sent instead",
				"flow", h.Config.Name, "error", transformErr)
		}
	}

	// If no body transform, use a simple error message
	if body == nil {
		body = map[string]interface{}{
			"error": err.Error(),
		}
	}

	return flow.NewFlowError(err, er.Status, body, er.Headers)
}

// evaluateFilter evaluates the from.filter CEL expression.
// Returns true if the request should be processed, false if filtered out.
func (h *FlowHandler) evaluateFilter(ctx context.Context, input map[string]interface{}) (bool, error) {
	condition := h.Config.From.FilterCondition()
	if condition == "" {
		return true, nil
	}

	// Initialize transformer if needed
	if err := h.ensureTransformer(); err != nil {
		return false, err
	}

	// Build context for filter evaluation
	data := map[string]interface{}{
		"input": input,
	}

	return h.Transformer.EvaluateCondition(ctx, data, condition)
}

// evaluateAccept evaluates the accept gate CEL expression.
// Returns true if the request should be processed, false if rejected.
func (h *FlowHandler) evaluateAccept(ctx context.Context, input map[string]interface{}) (bool, error) {
	if h.Config.Accept == nil || h.Config.Accept.When == "" {
		return true, nil
	}

	// Initialize transformer if needed
	if err := h.ensureTransformer(); err != nil {
		return false, err
	}

	data := map[string]interface{}{
		"input": input,
	}

	return h.Transformer.EvaluateCondition(ctx, data, h.Config.Accept.When)
}

// attachMessageID puts the message identifier on a rejected result so the
// consumer can count how many times it has been requeued.
//
// An expression that cannot be evaluated is said out loud rather than dropped:
// without an identifier the consumer falls back to acknowledging, so the
// message is discarded instead of retried, and its warning — "no message ID
// available" — reads as a message that arrived without one rather than a
// configuration mistake in this flow.
func (h *FlowHandler) attachMessageID(ctx context.Context, input map[string]interface{}, result *flow.FilteredResultWithPolicy) {
	filter := h.Config.From.GetFilterConfig()
	if filter == nil || filter.IDField == "" || filter.OnReject != "requeue" {
		return
	}

	msgID, err := h.evaluateIDField(ctx, input)
	if err != nil {
		h.logger().WarnContext(ctx, "id_field could not be evaluated, so the message has no identifier to be counted under and will be acknowledged rather than requeued",
			"flow", h.Config.Name,
			"id_field", filter.IDField,
			"error", err)
		return
	}
	result.MessageID = msgID
}

// evaluateIDField evaluates the id_field CEL expression to extract a message ID.
func (h *FlowHandler) evaluateIDField(ctx context.Context, input map[string]interface{}) (string, error) {
	if h.Config.From.GetFilterConfig() == nil || h.Config.From.GetFilterConfig().IDField == "" {
		return "", nil
	}

	// Initialize transformer if needed
	if err := h.ensureTransformer(); err != nil {
		return "", err
	}

	// The message itself, not wrapped: EvaluateExpression binds what it is
	// given as `input`. Wrapping it once more put the message a level down, so
	// every expression the documentation shows — id_field = "input.payment_id"
	// — failed with "no such key", the error was discarded by the caller, and
	// the feature never produced an identifier for anyone.
	result, err := h.Transformer.EvaluateExpression(ctx, input, nil, h.Config.From.GetFilterConfig().IDField)
	if err != nil {
		return "", err
	}

	if s, ok := result.(string); ok {
		return s, nil
	}
	// A number arrives from JSON as a float, and the default formatting turns a
	// large one into 1.2345678e+07 — the key the requeue counter is kept under
	// and the identifier in every log line about the message, so an operator
	// searching for order 12345678 would find nothing.
	if f, ok := result.(float64); ok {
		return strconv.FormatFloat(f, 'f', -1, 64), nil
	}
	return fmt.Sprintf("%v", result), nil
}

// executeAsync returns 202 immediately and processes the flow in the background.
// Results are stored in cache and retrievable via GET /jobs/:job_id.
func (h *FlowHandler) executeAsync(ctx context.Context, input map[string]interface{}) (interface{}, error) {
	// Generate job ID
	b := make([]byte, 16)
	rand.Read(b)
	jobID := hex.EncodeToString(b)

	async := h.Config.Async

	// Store initial status
	storageConn, err := h.Connectors.Get(async.Storage)
	if err != nil {
		return nil, fmt.Errorf("async storage connector not found: %s: %w", async.Storage, err)
	}

	cacheStorage, ok := storageConn.(cache.Cache)
	if !ok {
		return nil, fmt.Errorf("async storage %s does not implement cache interface", async.Storage)
	}

	ttl := time.Hour
	if async.TTL != "" {
		if d, parseErr := flow.ParseDuration(async.TTL); parseErr == nil {
			ttl = d
		}
	}

	cacheKey := "job:" + jobID

	// Store pending status
	status := map[string]interface{}{
		"job_id": jobID,
		"status": "pending",
		"flow":   h.Config.Name,
	}
	statusBytes, _ := json.Marshal(status)
	_ = cacheStorage.Set(ctx, cacheKey, statusBytes, ttl)

	// Copy input to avoid race between caller and background goroutine
	inputCopy := make(map[string]interface{}, len(input))
	for k, v := range input {
		inputCopy[k] = v
	}

	// Execute in background
	go func() {
		bgCtx := context.Background()

		// Run the flow core
		result, err := h.executeFlowCore(bgCtx, inputCopy)

		// Store result
		var finalStatus map[string]interface{}
		if err != nil {
			finalStatus = map[string]interface{}{
				"job_id": jobID,
				"status": "failed",
				"flow":   h.Config.Name,
				"error":  err.Error(),
			}
		} else {
			finalStatus = map[string]interface{}{
				"job_id": jobID,
				"status": "completed",
				"flow":   h.Config.Name,
				"result": result,
			}
		}

		finalBytes, _ := json.Marshal(finalStatus)
		_ = cacheStorage.Set(bgCtx, cacheKey, finalBytes, ttl)
	}()

	// Return 202 response
	return map[string]interface{}{
		"job_id":           jobID,
		"status":           "pending",
		"http_status_code": 202,
	}, nil
}

// checkIdempotency checks if a cached result exists for the idempotency key.
// Returns (result, found, error). On cache miss, returns (nil, false, nil).
func (h *FlowHandler) checkIdempotency(ctx context.Context, input map[string]interface{}) (interface{}, bool, error) {
	idem := h.Config.Idempotency
	if idem == nil {
		return nil, false, nil
	}

	key, err := h.evaluateIdempotencyKey(ctx, input)
	if err != nil {
		return nil, false, err
	}
	if key == "" {
		// No idempotency key provided — proceed normally
		return nil, false, nil
	}

	cacheKey := "idempotency:" + h.Config.Name + ":" + key

	storageConn, err := h.Connectors.Get(idem.Storage)
	if err != nil {
		return nil, false, fmt.Errorf("idempotency storage connector not found: %s: %w", idem.Storage, err)
	}

	cacheStorage, ok := storageConn.(cache.Cache)
	if !ok {
		return nil, false, fmt.Errorf("idempotency storage %s does not implement cache interface", idem.Storage)
	}

	data, exists, err := cacheStorage.Get(ctx, cacheKey)
	if err != nil {
		return nil, false, nil // Fail open
	}

	if !exists {
		return nil, false, nil
	}

	// Deserialize cached result
	var result interface{}
	if jsonErr := json.Unmarshal(data, &result); jsonErr != nil {
		return nil, false, nil // Corrupted cache, re-execute
	}

	slog.Debug("idempotency cache hit", "flow", h.Config.Name, "key", key)
	return result, true, nil
}

// storeIdempotencyResult stores the execution result in cache for future idempotent requests.
func (h *FlowHandler) storeIdempotencyResult(ctx context.Context, input map[string]interface{}, result interface{}) {
	idem := h.Config.Idempotency
	if idem == nil {
		return
	}

	key, err := h.evaluateIdempotencyKey(ctx, input)
	if err != nil || key == "" {
		return
	}

	cacheKey := "idempotency:" + h.Config.Name + ":" + key

	storageConn, err := h.Connectors.Get(idem.Storage)
	if err != nil {
		return
	}

	cacheStorage, ok := storageConn.(cache.Cache)
	if !ok {
		return
	}

	data, err := json.Marshal(result)
	if err != nil {
		return
	}

	ttl := 24 * time.Hour // Default 24h
	if idem.TTL != "" {
		if d, parseErr := flow.ParseDuration(idem.TTL); parseErr == nil {
			ttl = d
		}
	}

	_ = cacheStorage.Set(ctx, cacheKey, data, ttl)
}

// evaluateIdempotencyKey evaluates the CEL expression for the idempotency key.
func (h *FlowHandler) evaluateIdempotencyKey(ctx context.Context, input map[string]interface{}) (string, error) {
	if err := h.ensureTransformer(); err != nil {
		return "", err
	}

	result, err := h.Transformer.EvaluateExpression(ctx, input, nil, h.Config.Idempotency.Key)
	if err != nil {
		return "", err
	}

	switch v := result.(type) {
	case string:
		return v, nil
	default:
		if v == nil {
			return "", nil
		}
		return fmt.Sprintf("%v", v), nil
	}
}

// prepareDropResult attaches the `on_drop` aspect dispatcher as a deferred
// closure on the drop result instead of firing it inline. The owning
// consumer (single-flow path) or the fan-out aggregator (multi-flow path)
// is responsible for invoking flow.FireDropAspect on the *winning* result
// exactly once.
//
// The deferral exists for fan-out filter coordination. When several flows
// share the same MQ source via fan-out and only one passes its filter, the
// rejecting siblings' drops are intra-container routing — the message
// belongs to the matching flow, not to no-one. Firing on_drop for the
// rejecters would multiply notifications by N flows × M retry cycles and
// (worse) their `on_reject = "requeue"` policy would bounce a message that
// another sibling has already accepted. Deferring the firing lets the
// aggregator nil-out losers and only fire the winner's closure.
//
// When no fan-out is in play the consumer simply calls FireDropAspect
// after the handler returns and behavior is identical to the inline
// firing it replaces.
func (h *FlowHandler) prepareDropResult(ctx context.Context, input map[string]interface{}, dropResult *flow.FilteredResultWithPolicy) (interface{}, error) {
	if h.AspectExecutor != nil && h.Config.Name != "" {
		captured := dropResult
		// The closure runs in the same goroutine that called the
		// consumer, immediately after the handler returns. It is
		// invoked at most once — FireDropAspect nils out the slot
		// before calling — so there is no double-fire risk.
		dropResult.PendingOnDrop = func(asyncCtx context.Context) {
			_, _ = h.handleRequestWithAspectsForFlow(asyncCtx, input, func() (interface{}, error) {
				return captured, nil
			})
		}
	}
	return dropResult, nil
}

// handleRequestWithAspects wraps flow execution with aspect executor.
func (h *FlowHandler) handleRequestWithAspects(ctx context.Context, input map[string]interface{}) (interface{}, error) {
	return h.handleRequestWithAspectsForFlow(ctx, input, func() (interface{}, error) {
		return h.executeFlowCore(ctx, input)
	})
}

// handleRequestWithAspectsForFlow wraps a custom flow function with the
// aspect executor. Used by HandleRequest to layer aspects ABOVE retry, so
// `after` / `on_error` fire once per delivery instead of once per retry
// attempt.
func (h *FlowHandler) handleRequestWithAspectsForFlow(ctx context.Context, input map[string]interface{}, flowImpl func() (interface{}, error)) (interface{}, error) {
	// The same reading of the flow's intent that dispatched it. Parsing the
	// source operation alone took every source that does not speak in HTTP
	// methods — a gRPC method, a SOAP operation, a TCP command — for a read,
	// so a write flow answered with its (absent) rows: null, as soon as any
	// aspect was configured.
	operation := h.resolvedOperation()

	// Create the flow function that the aspect executor will wrap. The
	// aspect executor passes its own input map (with metadata fields
	// stripped); we ignore it because the caller's closure already
	// captured the original input.
	//
	// FilteredResultWithPolicy is wrapped in FilteredDropError so the
	// aspect executor short-circuits its after/on_error dispatch — the
	// message was deflected, not a success or a failure. We unwrap it on
	// the way out so the MQ consumer still sees the original type and
	// acks/nacks/requeues per its policy.
	flowFn := func(ctx context.Context, _ map[string]interface{}) (*connector.Result, error) {
		result, err := flowImpl()
		if err != nil {
			return nil, err
		}
		if filtered, ok := result.(*flow.FilteredResultWithPolicy); ok && filtered.Filtered {
			return nil, &flow.FilteredDropError{Result: filtered}
		}
		return h.resultToConnectorResult(result), nil
	}

	// Execute with aspects (match by flow name)
	result, err := h.AspectExecutor.Execute(
		ctx,
		h.Config.Name,
		h.Config.From.GetOperation(),
		h.toTarget(),
		input,
		flowFn,
	)

	// Unwrap FilteredDropError back into the original
	// FilteredResultWithPolicy. The aspect executor used the sentinel to
	// short-circuit after/on_error dispatch; the MQ consumer needs the
	// real type to ack / reject / requeue per its policy.
	var dropErr *flow.FilteredDropError
	if errors.As(err, &dropErr) && dropErr != nil {
		return dropErr.Result, nil
	}

	if err != nil {
		return nil, err
	}

	// Convert back from connector.Result to interface{}
	if result == nil {
		return nil, nil
	}

	// Build the response value
	var response interface{}

	// For read operations, return rows directly (unless echo flow with single result)
	if operation.IsRead() && !(h.Dest == nil && len(result.Rows) == 1) {
		response = result.Rows
	} else if len(result.Rows) > 0 {
		// For write operations, return appropriate format
		if len(result.Rows) == 1 {
			response = result.Rows[0]
		} else {
			response = result.Rows
		}
	} else {
		written := map[string]interface{}{
			"affected": result.Affected,
			"id":       result.LastID,
		}
		if captured, ok := result.Metadata["captured"].(map[string]interface{}); ok {
			written["captured"] = captured
		}
		response = written
	}

	// Propagate response headers from aspect metadata
	if result.Metadata != nil {
		if headers, ok := result.Metadata["_response_headers"].(map[string]string); ok && len(headers) > 0 {
			response = map[string]interface{}{
				"_data":             response,
				"_response_headers": headers,
			}
		}
	}

	return response, nil
}

// resultToConnectorResult converts an interface{} result to connector.Result.
func (h *FlowHandler) resultToConnectorResult(result interface{}) *connector.Result {
	if result == nil {
		return &connector.Result{}
	}

	switch v := result.(type) {
	case []map[string]interface{}:
		return &connector.Result{Rows: v}
	case []interface{}:
		// JSON-deserialized arrays (e.g., from cache) arrive as []interface{}.
		// Convert each element that is a map to map[string]interface{}.
		rows := make([]map[string]interface{}, 0, len(v))
		for _, item := range v {
			if m, ok := item.(map[string]interface{}); ok {
				rows = append(rows, m)
			}
		}
		return &connector.Result{Rows: rows}
	case map[string]interface{}:
		// Check if it's a write result
		if affected, ok := v["affected"]; ok {
			res := &connector.Result{}
			if a, ok := affected.(int64); ok {
				res.Affected = a
			} else if a, ok := affected.(int); ok {
				res.Affected = int64(a)
			}
			if id, ok := v["id"]; ok {
				res.LastID = id
			}
			// What a transaction captured is part of its answer. Dropping it
			// here left `after` aspects unable to see it, and a client of a
			// flow with any aspect lost it from the response.
			if captured, ok := v["captured"].(map[string]interface{}); ok {
				res.Metadata = map[string]interface{}{"captured": captured}
			}
			return res
		}
		return &connector.Result{Rows: []map[string]interface{}{v}}
	case *MultiDestResult:
		// Rendered as the row it is answered with, and what its transaction
		// destinations captured kept as values rather than read back out of
		// that rendering, which would have turned every integer into a float.
		res := &connector.Result{}
		if row, ok := structToRow(v); ok {
			res.Rows = []map[string]interface{}{row}
		}
		if len(v.Captured) > 0 {
			res.Metadata = map[string]interface{}{"captured": v.Captured}
		}
		return res
	default:
		// Anything else — a saga's outcome, a state transition, whatever a
		// connector chose to answer with. This used to return an empty result,
		// which the response builder then rendered as {"affected":0,"id":null}:
		// a service with any aspect configured answered a state transition with
		// nothing at all, because that is the path a flow takes once aspects
		// are in play. Carrying the value through as a row keeps the answer.
		if row, ok := structToRow(result); ok {
			return &connector.Result{Rows: []map[string]interface{}{row}}
		}
		return &connector.Result{}
	}
}

// structToRow renders a value the way it would be answered over the wire, so
// that passing through the aspect executor does not lose it.
func structToRow(value interface{}) (map[string]interface{}, bool) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, false
	}
	var row map[string]interface{}
	if err := json.Unmarshal(encoded, &row); err != nil {
		return nil, false
	}
	if len(row) == 0 {
		return nil, false
	}
	return row, true
}

// executeFlowCore executes the core flow logic without aspects, wrapping it
// in any configured sync primitives. Wrappers compose from outer to inner:
// lock → coordinate → sequence_guard → core. The outermost lock guarantees
// atomicity for the inner read-decide-write of sequence_guard, so a flow
// can safely combine them on the same key.
func (h *FlowHandler) executeFlowCore(ctx context.Context, input map[string]interface{}) (interface{}, error) {
	// Per-execution slot for the transform output. coordinate.signal.emit
	// resolves `output.*` against this — not the destination's raw response.
	outputSlot := &flow.OutputSlot{}
	ctx = flow.WithOutputCapture(ctx, outputSlot)
	// Beside it, so the `after` block can name keys a step just produced. The
	// write handlers take ctx by value, so what they gather cannot travel back
	// out of them any other way.
	ctx = flow.WithStepCapture(ctx, &flow.StepSlot{})

	// Innermost call: the actual flow logic.
	exec := func() (interface{}, error) {
		return h.executeFlowCoreInternal(ctx, input)
	}

	if h.SyncManager == nil {
		return exec()
	}

	// Wrap (innermost first): sequence_guard → coordinate → semaphore → lock.
	// Each wrap captures the previous exec; outer wraps run earlier.
	if h.Config.SequenceGuard != nil {
		sgCfg := &msync.FlowSequenceGuardConfig{
			Storage:  mapSyncStorage(h.Config.SequenceGuard.Storage),
			Key:      h.Config.SequenceGuard.Key,
			Sequence: h.Config.SequenceGuard.Sequence,
			OnOlder:  h.Config.SequenceGuard.OnOlder,
			TTL:      h.Config.SequenceGuard.TTL,
		}
		key := h.evaluateSyncKey(ctx, h.Config.SequenceGuard.Key, input)
		current := h.evaluateSyncSequence(ctx, h.Config.SequenceGuard.Sequence, input)
		inner := exec
		exec = func() (interface{}, error) {
			result, err := h.SyncManager.ExecuteWithSequenceGuard(ctx, sgCfg, key, current, inner)
			if skipped, ok := msync.IsSequenceGuardSkipped(err); ok {
				// Translate the sentinel error into the policy-aware filtered
				// result the MQ consumers know how to ack/reject/requeue.
				return &flow.FilteredResultWithPolicy{
					Filtered: true,
					Policy:   string(skipped.Policy),
					Reason:   "sequence_older",
					Detail: fmt.Sprintf("key %q: incoming sequence %d is not newer than the stored one",
						key, current),
				}, nil
			}
			return result, err
		}
	}

	if h.Config.Coordinate != nil {
		// `wait.when` is evaluated up front — the coordinate wrapper runs
		// before the flow body, so only `input` is in scope (step
		// results are not yet available; for DB pre-flight checks use
		// the `preflight` block which is designed for this). When the
		// condition is false, skip the wait entirely by passing an
		// empty waitKey — the manager treats that as "no wait".
		var waitKey string
		if h.Config.Coordinate.Wait != nil {
			should, err := h.shouldCoordinateWait(ctx, input)
			if err != nil {
				return nil, fmt.Errorf("coordinate.wait.when error: %w", err)
			}
			if should {
				waitKey = h.evaluateSyncKey(ctx, h.Config.Coordinate.Wait.For, input)
				slog.Info("coordinate wait blocking",
					"flow", h.Config.Name,
					"key", waitKey,
					"timeout", h.Config.Coordinate.Timeout)
			} else {
				slog.Info("coordinate wait skipped",
					"flow", h.Config.Name,
					"reason", "when=false")
			}
		}

		// Signal key is built post-success: it commonly references
		// output.* fields that don't exist until the flow body has
		// produced its result. Evaluating up front (with input only)
		// would silently fall back to the literal CEL source string.
		// `output` is bound to the transform output (captured via the
		// OutputSlot in ctx), not the destination's raw response —
		// matches the user's mental model. signal.when is evaluated
		// against the same context post-success; false → no emit.
		var signalKeyFn msync.SignalKeyBuilder
		if h.Config.Coordinate.Signal != nil {
			signalExpr := h.Config.Coordinate.Signal.Emit
			whenExpr := h.Config.Coordinate.Signal.When
			signalKeyFn = func(result interface{}) (string, bool) {
				// A dropped message is not a completed one. The signal is an
				// assertion that this flow applied its effect, and a drop
				// short-circuits before `to` — nothing was written, so the
				// waiters must not be released.
				//
				// From the coordinator's side a drop is indistinguishable from
				// a success: dedupe and sequence_guard return a
				// FilteredResultWithPolicy with a nil error, so the emit ran
				// anyway. Downstream that is worse than a missing signal — a
				// consumer waiting on `parent_ready` proceeded against a parent
				// that had been suppressed as a duplicate and, in the case that
				// found this, no longer existed.
				//
				// `signal.when` cannot cover this from configuration: the
				// transform has already run by then, so the output it sees on a
				// drop is identical to the one it sees on a write.
				if drop, ok := result.(*flow.FilteredResultWithPolicy); ok && drop.Filtered {
					slog.Info("coordinate signal skipped",
						"flow", h.Config.Name,
						"reason", "message dropped",
						"drop_reason", drop.Reason,
						"policy", drop.Policy)
					return "", false
				}
				output := outputSlot.Get()
				if output == nil {
					// Fallback to the destination response when no
					// transform ran (echo flows etc.).
					if m, ok := result.(map[string]interface{}); ok {
						output = m
					}
				}
				if !h.evaluateSignalWhen(ctx, whenExpr, input, output) {
					slog.Info("coordinate signal skipped",
						"flow", h.Config.Name,
						"reason", "when=false")
					return "", false
				}
				return h.evaluateSignalKey(ctx, signalExpr, input, output)
			}
		}

		var waitCfg *msync.FlowWaitConfig
		if h.Config.Coordinate.Wait != nil {
			waitCfg = &msync.FlowWaitConfig{
				When: h.Config.Coordinate.Wait.When,
				For:  h.Config.Coordinate.Wait.For,
			}
		}
		var signalFlowCfg *msync.FlowSignalConfig
		if h.Config.Coordinate.Signal != nil {
			signalFlowCfg = &msync.FlowSignalConfig{
				When: h.Config.Coordinate.Signal.When,
				Emit: h.Config.Coordinate.Signal.Emit,
				TTL:  h.Config.Coordinate.Signal.TTL,
			}
		}

		coordCfg := &msync.FlowCoordinateConfig{
			Storage:            mapSyncStorage(h.Config.Coordinate.Storage),
			Flow:               h.Config.Name,
			Wait:               waitCfg,
			Signal:             signalFlowCfg,
			Timeout:            h.Config.Coordinate.Timeout,
			OnTimeout:          h.Config.Coordinate.OnTimeout,
			MaxRetries:         h.Config.Coordinate.MaxRetries,
			MaxConcurrentWaits: h.Config.Coordinate.MaxConcurrentWaits,
			Preflight:          h.buildPreflightFn(input),
		}
		inner := exec
		exec = func() (interface{}, error) {
			result, err := h.SyncManager.ExecuteWithCoordinate(ctx, coordCfg, signalKeyFn, waitKey, inner)
			// On on_timeout = "ack" the manager returns ErrCoordinateAck.
			// Translate to a filter-rejection-style result so the MQ
			// consumer acks the broker delivery cleanly and the runtime
			// skips the rest of the flow (transform, to, aspects).
			if errors.Is(err, msync.ErrCoordinateAck) {
				slog.Info("coordinate wait timed out, acking delivery",
					"flow", h.Config.Name,
					"key", waitKey,
					"timeout", h.Config.Coordinate.Timeout,
					"action", "ack")
				return &flow.FilteredResultWithPolicy{
					Filtered: true,
					Policy:   "ack",
					Reason:   "coordinate_timeout",
					Detail: fmt.Sprintf("waited %s for signal %q, on_timeout = ack",
						h.Config.Coordinate.Timeout, waitKey),
				}, nil
			}
			return result, err
		}
	}

	if h.Config.Semaphore != nil {
		semKey := h.evaluateSyncKey(ctx, h.Config.Semaphore.Key, input)
		semCfg := &msync.FlowSemaphoreConfig{
			Storage:    mapSyncStorage(h.Config.Semaphore.Storage),
			Key:        h.Config.Semaphore.Key,
			Flow:       h.Config.Name,
			MaxPermits: h.Config.Semaphore.MaxPermits,
			Timeout:    h.Config.Semaphore.Timeout,
			Lease:      h.Config.Semaphore.Lease,
		}
		inner := exec
		exec = func() (interface{}, error) {
			return h.SyncManager.ExecuteWithSemaphore(ctx, semCfg, semKey, inner)
		}
	}

	if h.Config.Lock != nil {
		lockKey := h.evaluateSyncKey(ctx, h.Config.Lock.Key, input)
		lockCfg := &msync.FlowLockConfig{
			Storage: mapSyncStorage(h.Config.Lock.Storage),
			Key:     h.Config.Lock.Key,
			Flow:    h.Config.Name,
			Purpose: msync.LockPurposeFlow,
			Timeout: h.Config.Lock.Timeout,
			Wait:    h.Config.Lock.Wait,
			Retry:   h.Config.Lock.Retry,
		}
		inner := exec
		exec = func() (interface{}, error) {
			return h.SyncManager.ExecuteWithLock(ctx, lockCfg, lockKey, inner)
		}
	}

	return exec()
}

// mapSyncStorage maps flow.SyncStorageConfig to sync.SyncStorageConfig.
func mapSyncStorage(cfg *flow.SyncStorageConfig) *msync.SyncStorageConfig {
	if cfg == nil {
		return nil
	}
	return &msync.SyncStorageConfig{
		Driver:   cfg.Driver,
		URL:      cfg.URL,
		Host:     cfg.Host,
		Port:     cfg.Port,
		Password: cfg.Password,
		DB:       cfg.DB,
	}
}

// evaluateSyncKey evaluates a CEL expression for sync key, or returns the
// key as-is if it does not look like CEL. When the expression LOOKS like
// CEL (contains operators / function calls / `input.`) but evaluation
// fails, the runtime logs a warning before falling back to the literal —
// silent fallback used to ship corrupted keys to Redis (e.g. literal
// string `"'parent_ready:' + output.sku"` as the coord key).
func (h *FlowHandler) evaluateSyncKey(ctx context.Context, keyExpr string, input map[string]interface{}) string {
	if keyExpr == "" {
		return ""
	}

	if !looksLikeCEL(keyExpr) {
		return keyExpr
	}

	// The key is evaluated before the flow body runs, so on a flow with no
	// filter, accept gate or dedupe there is nothing that has created a
	// transformer yet. Giving up here returned the expression itself as the
	// key — the same key for every message — so a lock meant to be held per
	// order became one lock held by everything, and a coordinate key never
	// matched the signal it was waiting for.
	if err := h.ensureTransformer(); err != nil {
		slog.Warn("sync key CEL evaluation not possible, using literal expression as key",
			"expression", keyExpr, "error", err)
		return keyExpr
	}

	result, err := h.Transformer.EvaluateExpression(ctx, input, nil, keyExpr)
	if err != nil {
		slog.Warn("sync key CEL evaluation failed, using literal expression as key (likely a misconfiguration)",
			"expression", keyExpr,
			"error", err)
		return keyExpr
	}
	if s, ok := result.(string); ok {
		return s
	}
	return fmt.Sprintf("%v", result)
}

// buildPreflightFn produces the FlowPreflightFn closure that the sync
// manager runs before entering the wait. It evaluates the configured
// connector + query + params, decides skip-or-wait based on if_exists,
// and emits an INFO log with the row count so operators can see why the
// wait was (or wasn't) skipped.
//
// Returns nil when no preflight is configured — sync.ExecuteWithCoordinate
// short-circuits the preflight branch in that case.
func (h *FlowHandler) buildPreflightFn(input map[string]interface{}) msync.FlowPreflightFn {
	if h.Config.Coordinate == nil || h.Config.Coordinate.Preflight == nil {
		return nil
	}
	pf := h.Config.Coordinate.Preflight
	return func(ctx context.Context) (bool, error) {
		conn := h.getConnector(pf.Connector)
		if conn == nil {
			return false, fmt.Errorf("preflight connector %q not found", pf.Connector)
		}
		reader, ok := conn.(connector.Reader)
		if !ok {
			return false, fmt.Errorf("preflight connector %q does not support reads", pf.Connector)
		}

		// Resolve params: each value is a CEL expression evaluated
		// against `input`. Same shape used by step / enrich blocks.
		params := make(map[string]interface{}, len(pf.Params))
		for k, expr := range pf.Params {
			val, err := h.Transformer.EvaluateExpression(ctx, input, nil, expr)
			if err != nil {
				return false, fmt.Errorf("preflight param %q error: %w", k, err)
			}
			params[k] = val
		}

		slog.Info("coordinate preflight running",
			"connector", pf.Connector,
			"if_exists", pf.IfExists)

		result, err := meteredRead(ctx, reader, connector.Query{
			RawSQL:  pf.Query,
			Filters: params,
		})
		if err != nil {
			return false, fmt.Errorf("preflight query: %w", err)
		}

		rows := len(result.Rows)
		exists := rows > 0

		// if_exists semantics:
		//   "pass" — skip the wait when the resource already exists.
		//            (canonical Mercury use case: SKU already in DB,
		//            no need to wait for the parent_ready signal.)
		//   "fail" — return an error when the resource exists, so the
		//            flow takes the on_error branch instead of waiting.
		policy := pf.IfExists
		if policy == "" {
			policy = "pass"
		}
		switch policy {
		case "pass":
			if exists {
				slog.Info("coordinate preflight passed",
					"connector", pf.Connector,
					"action", "skip_wait",
					"reason", "resource_exists",
					"rows", rows)
				return true, nil
			}
			slog.Info("coordinate preflight rejected",
				"connector", pf.Connector,
				"action", "enter_wait",
				"reason", "resource_missing",
				"rows", 0)
			return false, nil
		case "fail":
			if exists {
				// Wrap the sync sentinel so ExecuteWithCoordinate
				// knows this is a policy decision (abort), not a
				// transient query error (fall through to wait).
				return false, fmt.Errorf("%w: resource exists (rows=%d)", msync.ErrPreflightCheckFailed, rows)
			}
			return false, nil
		default:
			return false, fmt.Errorf("preflight if_exists must be %q or %q, got %q", "pass", "fail", policy)
		}
	}
}

// shouldCoordinateWait evaluates coordinate.wait.when. An empty / missing
// expression defaults to true (wait fires) — matches the existing config
// shape where users only set `when` when they need a fast-path skip. The
// expression sees `input` only; step results are not in scope because
// coordinate runs OUTSIDE the flow body. Use the `preflight` block when
// a DB-driven pre-flight check is needed.
func (h *FlowHandler) shouldCoordinateWait(ctx context.Context, input map[string]interface{}) (bool, error) {
	if h.Config.Coordinate == nil || h.Config.Coordinate.Wait == nil {
		return false, nil
	}
	when := h.Config.Coordinate.Wait.When
	if when == "" {
		return true, nil
	}
	if err := h.ensureTransformer(); err != nil {
		return false, err
	}
	data := map[string]interface{}{"input": input}
	return h.Transformer.EvaluateCondition(ctx, data, when)
}

// evaluateSignalWhen evaluates coordinate.signal.when AFTER the flow body
// has returned, with `input` and `output` (transform output) bound. An
// empty / missing expression defaults to true (signal fires). Errors are
// logged at WARN and treated as false — failing closed prevents a buggy
// CEL expression from emitting spurious signals. Mirrors the
// signal.emit evaluation context.
func (h *FlowHandler) evaluateSignalWhen(ctx context.Context, when string, input, output map[string]interface{}) bool {
	if when == "" {
		return true
	}
	if err := h.ensureTransformer(); err != nil {
		slog.Warn("coordinate.signal.when cannot be evaluated, signal will not be emitted",
			"expression", when, "error", err)
		return false
	}
	val, err := h.Transformer.EvaluateExpressionWithOutput(ctx, input, output, when)
	if err != nil {
		slog.Warn("coordinate.signal.when CEL evaluation failed, signal will not be emitted",
			"expression", when,
			"error", err)
		return false
	}
	if b, ok := val.(bool); ok {
		return b
	}
	slog.Warn("coordinate.signal.when did not evaluate to a boolean, signal will not be emitted",
		"expression", when,
		"value", val)
	return false
}

// evaluateSignalKey evaluates coordinate.signal.emit AFTER the flow body has
// returned, with `input` and `output` (the captured transform output)
// bound. Returns (key, ok); ok=false signals "do not emit" so the runtime
// skips writing a corrupted key. Empty / failed evaluations are flagged
// at WARN so the operator notices.
func (h *FlowHandler) evaluateSignalKey(ctx context.Context, expr string, input, output map[string]interface{}) (string, bool) {
	if expr == "" {
		return "", false
	}
	if err := h.ensureTransformer(); err != nil {
		slog.Warn("coordinate.signal.emit cannot be evaluated, nothing will be signalled",
			"expression", expr, "error", err)
		return "", false
	}

	if !looksLikeCEL(expr) {
		// Pure literal — keep working but flag it. A literal here is
		// almost always a misconfiguration (no template means every flow
		// emits the same key).
		return expr, expr != ""
	}

	val, err := h.Transformer.EvaluateExpressionWithOutput(ctx, input, output, expr)
	if err != nil {
		slog.Warn("coordinate.signal.emit CEL evaluation failed, signal will not be emitted",
			"expression", expr,
			"error", err)
		return "", false
	}
	if s, ok := val.(string); ok {
		// An expression that evaluated cleanly to nothing is a real problem
		// and is reported here, by the code that knows which expression it
		// was. The caller no longer warns on its behalf: it cannot tell this
		// apart from a deliberate decision not to emit.
		if s == "" {
			slog.Warn("coordinate.signal.emit evaluated to an empty key, signal will not be emitted",
				"expression", expr)
			return "", false
		}
		return s, true
	}
	return fmt.Sprintf("%v", val), true
}

// looksLikeCEL is the heuristic that decides whether a sync key string
// should be passed through the CEL evaluator. CEL operators / function
// calls / `input.` references are the strong signals.
func looksLikeCEL(expr string) bool {
	return strings.Contains(expr, "+") ||
		strings.Contains(expr, "(") ||
		strings.Contains(expr, "input.") ||
		strings.Contains(expr, "output.") ||
		strings.Contains(expr, "step.")
}

// evaluateSyncSequence evaluates a CEL expression yielding an int64 sequence
// number. Empty / invalid / non-numeric expressions evaluate to 0 — the
// sequence_guard will treat that as "no sequence", which means new messages
// without a stored value pass through and any existing stored value blocks
// them (the safe default).
func (h *FlowHandler) evaluateSyncSequence(ctx context.Context, expr string, input map[string]interface{}) int64 {
	if expr == "" {
		return 0
	}
	// Same as the key above: this runs before anything else has needed a
	// transformer, and answering 0 makes every message look like it carries
	// no sequence at all.
	if err := h.ensureTransformer(); err != nil {
		return 0
	}
	result, err := h.Transformer.EvaluateExpression(ctx, input, nil, expr)
	if err != nil {
		return 0
	}
	switch v := result.(type) {
	case int:
		return int64(v)
	case int64:
		return v
	case uint64:
		return int64(v)
	case float64:
		return int64(v)
	case string:
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return 0
		}
		return n
	}
	return 0
}

// resolvedOperation is what this flow does, read from everything that says so.
//
// The source operation is the first word ("POST /orders"), but plenty of
// sources do not speak in methods: a queue name, a table, a glob, a cron
// expression. Each of those has its own rule for reading the intent, and they
// all have to agree — this used to be derived in two places, and the second
// one, reached whenever the destination implements only Reader or Writer,
// derived it from the source operation alone. So a flow whose destination said
// `operation = "INSERT"` was still treated as a read and refused with
// "destination connector does not support required operation".
func (h *FlowHandler) resolvedOperation() Operation {
	return resolveIntent(h.Config, h.SourceType)
}

// resolveIntent is resolvedOperation for a flow that has no handler yet, so
// anything reasoning about a flow at startup reads its intent the same way
// the dispatch will. sourceType is the source connector's type.
func resolveIntent(cfg *flow.Config, sourceType string) Operation {
	operation := parseOperation(cfg.From.GetOperation())

	// For event-driven sources (MQ consumers, CDC, file watchers), the operation
	// string is a queue name, table name, or glob pattern — not "METHOD /path".
	// These flows receive events and write to the destination.
	if operation.Method == "GET" && isEventDrivenSource(sourceType) {
		operation.Method = "POST"
	}

	// A remote GraphQL subscription is an event stream like a queue, but the
	// GraphQL connector also serves queries, so it cannot go on that list:
	// the operation says which one this is. "Subscription.x" carries no HTTP
	// method and parsed as a GET, so a flow storing each event ran a SELECT
	// with the event as its filter instead, and stored nothing.
	if operation.Method == "GET" && strings.HasPrefix(cfg.From.GetOperation(), "Subscription.") {
		operation.Method = "POST"
	}

	// For non-REST sources (gRPC, SOAP, etc.) where the from.operation doesn't
	// contain an HTTP method, use to.Operation to determine the write intent.
	if operation.Method == "GET" && cfg.To != nil && cfg.To.GetOperation() != "" {
		switch strings.ToUpper(cfg.To.GetOperation()) {
		case "INSERT":
			operation.Method = "POST"
		case "UPDATE":
			operation.Method = "PUT"
		case "DELETE":
			operation.Method = "DELETE"
		}
	}

	// A scheduled flow has no source at all: the clock triggered it, and the
	// only thing it carries is what its transform produced. There is nothing to
	// read from, so a destination that does not name an operation is written
	// to. Without this the published example that inserts a heartbeat row ran
	// `SELECT * FROM heartbeats` on every tick and wrote nothing, reporting
	// success either way.
	if operation.Method == "GET" && cfg.From == nil && cfg.To != nil {
		operation.Method = "POST"
	}

	// A transaction is a write whatever triggered it: it runs its statements
	// regardless of the source operation, and what it answers is a row count
	// and what it captured, never rows read.
	if operation.IsRead() && cfg.To != nil && cfg.To.Transaction != nil {
		operation.Method = "POST"
	}

	// A destination that runs an aggregation pipeline is read (#190), whatever
	// triggered the flow: its stages say what it does, and one that ends in
	// $merge writes on the server, not through the write path. A scheduled
	// rollup is written this way.
	if cfg.To != nil && cfg.To.GetPipeline() != nil {
		operation.Method = "GET"
	}

	// Several destinations can only be written to: there is no one place to
	// read an answer from, and no read path that would try. Every rule above
	// looks at `To`, which is nil once a flow has more than one `to` (they live
	// in MultiTo), so a scheduled flow, a gRPC or SOAP source, or a GET with
	// two destinations stayed a read — and a read with several destinations
	// fell through to the destination-less answer: the transform came back,
	// nothing was written, nothing was logged.
	if operation.IsRead() && len(cfg.MultiTo) > 0 {
		operation.Method = "POST"
	}

	return operation
}

// hasDestination reports whether the flow writes anywhere. A single `to` is
// resolved into Dest; several live in MultiTo and leave Dest nil, so Dest alone
// reads a fan-out flow as one with no destination at all.
func (h *FlowHandler) hasDestination() bool {
	return h.Dest != nil || len(h.Config.MultiTo) > 0
}

// executeFlowCoreInternal contains the actual flow logic.
func (h *FlowHandler) executeFlowCoreInternal(ctx context.Context, input map[string]interface{}) (interface{}, error) {
	// A destination declared optional that has not connected fails the
	// request at once, rather than handing it to a driver never connected.
	if h.Dest != nil && h.Connectors != nil && h.Config.To != nil {
		if err := h.Connectors.Available(h.Config.To.Connector); err != nil {
			return nil, err
		}
	}

	// Determine operation type from the flow config
	operation := h.resolvedOperation()

	// For read operations, check cache first. For QUERY the default cache key
	// already covers the body: buildInput merges body fields into input, and
	// the default key serializes every input pair (RFC 10008 requires the
	// request content to be part of the cache key).
	if operation.IsRead() && h.hasCacheConfig() {
		cacheKey, err := h.cacheKey(ctx, input)
		if err != nil {
			return nil, err
		}
		if cacheKey != "" {
			cached, hit, err := h.checkCacheFor(ctx, cacheKey, cache.Selection(input))
			if err == nil && hit {
				return cached, nil
			}
		}
	}

	// If this is a saga flow, dispatch to workflow engine (async) or saga executor (sync)
	if h.SagaExecutor != nil && h.SagaConfig != nil {
		if h.WorkflowEngine != nil && workflow.NeedsPersistence(h.SagaConfig) {
			instance, err := h.WorkflowEngine.Execute(ctx, h.SagaConfig.Name, input)
			if err != nil {
				return nil, err
			}
			return map[string]interface{}{
				"workflow_id": instance.ID,
				"status":      string(instance.Status),
				"saga":        instance.SagaName,
			}, nil
		}
		sagaResult, err := h.SagaExecutor.Execute(ctx, h.SagaConfig, input)
		if err != nil {
			return nil, err
		}
		return sagaResult, nil
	}

	// If this flow has a state_transition block, execute it
	if h.Config.StateTransition != nil && h.StateMachineEngine != nil {
		return h.executeStateTransition(ctx, input)
	}

	var result interface{}
	var err error

	// If batch processing is configured, execute batch
	if h.Config.Batch != nil {
		return h.executeBatch(ctx, input)
	}

	// Check if the destination is a subscription publish target
	if h.Config.To != nil && isSubscriptionPublish(h.Config.To.GetOperation()) {
		return h.handleSubscriptionPublish(ctx, input)
	}

	// Transactional multi-statement write: runs as "the write" of the flow,
	// regardless of the derived operation method, so it is wrapped by the same
	// dedupe / aspects / error_handling envelope as a classic to-write.
	//
	// It returned straight from here, which took the flow past everything that
	// happens to an answer on its way out: a `response` block was ignored, so
	// a flow that shaped its reply got the write's row counts instead, and the
	// `validate { output }` contract was never checked. The write is the
	// write; what the flow says about it is decided below, the same as for any
	// other destination.
	transactional := h.Config.To != nil && h.Config.To.Transaction != nil

	// For flows with steps, execute steps + transform instead of reading from destination
	// This supports orchestration flows where data comes from multiple sources.
	//
	// A flow with no destination counts however it was triggered. Steps ran
	// only for a read, so an orchestration flow answering POST — call these
	// three things, answer with what they said — skipped every step it
	// declared and echoed the request back, headers and all. A flow that does
	// have a destination already runs its steps on the way to writing.
	//
	// "No destination" has to count MultiTo: checking Dest alone sent every
	// flow with a step and several `to` blocks down this path, which runs the
	// steps and answers — so since 3.0.0 such a flow wrote nothing, answered
	// 200 (or acked the message) and logged nothing.
	if transactional {
		result, err = h.handleTransaction(ctx, input)
	} else if len(h.Config.Steps) > 0 && (operation.IsRead() || !h.hasDestination()) {
		var gathered map[string]interface{}
		result, gathered, err = h.handleStepsFlow(ctx, input)
		// What the steps gathered travels with the request, so the response
		// block can be shaped out of them.
		ctx = withStepResults(ctx, gathered)

		// A destination that can only be written to is a renderer, not a
		// source: what a read flow does with it is hand it the answer. The
		// PDF page is written this way — gather the invoice with steps, render
		// it through the pdf connector — and it answered with the gathered
		// JSON, because a read flow with steps never touched its destination.
		if err == nil && rendersTheAnswer(h.Dest) {
			result, err = h.renderThrough(ctx, result)
		}
	} else if h.Dest != nil && operation.IsRead() && rendersTheAnswer(h.Dest) {
		// The same, for a read flow with no steps: build the payload the usual
		// way and hand it to the renderer. Without this the flow was refused
		// with "destination connector does not support required operation",
		// since a read looks for something to read from.
		var computed map[string]interface{}
		computed, err = h.applyTransforms(ctx, input)
		if err != nil {
			return nil, fmt.Errorf("transform error: %w", err)
		}
		delete(computed, "headers")
		result, err = h.renderThrough(ctx, computed)
	} else if len(h.Config.MultiTo) > 0 && !operation.IsRead() {
		// Check for multi-destination writes
		result, err = h.handleMultiDestWrite(ctx, input, operation)
	} else if h.Dest == nil {
		// No destination: the flow's answer is what it computed.
		//
		// This said "return transformed input" and returned the input, so a
		// flow with no `to` ignored its transform and its enrich blocks
		// entirely — a gateway that calls somebody else's API and shapes the
		// answer, which is what a flow without a destination is usually for,
		// echoed the request back instead, headers and all.
		if (h.Config.Transform != nil && len(h.Config.Transform.Mappings) > 0) || len(h.Config.Enrichments) > 0 {
			var computed map[string]interface{}
			computed, err = h.applyTransforms(ctx, input)
			if err != nil {
				return nil, fmt.Errorf("transform error: %w", err)
			}
			delete(computed, "headers")
			result = computed
		} else {
			result = input
		}
	} else {
		// Single destination (original behavior)
		// Get the destination as a reader/writer
		dest, ok := h.Dest.(connector.ReadWriter)

		if !ok {
			// Try just reader or writer based on operation
			result, err = h.handleSimpleRequest(ctx, input)
		} else {
			// Read methods are asked once, here, rather than listed again:
			// the list and IsRead had already drifted apart, and a method in
			// one and not the other is answered with a 500.
			switch {
			case operation.IsRead():
				result, err = h.handleRead(ctx, input, dest)
			case operation.Method == "POST":
				result, err = h.handleCreate(ctx, input, dest)
			case operation.Method == "PUT", operation.Method == "PATCH":
				result, err = h.handleUpdate(ctx, input, dest)
			case operation.Method == "DELETE":
				result, err = h.handleDelete(ctx, input, dest)
			default:
				return nil, fmt.Errorf("unsupported operation: %s", operation.Method)
			}
		}
	}

	if err != nil {
		return nil, err
	}

	// Apply response transform if configured
	if len(h.Config.Response) > 0 {
		// Announced like the other stages: the editor offers a breakpoint on
		// the response block, and shaping the answer is the last thing a flow
		// does — the one place worth stopping at when what came back is not
		// what was expected.
		shaped, respErr := trace.RecordStage(ctx, trace.StageResponse, "", result, func() (interface{}, error) {
			return h.applyResponseTransform(ctx, input, result)
		})
		if respErr != nil {
			return nil, fmt.Errorf("response transform error: %w", respErr)
		}
		result = shaped
	}

	// Check the answer against the contract the flow declares for it.
	//
	// The input side has always been checked, which is what makes the absence
	// of this one dangerous rather than merely missing: someone who sees
	// `validate { input = ... }` refuse a bad request reasonably assumes the
	// output half does the same. See validateResult.
	if _, valErr := trace.RecordStage(ctx, trace.StageValidateOut, "", result, func() (interface{}, error) {
		return nil, h.validateResult(ctx, result)
	}); valErr != nil {
		return nil, valErr
	}

	// For read operations, store result in cache
	if operation.IsRead() && h.hasCacheConfig() {
		cacheKey, err := h.cacheKey(ctx, input)
		if err != nil {
			return nil, err
		}
		if cacheKey != "" {
			_ = h.storeInCacheFor(ctx, cacheKey, cache.Selection(input), result)
		}
	}

	// For write operations, execute invalidation if configured.
	//
	// The error used to be discarded here, so a flow that invalidated nothing
	// was indistinguishable from one that invalidated everything it was asked
	// to: it answered 200, the caller believed the entries were gone, and they
	// were still there. executeInvalidation reports the transient half itself
	// — a cache it could not reach, where the flow's own work is already
	// committed and failing the request afterwards would be wrong — and
	// returns only what will fail the same way on every message until someone
	// changes the configuration.
	if !operation.IsRead() && h.Config.After != nil && h.Config.After.Invalidate != nil {
		if err := h.executeInvalidation(ctx, input, result); err != nil {
			return nil, err
		}
	}

	return result, nil
}

// executeBatch processes data in chunks from a source connector to a target connector.
func (h *FlowHandler) executeBatch(ctx context.Context, input map[string]interface{}) (interface{}, error) {
	batch := h.Config.Batch
	if batch == nil {
		return nil, fmt.Errorf("no batch configuration")
	}

	// Get source connector (Reader)
	sourceConn, err := h.Connectors.Get(batch.Source)
	if err != nil {
		return nil, fmt.Errorf("batch source connector %q not found: %w", batch.Source, err)
	}
	reader, ok := sourceConn.(connector.Reader)
	if !ok {
		return nil, fmt.Errorf("batch source connector %q does not support reading", batch.Source)
	}

	// Get target connector (Writer)
	targetConn, err := h.Connectors.Get(batch.To.Connector)
	if err != nil {
		return nil, fmt.Errorf("batch target connector %q not found: %w", batch.To.Connector, err)
	}
	writer, ok := targetConn.(connector.Writer)
	if !ok {
		return nil, fmt.Errorf("batch target connector %q does not support writing", batch.To.Connector)
	}

	chunkSize := batch.ChunkSize
	if chunkSize <= 0 {
		chunkSize = 100
	}

	// Initialize transformer if needed
	if err := h.ensureTransformer(); err != nil {
		return nil, err
	}

	// Evaluate params if present
	params := batch.Params
	if len(params) > 0 {
		evaluated := make(map[string]interface{})
		for k, v := range params {
			if expr, ok := v.(string); ok {
				result, err := h.Transformer.EvaluateExpression(ctx, input, nil, expr)
				if err == nil {
					evaluated[k] = result
				} else {
					evaluated[k] = v
				}
			} else {
				evaluated[k] = v
			}
		}
		params = evaluated
	}

	// Build transform rules for per-item transforms if configured
	var itemRules []transform.Rule
	if batch.Transform != nil && batch.Transform.Mappings != nil {
		itemRules = transform.RulesFromMappings(batch.Transform.Mappings, batch.Transform.Order)
	}

	batchResult := &flow.BatchResult{}
	offset := 0

	for {
		// Build query for this chunk
		query := connector.Query{
			RawSQL:  batch.Query,
			Filters: make(map[string]interface{}),
			Pagination: &connector.Pagination{
				Limit:  chunkSize,
				Offset: offset,
			},
		}

		// Copy params as filters (for named params in SQL)
		for k, v := range params {
			query.Filters[k] = v
		}

		// Read a chunk
		readResult, err := meteredRead(ctx, reader, query)
		if err != nil {
			if batch.OnError == "continue" {
				batchResult.Errors = append(batchResult.Errors, fmt.Sprintf("chunk at offset %d read error: %v", offset, err))
				batchResult.Chunks++
				break // Cannot continue reading after a read error
			}
			return nil, fmt.Errorf("batch read at offset %d failed: %w", offset, err)
		}

		// No more data
		if readResult == nil || len(readResult.Rows) == 0 {
			break
		}

		rows := readResult.Rows

		// Apply per-item transform if configured
		if len(itemRules) > 0 {
			transformed := make([]map[string]interface{}, 0, len(rows))
			for _, row := range rows {
				// Make item fields available as input.* (standard Mycel convention)
				// and batch_input.* for the original flow input
				itemInput := make(map[string]interface{})
				for k, v := range row {
					itemInput[k] = v
				}
				itemInput["_batch_input"] = input
				out, err := h.Transformer.Transform(ctx, itemInput, itemRules)
				if err != nil {
					if batch.OnError == "continue" {
						batchResult.Failed++
						continue
					}
					return nil, fmt.Errorf("batch transform error: %w", err)
				}
				transformed = append(transformed, out)
			}
			rows = transformed
		}

		// Write chunk to target
		for _, row := range rows {
			writeData := &connector.Data{
				Target:    batch.To.GetTarget(),
				Operation: batch.To.GetOperation(),
				Payload:   flow.WrapPayload(row, batch.To.Envelope),
			}

			_, err := meteredWrite(ctx, writer, writeData)
			if err != nil {
				if batch.OnError == "continue" {
					batchResult.Failed++
					batchResult.Errors = append(batchResult.Errors, fmt.Sprintf("write error: %v", err))
					continue
				}
				return nil, fmt.Errorf("batch write failed: %w", err)
			}
			batchResult.Processed++
		}

		batchResult.Chunks++

		// If we got fewer rows than chunk_size, we're done
		if len(readResult.Rows) < chunkSize {
			break
		}

		offset += chunkSize
	}

	return batchResult, nil
}

// handleRead handles GET requests.
func (h *FlowHandler) handleRead(ctx context.Context, input map[string]interface{}, dest connector.Reader) (interface{}, error) {
	// What the flow computed is part of what it asks for.
	//
	// The transform block ran on every write path and on no read path at all:
	// on a GET it was applied neither to the request nor to the answer, so it
	// was parsed, offered by the editor, documented as the thing `to` sees —
	// and dead. A flow reading `SELECT ... WHERE id = :user_id` from a
	// transform that computed user_id sent the query with the parameter
	// unbound, which Postgres reports as a syntax error at ":" and SQLite as a
	// missing argument: neither names the flow, and nothing suggests the
	// transform never ran.
	//
	// The computed fields are laid over the request rather than replacing it,
	// so the path parameters of `GET /users/:id` are still there for a flow
	// that also transforms.
	//
	// Only a destination that spells its own query out is served this way. A
	// destination named by table or collection builds its criteria from the
	// request, and feeding it computed fields would silently add filters to
	// reads that work today. Shaping what comes back is the `response` block's
	// job, and a read flow whose transform is written against the answer
	// rather than the request is still not served by either — see the enrich
	// example, whose enrichments do not run on a read at all.
	if h.Config.To.GetQuery() != "" && h.Config.Transform != nil && len(h.Config.Transform.Mappings) > 0 {
		computed, err := h.applyTransforms(ctx, input)
		if err != nil {
			return nil, fmt.Errorf("transform error: %w", err)
		}
		merged := make(map[string]interface{}, len(input)+len(computed))
		for key, val := range input {
			merged[key] = val
		}
		for key, val := range computed {
			merged[key] = val
		}
		input = merged
	}

	query := connector.Query{
		Target:    connector.ResolveTarget(h.Config.To.GetTarget(), input),
		Operation: "SELECT",
		Filters:   make(map[string]interface{}),
	}

	// Override operation if specified in to block config
	if h.Config.To.GetOperation() != "" {
		query.Operation = h.Config.To.GetOperation()
	}

	// GraphQL Query Optimization: Extract requested fields from input
	// These fields are injected by the GraphQL resolver when field analysis is enabled
	if topFields := optimizer.ColumnsFromInput(input); len(topFields) > 0 {
		// Convert GraphQL camelCase field names to snake_case column names
		columns := make([]string, len(topFields))
		for i, f := range topFields {
			columns[i] = optimizer.CamelToSnake(f)
		}
		query.Fields = columns
	}

	// Use raw SQL query if configured
	if h.Config.To.GetQuery() != "" {
		query.RawSQL = h.Config.To.GetQuery()
		// Pass all input as filters/params for named parameter substitution
		for key, val := range input {
			// Skip internal GraphQL optimization fields, and the request's
			// headers, which are metadata rather than a parameter.
			if isInternalField(key) || key == "headers" {
				continue
			}
			query.Filters[key] = val
		}

		// GraphQL Query Optimization: Rewrite SELECT * to SELECT specific columns
		if allFields := optimizer.FieldsFromInput(input); len(allFields) > 0 {
			optimizedSQL, _ := optimizer.OptimizeQueryWithFields(query.RawSQL, allFields)
			query.RawSQL = optimizedSQL
		}
	} else if isGraphQLOperation(h.Config.From.GetOperation()) {
		// For GraphQL, use all input arguments as filters
		// This supports queries like Query.user(id: 1) -> filters by id
		for key, val := range input {
			// Skip special keys that aren't filters. The request's headers
			// reach a GraphQL flow as input.headers (#183) and are not a
			// column to filter on.
			if key == "parent_id" || hasPrefix(key, "parent_") || isInternalField(key) || key == "headers" {
				continue
			}
			query.Filters[key] = val
		}
	} else if h.SourceType == "soap" || h.SourceType == "tcp" || h.SourceType == "grpc" {
		// For SOAP/TCP, the operation name is not a REST path — use all input as filters.
		// Example: "GetItem" with input {id: 1} → SELECT * FROM items WHERE id = 1
		// The request's headers (gRPC: metadata) are not a filter.
		for key, val := range input {
			if isInternalField(key) || key == "headers" {
				continue
			}
			query.Filters[key] = val
		}
	} else if destMethodIsQuery(h.Config.To) {
		// The destination is an HTTP QUERY (RFC 10008): its criteria travel in
		// the request body, so forward the whole input — the inbound QUERY
		// body, path and query string params — as filters; the HTTP connector
		// encodes filters as the outbound body for QUERY. Header metadata and
		// internal fields stay out.
		for key, val := range input {
			if isInternalField(key) || key == "headers" {
				continue
			}
			query.Filters[key] = val
		}
	} else {
		// For REST, extract path parameters from operation and use as filters
		// For operations like "GET /users/:id", extract :id as a filter
		operation := parseOperation(h.Config.From.GetOperation())
		pathParams := extractPathParams(operation.Path)

		for _, param := range pathParams {
			if val, ok := input[param]; ok {
				query.Filters[param] = val
			}
		}

		// A filter document written on the destination, which is how a Mongo
		// read says which documents it wants. Nothing read it here, so a flow
		// asking for the active users answered with all of them — the
		// collection, unfiltered, reported as the answer.
		if len(h.Config.To.GetQueryFilter()) > 0 {
			resolved, err := h.resolveFilterDocument(ctx, h.Config.To.GetQueryFilter(), input)
			if err != nil {
				return nil, err
			}
			for key, val := range resolved {
				query.Filters[key] = val
			}
		}

		// Also apply explicit filter if present
		if h.Config.To.GetFilter() != "" {
			// Parse filter expression and add to query
			// For now, we'll handle simple ID-based filters
			if id, ok := input["id"]; ok {
				query.Filters["id"] = id
			}
		}
	}

	// cel_params on the destination (#191): always CEL, typed, and laid over
	// the filters — which for a raw query are its named parameters.
	if cel := h.Config.To.GetCELParams(); len(cel) > 0 && h.Config.To.GetPipeline() == nil {
		evaluated, err := h.evaluateCELParams(ctx, "to block", cel, input, nil)
		if err != nil {
			return nil, err
		}
		for key, val := range evaluated {
			query.Filters[key] = val
		}
	}

	// A connector whose query is a document (Elasticsearch) takes the body
	// as it, with ":name" bound from the params and the request.
	if body := h.Config.To.GetBody(); len(body) > 0 && readsBody(dest) {
		bound, err := h.mergeCELParams(ctx, "to block", h.Config.To.GetParams(), h.Config.To.GetCELParams(), input, nil)
		if err != nil {
			return nil, err
		}
		rawQuery, err := h.resolveQueryBody(ctx, "to block", body, bound, input, nil)
		if err != nil {
			return nil, err
		}
		query.RawQuery = rawQuery
	}

	// An aggregation pipeline on the destination (#190) replaces the filters:
	// what it reads is what its stages say, with ":name" bound from its
	// params or, failing that, from the request.
	if h.Config.To.GetPipeline() != nil {
		stages, err := h.pipelineQuery(ctx, "to block", h.Config.To.GetPipeline(),
			mergeRaw(h.Config.To.GetParams(), h.Config.To.GetCELParams()), input, nil)
		if err != nil {
			return nil, err
		}
		query.Operation = "AGGREGATE"
		query.Pipeline = stages
		query.Filters = map[string]interface{}{}
		query.Fields = nil
	}

	readResult, readErr := trace.RecordStage(ctx, trace.StageRead, h.Config.To.GetTarget(), query.Filters, func() (interface{}, error) {
		result, err := meteredRead(ctx, dest, query)
		if err != nil {
			return nil, err
		}
		return result.Rows, nil
	})
	if readErr != nil {
		return nil, readErr
	}

	return h.shapeReadResult(ctx, input, readResult)
}

// shapeReadResult applies a read flow's enrichments and transform to what came
// back.
//
// A flow's transform feeds whatever the flow has left to say. Writing, that is
// the row. Reading with a query of its own, the query's parameters, which is
// handled above. Reading a table by name there is nothing left to ask for, so
// what the transform describes is the answer — which is how every read flow in
// the examples is written, and none of them worked: the transform was ignored,
// and with it the `enrich` blocks that fetch the price or the stock level a
// read is being shaped to include. `enrich` on a read flow, which is the most
// natural place for it, never called anything at all.
//
// The row is laid over the request, so a transform can read a path parameter
// that is not a column as well as the columns. A list is shaped row by row.
func (h *FlowHandler) shapeReadResult(ctx context.Context, input map[string]interface{}, readResult interface{}) (interface{}, error) {
	shaping := h.Config.To.GetQuery() == "" &&
		((h.Config.Transform != nil && len(h.Config.Transform.Mappings) > 0) || len(h.Config.Enrichments) > 0)
	if !shaping {
		return readResult, nil
	}

	shape := func(row map[string]interface{}) (interface{}, error) {
		merged := make(map[string]interface{}, len(input)+len(row))
		for key, val := range input {
			merged[key] = val
		}
		for key, val := range row {
			merged[key] = val
		}
		return h.applyTransforms(ctx, merged)
	}

	switch rows := readResult.(type) {
	case []map[string]interface{}:
		shaped := make([]interface{}, 0, len(rows))
		for _, row := range rows {
			one, err := shape(row)
			if err != nil {
				return nil, fmt.Errorf("transform error: %w", err)
			}
			shaped = append(shaped, one)
		}
		return shaped, nil
	case map[string]interface{}:
		one, err := shape(rows)
		if err != nil {
			return nil, fmt.Errorf("transform error: %w", err)
		}
		return one, nil
	default:
		return readResult, nil
	}
}

// rendersTheAnswer reports a destination that can only be written to, which on
// a read flow means it turns the answer into something — a PDF, a rendered
// document, a notification — rather than being where the answer comes from.
func rendersTheAnswer(dest connector.Connector) bool {
	if dest == nil {
		return false
	}
	if _, readable := dest.(connector.Reader); readable {
		return false
	}
	_, writable := dest.(connector.Writer)
	return writable
}

// renderThrough hands a read flow's answer to its destination and answers with
// what came back.
func (h *FlowHandler) renderThrough(ctx context.Context, answer interface{}) (interface{}, error) {
	writer, ok := h.Dest.(connector.Writer)
	if !ok {
		return answer, nil
	}

	payload, ok := answer.(map[string]interface{})
	if !ok {
		payload = map[string]interface{}{"data": answer}
	}

	data := &connector.Data{
		Target:    h.Config.To.GetTarget(),
		Operation: h.Config.To.GetOperation(),
		Payload:   payload,
	}

	result, err := meteredWrite(ctx, writer, data)
	if err != nil {
		return nil, err
	}
	if len(result.Rows) == 1 {
		return result.Rows[0], nil
	}
	if len(result.Rows) > 0 {
		return result.Rows, nil
	}
	if len(result.Metadata) > 0 {
		return result.Metadata, nil
	}
	return answer, nil
}

// handleStepsFlow handles flows with steps where data comes from step execution + transform.
// This is used for orchestration flows where data is aggregated from multiple sources.
func (h *FlowHandler) handleStepsFlow(ctx context.Context, input map[string]interface{}) (interface{}, map[string]interface{}, error) {
	// Execute all steps and collect results
	stepResults, err := h.executeSteps(ctx, input)
	if err != nil {
		return nil, nil, fmt.Errorf("step execution failed: %w", err)
	}
	flow.StepResultsFromContext(ctx).Set(stepResults)

	// Everything the transform applies, the named block it `use`s included.
	// This used to look only at the inline mappings, so a transform that was
	// nothing but `use = "transform.shape"` counted as no transform at all:
	// the flow answered the first step's raw rows and nothing said why. The
	// same block worked in a flow without steps, which pointed the blame at
	// the steps.
	rules, err := h.transformRules()
	if err != nil {
		return nil, stepResults, err
	}

	// If no transform is configured, return the result of the step written
	// first. It used to walk the map of results and return whichever came out
	// of it, so a flow with more than one step answered a different step's
	// result on each request, with nothing in the configuration to explain why
	// the same call returned a customer once and an order the next time.
	if len(rules) == 0 {
		for _, step := range h.Config.Steps {
			if result, ok := stepResults[step.Name]; ok {
				return result, stepResults, nil
			}
		}
		return nil, stepResults, nil
	}

	// Create CEL transformer if not already available
	celTransformer := h.Transformer
	if celTransformer == nil {
		celTransformer, err = transform.NewCELTransformer()
		if err != nil {
			return nil, stepResults, fmt.Errorf("failed to create transformer: %w", err)
		}
	}

	// Apply transform with step results (no enriched data for steps-only flows)
	transformResult, err := celTransformer.TransformWithSteps(ctx, input, nil, stepResults, rules)
	if err != nil {
		return nil, stepResults, fmt.Errorf("transform failed: %w", err)
	}

	return transformResult, stepResults, nil
}

// isGraphQLOperation checks if an operation string is a GraphQL operation.
func isGraphQLOperation(op string) bool {
	return hasPrefix(op, "Query.") || hasPrefix(op, "Mutation.") || hasPrefix(op, "Subscription.")
}

// isSubscriptionPublish checks if a to.operation targets a GraphQL subscription.
func isSubscriptionPublish(op string) bool {
	return hasPrefix(op, "Subscription.")
}

// handleSubscriptionPublish applies transforms and publishes data to a subscription topic.
func (h *FlowHandler) handleSubscriptionPublish(ctx context.Context, input map[string]interface{}) (interface{}, error) {
	// Apply transforms (handles steps and enrichments internally)
	payload, err := h.applyTransforms(ctx, input)
	if err != nil {
		return nil, fmt.Errorf("transform failed: %w", err)
	}

	// Extract the subscription topic from the operation (e.g., "Subscription.orderUpdated" -> "orderUpdated")
	topic := strings.TrimPrefix(h.Config.To.GetOperation(), "Subscription.")

	// Publish to the subscription topic via the destination connector
	type publisher interface {
		Publish(topic string, data interface{})
	}
	if pub, ok := h.Dest.(publisher); ok {
		pub.Publish(topic, payload)
		return payload, nil
	}

	return nil, fmt.Errorf("destination connector does not support subscription publishing")
}

// isInternalField checks if a key is an internal field used for query optimization.
func isInternalField(key string) bool {
	return key == "__requested_fields" || key == "__requested_top_fields" ||
		key == "__requested_columns"
}

// stripInternalFields removes what the GraphQL resolver added for the flow's
// own use, so none of it reaches a connector as data.
//
// Each place that needed this listed the names itself, and adding one meant
// remembering all of them: a new field went into two of the three, and the
// third handed a []string to the database driver as a query parameter —
// "unsupported type []string". One list, asked in one way.
func stripInternalFields(input map[string]interface{}) {
	for key := range input {
		if isInternalField(key) {
			delete(input, key)
		}
	}
}

// identifiers returns what a connector may recognise the record by. The
// payload is what is written; this is how the destination is asked to file it.
func identifiers(input map[string]interface{}) map[string]interface{} {
	if len(input) == 0 {
		return nil
	}
	out := make(map[string]interface{}, len(input))
	for key, value := range input {
		if isInternalField(key) || key == "headers" {
			continue
		}
		out[key] = value
	}
	return out
}

// handleCreate handles POST requests.
func (h *FlowHandler) handleCreate(ctx context.Context, input map[string]interface{}, dest connector.Writer) (interface{}, error) {
	stripInternalFields(input)

	// Apply transforms if configured
	payload, err := h.applyTransforms(ctx, input)
	if err != nil {
		return nil, fmt.Errorf("transform error: %w", err)
	}

	// Remove meta fields that should not be written to destination
	delete(payload, "headers")

	// Nothing to write is worth saying so.
	//
	// An empty payload became `INSERT INTO items () VALUES ()`, and what came
	// back was the driver's opinion of it — `SQL logic error: near ")"` — for
	// a request that simply carried no fields. That is an ordinary mistake
	// (an empty body, a transform that produced nothing) and the message named
	// neither the flow nor the reason.
	if len(payload) == 0 && h.Config.To.GetQuery() == "" && h.Config.To.Transaction == nil {
		return nil, fmt.Errorf("flow %q has nothing to write: the request carried no fields%s",
			h.Config.Name, transformHint(h.Config))
	}

	data := &connector.Data{
		Target:    connector.ResolveTarget(h.Config.To.GetTarget(), input),
		Operation: "INSERT",
		Payload:   flow.WrapPayload(payload, h.Config.To.Envelope),
		// What the message carried, for a connector that identifies the record
		// by something in it: Elasticsearch takes the document id this way, and
		// with no filters at all it could only ever write to an id of its own
		// invention — so `index` could not put a document where a flow said.
		Filters: identifiers(input),
	}

	// Override operation if specified in to block config
	if h.Config.To.GetOperation() != "" {
		data.Operation = h.Config.To.GetOperation()
	}

	// Use raw SQL query if configured
	if h.Config.To.GetQuery() != "" {
		data.RawSQL = h.Config.To.GetQuery()
	}

	// What the destination says about the record itself: its identity, what to
	// do when the store already holds it, how long it stays.
	if err := applyDestinationPolicy(data, h.Config.To); err != nil {
		return nil, fmt.Errorf("flow %q: %w", h.Config.Name, err)
	}

	// And the connector's own parameters.
	if err := h.applyDestinationParams(ctx, data, h.Config.To, input); err != nil {
		return nil, fmt.Errorf("flow %q: %w", h.Config.Name, err)
	}

	// Dry-run: record what would be written without executing
	if tc := trace.FromContext(ctx); tc != nil && tc.DryRun {
		tc.Record(trace.Event{
			Stage:  trace.StageWrite,
			Name:   data.Target,
			Input:  trace.Snapshot(data.Payload),
			DryRun: true,
			Detail: fmt.Sprintf("%s → %s", data.Operation, data.Target),
		})
		return map[string]interface{}{
			"dry_run":   true,
			"operation": data.Operation,
			"target":    data.Target,
			"payload":   payload,
		}, nil
	}

	writeResult, writeErr := h.dedupeAwareWrite(ctx, input, payload, func(ctx context.Context) (interface{}, error) {
		return trace.RecordStage(ctx, trace.StageWrite, data.Target, trace.Snapshot(data.Payload), func() (interface{}, error) {
			return meteredWrite(ctx, dest, data)
		})
	})
	if writeErr != nil {
		return nil, writeErr
	}
	// Dedupe match: propagate the filtered result as-is so the MQ consumer
	// can ack/reject/requeue per the configured policy. Skip the connector
	// result unwrap below — there is no connector.Result on this path.
	if filtered, ok := writeResult.(*flow.FilteredResultWithPolicy); ok {
		return filtered, nil
	}
	result := writeResult.(*connector.Result)

	// If raw SQL returned rows (e.g., INSERT ... RETURNING), return those
	if len(result.Rows) > 0 {
		if len(result.Rows) == 1 {
			return result.Rows[0], nil
		}
		return result.Rows, nil
	}

	// For GraphQL and gRPC operations, return the created object instead of {id, affected}
	// This allows mutations like `createUser(input: {...}) { id email name }` to work
	//
	// Read back by the id the flow assigned when there is one. It used to use
	// only the driver's last insert id, which for a table keyed by anything
	// other than an autoincrementing integer is the row's position — so a
	// mutation whose flow generates its own key read back nothing and GraphQL
	// answered "Cannot return null for non-nullable field User.email" for a
	// record that had just been written.
	writtenID, hasWrittenID := payload["id"]
	if (isGraphQLOperation(h.Config.From.GetOperation()) || h.SourceType == "grpc") &&
		(result.LastID != 0 || hasWrittenID) {
		// Try to read back the created record
		if reader, ok := dest.(connector.Reader); ok {
			readBy := interface{}(result.LastID)
			if hasWrittenID && writtenID != nil {
				readBy = writtenID
			}
			query := connector.Query{
				Target:    connector.ResolveTarget(h.Config.To.GetTarget(), input),
				Operation: "SELECT",
				Filters:   map[string]interface{}{"id": readBy},
			}
			readResult, err := meteredRead(ctx, reader, query)
			if err == nil && len(readResult.Rows) > 0 {
				return readResult.Rows[0], nil
			}
		}
	}

	// If the connector returned metadata (e.g., FTP/SFTP path, MQTT topic), return it
	if len(result.Metadata) > 0 {
		return result.Metadata, nil
	}

	// Default: return insert metadata.
	//
	// The id the flow assigned wins over the one the driver reports. A flow
	// that generates its own key — `id = "uuid()"`, which is the first thing
	// the quick start teaches — was answered with the row's position in the
	// table instead: `{"affected":1,"id":1}` for a record whose id is a uuid,
	// so a caller that created something and then fetched it by the id it was
	// given looked up a record that does not exist.
	assigned := result.LastID
	if written, ok := payload["id"]; ok && written != nil {
		return map[string]interface{}{
			"id":       written,
			"affected": result.Affected,
		}, nil
	}
	return map[string]interface{}{
		"id":       assigned,
		"affected": result.Affected,
	}, nil
}

// transformHint points at the transform when there is one, since an empty
// payload from a flow that shapes its writes is a different mistake from an
// empty request body.
func transformHint(cfg *flow.Config) string {
	if cfg.Transform != nil && len(cfg.Transform.Mappings) > 0 {
		return " and the transform produced no fields"
	}
	return ""
}

// handleUpdate handles PUT/PATCH requests.
func (h *FlowHandler) handleUpdate(ctx context.Context, input map[string]interface{}, dest connector.Writer) (interface{}, error) {
	// The id addresses the row; it is not a column to set.
	//
	// It used to be deleted from the INPUT to keep it out of the payload,
	// which also took it away from everything downstream that reads input: a
	// transform, a step's params, and the ${input.id} in an
	// `after { invalidate }` — which is the pattern the documentation shows
	// for exactly this verb, and the example in this repository works around
	// by invalidating a static key instead. On a read the same reference
	// resolves, so the two behaved differently for no reason an author could
	// see, and a step naming it failed with "no such key: id".
	var id interface{}
	if v, ok := input["id"]; ok {
		id = v
	}

	stripInternalFields(input)

	// Apply transforms if configured
	payload, err := h.applyTransforms(ctx, input)
	if err != nil {
		return nil, fmt.Errorf("transform error: %w", err)
	}

	// Keep it out of the SET clause instead. Only where the payload IS the
	// request: when a transform ran, what it produced is the author's business,
	// and with the id back in scope naming it there is now a thing they can do.
	if id != nil && !h.hasAuthoredPayload() {
		payload = withoutKeys(payload, "id")
	}

	// Remove meta fields that should not be written to destination
	delete(payload, "headers")

	data := &connector.Data{
		Target:    connector.ResolveTarget(h.Config.To.GetTarget(), input),
		Operation: "UPDATE",
		Payload:   flow.WrapPayload(payload, h.Config.To.Envelope),
		Filters:   make(map[string]interface{}),
	}

	// Set ID filter
	if id != nil {
		data.Filters["id"] = id
	}

	// Use raw SQL query if configured
	if h.Config.To.GetQuery() != "" {
		data.RawSQL = h.Config.To.GetQuery()
	}

	if err := h.applyDestinationParams(ctx, data, h.Config.To, input); err != nil {
		return nil, fmt.Errorf("flow %q: %w", h.Config.Name, err)
	}

	// Dry-run: record what would be written without executing
	if tc := trace.FromContext(ctx); tc != nil && tc.DryRun {
		tc.Record(trace.Event{
			Stage:  trace.StageWrite,
			Name:   data.Target,
			Input:  trace.Snapshot(data.Payload),
			DryRun: true,
			Detail: fmt.Sprintf("%s → %s (filters: %v)", data.Operation, data.Target, data.Filters),
		})
		return map[string]interface{}{
			"dry_run":   true,
			"operation": data.Operation,
			"target":    data.Target,
			"payload":   payload,
			"filters":   data.Filters,
		}, nil
	}

	writeResult, err := h.dedupeAwareWrite(ctx, input, payload, func(ctx context.Context) (interface{}, error) {
		return meteredWrite(ctx, dest, data)
	})
	if err != nil {
		return nil, err
	}
	if filtered, ok := writeResult.(*flow.FilteredResultWithPolicy); ok {
		return filtered, nil
	}
	result := writeResult.(*connector.Result)

	// If raw SQL returned rows (e.g., UPDATE ... RETURNING), return those
	if len(result.Rows) > 0 {
		if len(result.Rows) == 1 {
			return result.Rows[0], nil
		}
		return result.Rows, nil
	}

	return map[string]interface{}{
		"affected": result.Affected,
	}, nil
}

// hasAuthoredPayload reports whether the flow states what to write, rather
// than passing the request through.
func (h *FlowHandler) hasAuthoredPayload() bool {
	return h.Config.Transform != nil && len(h.Config.Transform.Mappings) > 0
}

// withoutKeys copies a map minus the named keys. A copy, because a flow with
// no transform is handed back the very input map it was given, and deleting
// from it would take the field away from everything reading input afterwards
// — which is the bug this exists to avoid, one step further along.
func withoutKeys(m map[string]interface{}, keys ...string) map[string]interface{} {
	drop := make(map[string]bool, len(keys))
	for _, k := range keys {
		drop[k] = true
	}
	out := make(map[string]interface{}, len(m))
	for k, v := range m {
		if !drop[k] {
			out[k] = v
		}
	}
	return out
}

// handleDelete handles DELETE requests.
func (h *FlowHandler) handleDelete(ctx context.Context, input map[string]interface{}, dest connector.Writer) (interface{}, error) {
	data := &connector.Data{
		Target:    connector.ResolveTarget(h.Config.To.GetTarget(), input),
		Operation: "DELETE",
		Filters:   make(map[string]interface{}),
	}

	// Get ID from input for filter
	if id, ok := input["id"]; ok {
		data.Filters["id"] = id
	}

	// Use raw SQL query if configured
	if h.Config.To.GetQuery() != "" {
		data.RawSQL = h.Config.To.GetQuery()
		// Pass all input as params for named parameter substitution
		for key, val := range input {
			data.Filters[key] = val
		}
	}

	if err := h.applyDestinationParams(ctx, data, h.Config.To, input); err != nil {
		return nil, fmt.Errorf("flow %q: %w", h.Config.Name, err)
	}

	// Dry-run: record what would be deleted without executing
	if tc := trace.FromContext(ctx); tc != nil && tc.DryRun {
		tc.Record(trace.Event{
			Stage:  trace.StageWrite,
			Name:   data.Target,
			Input:  trace.Snapshot(data.Filters),
			DryRun: true,
			Detail: fmt.Sprintf("%s → %s (filters: %v)", data.Operation, data.Target, data.Filters),
		})
		return map[string]interface{}{
			"dry_run":   true,
			"operation": data.Operation,
			"target":    data.Target,
			"filters":   data.Filters,
		}, nil
	}

	result, err := meteredWrite(ctx, dest, data)
	if err != nil {
		return nil, err
	}

	// If raw SQL returned rows, return those
	if len(result.Rows) > 0 {
		if len(result.Rows) == 1 {
			return result.Rows[0], nil
		}
		return result.Rows, nil
	}

	return map[string]interface{}{
		"affected": result.Affected,
	}, nil
}

// handleSimpleRequest handles requests when dest only implements Reader or Writer.
func (h *FlowHandler) handleSimpleRequest(ctx context.Context, input map[string]interface{}) (interface{}, error) {
	operation := h.resolvedOperation()

	if operation.IsRead() {
		if reader, ok := h.Dest.(connector.Reader); ok {
			return h.handleRead(ctx, input, reader)
		}
	} else {
		if writer, ok := h.Dest.(connector.Writer); ok {
			switch operation.Method {
			case "POST":
				return h.handleCreate(ctx, input, writer)
			case "PUT", "PATCH":
				return h.handleUpdate(ctx, input, writer)
			case "DELETE":
				return h.handleDelete(ctx, input, writer)
			}
		}
	}

	return nil, fmt.Errorf("destination connector does not support required operation")
}

// MultiDestResult contains results from writing to multiple destinations.
type MultiDestResult struct {
	// Results contains the result from each destination, keyed by connector name.
	Results map[string]interface{} `json:"results"`
	// Errors contains any errors, keyed by connector name.
	Errors map[string]string `json:"errors,omitempty"`
	// Success indicates if all writes succeeded.
	Success bool `json:"success"`
	// Captured is what the flow's transaction destinations captured, merged.
	// A capture name is used by one of them only (`mycel validate` refuses
	// the same name in two), so the merge loses nothing.
	Captured map[string]interface{} `json:"captured,omitempty"`
}

// mergeCaptured adds what a transaction destination captured to the flow's
// result, so `after` aspects see it as `result.captured` however many
// destinations the flow has.
func (r *MultiDestResult) mergeCaptured(destResult interface{}) {
	answer, ok := destResult.(map[string]interface{})
	if !ok {
		return
	}
	captured, ok := answer["captured"].(map[string]interface{})
	if !ok || len(captured) == 0 {
		return
	}
	if r.Captured == nil {
		r.Captured = map[string]interface{}{}
	}
	for name, value := range captured {
		r.Captured[name] = value
	}
}

// handleMultiDestWrite handles writing to multiple destinations (fan-out pattern).
func (h *FlowHandler) handleMultiDestWrite(ctx context.Context, input map[string]interface{}, operation Operation) (interface{}, error) {
	if len(h.Config.MultiTo) == 0 {
		return nil, fmt.Errorf("no destinations configured")
	}

	// Apply the main transform first to get the base payload. What the steps
	// gathered travels on the context, so a transaction destination can bind
	// it as `step` the way a lone transaction does.
	basePayload, steps, err := h.applyTransformsWithSteps(ctx, input)
	if err != nil {
		return nil, fmt.Errorf("transform error: %w", err)
	}
	ctx = withStepResults(ctx, steps)

	// Remove meta fields that should not be written to destination
	delete(basePayload, "headers")

	// Dedupe wraps the destinations here for the same reason it wraps a
	// single one: it decides before the write and commits after it. Without
	// this the block was parsed, validated and never consulted, so a flow
	// with more than one destination had no deduplication at all — three
	// identical messages wrote three rows to every destination while the
	// configuration said otherwise.
	return h.dedupeAwareWrite(ctx, input, basePayload, func(ctx context.Context) (interface{}, error) {
		return h.writeToAllDestinations(ctx, input, basePayload, operation)
	})
}

// writeToAllDestinations performs the writes themselves, reporting each
// destination separately. It is what dedupe wraps, so the context it receives
// is the one carrying the facets this message changed.
//
// A flow fails only when every destination failed — unless a destination is
// `required`. Required destinations run first, and if one of them fails the
// flow fails with its error and the others do not run: with the default rule
// alone, a write that mattered could fail while a secondary call succeeded
// (or was skipped, which counts as success), and the message was acked with
// its main write lost and the secondary effect already applied.
func (h *FlowHandler) writeToAllDestinations(ctx context.Context, input, basePayload map[string]interface{}, operation Operation) (interface{}, error) {
	var required, others []*flow.ToConfig
	for _, dest := range h.Config.MultiTo {
		if dest.Required {
			required = append(required, dest)
		} else {
			others = append(others, dest)
		}
	}

	result := &MultiDestResult{
		Results: make(map[string]interface{}),
		Errors:  make(map[string]string),
		Success: true,
	}

	// Two destinations may share a connector — an order and its lines, both
	// going to the same database — and the report is keyed by name, so one
	// used to overwrite the other. Both writes happened; only one was ever
	// accounted for. Repeats are named by what distinguishes them.
	labels := destinationLabels(h.Config.MultiTo)

	if failed := h.writeDestinationGroup(ctx, input, basePayload, operation, required, labels, result); len(failed) > 0 {
		return nil, failed.err()
	}
	h.writeDestinationGroup(ctx, input, basePayload, operation, others, labels, result)

	// If all writes failed, return error
	if len(result.Results) == 0 && len(result.Errors) > 0 {
		return nil, fmt.Errorf("all destination writes failed: %v", result.Errors)
	}

	return result, nil
}

// destinationFailures are the destinations of one group that failed, keyed by
// their label, with the errors they returned.
type destinationFailures map[string]error

// err is the flow's error when required destinations failed. Each original
// error is wrapped rather than flattened to text, so error_handling still
// classifies it by what it is — a deadlock retried as a deadlock.
func (f destinationFailures) err() error {
	labels := make([]string, 0, len(f))
	for label := range f {
		labels = append(labels, label)
	}
	sort.Strings(labels)

	errs := make([]error, 0, len(labels))
	for _, label := range labels {
		errs = append(errs, fmt.Errorf("required destination %q failed: %w", label, f[label]))
	}
	return errors.Join(errs...)
}

// writeDestinationGroup writes one group of destinations into result and
// returns the ones that failed. Within the group, every parallel destination
// runs first, concurrently, and the sequential ones follow in declaration
// order.
func (h *FlowHandler) writeDestinationGroup(ctx context.Context, input, basePayload map[string]interface{}, operation Operation, dests []*flow.ToConfig, labels map[*flow.ToConfig]string, result *MultiDestResult) destinationFailures {
	failed := destinationFailures{}
	var mu sync.Mutex
	record := func(dc *flow.ToConfig, destResult interface{}, destErr error) {
		mu.Lock()
		defer mu.Unlock()
		if destErr != nil {
			result.Errors[labels[dc]] = destErr.Error()
			result.Success = false
			failed[labels[dc]] = destErr
			return
		}
		result.Results[labels[dc]] = destResult
		result.mergeCaptured(destResult)
	}

	var wg sync.WaitGroup
	for _, destConfig := range dests {
		if !destConfig.Parallel {
			continue
		}
		wg.Add(1)
		go func(dc *flow.ToConfig) {
			defer wg.Done()
			destResult, destErr := h.writeToDestination(ctx, input, basePayload, dc, operation)
			record(dc, destResult, destErr)
		}(destConfig)
	}
	wg.Wait()

	for _, destConfig := range dests {
		if destConfig.Parallel {
			continue
		}
		destResult, destErr := h.writeToDestination(ctx, input, basePayload, destConfig, operation)
		record(destConfig, destResult, destErr)
	}

	return failed
}

// destinationLabels names each destination in the report.
//
// A connector that appears once keeps its bare name, which is what anything
// reading the result already expects. A connector that appears twice has its
// entries told apart by what distinguishes them — the table, the queue, the
// path — so neither is lost to the other.
func destinationLabels(destinations []*flow.ToConfig) map[*flow.ToConfig]string {
	appearances := map[string]int{}
	for _, dest := range destinations {
		appearances[dest.Connector]++
	}

	labels := make(map[*flow.ToConfig]string, len(destinations))
	seen := map[string]int{}
	for _, dest := range destinations {
		if appearances[dest.Connector] == 1 {
			labels[dest] = dest.Connector
			continue
		}

		seen[dest.Connector]++
		if target := dest.GetTarget(); target != "" {
			labels[dest] = dest.Connector + ":" + target
			continue
		}
		labels[dest] = fmt.Sprintf("%s#%d", dest.Connector, seen[dest.Connector])
	}
	return labels
}

// writeToDestination writes data to a single destination.
func (h *FlowHandler) writeToDestination(ctx context.Context, input, basePayload map[string]interface{}, destConfig *flow.ToConfig, operation Operation) (interface{}, error) {
	// A destination tied to a dedupe facet runs only when that facet changed.
	// One attribute does the gating and the commit accounting both, so the
	// two cannot disagree: the same name decides whether this write happens
	// and whether its facet is committed afterwards.
	if !facetChanged(ctx, destConfig.Facet) {
		return map[string]interface{}{
			"skipped": true,
			"reason":  "dedupe facet unchanged",
			"facet":   destConfig.Facet,
		}, nil
	}

	// Check when condition if specified
	if destConfig.When != "" {
		// `input` is the message as it arrived and `output` is what the
		// transform made of it. Only the second used to be bound: the fields
		// were copied to the top level instead, where CEL cannot see them, so
		// `input.total > 1000` — the spelling every other condition in a flow
		// uses — failed the write with "no such key" rather than deciding it.
		evalInput := make(map[string]interface{}, len(input)+2)
		for k, v := range input {
			evalInput[k] = v
		}
		evalInput["input"] = input
		evalInput["output"] = basePayload

		shouldWrite, err := h.Transformer.EvaluateCondition(ctx, evalInput, destConfig.When)
		if err != nil {
			return nil, fmt.Errorf("when condition error: %w", err)
		}
		if !shouldWrite {
			return map[string]interface{}{"skipped": true, "reason": "condition not met"}, nil
		}
	}

	// Get the destination connector
	destConn, err := h.Connectors.Use(destConfig.Connector)
	if err != nil {
		return nil, fmt.Errorf("destination %s: %w", destConfig.Connector, err)
	}

	// Determine payload: use per-destination transform or base payload
	var payload map[string]interface{}
	if len(destConfig.Transform) > 0 {
		// Apply per-destination transform
		// Build input context with access to input and output (base payload)
		transformInput := make(map[string]interface{})
		for k, v := range input {
			transformInput[k] = v
		}
		transformInput["output"] = basePayload

		// A flow may shape each destination and never declare a transform of
		// its own, and then nothing has built the evaluator: this took the
		// service down with a nil dereference on the first message, which is
		// what a fan-out to two destinations with a transform on each looks
		// like.
		if err := h.ensureTransformer(); err != nil {
			return nil, err
		}

		// Convert map[string]string to []transform.Rule
		rules := transform.RulesFromMappings(destConfig.Transform, destConfig.TransformOrder)

		transformedPayload, err := h.Transformer.TransformWithSteps(ctx, transformInput, nil, nil, rules)
		if err != nil {
			return nil, fmt.Errorf("per-destination transform error: %w", err)
		}
		payload = transformedPayload
	} else {
		payload = basePayload
	}

	// A transaction is its own kind of write: its statements say what is
	// written, so none of what follows (target, operation, params) applies.
	// It used to fall through to a plain write of the payload, which ran none
	// of the statements and failed against the database.
	if destConfig.Transaction != nil {
		runner, ok := destConn.(connector.TxRunner)
		if !ok {
			return nil, fmt.Errorf("flow %q: connector %q does not support transactions (the to connector must be a database connector)", h.Config.Name, destConfig.Connector)
		}
		return h.runTransaction(ctx, destConfig.Connector, runner, destConfig.Transaction, input, payload, stepResultsFrom(ctx))
	}

	writer, ok := destConn.(connector.Writer)
	if !ok {
		return nil, fmt.Errorf("connector %s does not support write operations", destConfig.Connector)
	}

	// Build data for write
	data := &connector.Data{
		// Resolved against the message rather than the payload: a
		// per-destination transform has already replaced the payload by now,
		// so a target naming a field of the message would find nothing in it.
		Target:  connector.ResolveTarget(destConfig.GetTarget(), input),
		Payload: flow.WrapPayload(payload, destConfig.Envelope),
	}

	// Extra parameters the destination declares. The reference documents these
	// as CEL expressions and maps them to connector.Data.Params, and nothing
	// ever put them there: a `to` block's params reached no connector at all.
	if err := h.applyDestinationParams(ctx, data, destConfig, input); err != nil {
		return nil, err
	}

	// The headers this write carries, resolved against the message the same
	// way params are, and handed to the connector on the context.
	if len(destConfig.GetHeaders()) > 0 {
		headers, err := h.resolveFilterDocument(ctx, destConfig.GetHeaders(), input)
		if err != nil {
			return nil, fmt.Errorf("headers: %w", err)
		}
		ctx = connector.WithRequestHeaders(ctx, headerValues(headers))
	}

	// Set operation type
	switch operation.Method {
	case "POST":
		data.Operation = "INSERT"
	case "PUT", "PATCH":
		data.Operation = "UPDATE"
	case "DELETE":
		data.Operation = "DELETE"
	default:
		data.Operation = "INSERT"
	}

	// Set operation override if specified in config
	if destConfig.GetOperation() != "" {
		data.Operation = destConfig.GetOperation()
	}

	// Set raw SQL if configured
	if destConfig.GetQuery() != "" {
		data.RawSQL = destConfig.GetQuery()
		// Pass all input as params for named parameter substitution
		data.Filters = make(map[string]interface{})
		for key, val := range input {
			data.Filters[key] = val
		}
	}

	// Set query filter for NoSQL (MongoDB)
	if len(destConfig.GetQueryFilter()) > 0 {
		resolved, err := h.resolveFilterDocument(ctx, destConfig.GetQueryFilter(), input)
		if err != nil {
			return nil, err
		}
		data.Filters = resolved
	}

	// Set update document for NoSQL
	if len(destConfig.GetUpdate()) > 0 {
		data.Update = destConfig.GetUpdate()
	}

	if err := applyDestinationPolicy(data, destConfig); err != nil {
		return nil, fmt.Errorf("flow %q: %w", h.Config.Name, err)
	}

	// Dry-run: record what would be written without executing
	if tc := trace.FromContext(ctx); tc != nil && tc.DryRun {
		tc.Record(trace.Event{
			Stage:  trace.StageWrite,
			Name:   destConfig.Connector + ":" + data.Target,
			Input:  trace.Snapshot(data.Payload),
			DryRun: true,
			Detail: fmt.Sprintf("%s → %s.%s", data.Operation, destConfig.Connector, data.Target),
		})
		return map[string]interface{}{
			"dry_run":   true,
			"connector": destConfig.Connector,
			"operation": data.Operation,
			"target":    data.Target,
			"payload":   payload,
		}, nil
	}

	// Child span around the connector write so the trace shows downstream calls;
	// the span context is what the connector (e.g. HTTP) propagates outbound.
	ctx, span := tracing.StartConnectorSpan(ctx, destConfig.Connector, data.Operation, data.Target)
	start := time.Now()
	writeResult, err := meteredWrite(ctx, writer, data)
	tracing.End(span, err)

	// The write is recorded for `mycel trace` the way a dry run records it.
	// Only the dry run did, so a real trace of a flow with several
	// destinations listed no write at all and labelled the flow's answer READ.
	// Recorded rather than wrapped in RecordStage: parallel destinations run
	// here concurrently, and a breakpoint pause reads the terminal, which
	// cannot be shared between them.
	if tc := trace.FromContext(ctx); tc != nil {
		name := destConfig.Connector
		if data.Target != "" {
			name += ":" + data.Target
		}
		tc.Record(trace.Event{
			Stage:    trace.StageWrite,
			Name:     name,
			Input:    trace.Snapshot(data.Payload),
			Output:   trace.Snapshot(writeResult),
			Duration: time.Since(start),
			Error:    err,
		})
	}
	if err != nil {
		return nil, err
	}

	// Return appropriate result
	if len(writeResult.Rows) > 0 {
		if len(writeResult.Rows) == 1 {
			return writeResult.Rows[0], nil
		}
		return writeResult.Rows, nil
	}

	return map[string]interface{}{
		"id":       writeResult.LastID,
		"affected": writeResult.Affected,
	}, nil
}

// resolveFilterDocument resolves the values in a filter document against the
// message.
//
// The documentation writes one as `query_filter = { order_id = "input.order_id" }`,
// and the examples as `{ "_id" = ":id" }` — the two ways everything else in
// Mycel refers to something the message carries. Neither was resolved: the
// document went to the driver as written, so it matched documents whose field
// literally held the text "input.order_id", which is to say none.
//
// Operators and constants pass through: `{ status = "active" }` and
// `{ created_at = { "$gte" = "input.since" } }` both mean what they say.
func (h *FlowHandler) resolveFilterDocument(
	ctx context.Context,
	document map[string]interface{},
	input map[string]interface{},
) (map[string]interface{}, error) {
	// A read flow may have no transform block, and then nothing has built the
	// evaluator yet — without it every expression here would be left as the
	// text it is, and the filter would match documents holding that text.
	if err := h.ensureTransformer(); err != nil {
		return nil, err
	}

	out := make(map[string]interface{}, len(document))
	for key, val := range document {
		resolved, err := h.resolveFilterValue(ctx, key, val, input)
		if err != nil {
			return nil, err
		}
		out[key] = resolved
	}
	return out, nil
}

func (h *FlowHandler) resolveFilterValue(
	ctx context.Context,
	key string,
	val interface{},
	input map[string]interface{},
) (interface{}, error) {
	switch typed := val.(type) {
	case map[string]interface{}:
		return h.resolveFilterDocument(ctx, typed, input)

	case []interface{}:
		out := make([]interface{}, len(typed))
		for i, item := range typed {
			resolved, err := h.resolveFilterValue(ctx, key, item, input)
			if err != nil {
				return nil, err
			}
			out[i] = resolved
		}
		return out, nil

	case string:
		// ":name" is the path parameter of that name.
		if strings.HasPrefix(typed, ":") {
			if value, found := input[strings.TrimPrefix(typed, ":")]; found {
				return value, nil
			}
			return typed, nil
		}
		if h.Transformer == nil || !strings.Contains(typed, "input.") {
			return typed, nil
		}
		result, err := h.Transformer.EvaluateExpression(ctx, input, nil, typed)
		if err != nil {
			return nil, fmt.Errorf("query_filter %s: %w", key, err)
		}
		return result, nil
	}

	return val, nil
}

// headerValues turns evaluated header expressions into what goes on the wire.
//
// A header is text, so a number or a boolean is written out as one. A value
// that evaluated to null is not sent at all — neither as the word "null" nor
// as an empty header — since a header that says nothing is worse than none:
// the upstream would read an empty store code rather than fall back to its
// default.
func headerValues(evaluated map[string]interface{}) map[string]string {
	return connector.HeaderValues(evaluated)
}

// evaluateStepValues resolves the expressions in a step's params or body.
//
// A value that mentions the message or an earlier step is evaluated; anything
// else is the literal it looks like, so a constant stays a constant.
func (h *FlowHandler) evaluateStepValues(
	ctx context.Context,
	step *flow.StepConfig,
	what string,
	values map[string]interface{},
	input map[string]interface{},
	stepResults map[string]interface{},
) (map[string]interface{}, error) {
	out := make(map[string]interface{}, len(values))
	for key, val := range values {
		text, isText := val.(string)
		if !isText || h.Transformer == nil ||
			(!strings.Contains(text, "input.") && !strings.Contains(text, "step.")) {
			out[key] = val
			continue
		}
		result, err := h.Transformer.EvaluateExpressionWithSteps(ctx, input, stepResults, text)
		if err != nil {
			return nil, fmt.Errorf("step %s: failed to evaluate %s %s: %w", step.Name, what, key, err)
		}
		out[key] = result
	}
	return out, nil
}

// Operation represents a parsed HTTP operation from flow config.
type Operation struct {
	Method string
	Path   string
}

// IsRead reports whether the operation has read semantics. QUERY (RFC 10008)
// is a safe, idempotent method that carries its query in the request body —
// it shares GET's read path, response shaping, and caching behavior.
//
// HEAD and OPTIONS are safe methods too (RFC 9110 §9.2.1), and a flow may
// serve either: the editor offers both, and the router registers them like any
// other. Without them here they fell through to the write path and were
// dispatched as INSERT, so `operation = "HEAD /items"` — a plausible thing to
// write, and offered by completion — answered 500 to every request and would
// have written had the payload suited the table. Go's server drops the body of
// a HEAD response itself, which is the rest of what HEAD means.
func (o Operation) IsRead() bool {
	switch o.Method {
	case "GET", "QUERY", "HEAD", "OPTIONS":
		return true
	}
	return false
}

// destMethodIsQuery reports whether a flow destination targets the HTTP QUERY
// method, in either the split form (operation = "QUERY") or the combined form
// ("QUERY /path" in operation or target).
func destMethodIsQuery(to *flow.ToConfig) bool {
	if to == nil {
		return false
	}
	for _, s := range []string{to.GetOperation(), to.GetTarget()} {
		m := strings.ToUpper(strings.TrimSpace(s))
		if m == "QUERY" || strings.HasPrefix(m, "QUERY ") {
			return true
		}
	}
	return false
}

// parseOperation parses an operation string like "GET /users/:id" or "Query.users".
// isEventDrivenSource returns true for connector types that receive events
// and write to the destination (message queues, CDC, file watchers).
func isEventDrivenSource(sourceType string) bool {
	switch sourceType {
	case "mq", "mqtt", "cdc", "file", "websocket", "sse", "tcp", "webhook":
		return true
	}
	return false
}

func parseOperation(op string) Operation {
	// Check for GraphQL operation format: "Query.fieldName" or "Mutation.fieldName"
	if len(op) > 6 && (op[:6] == "Query." || (len(op) > 9 && op[:9] == "Mutation.")) {
		return parseGraphQLOperation(op)
	}

	// Split by first space for REST operations
	for i, c := range op {
		if c == ' ' {
			return Operation{
				Method: op[:i],
				Path:   op[i+1:],
			}
		}
	}
	// No space found, assume it's just the path
	return Operation{
		Method: "GET",
		Path:   op,
	}
}

// parseGraphQLOperation parses GraphQL operations like "Query.users" or "Mutation.createUser".
func parseGraphQLOperation(op string) Operation {
	// Query operations are read operations
	if len(op) > 6 && op[:6] == "Query." {
		return Operation{
			Method: "GET",
			Path:   op,
		}
	}

	// Mutation operations - determine method based on field name
	if len(op) > 9 && op[:9] == "Mutation." {
		fieldName := op[9:]
		lowerField := toLower(fieldName)

		// Create operations
		if hasPrefix(lowerField, "create") || hasPrefix(lowerField, "add") ||
			hasPrefix(lowerField, "insert") || hasPrefix(lowerField, "new") {
			return Operation{
				Method: "POST",
				Path:   op,
			}
		}

		// Update operations
		if hasPrefix(lowerField, "update") || hasPrefix(lowerField, "edit") ||
			hasPrefix(lowerField, "modify") || hasPrefix(lowerField, "set") {
			return Operation{
				Method: "PUT",
				Path:   op,
			}
		}

		// Delete operations
		if hasPrefix(lowerField, "delete") || hasPrefix(lowerField, "remove") ||
			hasPrefix(lowerField, "destroy") {
			return Operation{
				Method: "DELETE",
				Path:   op,
			}
		}

		// Default mutations to POST
		return Operation{
			Method: "POST",
			Path:   op,
		}
	}

	return Operation{
		Method: "GET",
		Path:   op,
	}
}

// toLower converts a string to lowercase without importing strings package.
func toLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 32
		}
	}
	return string(b)
}

// hasPrefix checks if s starts with prefix (case-insensitive already handled).
func hasPrefix(s, prefix string) bool {
	return len(s) >= len(prefix) && s[:len(prefix)] == prefix
}

// extractPathParams extracts parameter names from a path like "/users/:id".
// Returns a slice of parameter names without the colon prefix.
func extractPathParams(path string) []string {
	var params []string
	parts := splitPath(path)

	for _, part := range parts {
		if len(part) > 0 && part[0] == ':' {
			params = append(params, part[1:])
		}
	}

	return params
}

// splitPath splits a path into segments.
func splitPath(path string) []string {
	var parts []string
	start := 0

	for i := 0; i < len(path); i++ {
		if path[i] == '/' {
			if i > start {
				parts = append(parts, path[start:i])
			}
			start = i + 1
		}
	}

	if start < len(path) {
		parts = append(parts, path[start:])
	}

	return parts
}

// executeSteps executes intermediate connector calls and returns their results.
// Results are available as step.<name>.* in transform expressions.
func (h *FlowHandler) executeSteps(ctx context.Context, input map[string]interface{}) (map[string]interface{}, error) {
	if len(h.Config.Steps) == 0 {
		return make(map[string]interface{}), nil
	}

	// Announced, because a phase that runs without saying so cannot be traced
	// and cannot be stopped at. The stage was named in the trace package, given
	// a line by the debug adapter and offered as a breakpoint by the editor,
	// and nothing ever emitted it: a breakpoint on it waited forever, and a
	// trace of a flow with steps did not show them running.
	out, err := trace.RecordStage(ctx, trace.StageStep, "", input, func() (interface{}, error) {
		return h.executeStepsCore(ctx, input)
	})
	if err != nil {
		return nil, err
	}
	results, _ := out.(map[string]interface{})
	if results == nil {
		results = make(map[string]interface{})
	}
	return results, nil
}

// absorbStepError applies a step's on_error to a failure. It reports whether
// the failure was absorbed and, if it was, the value the step takes instead.
//
// skip and default turn a failure into a value and let the flow succeed, which
// is what they are for — optional enrichment — and is also why the failure
// has to be visible: it left no trace at all, so a step failing on every
// request (wrong credentials, an untrusted certificate, a malformed query) was
// indistinguishable from one that legitimately found nothing. The flow answered
// with empty fields and a fast, successful request log (#139).
func (h *FlowHandler) absorbStepError(ctx context.Context, step *flow.StepConfig, stage string, err error) (interface{}, bool) {
	switch {
	case step.OnError == "skip":
	case step.OnError == "default" && step.Default != nil:
	default:
		return nil, false
	}
	err = (&stepTiming{step: step, ctx: ctx}).explain(context.Background(), err)

	logger := h.Logger
	if logger == nil {
		logger = slog.Default()
	}
	flowName := ""
	if h.Config != nil {
		flowName = h.Config.Name
	}
	logger.WarnContext(ctx, "step failed; on_error let the flow continue",
		"flow", flowName,
		"step", step.Name,
		"connector", step.Connector,
		"on_error", step.OnError,
		"stage", stage,
		"error", err.Error())
	metrics.Default().RecordStepErrorAbsorbed(flowName, step.Name, step.Connector, step.OnError)

	return step.Default, true
}

func (h *FlowHandler) executeStepsCore(ctx context.Context, input map[string]interface{}) (_ map[string]interface{}, err error) {
	// A step's timeout (#149) bounds its call with a deadline on the context.
	// The failure that comes back is whatever the connector made of the
	// cancelled context; this says which step ran out of time and after how
	// long, on every way out of the loop.
	parentCtx := ctx
	var timing *stepTiming
	defer func() {
		if err != nil && timing != nil {
			err = timing.explain(parentCtx, err)
		}
	}()

	// Initialize CEL transformer if needed (for evaluating step params and conditions)
	if err := h.ensureTransformer(); err != nil {
		return nil, err
	}

	stepResults := make(map[string]interface{})

	// Analyze step dependencies for optimization (skip unused steps)
	neededSteps := h.analyzeNeededSteps(input)

	for _, step := range h.Config.Steps {
		timing = nil
		// Step optimization: skip steps whose output isn't requested
		if neededSteps != nil && !neededSteps[step.Name] {
			// Step not needed based on requested fields - skip it
			// Always set a value (nil if no default) so CEL expressions can check "step.X != null"
			if step.Default != nil {
				stepResults[step.Name] = step.Default
			} else {
				stepResults[step.Name] = nil
			}
			continue
		}
		// Evaluate the "when" condition if present
		if step.When != "" && h.Transformer != nil {
			// Build context with input and previous step results
			evalCtx := map[string]interface{}{
				"input": input,
				"step":  stepResults,
			}
			shouldExecute, err := h.Transformer.EvaluateCondition(ctx, evalCtx, step.When)
			if err != nil {
				// If condition evaluation fails, skip the step (or fail based on on_error)
				// Only skip absorbs a condition that cannot be evaluated, and
				// it leaves the step empty rather than at its default.
				if step.OnError == "skip" {
					h.absorbStepError(ctx, step, "failed to evaluate condition", err)
					stepResults[step.Name] = nil
					continue
				}
				return nil, fmt.Errorf("step %s: failed to evaluate condition: %w", step.Name, err)
			}
			if !shouldExecute {
				// Condition is false, skip this step
				// Always set a value (nil if no default) so CEL expressions can check "step.X != null"
				if step.Default != nil {
					stepResults[step.Name] = step.Default
				} else {
					stepResults[step.Name] = nil
				}
				continue
			}
		}

		// From here on the step's call runs under its timeout, if it has one.
		ctx, cancelStep := withStepTimeout(ctx, step)
		defer cancelStep()
		timing = &stepTiming{step: step, ctx: ctx}

		// A step that calls a flow rather than a connector (#147).
		if step.Flow != "" {
			value, err := h.runFlowStep(ctx, step, input, stepResults)
			if err != nil {
				if absorbed, ok := h.absorbStepError(ctx, step, "flow call failed", err); ok {
					stepResults[step.Name] = absorbed
					continue
				}
				return nil, fmt.Errorf("step %s: flow %s: %w", step.Name, step.Flow, err)
			}
			stepResults[step.Name] = value
			continue
		}

		// Get the connector for this step
		conn, err := h.Connectors.Use(step.Connector)
		if err != nil {
			if value, absorbed := h.absorbStepError(ctx, step, "connector not found", err); absorbed {
				stepResults[step.Name] = value
				continue
			}
			return nil, fmt.Errorf("step %s: connector not found: %w", step.Name, err)
		}

		// An aggregation pipeline (#190). Its params are all CEL and are
		// bound where the pipeline names them, so it is resolved here rather
		// than by the params rule below. Ending in $merge or $out, it writes
		// on the server and leaves the step with nothing.
		if step.GetPipeline() != nil {
			value, err := h.runPipelineStep(ctx, step, conn, input, stepResults)
			if err != nil {
				if absorbed, ok := h.absorbStepError(ctx, step, "pipeline failed", err); ok {
					stepResults[step.Name] = absorbed
					continue
				}
				return nil, fmt.Errorf("step %s: pipeline failed: %w", step.Name, err)
			}
			stepResults[step.Name] = value
			continue
		}

		// Build params by evaluating CEL expressions if needed
		params, err := h.evaluateStepValues(ctx, step, "param", step.GetParams(), input, stepResults)
		if err != nil {
			return nil, err
		}
		// And cel_params (#191), which are always expressions and keep the
		// type they evaluate to: a timestamp is bound as a time.
		params, err = h.mergeCELParams(ctx, "step "+step.Name, params, step.GetCELParams(), input, stepResults)
		if err != nil {
			return nil, err
		}

		// And the body the same way. It was passed through as written, so the
		// documented form — body = { items = "step.cart.items" } — sent that
		// text over the wire, and a step writing to a database stored the words
		// "input.name" in the column.
		body, err := h.evaluateStepValues(ctx, step, "body field", step.GetBody(), input, stepResults)
		if err != nil {
			return nil, err
		}

		// And the headers this request carries. They ride on the context,
		// scoped to this step: the connectors that speak HTTP send them over
		// their own, and the next step starts without them.
		headers, err := h.evaluateStepValues(ctx, step, "header", step.GetHeaders(), input, stepResults)
		if err != nil {
			return nil, err
		}
		ctx = connector.WithRequestHeaders(ctx, headerValues(headers))

		// Execute the step based on connector type and operation
		var result interface{}

		// Database query
		if step.GetQuery() != "" {
			if reader, ok := conn.(connector.Reader); ok {
				query := connector.Query{
					Target:    step.GetTarget(),
					Operation: "SELECT",
					RawSQL:    step.GetQuery(),
					Filters:   params,
				}
				readResult, err := meteredRead(ctx, reader, query)
				if err != nil {
					if value, absorbed := h.absorbStepError(ctx, step, "query failed", err); absorbed {
						stepResults[step.Name] = value
						continue
					}
					return nil, fmt.Errorf("step %s: query failed: %w", step.Name, err)
				}
				result = stepRows(step, readResult.Rows)
			}
		} else if step.GetOperation() != "" {
			// HTTP/REST or other operation-based connector
			if caller, ok := conn.(Caller); ok {
				// For Caller interface (TCP, HTTP client, gRPC)
				callParams := params
				if len(body) > 0 {
					callParams = body
				}
				callResult, err := meteredCall(ctx, caller, step.GetOperation(), callParams)
				if err != nil {
					if value, absorbed := h.absorbStepError(ctx, step, "call failed", err); absorbed {
						stepResults[step.Name] = value
						continue
					}
					return nil, fmt.Errorf("step %s: call failed: %w", step.Name, err)
				}
				result = callResult
			} else if reader, ok := conn.(connector.Reader); ok && !connector.IsWriteOperation(step.GetOperation()) {
				// For Reader interface (database SELECT).
				//
				// Which ability to use is decided by the operation, not by
				// which interface the connector happens to satisfy first: a
				// database satisfies both, so a step naming INSERT came down
				// here and the branch below was unreachable. A step could not
				// write, and did not say so — the insert quietly became a
				// select, and the id a later step wanted was never there.
				query := connector.Query{
					Target:    step.GetTarget(),
					Operation: step.GetOperation(),
					Filters:   params,
				}
				// A connector whose query is a document (Elasticsearch)
				// takes the body as it. It was evaluated above for the
				// connectors that send it, which is not what a search
				// needs: there it was dropped, and the search ran without
				// its query — every document in the index (#191).
				if len(step.GetBody()) > 0 && readsBody(conn) {
					rawQuery, err := h.resolveQueryBody(ctx, "step "+step.Name, step.GetBody(), params, input, stepResults)
					if err != nil {
						return nil, err
					}
					query.RawQuery = rawQuery
				}
				readResult, err := meteredRead(ctx, reader, query)
				if err != nil {
					if value, absorbed := h.absorbStepError(ctx, step, "read failed", err); absorbed {
						stepResults[step.Name] = value
						continue
					}
					return nil, fmt.Errorf("step %s: read failed: %w", step.Name, err)
				}
				result = stepRows(step, readResult.Rows)
			} else if writer, ok := conn.(connector.Writer); ok {
				// For Writer interface (INSERT, UPDATE, DELETE)
				data := &connector.Data{
					Target:    step.GetTarget(),
					Operation: step.GetOperation(),
					Payload:   flow.WrapPayload(body, step.Envelope),
					Filters:   params,
				}
				writeResult, err := meteredWrite(ctx, writer, data)
				if err != nil {
					if value, absorbed := h.absorbStepError(ctx, step, "write failed", err); absorbed {
						stepResults[step.Name] = value
						continue
					}
					return nil, fmt.Errorf("step %s: write failed: %w", step.Name, err)
				}
				if len(writeResult.Rows) > 0 {
					result = writeResult.Rows
				} else {
					result = map[string]interface{}{
						"affected": writeResult.Affected,
						"id":       writeResult.LastID,
					}
				}
			}
		} else if step.GetTarget() != "" {
			// Simple target-based read
			if reader, ok := conn.(connector.Reader); ok {
				query := connector.Query{
					Target:    step.GetTarget(),
					Operation: "SELECT",
					Filters:   params,
				}
				readResult, err := meteredRead(ctx, reader, query)
				if err != nil {
					if value, absorbed := h.absorbStepError(ctx, step, "read failed", err); absorbed {
						stepResults[step.Name] = value
						continue
					}
					return nil, fmt.Errorf("step %s: read failed: %w", step.Name, err)
				}
				if len(readResult.Rows) == 1 {
					result = readResult.Rows[0]
				} else {
					result = readResult.Rows
				}
			}
		}

		stepResults[step.Name] = result
	}

	return stepResults, nil
}

// stepRows is what a step read leaves behind for the steps after it.
//
// One row is that row, so `step.user.name` reads a field. Several are the list.
// None used to be the empty list, which is where this went wrong: every later
// reference to `step.user.name` then indexed a list with a string, and CEL says
// so in those words — "unsupported index type 'string' in list" — naming
// neither the step nor the fact that its query matched nothing. A lookup that
// finds no row is a common thing for a flow to have to handle, and it read like
// a bug in the expression.
//
// So nothing found is nothing, and a step that declares a `default` gets it,
// which is what a default is for.
func stepRows(step *flow.StepConfig, rows []map[string]interface{}) interface{} {
	switch {
	case len(rows) == 1:
		return rows[0]
	case len(rows) == 0:
		if step.Default != nil {
			return step.Default
		}
		return nil
	default:
		return rows
	}
}

// analyzeNeededSteps determines which steps are needed based on requested fields.
// Returns nil if no optimization is possible (execute all steps).
// Returns a map of step names to whether they should be executed.
func (h *FlowHandler) analyzeNeededSteps(input map[string]interface{}) map[string]bool {
	// Check if requested fields info is available
	requestedFields, ok := input["__requested_top_fields"].([]string)
	if !ok || len(requestedFields) == 0 {
		// No field info - execute all steps (no optimization)
		return nil
	}

	// Get transform expressions
	var transformExprs map[string]string
	if h.Config.Transform != nil && len(h.Config.Transform.Mappings) > 0 {
		transformExprs = optimizer.ExtractTransformExpressions(h.Config.Transform.Mappings)
	}

	if len(transformExprs) == 0 {
		// No transform mappings - execute all steps
		return nil
	}

	// Create step optimizer and analyze dependencies
	stepOptimizer := optimizer.NewStepOptimizer(h.Config.Steps, transformExprs, requestedFields)
	return stepOptimizer.AnalyzeDependencies()
}

// executeEnrichments fetches data from external connectors for enrichment.
// Returns a map of enrichment names to their fetched data.
func (h *FlowHandler) executeEnrichments(ctx context.Context, input map[string]interface{}, enrichments []*flow.EnrichConfig) (map[string]interface{}, error) {
	if len(enrichments) == 0 {
		return make(map[string]interface{}), nil
	}

	out, err := trace.RecordStage(ctx, trace.StageEnrich, "", input, func() (interface{}, error) {
		return h.executeEnrichmentsCore(ctx, input, enrichments)
	})
	if err != nil {
		return nil, err
	}
	enrichedOut, _ := out.(map[string]interface{})
	if enrichedOut == nil {
		enrichedOut = make(map[string]interface{})
	}
	return enrichedOut, nil
}

func (h *FlowHandler) executeEnrichmentsCore(ctx context.Context, input map[string]interface{}, enrichments []*flow.EnrichConfig) (map[string]interface{}, error) {

	enriched := make(map[string]interface{})

	for _, enrich := range enrichments {
		// Get the connector for this enrichment
		conn, err := h.Connectors.Use(enrich.Connector)
		if err != nil {
			return nil, fmt.Errorf("enrich %s: %w", enrich.Name, err)
		}

		// Build params by evaluating CEL expressions
		params := make(map[string]interface{})
		if h.Transformer != nil && len(enrich.Params) > 0 {
			for key, expr := range enrich.Params {
				// Evaluate the param expression using CEL
				result, err := h.Transformer.EvaluateExpression(ctx, input, nil, expr)
				if err != nil {
					return nil, fmt.Errorf("enrich %s: failed to evaluate param %s: %w", enrich.Name, key, err)
				}
				params[key] = result
			}
		} else {
			// Simple param copy without CEL evaluation
			for key, val := range enrich.Params {
				params[key] = val
			}
		}

		// The headers this lookup carries, evaluated like its params and
		// handed to the connector on the context.
		if declared := enrich.GetHeaders(); len(declared) > 0 {
			headers := make(map[string]interface{}, len(declared))
			for name, value := range declared {
				text, isText := value.(string)
				if !isText || h.Transformer == nil || !strings.Contains(text, "input.") {
					headers[name] = value
					continue
				}
				evaluated, err := h.Transformer.EvaluateExpression(ctx, input, nil, text)
				if err != nil {
					return nil, fmt.Errorf("enrich %s: failed to evaluate header %s: %w", enrich.Name, name, err)
				}
				headers[name] = evaluated
			}
			ctx = connector.WithRequestHeaders(ctx, headerValues(headers))
		}

		// Execute the enrichment based on connector capabilities
		var result interface{}

		// A call before a read, where the connector can do both.
		//
		// An enrichment asks a service a question — it has params, not filters
		// — and the read path flattens the answer: a GraphQL field holding a
		// list of one came back as the object, and the same field holding two
		// came back as the list, so a gateway forwarding it answered a
		// different shape depending on how many rows existed upstream. The
		// call path hands back what the service actually said.
		if caller, ok := conn.(Caller); ok {
			callResult, err := meteredCall(ctx, caller, enrich.GetOperation(), params)
			if err != nil {
				return nil, fmt.Errorf("enrich %s: call failed: %w", enrich.Name, err)
			}
			result = callResult
		} else if reader, ok := conn.(connector.Reader); ok {
			query := connector.Query{
				Target:    enrich.GetOperation(),
				Operation: "SELECT",
				Filters:   params,
			}
			readResult, err := meteredRead(ctx, reader, query)
			if err != nil {
				return nil, fmt.Errorf("enrich %s: read failed: %w", enrich.Name, err)
			}
			// Return single row if only one result, otherwise return all
			if len(readResult.Rows) == 1 {
				result = readResult.Rows[0]
			} else {
				result = readResult.Rows
			}
		} else {
			return nil, fmt.Errorf("enrich %s: connector %s does not support read or call operations", enrich.Name, enrich.Connector)
		}

		enriched[enrich.Name] = result
	}

	return enriched, nil
}

// applyTransforms applies configured transformations to the input data.
// stepResultsKey carries what a flow's steps gathered to whoever shapes its
// answer.
type stepResultsKey struct{}

// withStepResults returns a context carrying what the steps produced.
func withStepResults(ctx context.Context, results map[string]interface{}) context.Context {
	if len(results) == 0 {
		return ctx
	}
	return context.WithValue(ctx, stepResultsKey{}, results)
}

// stepResultsFrom returns what the flow's steps gathered, or nothing.
func stepResultsFrom(ctx context.Context) map[string]interface{} {
	results, _ := ctx.Value(stepResultsKey{}).(map[string]interface{})
	return results
}

// applyResponseTransform applies response transformation rules to the result.
// Available variables: input (original request), output (destination result).
func (h *FlowHandler) applyResponseTransform(ctx context.Context, input map[string]interface{}, result interface{}) (interface{}, error) {
	// Initialize CEL transformer if needed
	if err := h.ensureTransformer(); err != nil {
		return nil, err
	}

	// Build rules from response config
	rules := transform.RulesFromMappings(h.Config.Response, h.Config.ResponseOrder)

	// Build context: input = original request, output = destination result
	output := make(map[string]interface{})
	switch v := result.(type) {
	case map[string]interface{}:
		output = v
	case []interface{}:
		// For array results, make the array available as output.items
		output["items"] = v
	}

	transformed, err := h.Transformer.TransformResponseWithSteps(ctx, input, output, stepResultsFrom(ctx), rules)
	if err != nil {
		return nil, err
	}

	return transformed, nil
}

// applyTransforms applies the flow transform (and its steps/enrichments) and
// returns the resulting payload. It is the common path for to-writes.
// transformRules is everything the flow's transform block applies, in order.
//
// A named transform supplies the base mappings and the inline block layers
// over it: a field declared in both takes the inline expression but keeps the
// named block's position, so the fields below it see the same `output` either
// way. Every path that applies a transform asks here, so a block that is only
// `use = "transform.x"` means the same thing whether or not the flow has
// steps — it used to be honoured by one path and ignored by the other.
func (h *FlowHandler) transformRules() ([]transform.Rule, error) {
	if h.Config.Transform == nil {
		return nil, nil
	}

	mappings := h.Config.Transform.Mappings
	order := h.Config.Transform.Order

	if h.Config.Transform.Use != "" {
		named, ok := h.NamedTransforms[h.Config.Transform.Use]
		if !ok {
			return nil, fmt.Errorf("named transform not found: %s", h.Config.Transform.Use)
		}
		merged := make(map[string]string, len(named.Mappings)+len(mappings))
		for target, expr := range named.Mappings {
			merged[target] = expr
		}
		for target, expr := range mappings {
			merged[target] = expr
		}
		mappings = merged
		order = transform.MergeOrder(named.Order, order)
	}

	return transform.RulesFromMappings(mappings, order), nil
}

func (h *FlowHandler) applyTransforms(ctx context.Context, input map[string]interface{}) (map[string]interface{}, error) {
	payload, _, err := h.applyTransformsWithSteps(ctx, input)
	return payload, err
}

// applyTransformsWithSteps is applyTransforms plus the intermediate step
// results, which the transaction executor exposes in its CEL scope as `step`.
// Steps run exactly once here (they are side-effecting), so this is the single
// place that both the payload and the step results are produced.
func (h *FlowHandler) applyTransformsWithSteps(ctx context.Context, input map[string]interface{}) (map[string]interface{}, map[string]interface{}, error) {
	// No transform configured and no steps - return input as-is
	if h.Config.Transform == nil && len(h.Config.Enrichments) == 0 && len(h.Config.Steps) == 0 {
		return input, nil, nil
	}

	// Span the transform+steps stage (steps run here exactly once). Granular
	// per-step / per-rule spans are a future refinement; this captures the
	// stage as a whole so it shows up between the flow span and the write.
	ctx, span := tracing.StartSpan(ctx, "transform")
	defer span.End()

	// Initialize CEL transformer if needed (thread-safe for concurrent async flows)
	h.transformerOnce.Do(func() {
		celOptions := transform.CreateWASMFunctionOptions(h.FunctionsRegistry)
		h.Transformer, h.transformerErr = transform.NewCELTransformerWithOptions(celOptions...)
	})
	if h.transformerErr != nil {
		return nil, nil, fmt.Errorf("failed to create CEL transformer: %w", h.transformerErr)
	}

	// Execute steps first (their results are available in transforms)
	stepResults, err := h.executeSteps(ctx, input)
	if err != nil {
		return nil, nil, fmt.Errorf("step execution failed: %w", err)
	}
	// Carried forward for the `after` block, which runs once this handler has
	// returned and cannot otherwise see what a step found.
	flow.StepResultsFromContext(ctx).Set(stepResults)

	// Collect all enrichments (flow-level + transform-level)
	var allEnrichments []*flow.EnrichConfig
	allEnrichments = append(allEnrichments, h.Config.Enrichments...)

	// Add enrichments from named transform if using one
	if h.Config.Transform != nil && h.Config.Transform.Use != "" {
		named, ok := h.NamedTransforms[h.Config.Transform.Use]
		if ok && len(named.Enrichments) > 0 {
			// Convert transform.EnrichConfig to flow.EnrichConfig
			for _, e := range named.Enrichments {
				params := map[string]interface{}{"operation": e.Operation}
				if len(e.Headers) > 0 {
					headers := make(map[string]interface{}, len(e.Headers))
					for name, value := range e.Headers {
						headers[name] = value
					}
					params["headers"] = headers
				}
				allEnrichments = append(allEnrichments, &flow.EnrichConfig{
					Name:            e.Name,
					Connector:       e.Connector,
					Params:          e.Params,
					ConnectorParams: params,
				})
			}
		}
	}

	// Add inline enrichments from transform block
	if h.Config.Transform != nil {
		allEnrichments = append(allEnrichments, h.Config.Transform.Enrichments...)
	}

	// Execute enrichments
	enriched, err := h.executeEnrichments(ctx, input, allEnrichments)
	if err != nil {
		return nil, nil, fmt.Errorf("enrichment failed: %w", err)
	}

	// No transform configured, just return input (steps and enrichments were for side effects)
	if h.Config.Transform == nil {
		return input, stepResults, nil
	}

	rules, err := h.transformRules()
	if err != nil {
		return nil, nil, err
	}

	// No rules to apply
	if len(rules) == 0 {
		return input, stepResults, nil
	}

	// Apply transforms using CEL with enriched data and step results
	transformResult, transformErr := trace.RecordStage(ctx, trace.StageTransform, "", input, func() (interface{}, error) {
		return h.Transformer.TransformWithSteps(ctx, input, enriched, stepResults, rules)
	})
	if transformErr != nil {
		return nil, nil, transformErr
	}
	if m, ok := transformResult.(map[string]interface{}); ok {
		// Capture for downstream consumers (coordinate.signal.emit needs
		// `output.*` post-success).
		if slot := flow.TransformOutputFromContext(ctx); slot != nil {
			slot.Set(m)
		}
		return m, stepResults, nil
	}
	return nil, nil, fmt.Errorf("transform returned unexpected type")
}

// resolveValidatorRefs adds custom validator constraints to fields that reference
// a registered validator (regex/CEL/WASM) via the `validator` attribute.
// Safe to call multiple times — skips fields that already have the constraint.
func (h *FlowHandler) resolveValidatorRefs(schema *validate.TypeSchema) {
	if h.ValidatorRegistry == nil {
		return
	}
	// A type schema is shared by every flow that names it, and this appends
	// to its fields; concurrent requests did it at once. Every validation
	// calls this first, so the lock also orders the reads that follow.
	validatorRefsMu.Lock()
	defer validatorRefsMu.Unlock()
	h.resolveValidatorRefsLocked(schema, map[*validate.TypeSchema]bool{})
}

// resolveValidatorRefsLocked resolves the references of a type and of every
// declared type its fields name, directly or as list elements: validation
// checks those too.
func (h *FlowHandler) resolveValidatorRefsLocked(schema *validate.TypeSchema, seen map[*validate.TypeSchema]bool) {
	if schema == nil || seen[schema] {
		return
	}
	seen[schema] = true
	for _, field := range schema.Fields {
		h.resolveValidatorRefsLocked(h.Types[field.Type], seen)
		h.resolveValidatorRefsLocked(h.Types[field.Items], seen)
	}
	for i := range schema.Fields {
		field := &schema.Fields[i]
		if field.ValidatorRef == "" {
			continue
		}
		// Skip if already resolved
		alreadyResolved := false
		for _, c := range field.Constraints {
			if c.Name() == "custom:"+field.ValidatorRef {
				alreadyResolved = true
				break
			}
		}
		if alreadyResolved {
			continue
		}
		v, ok := h.ValidatorRegistry.Get(field.ValidatorRef)
		if !ok {
			continue
		}
		validatorFn := v // capture for closure
		field.Constraints = append(field.Constraints, &validate.CustomValidatorConstraint{
			ValidatorName: field.ValidatorRef,
			ValidateFn:    validatorFn.Validate,
		})
	}
}

// validateInput validates input data against the configured input type schema.
func (h *FlowHandler) validateInput(ctx context.Context, input map[string]interface{}) error {
	// Skip if no validation configured
	if h.Config.Validate == nil || h.Config.Validate.Input == "" {
		return nil
	}

	// Get the type schema
	schema, ok := h.Types[h.Config.Validate.Input]
	if !ok {
		return fmt.Errorf("type schema not found: %s", h.Config.Validate.Input)
	}

	h.ensureValidator()

	// Resolve custom validator references on fields
	h.resolveValidatorRefs(schema)

	// Validate
	result := h.Validator.Validate(ctx, input, schema)
	if !result.Valid {
		// Build error message from all validation errors
		if len(result.Errors) > 0 {
			return &ValidationError{Errors: result.Errors}
		}
		return fmt.Errorf("validation failed")
	}

	return nil
}

// validateOutput validates output data against the configured output type schema.
func (h *FlowHandler) validateOutput(ctx context.Context, output map[string]interface{}) error {
	// Skip if no validation configured
	if h.Config.Validate == nil || h.Config.Validate.Output == "" {
		return nil
	}

	// Get the type schema
	schema, ok := h.Types[h.Config.Validate.Output]
	if !ok {
		return fmt.Errorf("output type schema not found: %s", h.Config.Validate.Output)
	}

	h.ensureValidator()

	// Resolve custom validator references on fields
	h.resolveValidatorRefs(schema)

	// Validate
	result := h.Validator.Validate(ctx, output, schema)
	if !result.Valid {
		if len(result.Errors) > 0 {
			return &OutputValidationError{Errors: result.Errors}
		}
		return fmt.Errorf("output validation failed")
	}

	return nil
}

// OutputValidationError reports that the service's own answer failed the
// contract its `validate` block names for the output.
//
// It is deliberately not a ValidationError. The two read alike — the same
// checker, the same field messages — but they say opposite things about who
// erred, and the whole of what a caller is told follows from that: an input
// failure is the caller's to fix and is quoted back to it, while an answer
// that broke its own contract is ours, and its text names the fields of an
// internal record.
//
// Sharing one type meant a flow whose output was wrong answered 400 — telling
// a caller its request was at fault when no request could have satisfied it,
// and telling it not to retry something a retry might well have fixed.
type OutputValidationError struct {
	Errors []validate.Error
}

func (e *OutputValidationError) Error() string {
	if len(e.Errors) == 0 {
		return "output validation failed"
	}
	return "output " + e.Errors[0].Error()
}

// ValidationError represents validation failures.
type ValidationError struct {
	Errors []validate.Error
}

func (e *ValidationError) Error() string {
	if len(e.Errors) == 0 {
		return "validation failed"
	}
	return e.Errors[0].Error()
}

// ValidationFields reports the fields that failed, which is what lets an
// aspect recognise a rejected payload. The aspect executor cannot import this
// package — this one imports it — so the two agree through the interface in
// pkg/errors rather than through this type.
func (e *ValidationError) ValidationFields() []string {
	fields := make([]string, 0, len(e.Errors))
	for _, err := range e.Errors {
		fields = append(fields, err.Error())
	}
	return fields
}

// Caller is implemented by connectors that can make RPC-style calls.
// This is used for enrichments with TCP, HTTP client, gRPC, etc.
type Caller interface {
	// Call invokes an operation on the connector with the given parameters.
	Call(ctx context.Context, operation string, params map[string]interface{}) (interface{}, error)
}

// ===== State Machine Methods =====

// executeStateTransition evaluates CEL expressions for the state_transition block
// and dispatches to the state machine engine.
func (h *FlowHandler) executeStateTransition(ctx context.Context, input map[string]interface{}) (interface{}, error) {
	st := h.Config.StateTransition

	// Initialize transformer if needed
	if err := h.ensureTransformer(); err != nil {
		return nil, err
	}

	// Evaluate ID expression
	entityID, err := h.Transformer.EvaluateExpression(ctx, input, nil, st.ID)
	if err != nil {
		return nil, fmt.Errorf("state_transition id evaluation error: %w", err)
	}
	idStr, ok := entityID.(string)
	if !ok {
		idStr = fmt.Sprintf("%v", entityID)
	}

	// Evaluate event expression
	eventVal, err := h.Transformer.EvaluateExpression(ctx, input, nil, st.Event)
	if err != nil {
		return nil, fmt.Errorf("state_transition event evaluation error: %w", err)
	}
	eventStr, ok := eventVal.(string)
	if !ok {
		return nil, fmt.Errorf("state_transition event must be a string, got %T", eventVal)
	}

	// Evaluate data expression (optional)
	var data map[string]interface{}
	if st.Data != "" {
		dataVal, err := h.Transformer.EvaluateExpression(ctx, input, nil, st.Data)
		if err == nil {
			if m, ok := dataVal.(map[string]interface{}); ok {
				data = m
			}
		}
	}
	// If no data expression or evaluation failed, use input as data
	if data == nil {
		data = input
	}

	// Where the entity lives. The block can name it; otherwise the flow's own
	// destination is used, which is where the row is read from and written to
	// anyway. With neither, the engine falls back to trying every connector —
	// which is how a state ended up published to a message queue that accepted
	// the write while the row it was meant for went untouched.
	connectorName := st.Connector
	if connectorName == "" && h.Config.To != nil {
		connectorName = h.Config.To.Connector
	}

	return h.StateMachineEngine.TransitionOn(ctx, connectorName, st.Machine, st.Entity, idStr, eventStr, data)
}

// ===== Cache Helper Methods =====

// hasCacheConfig returns true if the flow has cache configuration.
// toTarget returns the destination target string, or empty string for echo flows.
func (h *FlowHandler) toTarget() string {
	if h.Config.To != nil {
		return h.Config.To.GetTarget()
	}
	return ""
}

func (h *FlowHandler) hasCacheConfig() bool {
	if h.Config.Cache == nil {
		return false
	}
	// Must have either storage or use reference
	return h.Config.Cache.Storage != "" || h.Config.Cache.Use != ""
}

// cacheKey is the key this request is cached under.
//
// A `key_from` is evaluated as CEL against the message and has to yield a
// non-empty string: the alternative is caching under an empty key or under
// Go's rendering of a list, and reporting success. A `key` template, or
// none, goes through buildCacheKey as before. The named cache's prefix goes
// in front either way.
func (h *FlowHandler) cacheKey(ctx context.Context, input map[string]interface{}) (string, error) {
	if h.Config.Cache == nil || h.Config.Cache.KeyFrom == "" {
		return h.buildCacheKey(input), nil
	}
	if err := h.ensureTransformer(); err != nil {
		return "", fmt.Errorf("flow %s: cache key_from: %w", h.Config.Name, err)
	}
	value, err := h.Transformer.EvaluateExpression(ctx, input, nil, h.Config.Cache.KeyFrom)
	if err != nil {
		return "", fmt.Errorf("flow %s: cache key_from: %w", h.Config.Name, err)
	}
	key, isText := value.(string)
	if !isText || key == "" {
		return "", fmt.Errorf("flow %s: cache key_from must evaluate to a non-empty string, got %T (%v)",
			h.Config.Name, value, value)
	}

	prefix := ""
	if h.Config.Cache.Use != "" {
		if named, ok := h.NamedCaches[h.Config.Cache.Use]; ok {
			prefix = named.Prefix
		}
	}
	return withCachePrefix(prefix, key), nil
}

// buildCacheKey builds the cache key by interpolating variables from input.
// Supports ${input.params.id}, ${input.query.page}, ${input.data.field}, etc.
func (h *FlowHandler) buildCacheKey(input map[string]interface{}) string {
	if h.Config.Cache == nil {
		return ""
	}

	// Get key template from cache config or named cache
	keyTemplate := h.Config.Cache.Key
	if keyTemplate == "" && h.Config.Cache.Use != "" {
		// If using named cache, build default key from flow name
		if _, ok := h.NamedCaches[h.Config.Cache.Use]; ok {
			keyTemplate = h.Config.Name
		}
	}

	// A named cache's prefix goes on whatever key is used, which is what a
	// prefix is: the namespace shared by everything in that cache. It used to
	// apply only when the flow wrote no key of its own, so two flows sharing a
	// named cache with keys of their own shared its keyspace as well — and
	// prefixing is exactly what keeps them apart. The field's own comment, the
	// documentation and the name all said "prepended to all cache keys".
	prefix := ""
	if h.Config.Cache.Use != "" {
		if named, ok := h.NamedCaches[h.Config.Cache.Use]; ok {
			prefix = named.Prefix
		}
	}

	if keyTemplate == "" {
		// Default key format: flow_name:param1=val1:param2=val2
		//
		// Sorted, because ranging over the map produced a different key on
		// every call for the same input: the entry was written under one key
		// and looked up under another, so a flow with `cache {}` and no
		// explicit key never got a hit while still paying to store — and left
		// one entry per iteration order behind in the cache.
		//
		// The selection a GraphQL resolver adds is not part of it: it used to
		// be rendered in, in Go syntax (`__requested_fields=[name]`), which
		// kept a narrow answer from a wide request only by making the key one
		// nobody could write in an invalidation. The selection is accounted
		// for by the entry instead (cache.Selection, #146).
		//
		// The request's headers are not part of it either. They were, so two
		// clients sending a different User-Agent never shared an entry, an
		// invalidation by the flow's name and parameters missed it, and the
		// caller's Authorization ended up in the key's name in Redis.
		names := make([]string, 0, len(input))
		for k := range input {
			if isInternalField(k) || k == "headers" {
				continue
			}
			names = append(names, k)
		}
		sort.Strings(names)

		keyTemplate = h.Config.Name
		for _, k := range names {
			keyTemplate += fmt.Sprintf(":%s=%v", k, input[k])
		}
		return withCachePrefix(prefix, keyTemplate)
	}

	// Interpolate variables in key template
	return withCachePrefix(prefix, h.interpolateKey(keyTemplate, input))
}

// withCachePrefix puts a named cache's prefix in front of a key.
func withCachePrefix(prefix, key string) string {
	if prefix == "" || key == "" {
		return key
	}
	return prefix + ":" + key
}

// interpolateKey replaces ${input.xxx} placeholders with actual values.
func (h *FlowHandler) interpolateKey(template string, input map[string]interface{}) string {
	result := template

	// Find and replace all ${...} patterns
	for {
		start := strings.Index(result, "${")
		if start == -1 {
			break
		}
		end := strings.Index(result[start:], "}")
		if end == -1 {
			break
		}
		end += start

		placeholder := result[start : end+1]
		path := result[start+2 : end] // Remove ${ and }

		value := h.resolveInputPath(path, input)
		// A key is a string. Aiming a template at a list or a map renders Go's
		// own syntax into it — `url-rewrite-[a b c]` — and then deletes that,
		// reporting success. It is the same shape as the query-string %v fixed
		// in 3.2.2, and here there is a right answer to point at.
		switch value.(type) {
		case nil, string, bool,
			int, int8, int16, int32, int64,
			uint, uint8, uint16, uint32, uint64,
			float32, float64:
		default:
			slog.Warn("cache key template resolved to a non-scalar; the key will contain Go syntax",
				"flow", h.Config.Name,
				"template", template,
				"path", path,
				"type", fmt.Sprintf("%T", value),
				"hint", "for a set of keys whose size depends on the data, use keys_from / patterns_from")
		}
		result = strings.Replace(result, placeholder, fmt.Sprintf("%v", value), 1)
	}

	return result
}

// resolveInputPath resolves a path like "input.params.id" from the input map.
func (h *FlowHandler) resolveInputPath(path string, input map[string]interface{}) interface{} {
	// Remove "input." prefix if present
	path = strings.TrimPrefix(path, "input.")

	// Handle nested paths like "params.id" or "query.page"
	parts := strings.Split(path, ".")
	var current interface{} = input

	for _, part := range parts {
		switch v := current.(type) {
		case map[string]interface{}:
			current = v[part]
		case map[string]string:
			current = v[part]
		default:
			return ""
		}
		if current == nil {
			return ""
		}
	}

	return current
}

// checkCache attempts to retrieve a value from the cache.
func (h *FlowHandler) checkCache(ctx context.Context, key string) (interface{}, bool, error) {
	return h.checkCacheFor(ctx, key, "")
}

// checkCacheFor looks key up as a request with this selection sees it: a
// GraphQL request gets the answer computed for what it selected, never one
// computed for a narrower selection (#146). See cache.Selection.
func (h *FlowHandler) checkCacheFor(ctx context.Context, key, selection string) (interface{}, bool, error) {
	cacheConn := h.getCacheConnector()
	if cacheConn == nil {
		return nil, false, nil
	}

	data, found, err := cache.GetFor(ctx, cacheConn, key, selection)
	if err != nil || !found {
		// A cache error is a miss as far as the flow is concerned: it falls
		// through and does the work. Counting it as one keeps the hit rate
		// honest about how often the cache actually saved a round trip.
		metrics.Default().RecordCacheMiss(h.cacheMetricName())
		return nil, false, err
	}

	result, err := h.decodeCached(data)
	if err != nil {
		// The entry was there and could not be used. That is neither a hit —
		// the flow is about to do the work — nor a miss the cache could fix by
		// being warmer, so it gets its own counter. Counting it as a hit, which
		// is what happened before, overstated the hit rate in exactly the case
		// where something was wrong.
		//
		// And it was silent: checkCache returned the error and the one call
		// site dropped it, so from outside, "the key was not there" and "the
		// key was there and I could not read it" were the same event. The
		// second is the one worth knowing about — it means a corrupt entry, or
		// a key written by something that does not encode the way this flow
		// does. The key is named because that is what makes it actionable, and
		// only the key: the value is what may not be ours to log.
		metrics.Default().RecordCacheDecodeError(h.cacheMetricName())
		slog.WarnContext(ctx, "cache entry could not be decoded; treating as a miss and doing the work",
			"flow", h.Config.Name,
			"cache", h.cacheMetricName(),
			"key", key,
			"bytes", len(data),
			"error", err)
		return nil, false, err
	}

	metrics.Default().RecordCacheHit(h.cacheMetricName())
	return result, true, nil
}

// decodeCached turns stored bytes back into a value, under whatever encoding
// the flow declared.
func (h *FlowHandler) decodeCached(data []byte) (interface{}, error) {
	return flow.DecodeCacheValue(data, h.cacheEncoding())
}

// cacheEncoding resolves the wire format for this flow's entries. A flow that
// declares its own wins; otherwise a named cache it references supplies one;
// otherwise it is plain JSON, which is what every cache did before the
// attribute existed.
//
// Resolved the same way ttl and prefix are, and for the same reason: the
// format belongs to the namespace, so a flow taking the namespace from a named
// cache should take the format with it.
func (h *FlowHandler) cacheEncoding() []string {
	if h.Config.Cache == nil {
		return nil
	}
	if len(h.Config.Cache.Encoding) > 0 {
		return h.Config.Cache.Encoding
	}
	if h.Config.Cache.Use != "" {
		if named, ok := h.NamedCaches[h.Config.Cache.Use]; ok && len(named.Encoding) > 0 {
			return named.Encoding
		}
	}
	return nil
}

// storeInCache stores a value in the cache with configured TTL.
func (h *FlowHandler) storeInCache(ctx context.Context, key string, value interface{}) error {
	return h.storeInCacheFor(ctx, key, "", value)
}

// storeInCacheFor stores value as the answer computed for this selection.
func (h *FlowHandler) storeInCacheFor(ctx context.Context, key, selection string, value interface{}) error {
	cacheConn := h.getCacheConnector()
	if cacheConn == nil {
		return nil
	}

	data, err := flow.EncodeCacheValue(value, h.cacheEncoding())
	if err != nil {
		return err
	}

	// Get TTL
	ttl := h.getCacheTTL()

	return cache.SetFor(ctx, cacheConn, key, selection, data, ttl)
}

// cacheMetricName labels the cache metrics. It is the configured storage name
// where there is one, falling back to the flow name — both bounded, unlike the
// cache key, which is evaluated per message.
func (h *FlowHandler) cacheMetricName() string {
	if h.Config.Cache != nil {
		if h.Config.Cache.Storage != "" {
			return h.Config.Cache.Storage
		}
		if h.Config.Cache.Use != "" {
			if named, ok := h.NamedCaches[h.Config.Cache.Use]; ok && named.Storage != "" {
				return named.Storage
			}
		}
	}
	return h.Config.Name
}

// getCacheConnector returns the cache connector for this flow.
func (h *FlowHandler) getCacheConnector() cache.Cache {
	// Resolved once and kept, so concurrent requests take the lock.
	h.transformerMu.Lock()
	defer h.transformerMu.Unlock()

	// If already resolved, return it
	if h.CacheConnector != nil {
		return h.CacheConnector
	}

	if h.Config.Cache == nil {
		return nil
	}

	// Get storage name (from cache.storage or from named cache)
	storageName := h.Config.Cache.Storage
	if storageName == "" && h.Config.Cache.Use != "" {
		if named, ok := h.NamedCaches[h.Config.Cache.Use]; ok {
			storageName = named.Storage
		}
	}

	if storageName == "" || h.Connectors == nil {
		return nil
	}

	// Get connector from registry
	conn, err := h.Connectors.Get(storageName)
	if err != nil {
		return nil
	}

	// Cast to cache interface
	h.CacheConnector = cache.GetCache(conn)
	return h.CacheConnector
}

// ensureValidator creates the type validator on first use, safely from
// concurrent requests.
func (h *FlowHandler) ensureValidator() {
	h.transformerMu.Lock()
	defer h.transformerMu.Unlock()
	if h.Validator == nil {
		h.Validator = validate.NewTypeValidator(validate.NewConstraintRegistry()).WithTypes(h.Types)
	}
}

// validatorRefsMu guards resolveValidatorRefs, which writes to type schemas
// shared across flows.
var validatorRefsMu sync.Mutex

// getCacheTTL returns the TTL for cache entries.
func (h *FlowHandler) getCacheTTL() time.Duration {
	if h.Config.Cache == nil {
		return 0
	}

	// First check flow-level TTL
	if h.Config.Cache.TTL != "" {
		if ttl, err := flow.ParseDuration(h.Config.Cache.TTL); err == nil {
			return ttl
		}
	}

	// Fall back to named cache TTL
	if h.Config.Cache.Use != "" {
		if named, ok := h.NamedCaches[h.Config.Cache.Use]; ok && named.TTL != "" {
			if ttl, err := flow.ParseDuration(named.TTL); err == nil {
				return ttl
			}
		}
	}

	return 0 // Will use connector default
}

// executeInvalidation executes cache invalidation after write operations.
func (h *FlowHandler) executeInvalidation(ctx context.Context, input map[string]interface{}, result interface{}) error {
	if h.Config.After == nil || h.Config.After.Invalidate == nil {
		return nil
	}

	inv := h.Config.After.Invalidate

	// Get invalidation cache connector
	var cacheConn cache.Cache
	if inv.Storage != "" {
		conn, err := h.Connectors.Get(inv.Storage)
		if err != nil {
			return err
		}
		cacheConn = cache.GetCache(conn)
	} else {
		cacheConn = h.getCacheConnector()
	}

	if cacheConn == nil {
		return nil
	}

	// Build context for interpolation (merge input and result)
	interpolationCtx := make(map[string]interface{})
	for k, v := range input {
		interpolationCtx[k] = v
	}
	if resultMap, ok := result.(map[string]interface{}); ok {
		interpolationCtx["result"] = resultMap
	}

	// Invalidate specific keys
	keys := make([]string, 0, len(inv.Keys))
	for _, keyTemplate := range inv.Keys {
		keys = append(keys, h.interpolateKey(keyTemplate, interpolationCtx))
	}
	computed, err := h.invalidationList(ctx, inv.KeysFrom, "keys_from", input, result)
	if err != nil {
		return h.reportInvalidationFailure("keys_from", err, true)
	}
	keys = dedupeStrings(append(keys, computed...))
	if len(keys) > 0 {
		if err := cacheConn.Delete(ctx, keys...); err != nil {
			return h.reportInvalidationFailure("keys", err, false)
		}
	}

	// Invalidate patterns
	patterns := make([]string, 0, len(inv.Patterns))
	for _, patternTemplate := range inv.Patterns {
		patterns = append(patterns, h.interpolateKey(patternTemplate, interpolationCtx))
	}
	computed, err = h.invalidationList(ctx, inv.PatternsFrom, "patterns_from", input, result)
	if err != nil {
		return h.reportInvalidationFailure("patterns_from", err, true)
	}
	for _, pattern := range dedupeStrings(append(patterns, computed...)) {
		if err := cacheConn.DeletePattern(ctx, pattern); err != nil {
			return h.reportInvalidationFailure("patterns", err, false)
		}
	}

	return nil
}

// reportInvalidationFailure counts and logs an invalidation that did not
// happen, and decides whether the request should fail with it.
//
// The two kinds want different answers. A cache that could not be reached is
// transient, and the flow's own work is already done and committed, so failing
// the request afterwards would be wrong — but an operator has to see it,
// because the cache is now serving what that write made stale and nothing will
// correct it.
//
// An expression that does not evaluate, or that yields something other than a
// list of strings, is not transient: it will fail identically on every message
// for as long as the flow is deployed, invalidating nothing while reporting
// success, and `mycel validate` does not evaluate CEL so it is not caught
// beforehand either. Failing loudly on the first message beats invalidating
// nothing for a month.
func (h *FlowHandler) reportInvalidationFailure(attr string, err error, fatal bool) error {
	metrics.Default().RecordCacheInvalidateError(h.invalidateMetricName(), attr)
	slog.Warn("cache invalidation did not happen",
		"flow", h.Config.Name,
		"cache", h.invalidateMetricName(),
		"attr", attr,
		"fatal", fatal,
		"error", err)
	if fatal {
		return fmt.Errorf("after.invalidate.%s: %w", attr, err)
	}
	return nil
}

// invalidateMetricName labels the invalidation metrics by the cache being
// invalidated, which is not always the one the flow reads from.
func (h *FlowHandler) invalidateMetricName() string {
	if h.Config.After != nil && h.Config.After.Invalidate != nil && h.Config.After.Invalidate.Storage != "" {
		return h.Config.After.Invalidate.Storage
	}
	return h.cacheMetricName()
}

// invalidationList evaluates keys_from / patterns_from into the list of keys
// to drop.
//
// The scope is `input.*`, `output.*` and `step.*`: the set almost always comes
// from a query the flow just ran, and a step is where that query lives. The
// step results reach here through the slot in ctx, because this runs after the
// handler that gathered them has returned.
func (h *FlowHandler) invalidationList(ctx context.Context, expr, attr string, input map[string]interface{}, result interface{}) ([]string, error) {
	if expr == "" {
		return nil, nil
	}
	if err := h.ensureTransformer(); err != nil {
		return nil, fmt.Errorf("invalidate %s: %w", attr, err)
	}

	output := map[string]interface{}{}
	if slot := flow.TransformOutputFromContext(ctx); slot != nil && slot.Get() != nil {
		output = slot.Get()
	} else if m, ok := result.(map[string]interface{}); ok {
		output = m
	}

	steps := map[string]interface{}{}
	if slot := flow.StepResultsFromContext(ctx); slot != nil && slot.Get() != nil {
		steps = slot.Get()
	}

	val, err := h.Transformer.EvaluateWith(ctx, expr, map[string]interface{}{
		"input":  input,
		"output": output,
		"step":   steps,
		"result": output,
	})
	if err != nil {
		return nil, fmt.Errorf("invalidate %s: %w", attr, err)
	}

	items, ok := val.([]interface{})
	if !ok {
		// A single key is a list of one; anything else is a mistake worth
		// naming, because the alternative is deleting a key spelled with Go
		// syntax in it and reporting success.
		if str, isStr := val.(string); isStr {
			return []string{str}, nil
		}
		return nil, fmt.Errorf("invalidate %s must evaluate to a list of strings, got %T", attr, val)
	}

	out := make([]string, 0, len(items))
	for i, item := range items {
		str, ok := item.(string)
		if !ok {
			return nil, fmt.Errorf("invalidate %s: element %d is %T, not a string", attr, i, item)
		}
		if str != "" {
			out = append(out, str)
		}
	}
	return out, nil
}

// dedupeStrings keeps the first occurrence of each entry. Deleting the same
// key twice is harmless, but the union of a fixed list and a computed one
// overlaps often enough to be worth not sending twice.
func dedupeStrings(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := in[:0]
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

// generateThreadID creates a short random ID for debug threads.
func generateThreadID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return "t" + hex.EncodeToString(b)
}
