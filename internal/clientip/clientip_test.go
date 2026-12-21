package clientip

import (
	"bytes"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
)

func resolve(t *testing.T, trusted []string, remote string, headers map[string][]string) string {
	t.Helper()
	r, err := New(trusted)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "/", nil)
	req.RemoteAddr = remote
	for name, values := range headers {
		for _, v := range values {
			req.Header.Add(name, v)
		}
	}
	return r.FromRequest(req)
}

func TestWithNoTrustedProxyTheClientIsTheConnection(t *testing.T) {
	// A client reaching the service directly can write any X-Forwarded-For;
	// read from it, every request would be a new caller.
	got := resolve(t, nil, "203.0.113.7:51000", map[string][]string{
		"X-Forwarded-For": {"198.51.100.1"},
		"X-Real-IP":       {"198.51.100.2"},
	})
	if got != "203.0.113.7" {
		t.Fatalf("client = %q, want the connection's address", got)
	}
}

func TestForwardedHeadersFromAnUntrustedSenderAreIgnored(t *testing.T) {
	got := resolve(t, []string{"10.0.0.0/8"}, "203.0.113.7:51000", map[string][]string{
		"X-Forwarded-For": {"198.51.100.1"},
	})
	if got != "203.0.113.7" {
		t.Fatalf("client = %q", got)
	}
}

func TestBehindATrustedProxyTheClientIsTheRightMostUntrustedEntry(t *testing.T) {
	// The client sent "1.1.1.1" itself; the proxy appended what it saw.
	got := resolve(t, []string{"10.0.0.0/8"}, "10.0.0.5:443", map[string][]string{
		"X-Forwarded-For": {"1.1.1.1, 203.0.113.7"},
	})
	if got != "203.0.113.7" {
		t.Fatalf("client = %q, want the address the proxy saw, not the one the client wrote", got)
	}
}

func TestAChainOfTrustedProxiesIsWalkedBack(t *testing.T) {
	got := resolve(t, []string{"10.0.0.0/8", "192.168.1.9"}, "10.0.0.5:443", map[string][]string{
		"X-Forwarded-For": {"9.9.9.9, 203.0.113.7", "192.168.1.9"},
	})
	if got != "203.0.113.7" {
		t.Fatalf("client = %q", got)
	}
}

func TestWhenEveryHopIsTrustedTheLeftMostIsTheClient(t *testing.T) {
	got := resolve(t, []string{"10.0.0.0/8"}, "10.0.0.5:443", map[string][]string{
		"X-Forwarded-For": {"10.1.1.1, 10.2.2.2"},
	})
	if got != "10.1.1.1" {
		t.Fatalf("client = %q", got)
	}
}

func TestXRealIPIsReadFromATrustedProxyWithoutForwardedFor(t *testing.T) {
	got := resolve(t, []string{"10.0.0.5"}, "10.0.0.5:443", map[string][]string{
		"X-Real-IP": {"203.0.113.7"},
	})
	if got != "203.0.113.7" {
		t.Fatalf("client = %q", got)
	}
}

func TestATrustedProxyWithoutHeadersIsTheClient(t *testing.T) {
	got := resolve(t, []string{"10.0.0.5"}, "10.0.0.5:443", nil)
	if got != "10.0.0.5" {
		t.Fatalf("client = %q", got)
	}
}

func TestIPv6AddressesLoseTheirBrackets(t *testing.T) {
	if got := resolve(t, nil, "[2001:db8::1]:443", nil); got != "2001:db8::1" {
		t.Fatalf("client = %q", got)
	}
	got := resolve(t, []string{"2001:db8::/32"}, "[2001:db8::1]:443", map[string][]string{
		"X-Forwarded-For": {"[2001:db9::7]:1234"},
	})
	if got != "2001:db9::7" {
		t.Fatalf("client = %q", got)
	}
}

func TestResolveWorksWithoutHTTPHeaders(t *testing.T) {
	r, _ := New([]string{"10.0.0.0/8"})
	if got := r.Resolve("10.0.0.5:9000", nil); got != "10.0.0.5" {
		t.Fatalf("client = %q", got)
	}
	md := map[string][]string{"x-forwarded-for": {"203.0.113.7"}}
	got := r.Resolve("10.0.0.5:9000", func(name string) []string { return md[strings.ToLower(name)] })
	if got != "203.0.113.7" {
		t.Fatalf("client = %q", got)
	}
}

func TestATrustedProxyListIsChecked(t *testing.T) {
	for _, bad := range []string{"10.0.0.0/33", "not-an-ip", "10.0.0"} {
		if err := Validate([]string{bad}); err == nil {
			t.Errorf("%q accepted", bad)
		} else if !strings.Contains(err.Error(), bad) {
			t.Errorf("error %q does not name %q", err, bad)
		}
	}
	if err := Validate([]string{"10.0.0.1", "10.0.0.0/8", "::1", "fd00::/8"}); err != nil {
		t.Fatal(err)
	}
}

func TestAnIgnoredForwardedAddressIsLoggedOncePerSender(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(prev)

	r, _ := New(nil)
	headers := func(string) []string { return []string{"198.51.100.1"} }
	r.Resolve("10.0.0.5:1", headers)
	r.Resolve("10.0.0.5:2", headers)
	r.Resolve("10.0.0.6:1", headers)
	r.Resolve("10.0.0.7:1", nil) // nothing forwarded: nothing to say

	if n := strings.Count(buf.String(), "forwarded client address ignored"); n != 2 {
		t.Fatalf("logged %d times, want once per sender (2):\n%s", n, buf.String())
	}
	if !strings.Contains(buf.String(), "trusted_proxies") {
		t.Error("the warning does not say what to configure")
	}
}

func TestTheDefaultTrustsNoProxyUntilOneIsSet(t *testing.T) {
	defer SetDefault(nil)
	if got := Default().Resolve("10.0.0.5:1", func(string) []string { return []string{"203.0.113.7"} }); got != "10.0.0.5" {
		t.Fatalf("client = %q", got)
	}
	r, _ := New([]string{"10.0.0.0/8"})
	SetDefault(r)
	if got := Default().Resolve("10.0.0.5:1", func(string) []string { return []string{"203.0.113.7"} }); got != "203.0.113.7" {
		t.Fatalf("client = %q", got)
	}
}
