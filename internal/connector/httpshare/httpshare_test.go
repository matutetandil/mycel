package httpshare

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"time"
)

// freePort finds a port nothing is listening on.
func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	return port
}

// answering returns a handler that says who it belongs to.
func answering(name string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%s %s", name, r.URL.Path)
	})
}

// ownMux is what a connector hands over: its own mux, with a 404 of its own
// for paths it does not serve.
func ownMux(name string, patterns ...string) http.Handler {
	mux := http.NewServeMux()
	for _, p := range patterns {
		mux.Handle(p, answering(name))
	}
	return mux
}

func get(t *testing.T, port int, path string) (int, string) {
	t.Helper()
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d%s", port, path))
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func acquire(t *testing.T, spec Spec) *Lease {
	t.Helper()
	lease, err := Acquire(spec)
	if err != nil {
		t.Fatalf("acquire %s: %v", spec.Owner, err)
	}
	t.Cleanup(func() { lease.Release(context.Background()) })
	return lease
}

func TestTwoConnectorsAnswerOnOnePort(t *testing.T) {
	port := freePort(t)
	acquire(t, Spec{Owner: "api", Type: "graphql", Port: port,
		Handler: ownMux("api", "/graphql", "/health"), Routes: []string{"/graphql"}, Builtins: []string{"/health"}})
	acquire(t, Spec{Owner: "ops", Type: "rest", Port: port,
		Handler: ownMux("ops", "/cache/invalidate", "/users/{id}"), Routes: []string{"/cache/invalidate", "/users/{id}"}})

	for path, want := range map[string]string{
		"/graphql":          "api /graphql",
		"/cache/invalidate": "ops /cache/invalidate",
		"/users/7":          "ops /users/7",
		"/health":           "api /health",
	} {
		if code, body := get(t, port, path); code != 200 || body != want {
			t.Errorf("GET %s = %d %q, want 200 %q", path, code, body, want)
		}
	}
}

func TestAPathNobodyServesIsAnsweredByTheConnectorThatOpenedThePort(t *testing.T) {
	// Before anyone joined, every request went to the first connector, which
	// answered a path it does not serve itself (a 404, or a 401 from its auth).
	// Joining the port must not change that answer.
	port := freePort(t)
	first := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	})
	acquire(t, Spec{Owner: "ops", Type: "rest", Port: port, Handler: first, Routes: []string{"/a"}})
	acquire(t, Spec{Owner: "api", Type: "graphql", Port: port, Handler: ownMux("api", "/graphql"), Routes: []string{"/graphql"}})

	if code, _ := get(t, port, "/nobody"); code != http.StatusTeapot {
		t.Errorf("unclaimed path answered %d, want the first connector's %d", code, http.StatusTeapot)
	}
}

func TestTheSameRouteOnTwoConnectorsIsRefusedNamingBoth(t *testing.T) {
	port := freePort(t)
	acquire(t, Spec{Owner: "api", Type: "graphql", Port: port, Handler: ownMux("api", "/graphql"), Routes: []string{"/graphql"}})

	_, err := Acquire(Spec{Owner: "ops", Type: "rest", Port: port, Handler: ownMux("ops", "/graphql"), Routes: []string{"/graphql"}})
	if err == nil {
		t.Fatal("two connectors serving /graphql on one port were accepted")
	}
	for _, want := range []string{`"api"`, `"ops"`, `"/graphql"`, fmt.Sprint(port)} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not name %s: %v", want, err)
		}
	}

	// The refused connector left nothing behind: the port still answers as
	// it did.
	if code, body := get(t, port, "/graphql"); code != 200 || body != "api /graphql" {
		t.Errorf("after the refusal GET /graphql = %d %q", code, body)
	}
}

func TestOverlappingPatternsAreRefusedNamingBoth(t *testing.T) {
	// Not the same string, but no request can be routed between them: the
	// mux panics on these, which would crash the service while it starts.
	port := freePort(t)
	acquire(t, Spec{Owner: "a", Type: "rest", Port: port, Handler: ownMux("a", "/items/{id}/x"), Routes: []string{"/items/{id}/x"}})

	_, err := Acquire(Spec{Owner: "b", Type: "rest", Port: port, Handler: ownMux("b", "/{kind}/7/x"), Routes: []string{"/{kind}/7/x"}})
	if err == nil {
		t.Fatal("overlapping patterns on one port were accepted")
	}
	for _, want := range []string{`"a"`, `"b"`, `"/items/{id}/x"`, `"/{kind}/7/x"`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not name %s: %v", want, err)
		}
	}
}

func TestABuiltinYieldsToAnotherConnectorsRoute(t *testing.T) {
	port := freePort(t)
	acquire(t, Spec{Owner: "api", Type: "graphql", Port: port,
		Handler: ownMux("api", "/graphql", "/health"), Routes: []string{"/graphql"}, Builtins: []string{"/health"}})
	acquire(t, Spec{Owner: "ops", Type: "rest", Port: port,
		Handler: ownMux("ops", "/health"), Routes: []string{"/health"}})

	if _, body := get(t, port, "/health"); body != "ops /health" {
		t.Errorf("GET /health answered by %q, want the flow that claims it", body)
	}
}

func TestABuiltinOfTheSecondConnectorIsServed(t *testing.T) {
	// The connector that opened the port serves no /health of its own; the
	// one that joined does, and the port must answer it rather than hand the
	// path to the first connector's 404.
	port := freePort(t)
	acquire(t, Spec{Owner: "ops", Type: "rest", Port: port,
		Handler: ownMux("ops", "/a"), Routes: []string{"/a"}})
	acquire(t, Spec{Owner: "api", Type: "graphql", Port: port,
		Handler: ownMux("api", "/graphql", "/playground"), Routes: []string{"/graphql"}, Builtins: []string{"/playground"}})

	if code, body := get(t, port, "/playground"); code != 200 || body != "api /playground" {
		t.Errorf("GET /playground = %d %q, want the joining connector's built-in", code, body)
	}
}

func TestTwoBuiltinsOnOnePathGoToTheFirstConnector(t *testing.T) {
	port := freePort(t)
	acquire(t, Spec{Owner: "api", Type: "graphql", Port: port,
		Handler: ownMux("api", "/graphql", "/health"), Routes: []string{"/graphql"}, Builtins: []string{"/health"}})
	acquire(t, Spec{Owner: "ops", Type: "rest", Port: port,
		Handler: ownMux("ops", "/x", "/health"), Routes: []string{"/x"}, Builtins: []string{"/health"}})

	if _, body := get(t, port, "/health"); body != "api /health" {
		t.Errorf("GET /health answered by %q, want the first connector", body)
	}
}

func TestAHealthThatChecksNothingYieldsToOneThatDoes(t *testing.T) {
	// The graphql server's /health answers "ok" whatever is going on; a rest
	// connector's runs the service's health checks. Whichever started first,
	// the port has to serve the one a probe can trust.
	for _, graphqlFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("graphql first %v", graphqlFirst), func(t *testing.T) {
			port := freePort(t)
			gql := Spec{Owner: "api", Type: "graphql", Port: port,
				Handler: ownMux("api", "/graphql", "/health"), Routes: []string{"/graphql"}, Fallbacks: []string{"/health"}}
			rest := Spec{Owner: "ops", Type: "rest", Port: port,
				Handler: ownMux("ops", "/a", "/health"), Routes: []string{"/a"}, Builtins: []string{"/health"}}
			if graphqlFirst {
				acquire(t, gql)
				acquire(t, rest)
			} else {
				acquire(t, rest)
				acquire(t, gql)
			}
			if _, body := get(t, port, "/health"); body != "ops /health" {
				t.Errorf("GET /health answered by %q, want the rest connector's health checks", body)
			}
		})
	}
}

func TestConnectorsOnOnePortMustBindTheSameHost(t *testing.T) {
	port := freePort(t)
	acquire(t, Spec{Owner: "api", Type: "graphql", Host: "0.0.0.0", Port: port, Handler: ownMux("api", "/graphql"), Routes: []string{"/graphql"}})

	// Every-interface spelled differently is the same address.
	acquire(t, Spec{Owner: "ops", Type: "rest", Host: "", Port: port, Handler: ownMux("ops", "/a"), Routes: []string{"/a"}})

	_, err := Acquire(Spec{Owner: "local", Type: "rest", Host: "127.0.0.1", Port: port, Handler: ownMux("local", "/b"), Routes: []string{"/b"}})
	if err == nil {
		t.Fatal("a connector binding another host joined the port")
	}
	if !strings.Contains(err.Error(), "127.0.0.1") || !strings.Contains(err.Error(), "same host") {
		t.Errorf("error does not say which hosts differ: %v", err)
	}
}

func TestReleasingTakesTheRoutesAwayAndTheLastClosesThePort(t *testing.T) {
	port := freePort(t)
	first, err := Acquire(Spec{Owner: "api", Type: "graphql", Port: port, Handler: ownMux("api", "/graphql"), Routes: []string{"/graphql"}})
	if err != nil {
		t.Fatal(err)
	}
	second, err := Acquire(Spec{Owner: "ops", Type: "rest", Port: port, Handler: ownMux("ops", "/a"), Routes: []string{"/a"}})
	if err != nil {
		t.Fatal(err)
	}

	if err := second.Release(context.Background()); err != nil {
		t.Fatal(err)
	}
	if code, _ := get(t, port, "/a"); code != http.StatusNotFound {
		t.Errorf("a released connector's route still answered %d", code)
	}
	if code, _ := get(t, port, "/graphql"); code != 200 {
		t.Errorf("the connector still on the port answered %d", code)
	}
	if Holder(port) == "" {
		t.Error("the port has a connector on it and Holder says nobody")
	}

	if err := first.Release(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Released twice is harmless: a connector closed by a reload and again
	// at shutdown.
	if err := first.Release(context.Background()); err != nil {
		t.Errorf("second release: %v", err)
	}
	l, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		t.Fatalf("the port is still taken after the last connector left: %v", err)
	}
	l.Close()
	if Holder(port) != "" {
		t.Error("Holder still names a connector on a closed port")
	}
}

func TestEachConnectorKeepsItsOwnWriteTimeout(t *testing.T) {
	// One server answers for both, but a short limit on one connector must
	// not cut the other's slow requests, nor a long one lift the first's.
	port := freePort(t)
	slow := func(name string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(300 * time.Millisecond)
			fmt.Fprint(w, name)
		})
	}
	acquire(t, Spec{Owner: "short", Type: "rest", Port: port, Handler: slow("short"), Routes: []string{"/short"},
		WriteTimeout: 100 * time.Millisecond})
	acquire(t, Spec{Owner: "long", Type: "graphql", Port: port, Handler: slow("long"), Routes: []string{"/long"},
		WriteTimeout: 5 * time.Second})

	if code, body := get(t, port, "/long"); code != 200 || body != "long" {
		t.Errorf("the connector with a long timeout answered %d %q", code, body)
	}

	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/short", port))
	if err == nil {
		body, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if readErr == nil && string(body) == "short" {
			t.Error("a request past its connector's write timeout was answered in full")
		}
	}
}

func TestPortZeroIsNeverShared(t *testing.T) {
	a := acquire(t, Spec{Owner: "a", Type: "rest", Port: 0, Host: "127.0.0.1", Handler: ownMux("a", "/x"), Routes: []string{"/x"}})
	b := acquire(t, Spec{Owner: "b", Type: "rest", Port: 0, Host: "127.0.0.1", Handler: ownMux("b", "/x"), Routes: []string{"/x"}})
	if a.Addr().String() == b.Addr().String() {
		t.Errorf("two leases on port 0 got the same address %s", a.Addr())
	}
}

func TestAConnectorThatCannotShareIsToldWhoHoldsThePort(t *testing.T) {
	port := freePort(t)
	acquire(t, Spec{Owner: "api", Type: "graphql", Port: port, Handler: ownMux("api", "/graphql"), Routes: []string{"/graphql"}})

	_, listenErr := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if listenErr == nil {
		t.Fatal("expected the port to be taken")
	}
	err := ExplainTaken(listenErr, port)
	if !errors.Is(err, syscall.EADDRINUSE) {
		t.Errorf("the original error is no longer reachable: %v", err)
	}
	for _, want := range []string{`graphql connector "api"`, "only rest and graphql"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not say %q: %v", want, err)
		}
	}

	// A port nobody leased keeps the plain error.
	other := freePort(t)
	plain := errors.New("bind: address already in use")
	if got := ExplainTaken(plain, other); got != plain {
		t.Errorf("an error for a port no connector holds was rewritten: %v", got)
	}
}

func TestASingleConnectorGetsEveryRequestAsBefore(t *testing.T) {
	// Nothing about a port with one connector changes: every request reaches
	// its handler, including paths it does not register.
	port := freePort(t)
	acquire(t, Spec{Owner: "only", Type: "rest", Port: port, Handler: answering("only"), Routes: []string{"/a"}})
	if _, body := get(t, port, "/anything/else"); body != "only /anything/else" {
		t.Errorf("GET /anything/else = %q", body)
	}
}

// The last connector leaving a port waited five seconds for a connection a
// client had opened and never used — what made a shutdown or a hot reload of
// a REST or GraphQL server stall, and a shorter shutdown timeout report the
// close as failed.
func TestReleasingThePortDoesNotWaitForAnUnusedConnection(t *testing.T) {
	port := freePort(t)
	lease, err := Acquire(Spec{Owner: "api", Type: "rest", Port: port, Handler: ownMux("api", "/x"), Routes: []string{"/x"}})
	if err != nil {
		t.Fatal(err)
	}
	unused, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatal(err)
	}
	defer unused.Close()
	time.Sleep(50 * time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start := time.Now()
	if err := lease.Release(ctx); err != nil {
		t.Fatalf("release: %v", err)
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("releasing the port took %v, waiting for a connection that sent nothing", took)
	}
}
