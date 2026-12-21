// Package rest provides a REST HTTP connector for exposing endpoints.
package rest

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/matutetandil/mycel/v3/internal/codec"
	"github.com/matutetandil/mycel/v3/internal/connector"
	"github.com/matutetandil/mycel/v3/internal/connector/httpshare"
	"github.com/matutetandil/mycel/v3/internal/flow"
	"github.com/matutetandil/mycel/v3/internal/health"
	"github.com/matutetandil/mycel/v3/internal/metrics"
	"github.com/matutetandil/mycel/v3/internal/ratelimit"
)

// HandlerFunc is a function that handles a flow request.
type HandlerFunc func(ctx context.Context, input map[string]interface{}) (interface{}, error)

// Connector exposes HTTP endpoints as a REST API.
type Connector struct {
	name          string
	port          int
	lease         *httpshare.Lease
	mux           *http.ServeMux
	mounted       map[string]http.HandlerFunc
	cors          *CORSConfig
	authConfig    *AuthConfig
	authenticator *Authenticator
	logger        *slog.Logger
	health        *health.Manager
	metrics       *metrics.Registry
	rateLimiter   *ratelimit.Limiter
	defaultFormat string // default format for request/response ("json", "xml")
	// exposeHeaders narrows input.headers to the names listed; nil keeps
	// every header.
	exposeHeaders []string
	environment   string // runtime environment (development, staging, production)

	// timeouts are the server's read, write and idle limits (#154).
	timeouts httpshare.Timeouts

	mu       sync.Mutex
	handlers map[string]HandlerFunc
	// formats holds the codec a flow declared for its operation, keyed the same
	// way as handlers.
	formats    map[string]string
	pathParams map[string][]string // maps path pattern to param names

	// routes and builtins are the patterns setupRoutes put on mux, kept so
	// the connector can share its port: a route of another connector on the
	// same pattern is an error, a builtin (/health, /metrics) yields.
	routes    []string
	builtins  []string
	fallbacks []string

	// started is atomic rather than guarded by mu, because Health reads it
	// from the health manager's own goroutine while the runtime is still
	// starting servers — an unsynchronised read that the race detector caught
	// on CI. A health check must also never be able to block on a mutex held
	// by something slower than it is.
	started atomic.Bool
}

// CORSConfig holds CORS configuration.
type CORSConfig struct {
	Origins []string
	Methods []string
	Headers []string
}

// New creates a new REST connector.
func New(name string, port int, cors *CORSConfig, logger *slog.Logger) *Connector {
	if logger == nil {
		logger = slog.Default()
	}

	return &Connector{
		name:       name,
		port:       port,
		mux:        http.NewServeMux(),
		mounted:    make(map[string]http.HandlerFunc),
		cors:       cors,
		logger:     logger,
		handlers:   make(map[string]HandlerFunc),
		pathParams: make(map[string][]string),
		timeouts:   DefaultTimeouts,
	}
}

// DefaultTimeouts are a rest connector's limits when none are written.
var DefaultTimeouts = httpshare.Timeouts{Read: 15 * time.Second, Write: 15 * time.Second, Idle: 60 * time.Second}

// SetTimeouts sets the server's read, write and idle limits.
func (c *Connector) SetTimeouts(t httpshare.Timeouts) { c.timeouts = t }

// answerTimeout answers a request that ran out of time: a 504 the caller can
// read, with the connector's CORS headers so a browser can read it too,
// rather than a closed connection that clients retry.
func (c *Connector) answerTimeout(w http.ResponseWriter, r *http.Request) {
	c.corsMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.writeJSON(w, http.StatusGatewayTimeout, map[string]string{"error": "request timed out"})
	})).ServeHTTP(w, r)
}

// Name returns the connector name.
func (c *Connector) Name() string {
	return c.name
}

// Type returns the connector type.
func (c *Connector) Type() string {
	return "rest"
}

// Connect is a no-op for REST connector (connection happens on Start).
func (c *Connector) Connect(ctx context.Context) error {
	return nil
}

// Close takes the connector off its port, stopping the listener if no other
// connector shares it.
func (c *Connector) Close(ctx context.Context) error {
	c.mu.Lock()
	lease := c.lease
	c.lease = nil
	c.mu.Unlock()
	if lease != nil {
		return lease.Release(ctx)
	}
	return nil
}

// Health checks if the connector is healthy.
func (c *Connector) Health(ctx context.Context) error {
	if !c.started.Load() {
		return fmt.Errorf("server not started")
	}
	return nil
}

// RegisterRoute registers a flow handler for an operation.
// Operation format: "METHOD /path" e.g., "GET /users", "POST /users", "GET /users/:id"
// Multiple flows can register for the same operation (fan-out): the first handler
// returns the HTTP response, additional handlers run concurrently as fire-and-forget.
// SetOperationFormat records the format a flow declared for one operation, so
// that the request is decoded and the answer encoded in it.
//
// The runtime already put the format on the context it hands the flow, but the
// request is read and the response written against the HTTP request's own
// context, which never saw it — so `format = "xml"` on a REST flow decoded
// whatever Content-Type said and answered in JSON regardless. The format
// example advertised an XML endpoint that returned JSON.
func (c *Connector) SetOperationFormat(operation, format string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.formats == nil {
		c.formats = make(map[string]string)
	}
	c.formats[operation] = format
}

func (c *Connector) RegisterRoute(operation string, handler func(ctx context.Context, input map[string]interface{}) (interface{}, error)) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if existing, ok := c.handlers[operation]; ok {
		c.handlers[operation] = HandlerFunc(connector.ChainRequestResponse(
			connector.HandlerFunc(existing),
			connector.HandlerFunc(handler),
			c.logger,
		))
		c.logger.Info("fan-out: multiple flows registered", "operation", operation)
	} else {
		c.handlers[operation] = handler
	}
}

// MountHandler attaches a plain HTTP handler at an exact path.
//
// Flows are the usual way a path comes to exist, but some belong to the service
// rather than to a flow — the auth endpoints are the case this exists for. They
// are registered when the server starts, and a flow that claims the same path
// wins, on the same reasoning as the built-in health endpoints.
func (c *Connector) MountHandler(pattern string, handler http.HandlerFunc) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.mounted[pattern] = handler
}

// SetHealthManager sets the health manager for this connector.
func (c *Connector) SetHealthManager(h *health.Manager) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.health = h
}

// SetMetrics sets the metrics registry for this connector.
func (c *Connector) SetMetrics(m *metrics.Registry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.metrics = m
}

// SetRateLimiter sets the rate limiter for this connector.
func (c *Connector) SetRateLimiter(rl *ratelimit.Limiter) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rateLimiter = rl
}

// Start starts the HTTP server.
func (c *Connector) Start(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.started.Load() {
		return fmt.Errorf("server already started")
	}

	// Setup routes
	c.setupRoutes()

	// Build middleware chain
	var handler http.Handler = c.mux

	// Apply rate limiting if configured
	if c.rateLimiter != nil {
		handler = c.rateLimiter.Middleware(handler)
		c.logger.Info("rate limiting enabled")
	}

	// Apply CORS
	handler = c.corsMiddleware(handler)

	// Apply authentication if configured
	if c.authConfig != nil {
		handler = c.authMiddleware(handler)
		c.logger.Info("authentication enabled", "type", c.authConfig.Type)
	}

	// Take the port before reporting success.
	//
	// ListenAndServe was called inside a goroutine, so a port already in use
	// was an error logged from a background thread while startup carried on:
	// the banner said "listening on :3000", the service said "Ready", the
	// health endpoint said healthy, and nothing was listening. A deployment
	// looked fine and answered nothing.
	//
	// The port is leased rather than listened on, so a graphql server or
	// another rest connector declaring the same port adds its routes to this
	// listener instead of failing to start.
	lease, err := httpshare.Acquire(httpshare.Spec{
		Owner:        c.name,
		Type:         "rest",
		Port:         c.port,
		Handler:      handler,
		Routes:       c.routes,
		Builtins:     c.builtins,
		Fallbacks:    c.fallbacks,
		ReadTimeout:  c.timeouts.Read,
		WriteTimeout: c.timeouts.Write,
		IdleTimeout:  c.timeouts.Idle,
		OnTimeout:    c.answerTimeout,
		Logger:       c.logger,
	})
	if err != nil {
		return fmt.Errorf("rest connector %q cannot listen on port %d: %w", c.name, c.port, err)
	}
	c.lease = lease

	c.started.Store(true)
	return nil
}

// setupRoutes configures all registered routes on the mux.
func (c *Connector) setupRoutes() {
	// Group handlers by path to handle multiple methods
	pathHandlers := make(map[string]map[string]HandlerFunc)
	pathFormats := make(map[string]map[string]string)

	for operation, handler := range c.handlers {
		method, origPath := parseOperation(operation)

		// Extract param names from original path (e.g., :id, :user_id)
		paramNames := extractParamNames(origPath)

		// Convert :param to {param} for Go 1.22+ mux
		path := convertPathParams(origPath)

		// Store param names for this path
		c.pathParams[path] = paramNames

		if _, ok := pathHandlers[path]; !ok {
			pathHandlers[path] = make(map[string]HandlerFunc)
		}
		pathHandlers[path][method] = handler
		if format := c.formats[operation]; format != "" {
			if _, ok := pathFormats[path]; !ok {
				pathFormats[path] = make(map[string]string)
			}
			pathFormats[path][method] = format
		}
	}

	// Register combined handlers for each path
	registered := make(map[string]bool, len(pathHandlers))
	for path, methods := range pathHandlers {
		handlers := methods // capture for closure
		formats := pathFormats[path]
		paramNames := c.pathParams[path]
		registered[path] = true
		c.routes = append(c.routes, path)
		c.mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			c.handleRequest(w, r, handlers, formats, paramNames)
		})
	}

	// The built-in endpoints come last and yield to a flow that claimed the
	// same path. Registering the same pattern twice panics the mux, which
	// turned a flow serving /health — an ordinary thing to write, and what the
	// named-operations example did — into a crash while the service was still
	// starting. An explicit flow is a deliberate choice, so it wins.
	claimed := func(path string) bool {
		if registered[path] {
			c.logger.Info("built-in endpoint replaced by a flow", "path", path)
			return true
		}
		return false
	}

	// Handlers the service mounted itself, such as the auth endpoints.
	for pattern, handler := range c.mounted {
		if claimed(pattern) {
			continue
		}
		// A builtin on a shared port: the service mounts the same auth
		// endpoints on every rest connector, so two of them sharing a port
		// both bring /auth/login, and that is one endpoint, not a collision.
		c.builtins = append(c.builtins, pattern)
		c.mux.HandleFunc(pattern, handler)
	}

	// Health check endpoints
	if c.health != nil {
		// Use the health manager for full health checks
		c.health.RegisterHandlersUnless(c.mux, func(path string) bool {
			if claimed(path) {
				return true
			}
			c.builtins = append(c.builtins, path)
			return false
		})
	} else if !claimed("/health") {
		// Checks nothing: on a shared port it yields to a /health that does.
		c.fallbacks = append(c.fallbacks, "/health")
		// Fallback to simple health check
		c.mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
		})
	}

	// Metrics endpoint
	if c.metrics != nil && !claimed("/metrics") {
		c.builtins = append(c.builtins, "/metrics")
		c.mux.Handle("/metrics", c.metrics.Handler())
	}
}

// handleRequest processes an HTTP request.
func (c *Connector) handleRequest(w http.ResponseWriter, r *http.Request, handlers map[string]HandlerFunc, formats map[string]string, paramNames []string) {
	start := time.Now()
	path := r.URL.Path

	// The flow's declared format, put where the request decoding and the
	// response encoding both look for it.
	if format := formats[r.Method]; format != "" {
		r = r.WithContext(codec.WithFormat(r.Context(), format))
	}

	// Track in-flight requests
	if c.metrics != nil {
		c.metrics.IncRequestsInFlight(r.Method, path)
		defer c.metrics.DecRequestsInFlight(r.Method, path)
	}

	// RFC 10008: advertise QUERY support (and the accepted media types) for
	// this path via the Accept-Query response header, on every response.
	if _, hasQuery := handlers["QUERY"]; hasQuery {
		w.Header().Set("Accept-Query", "application/json, application/xml")
	}

	handler, ok := handlers[r.Method]
	if !ok {
		if c.metrics != nil {
			c.metrics.RecordRequest(r.Method, path, "405", time.Since(start))
		}
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// RFC 10008: a QUERY request with content MUST declare its media type.
	if r.Method == "QUERY" && r.ContentLength != 0 && r.Header.Get("Content-Type") == "" {
		if c.metrics != nil {
			c.metrics.RecordRequest(r.Method, path, "415", time.Since(start))
		}
		http.Error(w, "QUERY requires a Content-Type header", http.StatusUnsupportedMediaType)
		return
	}

	// Build input from request
	input, err := c.buildInput(r, paramNames)
	if err != nil {
		if c.metrics != nil {
			c.metrics.RecordRequest(r.Method, path, "400", time.Since(start))
		}
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	// Execute flow handler
	result, err := handler(r.Context(), input)
	duration := time.Since(start)

	// Fire deferred on_drop closure (no-op on success / no on_drop
	// aspects). The flow handler defers firing so fan-out aggregation
	// can suppress losers; for sync REST there is no fan-out, so this
	// just fires inline as before.
	flow.FireDropAspect(r.Context(), result)

	// A gate that dropped the message answers in Mycel's words, not in Go's.
	//
	// The value a drop produces is an internal struct, and it went to the
	// caller as one: capitalised field names, a MessageID and a MaxRequeue
	// that mean nothing over HTTP, and a Detail carrying the very expression
	// that rejected them — `input.tenant == 'acme'` handed to the client that
	// just failed it. Renaming a field would also have changed the API
	// silently, since nothing here was ever chosen.
	result = describeDrop(result)

	if err != nil {
		status := c.writeError(w, err)
		if c.metrics != nil {
			c.metrics.RecordRequest(r.Method, path, strconv.Itoa(status), duration)
		}
		return
	}

	// Check for http_status_code override in response (from response block)
	statusCode := http.StatusOK
	if resultMap, ok := result.(map[string]interface{}); ok {
		if code, found := connector.ExtractStatusCode(resultMap, "http_status_code"); found {
			statusCode = code
		}
	}

	// Extract and apply response headers from aspects
	result = c.applyResponseHeaders(w, result)

	// Check for binary response (e.g., PDF, images)
	if c.writeBinaryResponse(w, statusCode, result) {
		if c.metrics != nil {
			c.metrics.RecordRequest(r.Method, path, strconv.Itoa(statusCode), duration)
		}
		return
	}

	// Write response using format-aware codec
	c.writeResponse(w, r, statusCode, result)
	if c.metrics != nil {
		c.metrics.RecordRequest(r.Method, path, strconv.Itoa(statusCode), duration)
	}
}

// buildInput extracts input data from the HTTP request.
func (c *Connector) buildInput(r *http.Request, paramNames []string) (map[string]interface{}, error) {
	input := make(map[string]interface{})

	// Path parameters (from Go 1.22+ pattern matching)
	// Extract all named path parameters based on the route definition
	for _, name := range paramNames {
		if val := r.PathValue(name); val != "" {
			input[name] = val
		}
	}

	// Query parameters
	for key, values := range r.URL.Query() {
		if len(values) == 1 {
			input[key] = values[0]
		} else {
			input[key] = values
		}
	}

	// Request headers (available as input.headers in transforms/CEL)
	input["headers"] = connector.InboundHeaders(r.Header, c.exposeHeaders)

	// Body for POST/PUT/PATCH/QUERY/DELETE — auto-detect format from
	// Content-Type. QUERY (RFC 10008) is a safe read method whose query lives
	// in the body. DELETE was left out, so a flow declared as `DELETE /keys`
	// with a JSON body of ids received no fields at all — not an error, an
	// empty input, which usually falls through to whatever the "no arguments"
	// branch does. RFC 9110 does not forbid a body on DELETE and "delete these
	// ids" is how a selective endpoint is shaped; a body-less DELETE stays
	// what it was, since an empty body decodes nothing.
	if r.Method == "POST" || r.Method == "PUT" || r.Method == "PATCH" || r.Method == "QUERY" || r.Method == "DELETE" {
		ct := r.Header.Get("Content-Type")

		// Handle multipart/form-data (file uploads)
		if strings.HasPrefix(ct, "multipart/form-data") {
			c.parseMultipart(r, input)
		} else {
			// Determine codec: flow-level format override > Content-Type detection > connector default
			var bodyCodec codec.Codec
			if ctxFormat := codec.FormatFromContext(r.Context()); ctxFormat != "" {
				bodyCodec = codec.Get(ctxFormat)
			} else if ct != "" {
				bodyCodec = codec.DetectFromContentType(ct)
			} else if c.defaultFormat != "" {
				bodyCodec = codec.Get(c.defaultFormat)
			} else {
				bodyCodec = codec.Get("json")
			}

			bodyBytes, err := io.ReadAll(r.Body)
			if err != nil {
				return nil, fmt.Errorf("could not read request body: %w", err)
			}
			if len(bodyBytes) > 0 {
				decoded, decodeErr := bodyCodec.Decode(bodyBytes)
				if decodeErr != nil {
					// A body that does not parse is a bad request, not an
					// empty one. Dropping the error here made a corrupt
					// payload indistinguishable from no payload: the flow ran
					// against an empty input and answered 200, or blamed a
					// missing key in a 500.
					return nil, fmt.Errorf("could not decode request body: %w", decodeErr)
				}
				for k, v := range decoded {
					input[k] = v
				}
			}
		}
	}

	return input, nil
}

// describeDrop turns the internal result of a dropped message into the answer
// an HTTP caller gets: that it was not processed, and which gate decided so.
// Anything else — the requeue counts a queue consumer needs, the detail meant
// for the log — stays inside.
func describeDrop(result interface{}) interface{} {
	dropped, ok := result.(*flow.FilteredResultWithPolicy)
	if !ok {
		return result
	}
	answer := map[string]interface{}{"status": "dropped"}
	if dropped.Reason != "" {
		answer["reason"] = dropped.Reason
	}
	return answer
}

// extractParamNames extracts parameter names from a path pattern.
// Example: "/orders/:id/:user_id" returns ["id", "user_id"]
func extractParamNames(path string) []string {
	var names []string
	parts := strings.Split(path, "/")
	for _, part := range parts {
		if len(part) > 0 && part[0] == ':' {
			names = append(names, part[1:])
		}
	}
	return names
}

// writeResponse writes a response using the appropriate codec.
// It checks for a flow-level format override in the context, then falls back
// to the connector's default format, and finally to JSON.
func (c *Connector) writeResponse(w http.ResponseWriter, r *http.Request, status int, data interface{}) {
	var respCodec codec.Codec
	if r != nil {
		if ctxFormat := codec.FormatFromContext(r.Context()); ctxFormat != "" {
			respCodec = codec.Get(ctxFormat)
		}
	}
	if respCodec == nil && c.defaultFormat != "" {
		respCodec = codec.Get(c.defaultFormat)
	}
	if respCodec == nil {
		respCodec = codec.Get("json")
	}

	w.Header().Set("Content-Type", respCodec.ContentType())
	w.WriteHeader(status)

	if data != nil {
		encoded, err := respCodec.Encode(data)
		if err != nil {
			c.logger.Error("Failed to encode response", slog.Any("error", err))
			return
		}
		w.Write(encoded)
	}
}

// parseMultipart extracts multipart/form-data fields and files into the input map.
// Form fields are added directly. Files are added as maps with metadata.
func (c *Connector) parseMultipart(r *http.Request, input map[string]interface{}) {
	// 32 MB max memory (rest spills to temp files)
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		return
	}

	// Regular form fields
	for key, values := range r.MultipartForm.Value {
		if len(values) == 1 {
			input[key] = values[0]
		} else {
			input[key] = values
		}
	}

	// File fields, published under `input.files.<field>` — which is what the
	// REST page documents and what nothing did: they were only ever put flat
	// on the input, so every transform written from the documentation failed
	// with "no such key: files". The flat key stays as well, for
	// configurations written against what the code did rather than what the
	// page said.
	//
	// The grouping is also the only unambiguous form: a form carrying a text
	// field and a file of the same name has one overwrite the other when both
	// are flat.
	uploaded := make(map[string]interface{})
	for key, fileHeaders := range r.MultipartForm.File {
		var files []map[string]interface{}
		for _, fh := range fileHeaders {
			file, err := fh.Open()
			if err != nil {
				continue
			}
			data, err := io.ReadAll(file)
			file.Close()
			if err != nil {
				continue
			}

			files = append(files, map[string]interface{}{
				"filename":     fh.Filename,
				"size":         fh.Size,
				"content_type": fh.Header.Get("Content-Type"),
				"data":         base64.StdEncoding.EncodeToString(data),
			})
		}
		if len(files) == 1 {
			input[key] = files[0]
			uploaded[key] = files[0]
		} else if len(files) > 0 {
			input[key] = files
			uploaded[key] = files
		}
	}

	if len(uploaded) > 0 {
		input["files"] = uploaded
	}
}

// applyResponseHeaders extracts _response_headers from the result wrapper
// (injected by aspect response enrichment) and sets them as HTTP headers.
// Returns the unwrapped data for normal response writing.
func (c *Connector) applyResponseHeaders(w http.ResponseWriter, data interface{}) interface{} {
	wrapper, ok := data.(map[string]interface{})
	if !ok {
		return data
	}

	headersRaw, hasHeaders := wrapper["_response_headers"]
	innerData, hasData := wrapper["_data"]
	if !hasHeaders || !hasData {
		return data
	}

	// Set HTTP headers
	if headers, ok := headersRaw.(map[string]string); ok {
		for k, v := range headers {
			w.Header().Set(k, v)
		}
	}

	return innerData
}

// writeBinaryResponse checks if the result contains binary data (_binary + _content_type)
// and writes it as a raw binary HTTP response. Returns true if handled.
func (c *Connector) writeBinaryResponse(w http.ResponseWriter, status int, data interface{}) bool {
	resultMap, ok := data.(map[string]interface{})
	if !ok {
		return false
	}

	binaryData, hasBinary := resultMap["_binary"]
	contentType, hasContentType := resultMap["_content_type"]
	if !hasBinary || !hasContentType {
		return false
	}

	ct, _ := contentType.(string)
	if ct == "" {
		return false
	}

	var raw []byte
	switch v := binaryData.(type) {
	case []byte:
		raw = v
	case string:
		// Assume base64-encoded
		decoded, err := base64.StdEncoding.DecodeString(v)
		if err != nil {
			c.logger.Error("Failed to decode binary response", slog.Any("error", err))
			return false
		}
		raw = decoded
	default:
		return false
	}

	w.Header().Set("Content-Type", ct)

	// Set Content-Disposition if filename is provided
	if filename, ok := resultMap["_filename"].(string); ok && filename != "" {
		w.Header().Set("Content-Disposition", fmt.Sprintf("inline; filename=%q", filename))
	}

	w.WriteHeader(status)
	w.Write(raw)
	return true
}

// writeJSON writes a JSON response (used by internal endpoints like health/errors).
func (c *Connector) writeJSON(w http.ResponseWriter, status int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)

	if data != nil {
		if err := json.NewEncoder(w).Encode(data); err != nil {
			c.logger.Error("Failed to encode response", slog.Any("error", err))
		}
	}
}

// writeError writes an error response.
func (c *Connector) writeError(w http.ResponseWriter, err error) int {
	// Check for FlowError with custom response
	var flowErr *flow.FlowError
	if errors.As(err, &flowErr) {
		// Set custom headers
		for k, v := range flowErr.Headers {
			w.Header().Set(k, v)
		}
		c.writeJSON(w, flowErr.Status, flowErr.Body)
		return flowErr.Status
	}

	// Whose fault the failure was is decided by type, not by reading the
	// message. See connector.ClientFault: the message contains names the
	// author of the flow chose, so a response field called `invalidated`
	// used to make every failure in that mapping a 400 — and a 400 was
	// taken as licence to quote the error back in production.
	status := http.StatusInternalServerError
	if connector.ClientFault(err) {
		status = http.StatusBadRequest
	}

	// What the caller is told follows from the same answer rather than from
	// the status, so a 4xx chosen for any other reason cannot publish
	// internal text.
	c.writeJSON(w, status, map[string]string{
		"error": connector.FailureMessage(err, c.environment, http.StatusText(status)),
	})
	return status
}

// corsMiddleware adds CORS headers to responses.
func (c *Connector) corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c.cors != nil {
			// Explicit CORS config — use it
			origin := r.Header.Get("Origin")
			if c.isOriginAllowed(origin) {
				w.Header().Set("Access-Control-Allow-Origin", origin)
			}

			w.Header().Set("Access-Control-Allow-Methods", strings.Join(c.cors.Methods, ", "))
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")

			// Handle preflight
			if isPreflight(r) {
				w.WriteHeader(http.StatusOK)
				return
			}
		} else if c.environment != "production" && c.environment != "prod" {
			// No CORS config + non-production: permissive CORS (allow all origins)
			origin := r.Header.Get("Origin")
			if origin != "" {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				w.Header().Set("Access-Control-Allow-Methods", "GET, HEAD, POST, PUT, PATCH, DELETE, QUERY, OPTIONS")
				w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")

				if isPreflight(r) {
					w.WriteHeader(http.StatusOK)
					return
				}
			}
		}

		next.ServeHTTP(w, r)
	})
}

// isPreflight reports whether this is a CORS preflight rather than an OPTIONS
// request meant for a flow.
//
// A preflight is an OPTIONS carrying Access-Control-Request-Method; the browser
// always sends it. Answering every OPTIONS as preflight made a flow that serves
// OPTIONS unreachable whenever CORS was configured — it was registered, it
// appeared in the banner, and the middleware replied before it was ever asked.
func isPreflight(r *http.Request) bool {
	return r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != ""
}

// isOriginAllowed checks if the origin is allowed by CORS config.
func (c *Connector) isOriginAllowed(origin string) bool {
	if c.cors == nil || len(c.cors.Origins) == 0 {
		return false
	}

	for _, allowed := range c.cors.Origins {
		if allowed == "*" || allowed == origin {
			return true
		}
	}

	return false
}

// parseOperation splits "METHOD /path" into method and path.
func parseOperation(op string) (method, path string) {
	parts := strings.SplitN(op, " ", 2)
	if len(parts) == 2 {
		return parts[0], parts[1]
	}
	return "GET", op
}

// convertPathParams converts :param to {param} for Go 1.22+ mux.
func convertPathParams(path string) string {
	// Replace :param with {param}
	result := strings.Builder{}
	i := 0
	for i < len(path) {
		if path[i] == ':' {
			// Find end of param name
			j := i + 1
			for j < len(path) && path[j] != '/' {
				j++
			}
			paramName := path[i+1 : j]
			result.WriteString("{")
			result.WriteString(paramName)
			result.WriteString("}")
			i = j
		} else {
			result.WriteByte(path[i])
			i++
		}
	}
	return result.String()
}

// InboundOnly implements connector.InboundOnly: this connector listens.
func (c *Connector) InboundOnly() bool { return true }

// RoutePattern is the pattern an operation such as "GET /users/:id" is served
// under on the connector's mux ("/users/{id}"). The method is dispatched
// inside the handler, so two methods on one path share a pattern.
func RoutePattern(operation string) string {
	_, path := parseOperation(operation)
	return convertPathParams(path)
}
