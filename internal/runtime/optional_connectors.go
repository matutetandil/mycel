package runtime

import (
	"context"
	"sync"

	"github.com/matutetandil/mycel/v3/internal/connector"
)

// Optional connectors (connector { optional = true }): what the runtime does
// with one that is not connected. The registry retries it in the background;
// here it is kept out of readiness, its source side is started once it
// connects, and uses of it fail at once while it is down.

// optionalChecker reports an optional connector to the health manager. While
// the connector is down its driver is never asked: a client that was never
// built has nothing to answer with.
type optionalChecker struct {
	connector.Connector
	registry *connector.Registry
}

func (c optionalChecker) Health(ctx context.Context) error {
	if err := c.registry.Available(c.Name()); err != nil {
		return err
	}
	return c.Connector.Health(ctx)
}

func (c optionalChecker) Optional() bool { return true }

// pendingStarts holds the sources of optional connectors that were down when
// the service started them.
type pendingStarts struct {
	mu       sync.Mutex
	starters map[string]Starter
}

// deferUntilAvailable records the starter of an optional connector that has
// not connected, so it is started when it does. It reports whether it did.
func (r *Runtime) deferUntilAvailable(name string, starter Starter) bool {
	r.pending.mu.Lock()
	defer r.pending.mu.Unlock()
	// Checked under the same lock the reconnect takes, so a connection that
	// lands between the check and the record still finds the starter.
	if r.connectors.Available(name) == nil {
		return false
	}
	if r.pending.starters == nil {
		r.pending.starters = make(map[string]Starter)
	}
	r.pending.starters[name] = starter
	r.logger.Warn("optional connector is not connected; it starts when it connects", "connector", name)
	return true
}

// optionalConnected runs when an optional connector of registry connects
// after startup.
func (r *Runtime) optionalConnected(registry *connector.Registry, name string) {
	r.pending.mu.Lock()
	starter, ok := r.pending.starters[name]
	delete(r.pending.starters, name)
	r.pending.mu.Unlock()

	// A registry a reload replaced has had its retries stopped; this is only
	// a guard against the one that was finishing.
	if !ok || registry != r.connectors {
		return
	}
	r.logger.Info("optional connector connected: starting it", "connector", name)
	if err := starter.Start(context.Background()); err != nil {
		r.logger.Error("failed to start optional connector after it connected", "connector", name, "error", err)
	}
}
