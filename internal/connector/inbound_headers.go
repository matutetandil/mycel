package connector

import (
	"fmt"
	"net/http"
	"strings"
)

// The headers of a request a server received, as a flow reads them:
// input.headers, names lower-cased, the first value of each.
//
// expose_headers on a server narrows them to the names it lists, so a flow
// does not see Authorization or cookies unless it asks for them. Without it,
// every header is there — which is how REST has always behaved.

// InboundHeaders is the input.headers map of a request. A nil allow keeps
// every header; otherwise only the ones it names (matched without regard to
// case) — an empty list, none.
func InboundHeaders(h http.Header, allow []string) map[string]interface{} {
	var keep map[string]bool
	if allow != nil {
		keep = make(map[string]bool, len(allow))
		for _, name := range allow {
			keep[strings.ToLower(name)] = true
		}
	}
	headers := make(map[string]interface{}, len(h))
	for key := range h {
		name := strings.ToLower(key)
		if keep != nil && !keep[name] {
			continue
		}
		headers[name] = h.Get(key)
	}
	return headers
}

// ExposeHeaders reads a server's expose_headers value: a list of header
// names. Absent (nil) is nil, meaning every header.
func ExposeHeaders(raw interface{}) ([]string, error) {
	if raw == nil {
		return nil, nil
	}
	names := []string{}
	switch v := raw.(type) {
	case []string:
		names = append(names, v...)
	case []interface{}:
		for _, item := range v {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("expose_headers: %v is not a header name", item)
			}
			names = append(names, s)
		}
	default:
		return nil, fmt.Errorf("expose_headers must be a list of header names")
	}
	for _, n := range names {
		if strings.TrimSpace(n) == "" {
			return nil, fmt.Errorf("expose_headers: an empty header name")
		}
	}
	return names, nil
}
