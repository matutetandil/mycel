// Package httpserve holds what every HTTP server Mycel runs needs around
// net/http.
package httpserve

import (
	"net"
	"net/http"
	"sync"
	"sync/atomic"
)

// DropSilentOnShutdown returns ln wrapped so that srv.Shutdown closes the
// connections that never sent a byte, instead of waiting for them.
//
// http.Server.Shutdown waits for every connection to go idle, and it counts a
// connection that was accepted but has not sent its first request (StateNew)
// as busy until it is five seconds old (Go issue 22682). Clients open those all
// the time: a browser preconnects, a load balancer keeps a warm pool, Go's own
// Transport dials a spare. Each one held a shutdown — and every hot reload,
// which closes and restarts the servers — for five seconds, and a shutdown
// timeout shorter than that reported the close as failed.
//
// A connection that sent nothing has no request in flight, so closing it loses
// nothing: the client dials again, and finds the new server or none. One that
// sent anything, or that was hijacked (a WebSocket), is left to Shutdown.
// Serve srv on the returned listener.
func DropSilentOnShutdown(srv *http.Server, ln net.Listener) net.Listener {
	t := &tracked{Listener: ln, conns: map[*conn]struct{}{}}
	// Shutdown runs these after it has closed the listeners, so no connection
	// is accepted after the sweep.
	srv.RegisterOnShutdown(t.closeSilent)
	return t
}

type tracked struct {
	net.Listener
	mu    sync.Mutex
	conns map[*conn]struct{}
}

func (t *tracked) Accept() (net.Conn, error) {
	raw, err := t.Listener.Accept()
	if err != nil {
		return nil, err
	}
	c := &conn{Conn: raw, owner: t}
	t.mu.Lock()
	t.conns[c] = struct{}{}
	t.mu.Unlock()
	return c, nil
}

func (t *tracked) closeSilent() {
	t.mu.Lock()
	silent := make([]*conn, 0, len(t.conns))
	for c := range t.conns {
		if !c.heard.Load() {
			silent = append(silent, c)
		}
	}
	t.mu.Unlock()
	for _, c := range silent {
		_ = c.Close()
	}
}

type conn struct {
	net.Conn
	owner *tracked
	heard atomic.Bool
	once  sync.Once
}

func (c *conn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.heard.Store(true)
	}
	return n, err
}

func (c *conn) Close() error {
	c.once.Do(func() {
		c.owner.mu.Lock()
		delete(c.owner.conns, c)
		c.owner.mu.Unlock()
	})
	return c.Conn.Close()
}
