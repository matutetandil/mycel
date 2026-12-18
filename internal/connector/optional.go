package connector

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/matutetandil/mycel/v3/internal/metrics"
)

// A connector marked optional is one the service does not depend on: the
// destination of side effects such as audit records or events written by an
// async aspect. Treated like any other, an outage of that destination took the
// service down with it — a failed connection aborted startup — even though
// nothing the service answers depended on it.
//
// So an optional connector that cannot connect at startup is marked
// unavailable and retried in the background, with backoff, until it connects.
// While it is unavailable, every use of it fails at once with ErrUnavailable
// instead of reaching a driver that was never connected.

// ErrUnavailable is returned for an optional connector that has not connected
// yet.
var ErrUnavailable = errors.New("connector is unavailable")

// unavailableError names the connector and why it is down.
type unavailableError struct {
	name  string
	cause error
}

func (e *unavailableError) Error() string {
	return fmt.Sprintf("connector %s is unavailable (optional, reconnecting in the background): %v", e.name, e.cause)
}

func (e *unavailableError) Unwrap() error { return ErrUnavailable }

// Reconnect backoff for optional connectors. Variables so tests can shorten
// them.
var (
	optionalRetryMin     = time.Second
	optionalRetryMax     = 30 * time.Second
	optionalRetryTimeout = 30 * time.Second

	// optionalStartupWait is the longest startup waits for an optional
	// connector's first attempt. The attempt itself may take as long as the
	// driver takes — MongoDB waits 30s for a server by default — and used to
	// be made inline, so a service whose optional store was down started that
	// much later, every time.
	optionalStartupWait = 3 * time.Second
)

// optionalState is the registry's bookkeeping for optional connectors.
type optionalState struct {
	mu          sync.Mutex
	optional    map[string]bool
	down        map[string]error
	onAvailable func(name string)

	retryCtx    context.Context
	retryCancel context.CancelFunc
	retries     sync.WaitGroup
}

func (s *optionalState) init() {
	if s.optional == nil {
		s.optional = make(map[string]bool)
		s.down = make(map[string]error)
		s.retryCtx, s.retryCancel = context.WithCancel(context.Background())
	}
}

// IsOptional reports whether the named connector was declared optional.
func (r *Registry) IsOptional(name string) bool {
	r.opt.mu.Lock()
	defer r.opt.mu.Unlock()
	return r.opt.optional[name]
}

// Available returns nil when the named connector can be used, and an error
// wrapping ErrUnavailable for an optional connector that has not connected.
func (r *Registry) Available(name string) error {
	r.opt.mu.Lock()
	defer r.opt.mu.Unlock()
	if cause, down := r.opt.down[name]; down {
		return &unavailableError{name: name, cause: cause}
	}
	return nil
}

// Use returns the named connector for an operation: Get, failing at once for
// an optional connector that has not connected instead of handing out a
// driver that was never connected.
func (r *Registry) Use(name string) (Connector, error) {
	conn, err := r.Get(name)
	if err != nil {
		return nil, err
	}
	if err := r.Available(name); err != nil {
		return nil, err
	}
	return conn, nil
}

// OnAvailable sets what to do when an optional connector connects after
// startup: the runtime starts it if it is a source.
func (r *Registry) OnAvailable(fn func(name string)) {
	r.opt.mu.Lock()
	defer r.opt.mu.Unlock()
	r.opt.onAvailable = fn
}

// startOptional makes an optional connector's first connection attempt and
// returns once it has succeeded, failed, or taken optionalStartupWait —
// whichever comes first. An attempt still running then is left to finish in
// the background: the connector is unavailable until it does, available if it
// connects, and retried with backoff if it fails. The attempt is never
// abandoned for a second one, so a connector is never connecting twice at
// once, and a driver that ignores its context still cannot hold up startup.
func (r *Registry) startOptional(name string, conn Connector) {
	r.opt.mu.Lock()
	r.opt.init()
	ctx := r.opt.retryCtx
	r.opt.retries.Add(1)
	r.opt.mu.Unlock()

	done := make(chan error, 1)
	go func() {
		attemptCtx, cancel := context.WithTimeout(ctx, optionalRetryTimeout)
		defer cancel()
		done <- conn.Connect(attemptCtx)
	}()

	select {
	case err := <-done:
		if err == nil {
			metrics.Default().SetConnectorConnected(name, true)
			r.opt.retries.Done()
			return
		}
		slog.Warn("optional connector failed to connect; starting without it and retrying in the background",
			"connector", name, "error", err)
		r.markDown(name, err)
		go r.retryConnect(ctx, name, conn)

	case <-time.After(optionalStartupWait):
		slog.Warn("optional connector is still connecting; starting without it",
			"connector", name, "waited", optionalStartupWait)
		r.markDown(name, fmt.Errorf("still connecting after %s", optionalStartupWait))
		go func() {
			err := <-done
			if ctx.Err() != nil {
				r.opt.retries.Done()
				return
			}
			if err == nil {
				r.markAvailable(name, 1)
				r.opt.retries.Done()
				return
			}
			r.markDown(name, err)
			slog.Warn("optional connector failed to connect; retrying in the background",
				"connector", name, "error", err)
			r.retryConnect(ctx, name, conn)
		}()
	}
}

func (r *Registry) markDown(name string, cause error) {
	metrics.Default().SetConnectorConnected(name, false)
	r.opt.mu.Lock()
	r.opt.down[name] = cause
	r.opt.mu.Unlock()
}

// markAvailable records that an optional connector connected after startup
// gave up waiting for it, and starts it if it is a source.
func (r *Registry) markAvailable(name string, attempts int) {
	r.opt.mu.Lock()
	delete(r.opt.down, name)
	onAvailable := r.opt.onAvailable
	r.opt.mu.Unlock()

	slog.Info("optional connector connected", "connector", name, "attempts", attempts)
	metrics.Default().SetConnectorConnected(name, true)
	if onAvailable != nil {
		onAvailable(name)
	}
}

// retryConnect retries a connector that failed to connect, with backoff,
// until it connects or the registry is closed. The caller has counted it in
// r.opt.retries.
func (r *Registry) retryConnect(ctx context.Context, name string, conn Connector) {
	defer r.opt.retries.Done()
	wait := optionalRetryMin
	for attempt := 2; ; attempt++ {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}

		attemptCtx, cancel := context.WithTimeout(ctx, optionalRetryTimeout)
		err := conn.Connect(attemptCtx)
		cancel()
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			r.markAvailable(name, attempt)
			return
		}

		r.opt.mu.Lock()
		r.opt.down[name] = err
		r.opt.mu.Unlock()
		slog.Warn("optional connector still unavailable", "connector", name, "attempt", attempt, "error", err)

		wait *= 2
		if wait > optionalRetryMax {
			wait = optionalRetryMax
		}
	}
}

// stopRetries ends the background reconnects and waits for them, so nothing
// connects a connector that is being closed.
func (r *Registry) stopRetries() {
	r.opt.mu.Lock()
	cancel := r.opt.retryCancel
	r.opt.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	r.opt.retries.Wait()
}

// neverConnected reports whether the named connector is down since startup,
// so Close has nothing to close.
func (r *Registry) neverConnected(name string) bool {
	r.opt.mu.Lock()
	defer r.opt.mu.Unlock()
	_, down := r.opt.down[name]
	return down
}
