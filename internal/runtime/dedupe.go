// Package runtime contains the dedupe primitive's runtime integration.
//
// Conceptually, dedupe runs in two phases bracketing the destination call:
//
//	Phase A (before `to`): compute a canonical fingerprint over the named
//	    projection, GET the previously stored fingerprint for the key, and
//	    compare byte-for-byte. On match the message is dropped according
//	    to on_duplicate without invoking `to`. Skipped entirely when the
//	    optional compare_when predicate is false, so a message can never be
//	    dropped against a fingerprint the flow has declared untrustworthy.
//
//	Phase B (after `to`): SET the new fingerprint for the key when the
//	    message's final disposition is terminal-as-processed — i.e. on a
//	    successful write, or when the write failed but error_handling will
//	    ack it (e.g. on_timeout {action="ack"}). Writing on any other
//	    failure (no class handler, or requeue/reject) would let a
//	    failed+retried message self-discard and lose a real change, so it
//	    is skipped.
//
// Both phases run under an in-process lock keyed on the dedupe.key, so two
// workers in the same process cannot both pass Phase A with identical
// fingerprints and double-call the downstream. For cross-process
// serialization (e.g. several Mycel pods consuming the same queue),
// callers must compose dedupe with an outer `lock {}` block — the
// in-process lock alone makes dedupe correct but does not extend its
// effectiveness across processes.
//
// Correctness invariant: dedupe NEVER drops a message that contains a real
// change. If stored == new fingerprint, then those exact bytes were
// previously committed to Phase B, which only runs after a successful
// `to`. Re-sending the same content is a no-op by construction. Cache
// errors fail open (the message is processed) so a broken Redis cannot
// silently swallow traffic.
//
// That invariant holds over the flow's own writes only. It says the content
// was applied once, not that it is still applied: nothing here observes a
// downstream record being removed by a path the flow never sees. compare_when
// is how a flow says so — see DedupeConfig.CompareWhen for why the check
// belongs there and not in the projection.
package runtime

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/matutetandil/mycel/v3/internal/flow"
	msync "github.com/matutetandil/mycel/v3/internal/sync"
	"github.com/matutetandil/mycel/v3/internal/trace"
	"github.com/matutetandil/mycel/v3/internal/transform"
)

// dedupeAwareWrite is the integration entry point for the dedupe primitive.
// It wraps the destination call in Phase A + lock + Phase B. When the flow
// has no dedupe configured (the common case), it transparently delegates
// to write() with zero overhead.
//
// The closure write() is whatever the handler would have called to perform
// the destination side-effect (e.g. dest.Write inside a trace.RecordStage).
// It is invoked at most once per dedupeAwareWrite call. On match it is not
// invoked at all.
func (h *FlowHandler) dedupeAwareWrite(
	ctx context.Context,
	input map[string]interface{},
	payload map[string]interface{},
	write func(context.Context) (interface{}, error),
) (interface{}, error) {
	cfg := h.Config.Dedupe
	if cfg == nil {
		return write(ctx)
	}
	if h.DedupeCache == nil {
		// Misconfiguration caught at registration time normally; defend
		// here so a missing connector cannot silently disable dedupe.
		return nil, fmt.Errorf("dedupe is configured for flow %q but its cache connector %q was not resolved", h.Config.Name, cfg.Cache)
	}
	if h.SyncManager == nil {
		return nil, fmt.Errorf("dedupe requires a SyncManager for in-process serialization (flow %q)", h.Config.Name)
	}

	if err := h.ensureTransformer(); err != nil {
		return nil, err
	}

	key, err := h.evalDedupeKey(ctx, input)
	if err != nil {
		return nil, err
	}

	// A flow declares one or the other; the parser refuses both.
	var fp []byte
	var facetFingerprints map[string][]byte
	if len(cfg.Facets) > 0 {
		facetFingerprints, err = h.computeDedupeFacetFingerprints(ctx, input, payload)
	} else {
		fp, err = h.computeDedupeFingerprint(ctx, input, payload)
	}
	if err != nil {
		return nil, err
	}

	storageKey := dedupeStorageKey(h.Config.Name, key)
	lockKey := dedupeLockKey(h.Config.Name, key)
	ttl := parseDedupeTTL(cfg.TTL)

	// SyncManager.ExecuteWithLock with nil Storage falls back to the
	// memory lock backend (internal/sync/manager.go:107). That is the
	// in-process serialization we want. Cross-process is the caller's
	// responsibility via the existing flow-level lock {} block.
	//
	// 5m is generous enough to outlast any reasonable downstream call
	// while still preventing a stuck flow from blocking other workers on
	// the same key forever. The internal heartbeat extends the TTL while
	// the inner write runs, so a long-running write cannot race-release
	// the lock mid-execution.
	lockCfg := &msync.FlowLockConfig{
		Storage: nil, // memory backend
		Key:     lockKey,
		Flow:    h.Config.Name,
		// Separated from the flow's own lock {} in the metrics: contention
		// here means duplicate deliveries piling up, not business-key
		// contention, and the two want different responses.
		Purpose: msync.LockPurposeDedupe,
		Timeout: "5m",
		Wait:    true,
	}

	compare := h.shouldCompareDedupe(ctx, input, payload, key)

	// The stage is announced around the whole decision, so a trace shows the
	// comparison and its verdict, and a breakpoint on dedupe stops before the
	// fingerprint is looked up rather than never.
	return trace.RecordStage(ctx, trace.StageDedupe, key, input, func() (interface{}, error) {
		if len(cfg.Facets) > 0 {
			return h.dedupeDecideFacets(ctx, lockCfg, storageKey, key, facetFingerprints, ttl, cfg, compare, write)
		}
		return h.dedupeDecide(ctx, lockCfg, lockKey, storageKey, key, fp, ttl, cfg, compare, write)
	})
}

// shouldCompareDedupe evaluates the optional compare_when predicate. It gates
// Phase A only: false means "do not consult the stored fingerprint", never
// "skip dedupe". Phase B still commits on a successful write, which is what
// lets suppression re-establish itself on the next message — gating both
// phases would leave the cache empty forever and the primitive permanently
// inert on the flow.
//
// Every failure path returns false, i.e. process the message. That is
// deliberately the opposite of the intuitive choice and matches the fail-open
// convention the Get error path already follows: the cost of a wrong `false`
// is one extra downstream call, and the cost of a wrong `true` is a message
// silently swallowed.
func (h *FlowHandler) shouldCompareDedupe(ctx context.Context, input, payload map[string]interface{}, key string) bool {
	expr := h.Config.Dedupe.CompareWhen
	if expr == "" {
		return true
	}
	val, err := h.Transformer.EvaluateExpressionWithOutput(ctx, input, payload, expr)
	if err != nil {
		slog.Warn("dedupe compare_when evaluation failed; not comparing, message will be processed",
			"flow", h.Config.Name,
			"key", key,
			"expression", expr,
			"error", err)
		return false
	}
	b, ok := val.(bool)
	if !ok {
		slog.Warn("dedupe compare_when did not evaluate to a boolean; not comparing, message will be processed",
			"flow", h.Config.Name,
			"key", key,
			"expression", expr,
			"value", val)
		return false
	}
	if !b {
		slog.Debug("dedupe comparison skipped by compare_when",
			"flow", h.Config.Name,
			"key", key)
	}
	return b
}

func (h *FlowHandler) dedupeDecide(
	ctx context.Context,
	lockCfg *msync.FlowLockConfig,
	lockKey, storageKey, key string,
	fp []byte,
	ttl time.Duration,
	cfg *flow.DedupeConfig,
	compare bool,
	write func(context.Context) (interface{}, error),
) (interface{}, error) {
	return h.SyncManager.ExecuteWithLock(ctx, lockCfg, lockKey, func() (interface{}, error) {
		// Phase A: GET stored, compare — unless the flow gated it.
		if compare {
			stored, found, getErr := h.DedupeCache.Get(ctx, storageKey)
			if getErr != nil {
				// Fail open: cache errors should never block message processing.
				// Worst case is one extra downstream call.
				slog.Warn("dedupe Get failed; proceeding with message",
					"flow", h.Config.Name,
					"key", key,
					"error", getErr)
			} else if found && bytes.Equal(stored, fp) {
				slog.Info("dedupe match; dropping duplicate",
					"flow", h.Config.Name,
					"key", key,
					"policy", cfg.OnDuplicate)
				return &flow.FilteredResultWithPolicy{
					Filtered: true,
					Policy:   cfg.OnDuplicate,
					Reason:   "dedupe_match",
					Detail:   fmt.Sprintf("key %q already seen within the dedupe window", key),
				}, nil
			}
		}

		// Not a duplicate — run the actual write.
		result, writeErr := write(ctx)
		if writeErr != nil {
			// Phase B runs after a failed write ONLY when the flow's
			// error_handling will ack this failure (e.g. on_timeout
			// {action="ack"}). "ack" means "treat this as processed/
			// terminal": the local call was abandoned but we assume the
			// effect was applied (idempotent work, remote still finishing),
			// so the duplicate the upstream redelivers must be filtered —
			// not reprocessed into a concurrent second operation.
			//
			// For any other failure — no class handler, or requeue/reject —
			// Phase B is skipped so a failed write does not poison the cache
			// and the message is reprocessed cleanly on the next delivery.
			if action, ok := h.errorClassAction(writeErr); !ok || action != "ack" {
				return result, writeErr
			}
			// Fall through to commit the fingerprint, then still return the
			// original error so error_handling applies the ack disposition.
		}

		// Phase B: SET the new fingerprint. Runs on a successful write, or on
		// an ack-disposition failure (see above). Best-effort — a failure
		// here just means the next identical message will not be deduped.
		if setErr := h.DedupeCache.Set(ctx, storageKey, fp, ttl); setErr != nil {
			slog.Warn("dedupe commit failed; next identical message will not be filtered",
				"flow", h.Config.Name,
				"key", key,
				"error", setErr)
		}
		// writeErr is nil on success, or the original error on the ack path;
		// returning it preserves the error_handling disposition either way.
		return result, writeErr
	})
}

// evalDedupeKey evaluates the configured key CEL expression against the
// message input. Empty results are rejected — silent emptiness would
// cause all messages to share a key and dedupe everything together.
func (h *FlowHandler) evalDedupeKey(ctx context.Context, input map[string]interface{}) (string, error) {
	cfg := h.Config.Dedupe
	// EvaluateExpression binds `input` itself; callers must pass the raw
	// input map, not a nested wrapper.
	val, err := h.Transformer.EvaluateExpression(ctx, input, nil, cfg.Key)
	if err != nil {
		return "", fmt.Errorf("dedupe key evaluation: %w", err)
	}
	key := fmt.Sprintf("%v", val)
	if key == "" {
		return "", fmt.Errorf("dedupe key %q evaluated to empty string", cfg.Key)
	}
	return key, nil
}

// computeDedupeFingerprint evaluates each fingerprint expression against
// `input.*` and `output.*` (the transformed payload), then encodes the
// resulting projection into a deterministic byte string via Fingerprint.
func (h *FlowHandler) computeDedupeFingerprint(ctx context.Context, input map[string]interface{}, payload map[string]interface{}) ([]byte, error) {
	cfg := h.Config.Dedupe
	projection := make(map[string]interface{}, len(cfg.Fingerprint))
	for name, expr := range cfg.Fingerprint {
		// EvaluateExpressionWithOutput binds both `input` and `output`,
		// matching the documented projection scope.
		v, err := h.Transformer.EvaluateExpressionWithOutput(ctx, input, payload, expr)
		if err != nil {
			return nil, fmt.Errorf("dedupe fingerprint[%q] evaluation: %w", name, err)
		}
		projection[name] = v
	}
	return Fingerprint(projection)
}

// ensureTransformer initializes the CEL transformer lazily.
//
// Whether one exists yet depends on what the flow has done so far, and the
// stages that run before the transform — the sync keys most of all — cannot
// depend on that order. A lock or a coordinate key is evaluated before the
// flow body runs, so on a flow with no filter, accept gate or dedupe there
// was nothing to have created one.
//
// It is the one place the transformer is created, and it is safe to call from
// concurrent requests: the first requests to a freshly started flow used to
// race to create it, each writing the field the others were reading.
func (h *FlowHandler) ensureTransformer() error {
	h.transformerMu.Lock()
	defer h.transformerMu.Unlock()
	if h.Transformer != nil {
		return nil
	}
	celOptions := transform.CreateWASMFunctionOptions(h.FunctionsRegistry)
	tr, err := transform.NewCELTransformerWithOptions(celOptions...)
	if err != nil {
		return fmt.Errorf("failed to create CEL transformer: %w", err)
	}
	h.Transformer = tr
	return nil
}

// dedupeStorageKey namespaces the cache key by flow so two flows can use
// the same logical key value without colliding in the same cache.
func dedupeStorageKey(flowName, key string) string {
	return "dedupe:" + flowName + ":" + key
}

// dedupeLockKey is distinct from dedupeStorageKey so a user's outer
// lock { key = "..." } cannot collide with the dedupe-internal lock even
// if the same string is used as both the lock key and the dedupe key.
func dedupeLockKey(flowName, key string) string {
	return "dedupe:lock:" + flowName + ":" + key
}

// parseDedupeTTL converts the TTL string into a duration. The HCL parser
// validates the format at parse time via flow.ParseDuration, so by the
// time we reach this code an error here would indicate either a malformed
// flow.Config built outside the parser (tests) or a bug. We still fall
// back to zero in that case rather than panicking — the documented
// fail-open contract for cache errors applies to TTL parsing too.
func parseDedupeTTL(s string) time.Duration {
	if s == "" {
		return 0
	}
	if d, err := flow.ParseDuration(s); err == nil {
		return d
	}
	return 0
}
