package httpshare

import (
	"context"
	"fmt"
	"net/http"
	"runtime/debug"
	"sync"
	"time"
)

// A request that outlives its connector's write timeout (#154).
//
// Past the write deadline net/http closes the connection without a response.
// The client saw EOF or "other side closed", which routers and HTTP clients
// read as a transport error and retry, so one slow request against a loaded
// database became several. Nothing was logged, and the flow ran to the end for
// a client that was gone.
//
// So shortly before the deadline, a request that has not started its response
// is answered by the connector (504, or a GraphQL error) and its context is
// cancelled, which stops the flow's queries. Whatever the handler writes after
// that is discarded. A response already under way cannot be replaced, so it
// keeps going under the write deadline as before; an upgrade takes the
// connection over and has no response to answer with.

// ErrRequestTimedOut is the cause of a request context cancelled because its
// time ran out.
var ErrRequestTimedOut = fmt.Errorf("request ran out of time: %w", context.DeadlineExceeded)

// answerMargin is how long before the write deadline a request is answered:
// enough to write the answer before the connection is closed under it.
func answerMargin(write time.Duration) time.Duration {
	margin := write / 10
	if margin > time.Second {
		margin = time.Second
	}
	return margin
}

// withTimeouts applies a connector's own read and write limits to each of its
// requests. The shared server sets none past the headers, so one connector's
// limits never apply to another's requests.
func withTimeouts(o *Spec) http.Handler {
	next := o.Handler
	read, write := o.ReadTimeout, o.WriteTimeout
	onTimeout := o.OnTimeout
	if onTimeout == nil {
		onTimeout = func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "request timed out", http.StatusGatewayTimeout)
		}
	}
	logger := o.Logger
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		now := time.Now()
		if read > 0 {
			_ = rc.SetReadDeadline(now.Add(read))
		}
		if write > 0 {
			_ = rc.SetWriteDeadline(now.Add(write))
		}
		if write <= 0 || r.Header.Get("Upgrade") != "" {
			next.ServeHTTP(w, r)
			return
		}

		ctx, cancel := context.WithCancelCause(r.Context())
		defer cancel(nil)
		g := &guardedWriter{w: w, header: w.Header().Clone()}

		done := make(chan struct{})
		var panicked interface{}
		var stack []byte
		go func() {
			defer func() {
				if p := recover(); p != nil {
					panicked, stack = p, debug.Stack()
				}
				close(done)
			}()
			next.ServeHTTP(g, r.WithContext(ctx))
		}()

		timer := time.NewTimer(write - answerMargin(write))
		defer timer.Stop()
		select {
		case <-done:
		case <-timer.C:
			if g.answerInstead(func(w http.ResponseWriter) { onTimeout(w, r) }) {
				cancel(ErrRequestTimedOut)
				if logger != nil {
					logger.Warn("a request ran out of time and was answered with a timeout",
						"connector", o.Owner, "method", r.Method, "path", r.URL.Path, "write_timeout", write)
				}
				// The handler goes on alone until it sees the cancellation;
				// what it writes is discarded, and a panic is only logged.
				go func() {
					<-done
					if panicked != nil && panicked != http.ErrAbortHandler && logger != nil {
						logger.Error("handler panicked after its request timed out",
							"connector", o.Owner, "panic", fmt.Sprint(panicked), "stack", string(stack))
					}
				}()
				return
			}
			<-done
		}
		if panicked != nil {
			// Raised where net/http recovers handler panics, as before.
			panic(panicked)
		}
	})
}

// guardedWriter lets either the handler or the timeout write the response,
// never both. The handler's headers are kept apart until it writes, so the
// timeout answer never shares a header map with a handler still running.
type guardedWriter struct {
	w      http.ResponseWriter
	header http.Header

	mu       sync.Mutex
	started  bool
	timedOut bool
}

func (g *guardedWriter) Header() http.Header { return g.header }

// start sends the handler's headers. Called with mu held.
func (g *guardedWriter) start() {
	if g.started {
		return
	}
	g.started = true
	dst := g.w.Header()
	for k := range dst {
		delete(dst, k)
	}
	for k, v := range g.header {
		dst[k] = v
	}
}

func (g *guardedWriter) WriteHeader(code int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.timedOut {
		return
	}
	first := !g.started
	g.start()
	if first {
		g.w.WriteHeader(code)
	}
}

func (g *guardedWriter) Write(b []byte) (int, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.timedOut {
		return 0, http.ErrHandlerTimeout
	}
	g.start()
	return g.w.Write(b)
}

func (g *guardedWriter) Flush() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.timedOut {
		return
	}
	g.start()
	if f, ok := g.w.(http.Flusher); ok {
		f.Flush()
	}
}

// FlushError lets http.ResponseController flush through the guard.
func (g *guardedWriter) FlushError() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.timedOut {
		return http.ErrHandlerTimeout
	}
	g.start()
	return http.NewResponseController(g.w).Flush()
}

// SetWriteDeadline and SetReadDeadline pass through, as on the plain writer.
func (g *guardedWriter) SetWriteDeadline(t time.Time) error {
	return http.NewResponseController(g.w).SetWriteDeadline(t)
}

func (g *guardedWriter) SetReadDeadline(t time.Time) error {
	return http.NewResponseController(g.w).SetReadDeadline(t)
}

// answerInstead writes answer if the handler has not started its response,
// and from then on discards the handler's writes. It reports whether it did.
func (g *guardedWriter) answerInstead(answer func(http.ResponseWriter)) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.started {
		return false
	}
	g.timedOut = true
	answer(g.w)
	_ = http.NewResponseController(g.w).Flush()
	return true
}

// Timeouts are a server connector's read_timeout, write_timeout and
// idle_timeout.
type Timeouts struct {
	Read, Write, Idle time.Duration
}

// ReadTimeouts reads the three attributes from a connector's properties,
// keeping def for each one not written. "0s" means no limit. A value that is
// not a duration is an error rather than the default, which would leave a
// limit in place that the file says is something else.
func ReadTimeouts(props map[string]interface{}, def Timeouts) (Timeouts, error) {
	out := def
	for _, f := range []struct {
		name string
		dst  *time.Duration
	}{{"read_timeout", &out.Read}, {"write_timeout", &out.Write}, {"idle_timeout", &out.Idle}} {
		v, written := props[f.name]
		if !written || v == nil {
			continue
		}
		s, ok := v.(string)
		if !ok {
			return def, fmt.Errorf("%s must be a duration such as \"60s\", got %v", f.name, v)
		}
		d, err := time.ParseDuration(s)
		if err != nil || d < 0 {
			return def, fmt.Errorf("%s = %q is not a duration such as \"60s\" (\"0s\" for no limit)", f.name, s)
		}
		*f.dst = d
	}
	return out, nil
}

// sameIdle refuses connectors on one port that disagree about idle_timeout:
// a kept-alive connection belongs to the port, not to a connector, so there
// is only one value to apply.
func sameIdle(group []*Spec, port int) error {
	first := group[0]
	for _, s := range group[1:] {
		if s.IdleTimeout != first.IdleTimeout {
			return fmt.Errorf("%s connector %q has idle_timeout %v and %s connector %q has %v on port %d: "+
				"connectors that share a port must agree on idle_timeout, which applies to the port's connections",
				s.Type, s.Owner, s.IdleTimeout, first.Type, first.Owner, first.IdleTimeout, port)
		}
	}
	return nil
}
