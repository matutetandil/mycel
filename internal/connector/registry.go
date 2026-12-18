package connector

import (
	"context"
	"fmt"
	"sync"
)

// Factory creates connectors based on configuration.
// Open/Closed Principle - new connector types can be added via new factories.
type Factory interface {
	// Create creates a new connector instance from configuration.
	Create(ctx context.Context, config *Config) (Connector, error)

	// Supports returns true if this factory can create the given connector type.
	Supports(connectorType, driver string) bool
}

// Registry manages connector factories and instances.
// Dependency Inversion Principle - core code depends on this abstraction.
type Registry struct {
	mu         sync.RWMutex
	factories  []Factory
	connectors map[string]Connector

	// opt tracks connectors declared optional and which of them are down.
	opt optionalState
}

// NewRegistry creates a new connector registry.
func NewRegistry() *Registry {
	return &Registry{
		factories:  make([]Factory, 0),
		connectors: make(map[string]Connector),
	}
}

// RegisterFactory adds a factory to the registry.
// Factories are checked in order, so register more specific factories first.
func (r *Registry) RegisterFactory(factory Factory) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.factories = append(r.factories, factory)
}

// Supports reports whether any registered factory can build this type and
// driver. It answers the question Create answers, without building anything —
// which is what lets the connector inventory be checked against the schema
// registry and the parser's list of built-in types.
func (r *Registry) Supports(connectorType, driver string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()

	for _, factory := range r.factories {
		if factory.Supports(connectorType, driver) {
			return true
		}
	}
	return false
}

// Create creates a connector using the appropriate factory.
func (r *Registry) Create(ctx context.Context, config *Config) (Connector, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	for _, factory := range r.factories {
		if factory.Supports(config.Type, config.Driver) {
			conn, err := factory.Create(ctx, config)
			if err != nil {
				return nil, fmt.Errorf("factory failed to create connector %s: %w", config.Name, err)
			}
			return conn, nil
		}
	}

	return nil, fmt.Errorf("no factory found for connector type=%s driver=%s", config.Type, config.Driver)
}

// Register creates and stores a connector instance.
func (r *Registry) Register(ctx context.Context, config *Config) error {
	conn, err := r.Create(ctx, config)
	if err != nil {
		return err
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if _, exists := r.connectors[config.Name]; exists {
		return fmt.Errorf("connector %s already registered", config.Name)
	}

	if config.Optional {
		r.opt.mu.Lock()
		r.opt.init()
		r.opt.optional[config.Name] = true
		r.opt.mu.Unlock()
	}

	r.connectors[config.Name] = conn
	return nil
}

// Get retrieves a registered connector by name.
func (r *Registry) Get(name string) (Connector, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	conn, ok := r.connectors[name]
	if !ok {
		return nil, fmt.Errorf("connector %s not found", name)
	}
	return conn, nil
}

// GetReader retrieves a connector as a Reader.
func (r *Registry) GetReader(name string) (Reader, error) {
	conn, err := r.Get(name)
	if err != nil {
		return nil, err
	}

	reader, ok := conn.(Reader)
	if !ok {
		return nil, fmt.Errorf("connector %s does not support reading", name)
	}
	return reader, nil
}

// GetWriter retrieves a connector as a Writer.
func (r *Registry) GetWriter(name string) (Writer, error) {
	conn, err := r.Get(name)
	if err != nil {
		return nil, err
	}

	writer, ok := conn.(Writer)
	if !ok {
		return nil, fmt.Errorf("connector %s does not support writing", name)
	}
	return writer, nil
}

// ConnectAll establishes connections to all registered connectors.
func (r *Registry) ConnectAll(ctx context.Context) error {
	r.mu.RLock()
	defer r.mu.RUnlock()

	// Optional connectors make their first attempt alongside everything else,
	// and startup waits a bounded time for each (see startOptional), so
	// several slow ones cost one wait rather than the sum of their drivers'
	// timeouts.
	var optional sync.WaitGroup
	for name, conn := range r.connectors {
		if r.IsOptional(name) {
			optional.Add(1)
			go func(name string, conn Connector) {
				defer optional.Done()
				r.startOptional(name, conn)
			}(name, conn)
		}
	}
	defer optional.Wait()

	for name, conn := range r.connectors {
		if r.IsOptional(name) {
			continue
		}
		if err := conn.Connect(ctx); err != nil {
			return fmt.Errorf("failed to connect %s: %w", name, err)
		}
	}
	return nil
}

// CloseAll closes all registered connectors.
// CloseAll closes every registered connector.
//
// Connectors are closed concurrently because they are independent and one of
// them being slow is normal — a queue consumer draining, a database returning
// its connections. Closing them in sequence made the shutdown cost the sum of
// every connector's worst case, which for a service holding a dozen of them is
// how a shutdown ends up outliving its grace period.
func (r *Registry) CloseAll(ctx context.Context) error {
	// Background reconnects first: one finishing now would connect what is
	// about to be closed.
	r.stopRetries()

	r.mu.RLock()
	defer r.mu.RUnlock()

	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		lastErr error
	)
	for name, conn := range r.connectors {
		if r.neverConnected(name) {
			// An optional connector that never connected has nothing open,
			// and a driver asked to close a client it never built may not
			// expect it.
			continue
		}
		wg.Add(1)
		go func(name string, conn Connector) {
			defer wg.Done()
			if err := conn.Close(ctx); err != nil {
				mu.Lock()
				lastErr = fmt.Errorf("failed to close %s: %w", name, err)
				mu.Unlock()
			}
		}(name, conn)
	}
	wg.Wait()
	return lastErr
}

// HealthCheckAll performs health checks on all registered connectors.
func (r *Registry) HealthCheckAll(ctx context.Context) map[string]error {
	r.mu.RLock()
	defer r.mu.RUnlock()

	results := make(map[string]error)
	for name, conn := range r.connectors {
		results[name] = conn.Health(ctx)
	}
	return results
}

// List returns the names of all registered connectors.
func (r *Registry) List() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()

	names := make([]string, 0, len(r.connectors))
	for name := range r.connectors {
		names = append(names, name)
	}
	return names
}

// Names is an alias for List.
func (r *Registry) Names() []string {
	return r.List()
}

// Replace replaces an existing connector with a new one.
// This is used by the mock system to wrap connectors.
func (r *Registry) Replace(name string, conn Connector) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.connectors[name] = conn
}
