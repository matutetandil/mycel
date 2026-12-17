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

// connectOptional handles a failed connection of an optional connector:
// marked down and retried in the background.
func (r *Registry) connectOptional(name string, conn Connector, err error) {
	slog.Warn("optional connector failed to connect; starting without it and retrying in the background",
		"connector", name, "error", err)
	metrics.Default().SetConnectorConnected(name, false)

	r.opt.mu.Lock()
	r.opt.init()
	r.opt.down[name] = err
	ctx := r.opt.retryCtx
	r.opt.retries.Add(1)
	r.opt.mu.Unlock()

	go r.retryConnect(ctx, name, conn)
}

func (r *Registry) retryConnect(ctx context.Context, name string, conn Connector) {
	defer r.opt.retries.Done()
	wait := optionalRetryMin
	for attempt := 1; ; attempt++ {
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
			r.opt.mu.Lock()
			delete(r.opt.down, name)
			onAvailable := r.opt.onAvailable
			r.opt.mu.Unlock()

			slog.Info("optional connector connected", "connector", name, "attempts", attempt)
			metrics.Default().SetConnectorConnected(name, true)
			if onAvailable != nil {
				onAvailable(name)
			}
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
