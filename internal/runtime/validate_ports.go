package runtime

import (
	"fmt"
	"sort"
	"strings"

	"github.com/matutetandil/mycel/v3/internal/connector"
	"github.com/matutetandil/mycel/v3/internal/connector/graphql"
	"github.com/matutetandil/mycel/v3/internal/connector/httpshare"
	"github.com/matutetandil/mycel/v3/internal/connector/rest"
	"github.com/matutetandil/mycel/v3/internal/parser"
)

// ValidateServerPorts checks the ports the service's servers listen on.
//
// rest connectors and graphql servers that declare the same port share one
// listener (#137), which works only if their routes do not collide and they
// bind the same host. Every other server needs a port of its own. Both were
// found only by starting the service — `mycel validate` accepted a GraphQL
// endpoint and a REST flow on the same path, and two servers on one port,
// and the service then failed to start.
func ValidateServerPorts(config *parser.Configuration) []error {
	if config == nil {
		return nil
	}

	routes := map[string][]string{}
	for _, f := range config.Flows {
		if f == nil || f.From == nil {
			continue
		}
		if op := f.From.GetOperation(); op != "" {
			routes[f.From.GetConnector()] = append(routes[f.From.GetConnector()], op)
		}
	}

	var errs []error
	var shared []httpshare.Spec
	var alone []listener
	for _, c := range config.Connectors {
		if c == nil {
			continue
		}
		switch {
		case c.Type == "rest":
			t, err := httpshare.ReadTimeouts(c.Properties, rest.DefaultTimeouts)
			if err != nil {
				errs = append(errs, fmt.Errorf("rest connector %q: %w", c.Name, err))
			}
			shared = append(shared, httpshare.Spec{
				Owner:        c.Name,
				Type:         "rest",
				Port:         connector.IntFromProps(c.Properties, "port", 3000),
				Routes:       restPatterns(routes[c.Name]),
				ReadTimeout:  t.Read,
				WriteTimeout: t.Write,
				IdleTimeout:  t.Idle,
			})
		case c.Type == "graphql" && (c.Driver == "" || c.Driver == "server"):
			spec, err := graphqlSpec(c)
			if err != nil {
				errs = append(errs, err)
			}
			shared = append(shared, spec)
		default:
			if l, ok := unsharedListener(c); ok {
				alone = append(alone, l)
			}
		}
	}

	errs = append(errs, httpshare.Check(shared)...)

	// A server that cannot share against anything else on its port.
	taken := map[int][]listener{}
	for _, s := range shared {
		taken[s.Port] = append(taken[s.Port], listener{name: s.Owner, typ: s.Type, host: s.Host, port: s.Port})
	}
	for _, l := range alone {
		for _, other := range taken[l.port] {
			if !sameAddress(l.host, other.host) {
				continue
			}
			hint := ""
			if other.typ == "rest" || other.typ == "graphql" {
				hint = "; only rest and graphql server connectors can share a port"
			}
			errs = append(errs, fmt.Errorf("%s connector %q and %s connector %q both listen on port %d%s",
				other.typ, other.name, l.typ, l.name, l.port, hint))
			break
		}
		taken[l.port] = append(taken[l.port], l)
	}
	return errs
}

type listener struct {
	name, typ, host string
	port            int
}

// restPatterns turns a rest connector's operations into the patterns its mux
// serves, once each: two methods on one path are one route.
func restPatterns(operations []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, op := range operations {
		p := rest.RoutePattern(op)
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

// graphqlSpec reads a graphql server's port and routes with the defaults its
// factory applies.
func graphqlSpec(c *connector.Config) (httpshare.Spec, error) {
	props := c.Properties
	t, err := httpshare.ReadTimeouts(props, graphql.DefaultServerTimeouts)
	if err != nil {
		err = fmt.Errorf("graphql connector %q: %w", c.Name, err)
	}
	spec := httpshare.Spec{
		Owner:        c.Name,
		Type:         "graphql",
		Host:         stringProp(props, "host", "0.0.0.0"),
		Port:         connector.IntFromProps(props, "port", 4000),
		Routes:       []string{stringProp(props, "endpoint", "/graphql")},
		ReadTimeout:  t.Read,
		WriteTimeout: t.Write,
		IdleTimeout:  t.Idle,
	}
	if subs, ok := props["subscriptions"].(map[string]interface{}); ok && connector.BoolFromProps(subs, "enabled", true) {
		spec.Routes = append(spec.Routes, stringProp(subs, "path", "/subscriptions"))
	}
	return spec, err
}

// unsharedListener reads the port of a server that keeps a listener of its
// own, with the defaults its factory applies. Clients are not listeners.
func unsharedListener(c *connector.Config) (listener, bool) {
	props := c.Properties
	l := listener{name: c.Name, typ: c.Type, host: stringProp(props, "host", "0.0.0.0")}
	switch c.Type {
	case "sse":
		l.port = connector.IntFromProps(props, "port", 3002)
	case "websocket":
		l.port = connector.IntFromProps(props, "port", 3001)
	case "soap":
		// A soap connector is a server only when it is given a port.
		l.port = connector.IntFromProps(props, "port", 0)
		l.host = ""
	case "grpc":
		if c.Driver != "" && c.Driver != "server" {
			return l, false
		}
		l.port = connector.IntFromProps(props, "port", 50051)
	case "tcp":
		if c.Driver != "" && c.Driver != "server" {
			return l, false
		}
		l.port = connector.IntFromProps(props, "port", 9000)
	default:
		return l, false
	}
	return l, l.port != 0
}

func stringProp(props map[string]interface{}, key, fallback string) string {
	if s, ok := props[key].(string); ok && s != "" {
		return s
	}
	return fallback
}

// sameAddress reports whether two hosts can both be bound on one port: they
// cannot when they are equal or when either is every interface.
func sameAddress(a, b string) bool {
	wild := func(h string) bool {
		switch strings.Trim(h, "[]") {
		case "", "0.0.0.0", "::":
			return true
		}
		return false
	}
	return wild(a) || wild(b) || a == b
}
