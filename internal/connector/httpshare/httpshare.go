// Package httpshare lets several server connectors answer on one port.
//
// Each HTTP server connector used to open its own listener, so a service
// could not put a GraphQL endpoint and a few REST routes on the same port —
// the second connector failed to start with "address already in use". That is
// how a great many existing services are built (a subgraph at /graphql and an
// operational route or two next to it), and replacing one meant moving its
// REST routes to a new address and reconfiguring every caller.
//
// A connector now leases the port instead of listening on it. The first lease
// opens the listener, later ones add their routes, and the last release shuts
// it down. Each connector keeps its own middleware (CORS, auth, rate limiting)
// and its own timeouts: the shared server only decides which connector a
// request belongs to.
package httpshare

import (
	"context"
	"errors"
	"fmt"
	"github.com/matutetandil/mycel/v3/internal/httpserve"
	"log/slog"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Spec describes one connector's claim on a port.
type Spec struct {
	// Owner and Type name the connector in every message about the port.
	Owner string
	Type  string

	// Host is the address to bind. Empty, "0.0.0.0" and "::" all mean every
	// interface and are treated as the same address.
	Host string
	Port int

	// Handler answers every request routed to this connector: its own mux
	// wrapped in its own middleware.
	Handler http.Handler

	// Routes are the patterns the connector serves, as registered on its own
	// http.ServeMux. Two connectors serving the same route is an error.
	Routes []string

	// Builtins are patterns the connector provides for the service rather
	// than for a flow (/health, /metrics, a playground). They yield to a
	// route of any connector and to an earlier connector's builtin.
	Builtins []string

	// Fallbacks are builtins with nothing behind them — a /health that
	// answers "ok" without checking anything. They yield to everything,
	// including another connector's builtin, so a port with a real health
	// endpoint on it serves that one whichever connector started first.
	Fallbacks []string

	// The connector's own timeouts. They are applied to its requests whether
	// or not the port is shared, so joining a port never changes how long
	// another connector's requests may take.
	ReadTimeout  time.Duration
	WriteTimeout time.Duration
	IdleTimeout  time.Duration

	Logger *slog.Logger
}

// Lease is a connector's place on a shared listener.
type Lease struct {
	shared *sharedServer
	spec   *Spec
	once   sync.Once
}

// sharedServer is one listener and the connectors routed through it.
type sharedServer struct {
	key      string
	host     string
	port     int
	server   *http.Server
	listener net.Listener
	router   atomic.Pointer[http.Handler]
	owners   []*Spec // in order of arrival; the first answers unclaimed paths
	logger   *slog.Logger
}

var (
	mu      sync.Mutex
	servers = map[string]*sharedServer{}
)

// Acquire opens the port for spec, or adds spec's routes to the listener
// already open on it.
//
// Port 0 asks the system for any free port, so a lease on it is never shared.
func Acquire(spec Spec) (*Lease, error) {
	if spec.Logger == nil {
		spec.Logger = slog.Default()
	}
	s := &spec
	host := normalizeHost(spec.Host)

	mu.Lock()
	defer mu.Unlock()

	key := fmt.Sprintf("%d", spec.Port)
	if spec.Port == 0 {
		key = fmt.Sprintf("0/%p", s)
	}

	if shared, ok := servers[key]; ok {
		if shared.host != host {
			first := shared.owners[0]
			return nil, fmt.Errorf("%s connector %q binds %s and %s connector %q binds %s on port %d: "+
				"connectors that share a port must bind the same host",
				spec.Type, spec.Owner, describeHost(host), first.Type, first.Owner, describeHost(shared.host), spec.Port)
		}
		candidate := append(append([]*Spec{}, shared.owners...), s)
		router, err := buildRouter(candidate, spec.Port)
		if err != nil {
			return nil, err
		}
		shared.owners = candidate
		shared.router.Store(&router)
		spec.Logger.Info("sharing port with another connector",
			"connector", spec.Owner, "port", spec.Port, "with", ownerNames(shared.owners[:len(shared.owners)-1]))
		return &Lease{shared: shared, spec: s}, nil
	}

	router, err := buildRouter([]*Spec{s}, spec.Port)
	if err != nil {
		return nil, err
	}

	addr := net.JoinHostPort(host, fmt.Sprintf("%d", spec.Port))
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}

	shared := &sharedServer{
		key:      key,
		host:     host,
		port:     spec.Port,
		listener: listener,
		owners:   []*Spec{s},
		logger:   spec.Logger,
	}
	shared.router.Store(&router)
	shared.server = &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			(*shared.router.Load()).ServeHTTP(w, r)
		}),
		// Header reads are bounded here, everything after them by the
		// connector the request belongs to (see withTimeouts).
		ReadHeaderTimeout: spec.ReadTimeout,
		IdleTimeout:       spec.IdleTimeout,
	}
	servers[key] = shared

	listener = httpserve.DropSilentOnShutdown(shared.server, listener)
	go func() {
		if err := shared.server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			shared.logger.Error("HTTP server error", "port", spec.Port, "error", err)
		}
	}()

	return &Lease{shared: shared, spec: s}, nil
}

// Addr is the address the listener is bound to, with the port the system
// chose when the lease asked for port 0.
func (l *Lease) Addr() net.Addr {
	return l.shared.listener.Addr()
}

// Release takes the connector off the port. The last connector to leave shuts
// the listener down.
func (l *Lease) Release(ctx context.Context) error {
	var err error
	l.once.Do(func() {
		mu.Lock()
		shared := l.shared
		remaining := make([]*Spec, 0, len(shared.owners))
		for _, o := range shared.owners {
			if o != l.spec {
				remaining = append(remaining, o)
			}
		}
		shared.owners = remaining
		if len(remaining) > 0 {
			// The routes left behind were accepted together already, so
			// rebuilding them cannot conflict.
			router, buildErr := buildRouter(remaining, shared.port)
			if buildErr == nil {
				shared.router.Store(&router)
			}
			mu.Unlock()
			return
		}
		delete(servers, shared.key)
		mu.Unlock()
		err = shared.server.Shutdown(ctx)
	})
	return err
}

// Holder names the connectors serving a port, for an error from a connector
// that found the port taken. Empty when no connector leased it.
func Holder(port int) string {
	mu.Lock()
	defer mu.Unlock()
	shared, ok := servers[fmt.Sprintf("%d", port)]
	if !ok || len(shared.owners) == 0 {
		return ""
	}
	return ownerNames(shared.owners)
}

// ExplainTaken turns a listen error from a connector that cannot share a port
// into one that says who holds it and which connectors can share.
func ExplainTaken(err error, port int) error {
	if err == nil {
		return nil
	}
	holder := Holder(port)
	if holder == "" {
		return err
	}
	return fmt.Errorf("%w: port %d is already served by %s; only rest and graphql server connectors can share a port", err, port, holder)
}

// buildRouter routes each pattern to the connector that serves it.
func buildRouter(owners []*Spec, port int) (http.Handler, error) {
	if len(owners) == 1 {
		// One connector on the port: everything goes to it, exactly as when
		// it had a listener of its own.
		return withTimeouts(owners[0]), nil
	}

	mux := http.NewServeMux()
	claimedBy := map[string]*Spec{}
	handlers := make([]http.Handler, len(owners))
	for i, o := range owners {
		handlers[i] = withTimeouts(o)
	}

	for i, o := range owners {
		for _, pattern := range o.Routes {
			if other, taken := claimedBy[pattern]; taken {
				return nil, collision(o, other, pattern, port)
			}
			if err := register(mux, pattern, handlers[i]); err != nil {
				return nil, conflict(o, owners[:i+1], claimedBy, pattern, port, err)
			}
			claimedBy[pattern] = o
		}
	}

	for _, weak := range []bool{false, true} {
		for i, o := range owners {
			patterns := o.Builtins
			if weak {
				patterns = o.Fallbacks
			}
			for _, pattern := range patterns {
				if other, taken := claimedBy[pattern]; taken {
					if other != o {
						o.Logger.Debug("built-in endpoint left to another connector on the shared port",
							"connector", o.Owner, "path", pattern, "served_by", other.Owner, "port", port)
					}
					continue
				}
				if err := register(mux, pattern, handlers[i]); err != nil {
					// A built-in never stops a port from starting: the route
					// it overlaps with belongs to somebody on purpose.
					o.Logger.Debug("built-in endpoint left out on the shared port",
						"connector", o.Owner, "path", pattern, "port", port, "reason", err)
					continue
				}
				claimedBy[pattern] = o
			}
		}
	}

	// A path nobody claims is answered by the connector that opened the port,
	// so its 404 (and anything its middleware says first) is what a caller
	// sees — the same answer the port gave before anyone joined it.
	fallback := handlers[0]
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, pattern := mux.Handler(r); pattern != "" {
			mux.ServeHTTP(w, r)
			return
		}
		fallback.ServeHTTP(w, r)
	}), nil
}

// register adds a pattern, turning the mux's panic on a conflicting pattern
// into an error.
func register(mux *http.ServeMux, pattern string, h http.Handler) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%v", r)
		}
	}()
	mux.Handle(pattern, h)
	return nil
}

func collision(o, other *Spec, pattern string, port int) error {
	return fmt.Errorf("%s connector %q and %s connector %q both serve %q on port %d",
		other.Type, other.Owner, o.Type, o.Owner, pattern, port)
}

// conflict reports two patterns that are not identical but that the mux
// cannot tell apart, naming the connector that registered the other one.
func conflict(o *Spec, earlier []*Spec, claimedBy map[string]*Spec, pattern string, port int, cause error) error {
	msg := cause.Error()
	for p, other := range claimedBy {
		if strings.Contains(msg, `"`+p+`"`) {
			return fmt.Errorf("%s connector %q serves %q and %s connector %q serves %q on port %d, and the two overlap: %v",
				o.Type, o.Owner, pattern, other.Type, other.Owner, p, port, cause)
		}
	}
	return fmt.Errorf("%s connector %q cannot serve %q on port %d next to %s: %v",
		o.Type, o.Owner, pattern, port, ownerNames(earlier[:len(earlier)-1]), cause)
}

// withTimeouts applies a connector's own read and write limits to each of its
// requests. The shared server sets none past the headers, so one connector's
// limits never apply to another's requests.
func withTimeouts(o *Spec) http.Handler {
	next := o.Handler
	read, write := o.ReadTimeout, o.WriteTimeout
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		now := time.Now()
		if read > 0 {
			_ = rc.SetReadDeadline(now.Add(read))
		}
		if write > 0 {
			_ = rc.SetWriteDeadline(now.Add(write))
		}
		next.ServeHTTP(w, r)
	})
}

func normalizeHost(host string) string {
	switch strings.Trim(host, "[]") {
	case "", "0.0.0.0", "::":
		return ""
	}
	return host
}

func describeHost(host string) string {
	if host == "" {
		return "every interface"
	}
	return host
}

func ownerNames(owners []*Spec) string {
	names := make([]string, 0, len(owners))
	for _, o := range owners {
		names = append(names, fmt.Sprintf("%s connector %q", o.Type, o.Owner))
	}
	sort.Strings(names)
	return strings.Join(names, " and ")
}

// Check applies the sharing rules to connectors that have not started, for
// `mycel validate`: every spec on one port must bind the same host, and their
// routes must not collide. Handlers are not needed and are ignored. Specs on
// port 0 are never shared and are skipped.
func Check(specs []Spec) []error {
	byPort := map[int][]*Spec{}
	var ports []int
	for i := range specs {
		s := specs[i]
		if s.Port == 0 {
			continue
		}
		s.Handler = http.NotFoundHandler()
		s.Logger = slog.New(slog.DiscardHandler)
		if _, seen := byPort[s.Port]; !seen {
			ports = append(ports, s.Port)
		}
		byPort[s.Port] = append(byPort[s.Port], &s)
	}
	sort.Ints(ports)

	var errs []error
	for _, port := range ports {
		group := byPort[port]
		if len(group) < 2 {
			continue
		}
		first := group[0]
		hostOK := true
		for _, s := range group[1:] {
			if normalizeHost(s.Host) != normalizeHost(first.Host) {
				errs = append(errs, fmt.Errorf("%s connector %q binds %s and %s connector %q binds %s on port %d: "+
					"connectors that share a port must bind the same host",
					s.Type, s.Owner, describeHost(normalizeHost(s.Host)), first.Type, first.Owner,
					describeHost(normalizeHost(first.Host)), port))
				hostOK = false
			}
		}
		if !hostOK {
			continue
		}
		if _, err := buildRouter(group, port); err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}
