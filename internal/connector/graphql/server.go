package graphql

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"

	"github.com/graphql-go/graphql"
	"github.com/matutetandil/mycel/v3/internal/connector"
	"github.com/matutetandil/mycel/v3/internal/connector/httpshare"
	"github.com/matutetandil/mycel/v3/internal/ratelimit"
	"github.com/matutetandil/mycel/v3/internal/validate"
)

// TypeSchema is an alias for validate.TypeSchema for use in HCL-first mode.
type TypeSchema = validate.TypeSchema

// ServerConnector exposes a GraphQL API endpoint.
type ServerConnector struct {
	name                string
	config              *ServerConfig
	schemaBuilder       *SchemaBuilder
	schema              *graphql.Schema
	lease               *httpshare.Lease
	mux                 *http.ServeMux
	logger              *slog.Logger
	mu                  sync.RWMutex
	started             bool
	schemaBuilt         bool
	subscriptionManager *SubscriptionManager

	// routes, builtins and fallbacks are the patterns setupHandlers put on
	// mux, so the server can share its port with rest connectors: another
	// connector's route on one of these is an error, a builtin (the
	// playground) or a fallback (/health) yields.
	routes    []string
	builtins  []string
	fallbacks []string

	// defaults fills in the values the schema says a caller may leave out.
	// See input_defaults.go: the library refuses an omitted non-null value
	// even when the schema gives it a default.
	defaults *defaultFiller

	// environment decides how much a caller is told about a failure. Only
	// the REST connector used to ask: every other server, this one
	// included, encoded the raw error text into its response in production
	// as anywhere else.
	environment string

	// rateLimiter is the service-wide limit, set by the runtime when the
	// service writes a rate_limit block. Nil means unlimited.
	rateLimiter *ratelimit.Limiter
}

// SetRateLimiter sets the service-wide rate limiter (runtime.RateLimitRegistrar).
func (c *ServerConnector) SetRateLimiter(rl *ratelimit.Limiter) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rateLimiter = rl
}

// NewServer creates a new GraphQL server connector.
func NewServer(name string, config *ServerConfig, logger *slog.Logger) *ServerConnector {
	if logger == nil {
		logger = slog.Default()
	}

	// Set defaults
	if config.Host == "" {
		config.Host = "0.0.0.0"
	}
	if config.Port == 0 {
		config.Port = 4000
	}
	if config.Endpoint == "" {
		config.Endpoint = "/graphql"
	}
	if config.PlaygroundPath == "" {
		config.PlaygroundPath = "/playground"
	}

	return &ServerConnector{
		name:          name,
		config:        config,
		schemaBuilder: NewSchemaBuilder(),
		mux:           http.NewServeMux(),
		logger:        logger,
	}
}

// Name returns the connector name.
func (c *ServerConnector) Name() string {
	return c.name
}

// Type returns the connector type.
func (c *ServerConnector) Type() string {
	return "graphql"
}

// Connect initializes the GraphQL server.
func (c *ServerConnector) Connect(ctx context.Context) error {
	// Federation is on unless the configuration says otherwise: every GraphQL
	// server exposes _service { sdl } so gateways (Apollo Router, Cosmo) can
	// discover and compose it without being told to.
	//
	// `enabled` was parsed and then never read, so a server told
	// `federation { enabled = false }` published its whole schema through
	// _service anyway — which is the one reason anybody writes that.
	version := 2
	federate := true
	if c.config.Federation != nil {
		federate = c.config.Federation.Enabled
		if c.config.Federation.Version > 0 {
			version = c.config.Federation.Version
		}
	}
	if federate {
		c.schemaBuilder.EnableFederation(version)
	}
	c.logger.Debug("federation",
		"enabled", federate,
		"version", version,
		"connector", c.name,
	)

	// Load SDL schema if path is provided
	if c.config.Schema.Path != "" {
		if err := c.schemaBuilder.LoadSDL(c.config.Schema.Path); err != nil {
			return fmt.Errorf("failed to load GraphQL schema: %w", err)
		}
		c.logger.Info("loaded GraphQL schema from file",
			"path", c.config.Schema.Path,
			"connector", c.name,
		)
	}

	return nil
}

// LoadHCLTypes loads type schemas from HCL for HCL-first mode.
// This converts HCL type definitions to GraphQL types.
func (c *ServerConnector) LoadHCLTypes(types map[string]*TypeSchema) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if len(types) == 0 {
		return nil
	}

	if err := c.schemaBuilder.LoadHCLTypes(types); err != nil {
		return fmt.Errorf("failed to load HCL types: %w", err)
	}

	c.logger.Info("loaded HCL types for GraphQL",
		"count", len(types),
		"connector", c.name,
	)

	return nil
}

// RegisterRouteWithReturnType registers a handler with a specific return type.
// Use this for HCL-first mode where the return type is specified in the flow config.
func (c *ServerConnector) RegisterRouteWithReturnType(operation string, handler func(ctx context.Context, input map[string]interface{}) (interface{}, error), returnType string) {
	c.RegisterRouteWithArgs(operation, handler, returnType, nil)
}

// RegisterRouteWithArgs registers a handler with return type and typed arguments.
// If args is nil or empty, falls back to generic JSON input argument.
func (c *ServerConnector) RegisterRouteWithArgs(operation string, handler func(ctx context.Context, input map[string]interface{}) (interface{}, error), returnType string, args []*ArgDef) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if err := c.schemaBuilder.RegisterHandlerWithArgs(operation, handler, returnType, args); err != nil {
		c.logger.Error("failed to register GraphQL handler with args",
			"operation", operation,
			"returnType", returnType,
			"argCount", len(args),
			"error", err,
		)
		return
	}

	c.logger.Debug("registered GraphQL handler with return type",
		"operation", operation,
		"returnType", returnType,
		"argCount", len(args),
		"connector", c.name,
	)
}

// RegisterEntity registers a federated entity for resolution by this subgraph.
func (c *ServerConnector) RegisterEntity(typeName string, keys []EntityKey, resolver EntityResolver) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.schemaBuilder.RegisterEntity(typeName, keys, resolver)
	c.logger.Debug("registered federated entity",
		"type", typeName,
		"connector", c.name,
	)
}

// IsFederationEnabled returns true if Federation is enabled.
func (c *ServerConnector) IsFederationEnabled() bool {
	return c.schemaBuilder.IsFederationEnabled()
}

// Close shuts down the GraphQL server.
func (c *ServerConnector) Close(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	// Close subscription manager first
	if c.subscriptionManager != nil {
		c.subscriptionManager.Close()
	}

	if c.lease != nil && c.started {
		c.logger.Info("shutting down GraphQL server", "connector", c.name)
		lease := c.lease
		c.lease = nil
		return lease.Release(ctx)
	}

	return nil
}

// Health checks if the connector is healthy.
func (c *ServerConnector) Health(ctx context.Context) error {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if !c.started {
		return nil // Not started yet is OK
	}

	return nil
}

// RegisterRoute registers a flow handler for a GraphQL operation.
// Operation format: "Query.fieldName" or "Mutation.fieldName"
// This method implements the runtime.RouteRegistrar interface.
func (c *ServerConnector) RegisterRoute(operation string, handler func(ctx context.Context, input map[string]interface{}) (interface{}, error)) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if err := c.schemaBuilder.RegisterHandler(operation, handler); err != nil {
		c.logger.Error("failed to register GraphQL handler",
			"operation", operation,
			"error", err,
		)
		return
	}

	c.logger.Debug("registered GraphQL handler",
		"operation", operation,
		"connector", c.name,
	)
}

// Start launches the HTTP server.
func (c *ServerConnector) Start(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.started {
		return nil
	}

	// Build schema from registered handlers
	schema, err := c.schemaBuilder.Build()
	if err != nil {
		return fmt.Errorf("failed to build GraphQL schema: %w", err)
	}
	c.schema = schema
	c.schemaBuilt = true
	c.defaults = newDefaultFiller(schema)

	// Initialize subscription manager if subscriptions are configured
	if c.config.Subscriptions != nil && c.config.Subscriptions.Enabled {
		c.subscriptionManager = NewSubscriptionManagerWithTimings(
			c.schema, c.logger,
			c.config.Subscriptions.KeepAliveInterval,
			c.config.Subscriptions.ConnectionTimeout,
		)
		// Share PubSub between SchemaBuilder (for Subscribe resolvers) and
		// SubscriptionManager (for WebSocket client delivery)
		c.subscriptionManager.pubsub = c.schemaBuilder.GetPubSub()
		c.logger.Info("initialized GraphQL subscription manager",
			"connector", c.name,
		)
	}

	// Set up HTTP handlers
	c.setupHandlers()

	// Take the port before reporting success: ListenAndServe inside a
	// goroutine meant a port already in use was logged from a background
	// thread while startup carried on, and the service reported itself ready
	// with nothing listening.
	//
	// The port is leased rather than listened on, so rest connectors that
	// declare the same port add their routes to this listener.
	timeouts := c.config.Timeouts
	if timeouts == (httpshare.Timeouts{}) {
		timeouts = DefaultServerTimeouts
	}
	lease, err := httpshare.Acquire(httpshare.Spec{
		Owner:        c.name,
		Type:         "graphql",
		Host:         c.config.Host,
		Port:         c.config.Port,
		Handler:      c.corsMiddleware(c.limited(c.mux)),
		Routes:       c.routes,
		Builtins:     c.builtins,
		Fallbacks:    c.fallbacks,
		ReadTimeout:  timeouts.Read,
		WriteTimeout: timeouts.Write,
		IdleTimeout:  timeouts.Idle,
		OnTimeout:    c.answerTimeout,
		Logger:       c.logger,
	})
	if err != nil {
		return fmt.Errorf("graphql connector %q cannot listen on port %d: %w", c.name, c.config.Port, err)
	}
	c.lease = lease

	c.logger.Info("starting GraphQL server",
		"address", fmt.Sprintf("%s:%d", c.config.Host, c.config.Port),
		"endpoint", c.config.Endpoint,
		"playground", c.config.Playground,
		"connector", c.name,
	)

	c.started = true
	return nil
}

// setupHandlers configures the HTTP handlers.
func (c *ServerConnector) setupHandlers() {
	// GraphQL endpoint
	c.mux.HandleFunc(c.config.Endpoint, c.handleGraphQL)
	c.routes = append(c.routes, c.config.Endpoint)

	// Playground endpoint
	if c.config.Playground {
		c.mux.HandleFunc(c.config.PlaygroundPath, c.handlePlayground)
		c.builtins = append(c.builtins, c.config.PlaygroundPath)
	}

	// Subscriptions WebSocket endpoint
	if c.subscriptionManager != nil {
		subscriptionPath := "/subscriptions"
		if c.config.Subscriptions != nil && c.config.Subscriptions.Path != "" {
			subscriptionPath = c.config.Subscriptions.Path
		}
		c.mux.HandleFunc(subscriptionPath, c.subscriptionManager.Handler())
		c.routes = append(c.routes, subscriptionPath)
		c.logger.Info("registered GraphQL subscription endpoint",
			"path", subscriptionPath,
			"connector", c.name,
		)
	}

	// Health check
	// It checks nothing, so on a shared port it yields to a rest connector's
	// /health, which runs the service's health checks.
	c.fallbacks = append(c.fallbacks, "/health")
	c.mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
	})
}

// handleGraphQL handles GraphQL requests.
func (c *ServerConnector) handleGraphQL(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	// Only allow POST and GET
	if r.Method != http.MethodPost && r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var request GraphQLRequest

	// Parse request based on method
	if r.Method == http.MethodPost {
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			writeGraphQLError(w, "Invalid JSON request body", http.StatusBadRequest)
			return
		}
	} else {
		// GET request - parse from query params
		request.Query = r.URL.Query().Get("query")
		request.OperationName = r.URL.Query().Get("operationName")
		if vars := r.URL.Query().Get("variables"); vars != "" {
			if err := json.Unmarshal([]byte(vars), &request.Variables); err != nil {
				writeGraphQLError(w, "Invalid variables JSON", http.StatusBadRequest)
				return
			}
		}
	}

	if request.Query == "" {
		writeGraphQLError(w, "Query is required", http.StatusBadRequest)
		return
	}

	// Refuse introspection when it is turned off. The schema is a map of
	// everything the service can do, so publishing it is a choice; the
	// attribute was accepted by the parser and read by nothing, which meant
	// asking for it to be off left it on.
	if !c.config.Introspection && queryUsesIntrospection(request.Query) {
		// A GraphQL client reads errors from the body, so the refusal is a 200
		// carrying an errors array rather than an HTTP status.
		writeGraphQLError(w, "introspection is disabled", http.StatusOK)
		return
	}

	// Share resolutions across the fields of this request, so that independent
	// fields overlap and identical ones run once.
	ctx := WithResolutions(r.Context())

	// The request's headers, for every resolver of this request to put in its
	// flow's input — never through the arguments, where a client could set
	// them with a variable.
	ctx = withInboundHeaders(ctx, connector.InboundHeaders(r.Header, c.config.ExposeHeaders))

	// A value the schema gives a default may be left out of the request.
	query, variables := c.defaults.apply(request.Query, request.Variables, request.OperationName)

	// Execute GraphQL query
	result := graphql.Do(graphql.Params{
		Schema:         *c.schema,
		RequestString:  query,
		VariableValues: variables,
		OperationName:  request.OperationName,
		Context:        ctx,
	})

	// In production a failure inside a flow is not described to the caller.
	// See withheldFailures: a malformed query still is, because that is the
	// caller's own to fix.
	result.Errors = withheldFailures(result.Errors, c.environment)

	// Write response
	if err := json.NewEncoder(w).Encode(result); err != nil {
		c.logger.Error("failed to encode GraphQL response",
			"error", err,
			"connector", c.name,
		)
	}
}

// handlePlayground serves the GraphiQL IDE.
func (c *ServerConnector) handlePlayground(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html")
	w.Write([]byte(GraphiQLHTML(c.config.Endpoint)))
}

// corsMiddleware adds CORS headers to responses.
func (c *ServerConnector) corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Default CORS headers
		origins := "*"
		methods := "GET, POST, OPTIONS"
		headers := "Content-Type, Authorization"

		if c.config.CORS != nil {
			if len(c.config.CORS.Origins) > 0 {
				origins = strings.Join(c.config.CORS.Origins, ", ")
			}
			if len(c.config.CORS.Methods) > 0 {
				methods = strings.Join(c.config.CORS.Methods, ", ")
			}
			if len(c.config.CORS.Headers) > 0 {
				headers = strings.Join(c.config.CORS.Headers, ", ")
			}
		}

		w.Header().Set("Access-Control-Allow-Origin", origins)
		w.Header().Set("Access-Control-Allow-Methods", methods)
		w.Header().Set("Access-Control-Allow-Headers", headers)

		if c.config.CORS != nil && c.config.CORS.AllowCredentials {
			w.Header().Set("Access-Control-Allow-Credentials", "true")
		}

		// Handle preflight
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusOK)
			return
		}

		next.ServeHTTP(w, r)
	})
}

// Port returns the configured port.
func (c *ServerConnector) Port() int {
	return c.config.Port
}

// RegisterSubscription registers a subscription field in the GraphQL schema.
// The field name becomes the PubSub topic. When data is published to this topic,
// all WebSocket subscribers receive the event.
func (c *ServerConnector) RegisterSubscription(fieldName string, returnType string) {
	c.RegisterSubscriptionWithFilter(fieldName, returnType, "")
}

// RegisterSubscriptionWithFilter registers a subscription field with an optional CEL filter.
// The filter expression is evaluated for each subscriber. If it returns false, the message is skipped.
// Available variables in the filter: input (published data), context.auth (subscriber's connection params).
func (c *ServerConnector) RegisterSubscriptionWithFilter(fieldName string, returnType string, filter string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	// Use a no-op handler — the subscription resolver uses PubSub internally
	handler := func(ctx context.Context, input map[string]interface{}) (interface{}, error) {
		return input, nil
	}

	operation := "Subscription." + fieldName
	if err := c.schemaBuilder.RegisterHandlerWithArgs(operation, handler, returnType, nil); err != nil {
		c.logger.Error("failed to register subscription",
			"field", fieldName,
			"error", err,
		)
		return
	}

	// Set filter if provided
	if filter != "" {
		c.schemaBuilder.SetSubscriptionFilter(fieldName, filter)
	}

	c.logger.Debug("registered GraphQL subscription",
		"field", fieldName,
		"returnType", returnType,
		"filter", filter,
		"connector", c.name,
	)
}

// Publish sends data to all subscribers of a topic.
// Use this from flows to trigger subscription updates.
func (c *ServerConnector) Publish(topic string, data interface{}) {
	// Publish via PubSub (shared with subscription resolvers and WebSocket manager)
	c.schemaBuilder.GetPubSub().Publish(topic, data)
}

// GetSubscriptionManager returns the subscription manager for advanced usage.
func (c *ServerConnector) GetSubscriptionManager() *SubscriptionManager {
	return c.subscriptionManager
}

// answerTimeout answers a request that ran out of time (#154) with a GraphQL
// error a client or router can read, rather than a closed connection that
// they retry as a transport failure. A 200, as for any other field error, so
// nothing treats it as one.
func (c *ServerConnector) answerTimeout(w http.ResponseWriter, r *http.Request) {
	c.corsMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(GraphQLResponse{
			Errors: []GraphQLError{{
				Message:    "request timed out",
				Extensions: map[string]interface{}{"code": "TIMEOUT"},
			}},
		})
	})).ServeHTTP(w, r)
}

// limited applies the service-wide rate limit in front of h, before a request
// is read or parsed: one HTTP request is one count, however many operations
// it batches. Inside the CORS middleware, so a browser can read the refusal.
func (c *ServerConnector) limited(h http.Handler) http.Handler {
	if c.rateLimiter == nil {
		return h
	}
	c.logger.Info("rate limiting enabled", "connector", c.name)
	return c.rateLimiter.Handler(h, refuseRateLimited)
}

// refuseRateLimited answers a request over the limit with a 429 whose body is
// a GraphQL error a client can read, with a code to branch on.
func refuseRateLimited(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusTooManyRequests)
	json.NewEncoder(w).Encode(GraphQLResponse{
		Errors: []GraphQLError{{
			Message:    "rate limit exceeded",
			Extensions: map[string]interface{}{"code": "RATE_LIMITED"},
		}},
	})
}

// writeGraphQLError writes a GraphQL error response.
func writeGraphQLError(w http.ResponseWriter, message string, status int) {
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(GraphQLResponse{
		Errors: []GraphQLError{
			{Message: message},
		},
	})
}

// Ensure ServerConnector implements the required interfaces.
var (
	_ connector.Connector = (*ServerConnector)(nil)
)

// InboundOnly implements connector.InboundOnly: this connector listens.
func (c *ServerConnector) InboundOnly() bool { return true }

// introspectionField matches a selection of one of the introspection meta
// fields. The leading boundary keeps it from firing on a field whose name
// merely ends in the text, such as my__schema.
var introspectionField = regexp.MustCompile(`(^|[^_A-Za-z0-9])__(schema|type)\b`)

// graphQLString matches a block string or an ordinary one, escapes included.
var graphQLString = regexp.MustCompile(`"""(?s:.*?)"""|"(?:[^"\\]|\\.)*"`)

// queryUsesIntrospection reports whether a query asks about the schema itself.
//
// String literals are removed first: a search whose term happens to be
// "__schema" is an ordinary query, and refusing it would be a puzzling failure
// in a service that simply has a search field.
func queryUsesIntrospection(query string) bool {
	withoutStrings := graphQLString.ReplaceAllString(query, `""`)
	return introspectionField.MatchString(strings.ToLower(withoutStrings))
}
