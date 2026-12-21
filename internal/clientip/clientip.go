// Package clientip works out which address a request came from.
//
// A proxy in front of the service reports the address it is forwarding for in
// X-Forwarded-For (or X-Real-IP). Those headers are written by whoever sends
// the request, so they only say something when the sender is a proxy the
// service trusts. Read from anyone else, a client picks its own address: it
// sends a different one on every request and is never counted twice.
//
// The rule here: forwarded headers are read only when the connection comes from
// a trusted proxy, and the client is the right-most X-Forwarded-For entry that
// is not itself a trusted proxy — every proxy appends the address it saw, so
// entries to the left of the last untrusted one were written by the client.
// With no trusted proxies configured, the client is the connection's address.
package clientip

import (
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
)

// maxWarned bounds how many distinct senders are remembered for the
// one-warning-per-sender log, so a client spraying addresses cannot grow it.
const maxWarned = 64

// Resolver resolves a request's client address against a set of trusted
// proxies.
type Resolver struct {
	trusted []netip.Prefix

	warnMu sync.Mutex
	warned map[string]struct{}
}

// New builds a resolver trusting the given proxies, each an address
// ("10.0.0.5") or a CIDR range ("10.0.0.0/8").
func New(trustedProxies []string) (*Resolver, error) {
	r := &Resolver{warned: map[string]struct{}{}}
	for _, raw := range trustedProxies {
		p, err := parsePrefix(raw)
		if err != nil {
			return nil, err
		}
		r.trusted = append(r.trusted, p)
	}
	return r, nil
}

// Validate reports the first entry of a trusted proxy list that is neither an
// address nor a CIDR range.
func Validate(trustedProxies []string) error {
	_, err := New(trustedProxies)
	return err
}

func parsePrefix(raw string) (netip.Prefix, error) {
	s := strings.TrimSpace(raw)
	if strings.Contains(s, "/") {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return netip.Prefix{}, fmt.Errorf("trusted_proxies: %q is not an address or a CIDR range", raw)
		}
		return p.Masked(), nil
	}
	a, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("trusted_proxies: %q is not an address or a CIDR range", raw)
	}
	a = a.Unmap()
	return netip.PrefixFrom(a, a.BitLen()), nil
}

var defaultResolver atomic.Pointer[Resolver]

func init() {
	r, _ := New(nil)
	defaultResolver.Store(r)
}

// Default is the resolver built from the service's trusted_proxies. Until a
// configuration sets one, it trusts no proxy.
func Default() *Resolver { return defaultResolver.Load() }

// SetDefault installs the service's resolver. A nil resolver trusts no proxy.
func SetDefault(r *Resolver) {
	if r == nil {
		r, _ = New(nil)
	}
	defaultResolver.Store(r)
}

// FromRequest is the client address of an HTTP request.
func (r *Resolver) FromRequest(req *http.Request) string {
	return r.Resolve(req.RemoteAddr, func(name string) []string { return req.Header.Values(name) })
}

// Resolve is the client address of a connection from remoteAddr ("host:port"
// or a bare host) whose forwarded headers header returns by name — for
// protocols whose headers are not an http.Header, such as gRPC metadata.
// header may be nil when the protocol has none.
func (r *Resolver) Resolve(remoteAddr string, header func(name string) []string) string {
	remote := hostOf(remoteAddr)
	if header == nil {
		return remote
	}

	forwarded := splitForwarded(header("X-Forwarded-For"))
	realIP := firstNonEmpty(header("X-Real-IP"))

	if !r.isTrusted(remote) {
		if len(forwarded) > 0 || realIP != "" {
			r.warnUntrusted(remote)
		}
		return remote
	}

	if len(forwarded) > 0 {
		for i := len(forwarded) - 1; i >= 0; i-- {
			if !r.isTrusted(forwarded[i]) {
				return hostOf(forwarded[i])
			}
		}
		// Every hop is a trusted proxy: the left-most is as far back as
		// anyone trustworthy saw.
		return hostOf(forwarded[0])
	}
	if realIP != "" {
		return hostOf(realIP)
	}
	return remote
}

func (r *Resolver) isTrusted(addr string) bool {
	if len(r.trusted) == 0 {
		return false
	}
	a, err := netip.ParseAddr(hostOf(addr))
	if err != nil {
		return false
	}
	a = a.Unmap()
	for _, p := range r.trusted {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// warnUntrusted says, once per sender, that a forwarded address was ignored.
// Behind a proxy that is not listed every client shares the proxy's address —
// one budget for all of them — and this line is how that shows up.
func (r *Resolver) warnUntrusted(remote string) {
	r.warnMu.Lock()
	if _, seen := r.warned[remote]; seen || len(r.warned) >= maxWarned {
		r.warnMu.Unlock()
		return
	}
	r.warned[remote] = struct{}{}
	r.warnMu.Unlock()
	slog.Warn("forwarded client address ignored: the sender is not a trusted proxy, so the request is attributed to the sender itself; if it is a proxy or a router (Cosmo, a load balancer), list it in service.trusted_proxies",
		"sender", remote)
}

func splitForwarded(values []string) []string {
	var out []string
	for _, v := range values {
		for _, part := range strings.Split(v, ",") {
			if p := strings.TrimSpace(part); p != "" {
				out = append(out, p)
			}
		}
	}
	return out
}

func firstNonEmpty(values []string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

// hostOf strips a port and IPv6 brackets: "[::1]:80" → "::1",
// "10.0.0.1:443" → "10.0.0.1", "10.0.0.1" → "10.0.0.1".
func hostOf(addr string) string {
	addr = strings.TrimSpace(addr)
	if host, _, err := net.SplitHostPort(addr); err == nil {
		return host
	}
	return strings.TrimSuffix(strings.TrimPrefix(addr, "["), "]")
}
