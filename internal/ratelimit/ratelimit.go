// Package ratelimit provides rate limiting functionality for Mycel services.
package ratelimit

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/matutetandil/mycel/v3/internal/clientip"
)

// Config holds rate limiting configuration.
type Config struct {
	// Enabled enables rate limiting.
	Enabled bool

	// RequestsPerSecond is the rate limit in requests per second.
	RequestsPerSecond float64

	// Burst is the maximum burst size.
	Burst int

	// KeyExtractor specifies how to extract the rate limit key.
	// Options: "ip", "header:<name>", "query:<name>", "combined"
	KeyExtractor string

	// HeaderName is the header to use when KeyExtractor is "header:<name>".
	HeaderName string

	// ExcludePaths are paths that bypass rate limiting.
	ExcludePaths []string

	// EnableHeaders adds rate limit headers to responses.
	EnableHeaders bool

	// Storage specifies the storage backend: "" (in-memory) or a cache connector name for distributed rate limiting.
	Storage string

	// ClientIP resolves the caller's address. Nil uses clientip.Default(),
	// the resolver built from the service's trusted_proxies.
	ClientIP *clientip.Resolver
}

// RefuseFunc answers a request the limiter refused. Each protocol answers in
// its own shape — a GraphQL error body, a SOAP fault — on top of the 429
// status and Retry-After header the limiter has already set.
type RefuseFunc func(w http.ResponseWriter, r *http.Request)

// RefuseJSON is the default answer: a JSON body naming the limit.
func RefuseJSON(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusTooManyRequests)
	fmt.Fprintf(w, `{"error": "rate limit exceeded", "retry_after": 1}`)
}

// Limiter implements rate limiting logic.
type Limiter struct {
	config     *Config
	limiters   map[string]*clientLimiter
	mu         sync.RWMutex
	cleanup    *time.Ticker
	done       chan struct{}
	redisStore *RedisStore // optional Redis backend for distributed rate limiting
}

type clientLimiter struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

// New creates a new rate limiter.
func New(config *Config) *Limiter {
	if config == nil {
		config = &Config{
			Enabled:           false,
			RequestsPerSecond: 100,
			Burst:             200,
			KeyExtractor:      "ip",
		}
	}

	l := &Limiter{
		config:   config,
		limiters: make(map[string]*clientLimiter),
		done:     make(chan struct{}),
	}

	// Start cleanup goroutine
	l.cleanup = time.NewTicker(time.Minute)
	go l.cleanupLoop()

	return l
}

// Middleware returns an HTTP middleware that applies rate limiting.
func (l *Limiter) Middleware(next http.Handler) http.Handler {
	return l.Handler(next, RefuseJSON)
}

// Handler applies rate limiting in front of next and answers a refused request
// with refuse, which writes the status and body; the limiter sets Retry-After
// (and the X-RateLimit-* headers when enabled) before calling it.
func (l *Limiter) Handler(next http.Handler, refuse RefuseFunc) http.Handler {
	if refuse == nil {
		refuse = RefuseJSON
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !l.config.Enabled || l.Excluded(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}

		allowed, remaining := l.take(l.extractKey(r))

		if l.config.EnableHeaders {
			l.addHeaders(w, remaining)
		}

		if !allowed {
			w.Header().Set("Retry-After", "1")
			refuse(w, r)
			return
		}

		next.ServeHTTP(w, r)
	})
}

// Enabled reports whether the limiter refuses anything at all.
func (l *Limiter) Enabled() bool { return l != nil && l.config.Enabled }

// Excluded reports whether path is one the configuration exempts. Paths are
// matched as prefixes; a gRPC server passes the full method name.
func (l *Limiter) Excluded(path string) bool {
	for _, p := range l.config.ExcludePaths {
		if strings.HasPrefix(path, p) {
			return true
		}
	}
	return false
}

// AllowRequest counts one request from a caller the protocol identifies by
// remoteAddr and header, for servers whose requests are not http.Requests
// (gRPC, TCP). header may be nil; it is read for the key_extractor's header
// and for forwarded addresses from a trusted proxy.
func (l *Limiter) AllowRequest(remoteAddr string, header func(name string) []string) bool {
	if !l.Enabled() {
		return true
	}
	allowed, _ := l.take(l.keyFor(remoteAddr, header))
	return allowed
}

// take counts one request for key, in Redis when the limit is shared between
// instances and locally otherwise, and says whether it is allowed and how much
// room is left.
func (l *Limiter) take(key string) (bool, int) {
	if l.redisStore != nil {
		allowed, remaining, err := l.redisStore.Allow(context.Background(), key, l.windowLimit(), time.Second)
		if err == nil {
			return allowed, remaining
		}
		// Redis down: fall back to counting locally rather than refusing
		// everyone or letting everyone through.
	}
	limiter := l.getLimiter(key)
	allowed := limiter.Allow()
	remaining := int(limiter.Tokens())
	if remaining < 0 {
		remaining = 0
	}
	return allowed, remaining
}

// windowLimit is how many requests a one-second window allows when counted in
// Redis.
func (l *Limiter) windowLimit() int {
	if l.config.Burst > 0 {
		return l.config.Burst
	}
	return int(l.config.RequestsPerSecond)
}

// SetRedisStore sets a Redis store for distributed rate limiting.
// When set, Allow/AllowKey will use Redis instead of in-memory storage.
func (l *Limiter) SetRedisStore(store *RedisStore) {
	l.redisStore = store
}

// Allow checks if a request with the given key is allowed.
func (l *Limiter) Allow(key string) bool {
	if !l.config.Enabled {
		return true
	}
	allowed, _ := l.take(key)
	return allowed
}

// AllowN checks if n requests with the given key are allowed.
func (l *Limiter) AllowN(key string, n int) bool {
	if !l.config.Enabled {
		return true
	}
	return l.getLimiter(key).AllowN(time.Now(), n)
}

// Wait blocks until a request is allowed or context is cancelled.
func (l *Limiter) Wait(ctx context.Context, key string) error {
	if !l.config.Enabled {
		return nil
	}
	return l.getLimiter(key).Wait(ctx)
}

// Close stops the limiter and releases resources.
func (l *Limiter) Close() {
	close(l.done)
	l.cleanup.Stop()
}

// extractKey extracts the rate limit key from the request.
func (l *Limiter) extractKey(r *http.Request) string {
	if strings.HasPrefix(l.config.KeyExtractor, "query:") {
		if val := r.URL.Query().Get(strings.TrimPrefix(l.config.KeyExtractor, "query:")); val != "" {
			return val
		}
		return l.getIP(r)
	}
	return l.keyFor(r.RemoteAddr, func(name string) []string { return r.Header.Values(name) })
}

// keyFor is the rate limit key of a caller identified by its connection
// address and a header lookup.
func (l *Limiter) keyFor(remoteAddr string, header func(name string) []string) string {
	ip := l.resolver().Resolve(remoteAddr, header)
	first := func(name string) string {
		if header == nil {
			return ""
		}
		for _, v := range header(name) {
			if v != "" {
				return v
			}
		}
		return ""
	}
	switch {
	case strings.HasPrefix(l.config.KeyExtractor, "header:"):
		if val := first(strings.TrimPrefix(l.config.KeyExtractor, "header:")); val != "" {
			return val
		}
		return ip
	case l.config.KeyExtractor == "combined":
		return fmt.Sprintf("%s:%s", ip, first("User-Agent"))
	default:
		return ip
	}
}

func (l *Limiter) resolver() *clientip.Resolver {
	if l.config.ClientIP != nil {
		return l.config.ClientIP
	}
	return clientip.Default()
}

// getIP is the client address of an HTTP request.
func (l *Limiter) getIP(r *http.Request) string {
	return l.resolver().FromRequest(r)
}

// getLimiter gets or creates a rate limiter for the key.
func (l *Limiter) getLimiter(key string) *rate.Limiter {
	l.mu.RLock()
	cl, exists := l.limiters[key]
	l.mu.RUnlock()

	if exists {
		l.mu.Lock()
		cl.lastSeen = time.Now()
		l.mu.Unlock()
		return cl.limiter
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	// Double-check
	if cl, exists = l.limiters[key]; exists {
		cl.lastSeen = time.Now()
		return cl.limiter
	}

	limiter := rate.NewLimiter(rate.Limit(l.config.RequestsPerSecond), l.config.Burst)
	l.limiters[key] = &clientLimiter{
		limiter:  limiter,
		lastSeen: time.Now(),
	}

	return limiter
}

// addHeaders adds rate limit headers to the response.
func (l *Limiter) addHeaders(w http.ResponseWriter, remaining int) {
	w.Header().Set("X-RateLimit-Limit", fmt.Sprintf("%d", l.config.Burst))
	w.Header().Set("X-RateLimit-Remaining", fmt.Sprintf("%d", remaining))
	w.Header().Set("X-RateLimit-Reset", fmt.Sprintf("%d", time.Now().Add(time.Second).Unix()))
}

// cleanupLoop removes stale limiters.
func (l *Limiter) cleanupLoop() {
	for {
		select {
		case <-l.done:
			return
		case <-l.cleanup.C:
			l.mu.Lock()
			threshold := time.Now().Add(-3 * time.Minute)
			for key, cl := range l.limiters {
				if cl.lastSeen.Before(threshold) {
					delete(l.limiters, key)
				}
			}
			l.mu.Unlock()
		}
	}
}

// PerEndpointConfig holds rate limit configuration for specific endpoints.
type PerEndpointConfig struct {
	Path              string
	Method            string
	RequestsPerSecond float64
	Burst             int
}

// EndpointLimiter provides per-endpoint rate limiting.
type EndpointLimiter struct {
	global    *Limiter
	endpoints map[string]*Limiter
	mu        sync.RWMutex
}

// NewEndpointLimiter creates a new endpoint-aware rate limiter.
func NewEndpointLimiter(globalConfig *Config, endpoints []PerEndpointConfig) *EndpointLimiter {
	el := &EndpointLimiter{
		global:    New(globalConfig),
		endpoints: make(map[string]*Limiter),
	}

	for _, ep := range endpoints {
		key := fmt.Sprintf("%s:%s", ep.Method, ep.Path)
		el.endpoints[key] = New(&Config{
			Enabled:           true,
			RequestsPerSecond: ep.RequestsPerSecond,
			Burst:             ep.Burst,
			KeyExtractor:      globalConfig.KeyExtractor,
		})
	}

	return el
}

// Middleware returns an HTTP middleware for endpoint rate limiting.
func (el *EndpointLimiter) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Check endpoint-specific limiter first
		key := fmt.Sprintf("%s:%s", r.Method, r.URL.Path)

		el.mu.RLock()
		limiter, exists := el.endpoints[key]
		el.mu.RUnlock()

		if exists {
			limiter.Middleware(next).ServeHTTP(w, r)
			return
		}

		// Fall back to global limiter
		el.global.Middleware(next).ServeHTTP(w, r)
	})
}

// Close closes all limiters.
func (el *EndpointLimiter) Close() {
	el.global.Close()
	for _, l := range el.endpoints {
		l.Close()
	}
}

// AllowKey checks if a request with the given key is allowed.
// Returns true if the request is allowed, false if rate limited.
// This method is useful for programmatic rate limiting outside of HTTP middleware.
func (l *Limiter) AllowKey(key string) bool {
	return l.Allow(key)
}

// AllowKeyN checks if n requests with the given key are allowed.
// Returns true if the requests are allowed, false if rate limited.
func (l *Limiter) AllowKeyN(key string, n int) bool {
	if !l.config.Enabled {
		return true
	}
	limiter := l.getLimiter(key)
	return limiter.AllowN(time.Now(), n)
}

// ErrRateLimited is returned when a request is rate limited.
var ErrRateLimited = errors.New("rate limit exceeded")
