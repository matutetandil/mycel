package soap

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// #183 sibling: a SOAP flow got the body's elements and nothing of the HTTP
// request, while a REST flow reads input.headers.
func soapCallWithHeaders(t *testing.T, s *Server, inner string) map[string]interface{} {
	t.Helper()
	var received map[string]interface{}
	s.RegisterRoute("CreateOrder", func(ctx context.Context, input map[string]interface{}) (interface{}, error) {
		received = input
		return map[string]interface{}{"OrderId": "order-1"}, nil
	})
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(envelopeFor("CreateOrder", inner)))
	req.Header.Set("Content-Type", ContentType11)
	req.Header.Set("SOAPAction", "CreateOrder")
	req.Header.Set("Authorization", "Basic c2VjcmV0")
	w := httptest.NewRecorder()
	s.handleSOAPRequest(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("answered %d: %s", w.Code, w.Body.String())
	}
	return received
}

func TestASOAPFlowReadsTheRequestHeaders(t *testing.T) {
	got := soapCallWithHeaders(t, serverFor(t, "1.1"), `<CustomerId>c-1</CustomerId><headers>forged</headers>`)
	h, ok := got["headers"].(map[string]interface{})
	if !ok {
		t.Fatalf("input.headers = %#v, want the request's headers (and not a body element)", got["headers"])
	}
	if h["soapaction"] != "CreateOrder" || h["authorization"] != "Basic c2VjcmV0" {
		t.Errorf("headers = %v", h)
	}
	if got["CustomerId"] != "c-1" {
		t.Errorf("CustomerId = %v", got["CustomerId"])
	}
}

func TestExposeHeadersNarrowsWhatASOAPFlowSees(t *testing.T) {
	s := serverFor(t, "1.1")
	s.exposeHeaders = []string{"SOAPAction"}
	got := soapCallWithHeaders(t, s, `<CustomerId>c-1</CustomerId>`)
	h, _ := got["headers"].(map[string]interface{})
	if len(h) != 1 || h["soapaction"] != "CreateOrder" {
		t.Errorf("headers = %v, want only soapaction", h)
	}
}
