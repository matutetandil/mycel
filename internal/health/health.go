// Package health provides liveness and readiness probes for Mycel services.
package health

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/matutetandil/mycel/v3/internal/metrics"
)

// Checker represents something that can be health-checked.
type Checker interface {
	Name() string
	Health(ctx context.Context) error
}

// OptionalChecker is a Checker for something the service does not depend on —
// a connector declared optional. Its failure makes the service degraded, not
// unhealthy, and readiness does not look at it: taking pods out of rotation
// because a side-effect destination is down would turn its outage into the
// service's.
type OptionalChecker interface {
	Checker
	Optional() bool
}

func isOptional(c Checker) bool {
	o, ok := c.(OptionalChecker)
	return ok && o.Optional()
}

// Status represents the health status of a component.
type Status struct {
	Name    string `json:"name"`
	Status  string `json:"status"` // "healthy", "unhealthy", "degraded"
	Message string `json:"message,omitempty"`
	Latency string `json:"latency,omitempty"`
}

// Response represents the full health check response.
type Response struct {
	Status         string            `json:"status"` // "healthy", "unhealthy", "degraded"
	Timestamp      string            `json:"timestamp"`
	Version        string            `json:"version,omitempty"`
	ServiceVersion string            `json:"service_version,omitempty"`
	Uptime         string            `json:"uptime,omitempty"`
	Components     []Status          `json:"components,omitempty"`
	Metadata       map[string]string `json:"metadata,omitempty"`
}

// Manager manages health checks for the service.
type Manager struct {
	mu sync.RWMutex
	// checkers is a slice indexed by name, so that re-registering a
	// connector replaces its checker rather than adding another. See
	// Register. (The order here is registration order; the order components
	// appear in a response is not, since checkAll collects them as they
	// finish.)
	checkers       []Checker
	checkerIndex   map[string]int
	startTime      time.Time
	version        string
	serviceVersion string
	timeout        time.Duration
	ready          bool
	readyMu        sync.RWMutex
	detailedMode   bool // when false, omit component latencies and messages
}

// NewManager creates a new health check manager.
func NewManager(version string) *Manager {
	return &Manager{
		checkers:     make([]Checker, 0),
		checkerIndex: make(map[string]int),
		startTime:    time.Now(),
		version:      version,
		timeout:      5 * time.Second,
		ready:        false,
		detailedMode: true, // default to detailed (development)
	}
}

// SetTimeout sets the timeout for individual health checks.
func (m *Manager) SetTimeout(d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.timeout = d
}

// Register adds a checker, or replaces the one already registered under the
// same name.
//
// It used to append unconditionally, and a hot reload registers every
// connector again. Nothing removed the previous set, so each reload left
// behind a checker pointing at a connector the reload had already abandoned
// and closed — which then reported "sql: database is closed" for ever.
// Overall status is an AND across components, so **one reload was enough to
// mark a service unhealthy permanently** while it went on serving every
// request correctly. A container HEALTHCHECK, a Compose service_healthy
// condition and a Kubernetes readiness probe all act on that, and none of
// them recover on their own.
//
// Replacing by name is what the reload is doing conceptually: the connector
// called "db" is now a different object. Names come from the connector
// registry, where they are already unique.
func (m *Manager) Register(checker Checker) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.checkerIndex == nil {
		m.checkerIndex = make(map[string]int)
	}

	name := checker.Name()
	if at, found := m.checkerIndex[name]; found {
		m.checkers[at] = checker
		return
	}

	m.checkerIndex[name] = len(m.checkers)
	m.checkers = append(m.checkers, checker)
}

// SetCheckers replaces the whole set, which is what a reload needs.
//
// Registering by name stops a reload from accumulating checkers, but it
// cannot notice one that should no longer be there: a reload that drops a
// connector from the configuration leaves its checker behind, still pointing
// at the object the reload closed, and it reports "sql: database is closed"
// for ever exactly as an accumulated one did. Health is a statement about the
// service as it is now, so the set is stated rather than added to.
func (m *Manager) SetCheckers(checkers []Checker) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.checkers = make([]Checker, 0, len(checkers))
	m.checkerIndex = make(map[string]int, len(checkers))

	for _, checker := range checkers {
		name := checker.Name()
		if at, found := m.checkerIndex[name]; found {
			m.checkers[at] = checker
			continue
		}
		m.checkerIndex[name] = len(m.checkers)
		m.checkers = append(m.checkers, checker)
	}
}

// SetServiceVersion sets the service version (from config.hcl).
func (m *Manager) SetServiceVersion(v string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.serviceVersion = v
}

// SetDetailedMode sets whether health responses include component latencies and messages.
// In production, this is typically set to false for minimal health responses.
func (m *Manager) SetDetailedMode(detailed bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.detailedMode = detailed
}

// SetReady marks the service as ready to receive traffic.
func (m *Manager) SetReady(ready bool) {
	m.readyMu.Lock()
	defer m.readyMu.Unlock()
	m.ready = ready
}

// IsReady returns whether the service is ready.
func (m *Manager) IsReady() bool {
	m.readyMu.RLock()
	defer m.readyMu.RUnlock()
	return m.ready
}

// LiveHandler returns an HTTP handler for liveness probes.
// Liveness just checks if the process is alive - always returns 200 unless crashed.
func (m *Manager) LiveHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)

		resp := Response{
			Status:         "healthy",
			Timestamp:      time.Now().UTC().Format(time.RFC3339),
			Version:        m.version,
			ServiceVersion: m.serviceVersion,
			Uptime:         time.Since(m.startTime).Round(time.Second).String(),
		}

		json.NewEncoder(w).Encode(resp)
	}
}

// ReadyHandler returns an HTTP handler for readiness probes.
// Readiness checks if the service is ready to receive traffic.
func (m *Manager) ReadyHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		// Check if marked as ready
		if !m.IsReady() {
			w.WriteHeader(http.StatusServiceUnavailable)
			resp := Response{
				Status:    "unhealthy",
				Timestamp: time.Now().UTC().Format(time.RFC3339),
				Metadata:  map[string]string{"reason": "service not ready"},
			}
			json.NewEncoder(w).Encode(resp)
			return
		}

		// Check the components the service depends on: an optional one is
		// not part of readiness.
		resp := m.checkAll(r.Context(), false)

		if resp.Status == "healthy" {
			w.WriteHeader(http.StatusOK)
		} else {
			w.WriteHeader(http.StatusServiceUnavailable)
		}

		json.NewEncoder(w).Encode(resp)
	}
}

// HealthHandler returns an HTTP handler for detailed health checks.
// This is a more comprehensive check that includes all component statuses.
func (m *Manager) HealthHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		resp := m.checkAll(r.Context(), true)
		resp.Uptime = time.Since(m.startTime).Round(time.Second).String()

		// Degraded is serving: only an optional component is down.
		if resp.Status == "healthy" || resp.Status == "degraded" {
			w.WriteHeader(http.StatusOK)
		} else {
			w.WriteHeader(http.StatusServiceUnavailable)
		}

		json.NewEncoder(w).Encode(resp)
	}
}

// checkAll checks the registered components and returns the aggregated status.
// withOptional includes components the service does not depend on.
func (m *Manager) checkAll(ctx context.Context, withOptional bool) Response {
	m.mu.RLock()
	checkers := make([]Checker, 0, len(m.checkers))
	for _, c := range m.checkers {
		if withOptional || !isOptional(c) {
			checkers = append(checkers, c)
		}
	}
	timeout := m.timeout
	m.mu.RUnlock()

	resp := Response{
		Status:         "healthy",
		Timestamp:      time.Now().UTC().Format(time.RFC3339),
		Version:        m.version,
		ServiceVersion: m.serviceVersion,
		Components:     make([]Status, 0, len(checkers)),
	}

	// Check each component concurrently
	var wg sync.WaitGroup
	statusChan := make(chan Status, len(checkers))

	for _, checker := range checkers {
		wg.Add(1)
		go func(c Checker) {
			defer wg.Done()
			status := m.checkOne(ctx, c, timeout)
			statusChan <- status
		}(checker)
	}

	// Wait for all checks to complete
	wg.Wait()
	close(statusChan)

	// Collect results
	hasUnhealthy := false
	hasDegraded := false

	m.mu.RLock()
	detailed := m.detailedMode
	m.mu.RUnlock()

	for status := range statusChan {
		if !detailed {
			// In non-detailed mode, strip latency and error messages
			status.Latency = ""
			status.Message = ""
		}
		resp.Components = append(resp.Components, status)
		if status.Status == "unhealthy" {
			hasUnhealthy = true
		} else if status.Status == "degraded" {
			hasDegraded = true
		}
	}

	// Determine overall status
	if hasUnhealthy {
		resp.Status = "unhealthy"
	} else if hasDegraded {
		resp.Status = "degraded"
	}

	return resp
}

// checkOne checks a single component with timeout.
func (m *Manager) checkOne(ctx context.Context, checker Checker, timeout time.Duration) Status {
	status := Status{
		Name:   checker.Name(),
		Status: "healthy",
	}

	// Create context with timeout
	checkCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	start := time.Now()

	// Run health check
	errChan := make(chan error, 1)
	go func() {
		errChan <- checker.Health(checkCtx)
	}()

	select {
	case err := <-errChan:
		status.Latency = time.Since(start).Round(time.Millisecond).String()
		if err != nil {
			status.Status = "unhealthy"
			status.Message = err.Error()
		}
	case <-checkCtx.Done():
		status.Status = "unhealthy"
		status.Message = "health check timed out"
		status.Latency = timeout.String()
	}
	if status.Status == "unhealthy" && isOptional(checker) {
		status.Status = "degraded"
	}

	// mycel_connector_health was defined from the start and never set, so it
	// was permanently absent from /metrics even though the health endpoint had
	// the answer all along. Every checker registered today is a connector.
	metrics.Default().SetConnectorHealth(status.Name, checkerType(checker), status.Status == "healthy")

	return status
}

// checkerType reports the connector type for metric labelling. Checker itself
// only requires Name and Health, so the type comes off an optional assertion.
func checkerType(c Checker) string {
	if t, ok := c.(interface{ Type() string }); ok {
		return t.Type()
	}
	return "unknown"
}

// RegisterHandlers registers health check handlers on an HTTP mux.
func (m *Manager) RegisterHandlers(mux *http.ServeMux) {
	m.RegisterHandlersUnless(mux, func(string) bool { return false })
}

// RegisterHandlersUnless registers the health handlers, skipping any path the
// caller reports as already taken.
//
// Registering a pattern twice on an http.ServeMux panics, so a service with a
// flow serving /health used to crash during startup rather than start with the
// flow in charge.
func (m *Manager) RegisterHandlersUnless(mux *http.ServeMux, taken func(path string) bool) {
	for path, handler := range map[string]http.HandlerFunc{
		"/health":       m.HealthHandler(),
		"/health/live":  m.LiveHandler(),
		"/health/ready": m.ReadyHandler(),
	} {
		if taken(path) {
			continue
		}
		mux.HandleFunc(path, handler)
	}
}
