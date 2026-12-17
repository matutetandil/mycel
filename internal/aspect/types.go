package aspect

import (
	"fmt"
	"time"

	"github.com/matutetandil/mycel/v3/internal/connector"
)

// When defines when an aspect executes relative to the flow.
type When string

const (
	// Before executes before the flow, can modify input or abort.
	Before When = "before"
	// After executes after the flow, has access to result.
	After When = "after"
	// Around wraps the flow (for caching, retry, circuit breaker, etc.).
	Around When = "around"
	// OnError executes only when the flow fails. Has access to error details.
	OnError When = "on_error"
	// OnDrop executes when a flow ends without running its main path —
	// the message was deflected via a documented disposition (filter or
	// accept rejection, coordinate.on_timeout="ack", sequence_guard
	// older-than-stored). Has access to a `drop` variable with `.reason`
	// and `.policy` fields so a single aspect can route notifications
	// per disposition without writing one aspect per gate.
	OnDrop When = "on_drop"
)

// Config represents an aspect configuration.
type Config struct {
	// Name is the aspect identifier.
	Name string

	// On is a list of glob patterns matching flow names.
	// Example: ["create_*", "update_*", "delete_*"]
	On []string

	// When defines when the aspect executes: before, after, around, on_error.
	When When

	// If is an optional CEL condition that must be true for the aspect to execute.
	// For "after" aspects, has access to "result" variable.
	If string

	// Priority determines execution order (lower = earlier).
	// Default is 0. Aspects with same priority execute in definition order.
	Priority int

	// Action defines what the aspect does (for before/after).
	Action *ActionConfig

	// Response defines response enrichment (only for "after" aspects).
	// Fields are CEL expressions merged into the response body.
	// Headers are set as HTTP headers (or protocol equivalent).
	Response *ResponseConfig

	// Cache defines caching behavior (for around aspects).
	Cache *CacheConfig

	// Invalidate defines cache invalidation (for after aspects).
	Invalidate *InvalidateConfig

	// RateLimit defines rate limiting (for before aspects).
	RateLimit *RateLimitConfig

	// CircuitBreaker defines circuit breaker behavior (for around aspects).
	CircuitBreaker *CircuitBreakerConfig

	// Async runs the aspect off the request path: the response is returned
	// without waiting for it. Valid on after, on_error and on_drop, which only
	// produce side effects.
	Async bool

	// Timeout bounds one run of an async aspect (e.g. "2s"). Defaults to
	// DefaultAsyncTimeout.
	Timeout string
}

// ActionConfig defines an action to perform.
// Either Connector or Flow must be set, but not both.
type ActionConfig struct {
	// Connector is the target connector name (mutually exclusive with Flow).
	Connector string

	// Flow is the target flow name to invoke (mutually exclusive with Connector).
	// The invoked flow receives the transform output as input.
	Flow string

	// Operation is the operation to perform (e.g., "POST /audit").
	Operation string

	// Target is the target table/resource.
	Target string

	// ConflictKey names the fields that identify the record this action
	// writes. With it set, the destination resolves the case where it already
	// holds the record instead of adding another one.
	ConflictKey []string

	// OnConflict is what to do when the record is already there: "update",
	// "replace", "skip" or "error".
	OnConflict string

	// TTL is how long the written record stays, as a duration ("30d").
	// The destination's store does the expiring.
	TTL string

	// Transform defines field mappings using CEL expressions.
	Transform map[string]string
}

// ResponseConfig defines response enrichment for after aspects.
type ResponseConfig struct {
	// Fields are CEL expressions merged into each row of the response body.
	Fields map[string]string

	// Headers are key-value pairs set as HTTP headers (or protocol equivalent).
	// Values are literal strings, not CEL expressions.
	Headers map[string]string
}

// CacheConfig defines caching behavior for around aspects.
type CacheConfig struct {
	// Storage is the cache connector name.
	Storage string

	// TTL is the cache time-to-live (e.g., "5m", "1h").
	TTL string

	// Key is the cache key template: `${...}` spans are evaluated and
	// substituted, everything else is the key as written.
	// Available variables: input, input._flow, input._operation
	Key string

	// KeyFrom is a CEL expression yielding the key, for what a template of
	// scalars cannot identify. Mutually exclusive with Key.
	KeyFrom string
}

// InvalidateConfig defines cache invalidation for after aspects.
type InvalidateConfig struct {
	// Storage is the cache connector name.
	Storage string

	// Keys is a list of specific keys to invalidate.
	// Supports variable interpolation: "products:${input.id}"
	Keys []string

	// Patterns is a list of glob patterns to invalidate.
	// Supports wildcards: "products:*", "users:${input.user_id}:*"
	Patterns []string
}

// RateLimitConfig defines rate limiting for before aspects.
type RateLimitConfig struct {
	// Key is a CEL expression for the rate limit key.
	// Example: "input.user_id" or "input._client_ip"
	Key string

	// RequestsPerSecond is the allowed rate.
	RequestsPerSecond float64

	// Burst is the maximum burst size.
	Burst int
}

// CircuitBreakerConfig defines circuit breaker behavior.
type CircuitBreakerConfig struct {
	// Name is the circuit breaker identifier.
	Name string

	// FailureThreshold is the number of failures before opening.
	FailureThreshold int

	// SuccessThreshold is the number of successes before closing.
	SuccessThreshold int

	// Timeout is the time to wait before trying again.
	Timeout string
}

// Context provides runtime information to aspects.
type Context struct {
	// FlowName is the name of the flow being executed.
	FlowName string

	// Operation is the operation (e.g., "GET /users", "POST /orders").
	Operation string

	// Target is the target connector/table.
	Target string

	// Input is the flow input data.
	Input map[string]interface{}

	// Result is the flow result (only available in After aspects).
	Result *connector.Result

	// Error is the error if the flow failed (only in After).
	Error error

	// Connector registry for executing actions.
	Connectors *connector.Registry
}

// Validate validates the aspect configuration.
func (c *Config) Validate() error {
	if c.Name == "" {
		return &ValidationError{Field: "name", Message: "aspect name is required"}
	}

	if len(c.On) == 0 {
		return &ValidationError{Field: "on", Message: "at least one pattern is required"}
	}

	if c.When == "" {
		return &ValidationError{Field: "when", Message: "when is required (before, after, around, on_error, on_drop)"}
	}

	switch c.When {
	case Before, After, Around, OnError, OnDrop:
		// Valid
	default:
		return &ValidationError{Field: "when", Message: "must be 'before', 'after', 'around', 'on_error', or 'on_drop'"}
	}

	// Validate that appropriate config is provided for the aspect type
	hasAction := c.Action != nil
	hasCache := c.Cache != nil
	hasInvalidate := c.Invalidate != nil
	hasRateLimit := c.RateLimit != nil
	hasCircuitBreaker := c.CircuitBreaker != nil
	hasResponse := c.Response != nil && (len(c.Response.Fields) > 0 || len(c.Response.Headers) > 0)

	if !hasAction && !hasCache && !hasInvalidate && !hasRateLimit && !hasCircuitBreaker && !hasResponse {
		return &ValidationError{Field: "action", Message: "aspect must have at least one action type"}
	}

	// Response block is only valid for "after" aspects
	if hasResponse && c.When != After {
		return &ValidationError{Field: "response", Message: "response block is only valid for 'after' aspects"}
	}

	if err := c.validateAsync(hasResponse); err != nil {
		return err
	}

	// Around aspects typically use cache or circuit breaker
	if c.When == Around && !hasCache && !hasCircuitBreaker {
		// This is a warning, not an error - around can be used for other purposes
	}

	return nil
}

// validateAsync checks the async attributes. An aspect that runs before or
// around the flow changes what the flow does, so it cannot happen later; a
// response block edits an answer that async has already sent; and a timeout
// on an aspect that is not async would be read by nothing.
func (c *Config) validateAsync(hasResponse bool) error {
	if c.Async {
		switch c.When {
		case After, OnError, OnDrop:
		default:
			return &ValidationError{Field: "async", Message: fmt.Sprintf(
				"async is only valid on 'after', 'on_error' and 'on_drop' aspects: a %q aspect changes the flow's input or execution, so it cannot run once the response is gone", c.When)}
		}
		if hasResponse {
			return &ValidationError{Field: "async", Message: "an async aspect cannot have a response block: the response is sent before the aspect runs"}
		}
	}
	if c.Timeout != "" {
		if !c.Async {
			return &ValidationError{Field: "timeout", Message: "timeout bounds an async aspect, and this one is not async (add async = true, or remove timeout)"}
		}
		d, err := time.ParseDuration(c.Timeout)
		if err != nil {
			return &ValidationError{Field: "timeout", Message: fmt.Sprintf("%q is not a duration (e.g. \"2s\", \"500ms\")", c.Timeout)}
		}
		if d <= 0 {
			return &ValidationError{Field: "timeout", Message: fmt.Sprintf("%q must be longer than zero", c.Timeout)}
		}
	}
	return nil
}

// ValidationError represents a validation error.
type ValidationError struct {
	Field   string
	Message string
}

func (e *ValidationError) Error() string {
	return "aspect validation error: " + e.Field + ": " + e.Message
}
