package ratelimit

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The HTTP middleware is how every server applies the service-wide limit, and
// it counted locally even when the configuration named a shared store: with
// three replicas and storage = "redis", each replica allowed the full limit.
func TestTheMiddlewareCountsInTheSharedStore(t *testing.T) {
	store, _ := redisStore(t, "")
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })

	var replicas []http.Handler
	for i := 0; i < 2; i++ {
		l := New(&Config{Enabled: true, RequestsPerSecond: 3, Burst: 3, KeyExtractor: "ip", EnableHeaders: true})
		defer l.Close()
		l.SetRedisStore(store)
		replicas = append(replicas, l.Middleware(ok))
	}

	atStartOfWindow()
	allowed := 0
	var last *httptest.ResponseRecorder
	for i := 0; i < 6; i++ {
		r := httptest.NewRequest(http.MethodPost, "/orders", nil)
		r.RemoteAddr = "203.0.113.10:1234"
		w := httptest.NewRecorder()
		replicas[i%2].ServeHTTP(w, r)
		if w.Code == http.StatusOK {
			allowed++
		}
		last = w
	}
	if allowed != 3 {
		t.Fatalf("allowed %d of 6 across two replicas, want 3: the limit is one count", allowed)
	}
	if got := last.Header().Get("X-RateLimit-Remaining"); got != "0" {
		t.Errorf("remaining = %q, want what the shared store says (0)", got)
	}
}

func TestAProtocolAnswersARefusalInItsOwnShape(t *testing.T) {
	l := New(&Config{Enabled: true, RequestsPerSecond: 1, Burst: 1, KeyExtractor: "ip"})
	defer l.Close()
	h := l.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}), func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/graphql-response+json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"errors":[{"message":"rate limit exceeded"}]}`))
	})
	var w *httptest.ResponseRecorder
	for i := 0; i < 2; i++ {
		w = httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/graphql", nil))
	}
	if w.Code != http.StatusTooManyRequests || !strings.Contains(w.Body.String(), `"errors"`) {
		t.Fatalf("refusal = %d %q", w.Code, w.Body.String())
	}
	if w.Header().Get("Retry-After") == "" {
		t.Error("no Retry-After on a refusal answered by the protocol")
	}
}

func TestACallerThatIsNotAnHTTPRequestIsCounted(t *testing.T) {
	l := New(&Config{Enabled: true, RequestsPerSecond: 1, Burst: 2, KeyExtractor: "header:x-tenant"})
	defer l.Close()

	md := map[string][]string{"x-tenant": {"acme"}}
	header := func(name string) []string { return md[strings.ToLower(name)] }
	if !l.AllowRequest("203.0.113.1:5000", header) || !l.AllowRequest("203.0.113.2:5000", header) {
		t.Fatal("first two requests of the tenant refused")
	}
	if l.AllowRequest("203.0.113.3:5000", header) {
		t.Error("third request of the same tenant allowed, from a new address")
	}
	// Without the header the address is the key.
	if !l.AllowRequest("203.0.113.3:5000", nil) {
		t.Error("a caller with its own address refused")
	}

	off := New(&Config{Enabled: false})
	defer off.Close()
	for i := 0; i < 5; i++ {
		if !off.AllowRequest("203.0.113.1:1", nil) {
			t.Fatal("a disabled limiter refused")
		}
	}
}

func TestExcludedPathsMatchAsPrefixes(t *testing.T) {
	l := New(&Config{Enabled: true, ExcludePaths: []string{"/health", "/grpc.health.v1.Health/"}})
	defer l.Close()
	for path, want := range map[string]bool{
		"/health/ready":                true,
		"/grpc.health.v1.Health/Check": true,
		"/orders":                      false,
		"/shop.Orders/Create":          false,
	} {
		if got := l.Excluded(path); got != want {
			t.Errorf("Excluded(%q) = %v", path, got)
		}
	}
}
