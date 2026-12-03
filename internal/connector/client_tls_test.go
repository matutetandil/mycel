package connector_test

import (
	"context"
	"encoding/pem"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/matutetandil/mycel/v3/internal/connector"
	"github.com/matutetandil/mycel/v3/internal/connector/elasticsearch"
	"github.com/matutetandil/mycel/v3/internal/connector/graphql"
	"github.com/matutetandil/mycel/v3/internal/connector/soap"
	"github.com/matutetandil/mycel/v3/internal/connector/webhook"
)

// The shared tls block, on every client that calls a server over HTTPS and is
// likely to meet a private CA (#138). The GraphQL client, the SOAP client,
// Elasticsearch and the outbound webhook all parsed the block and never read
// it, so each failed every call to an endpoint signed by an internal CA with
// "certificate signed by unknown authority".

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// privateCAServer answers every request with body over HTTPS, under a
// certificate nothing trusts, and writes its CA where a tls block can find it.
func privateCAServer(t *testing.T, contentType, body string) (string, string) {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	return server.URL, ca
}

type tlsClientCase struct {
	name        string
	contentType string
	body        string
	build       func(url string, props map[string]interface{}) (connector.Connector, error)
	call        func(c connector.Connector) error
}

var tlsClients = []tlsClientCase{
	{
		name: "graphql", contentType: "application/json", body: `{"data":{"ping":"pong"}}`,
		build: func(url string, props map[string]interface{}) (connector.Connector, error) {
			props["endpoint"] = url
			return graphql.NewFactory(quiet).Create(context.Background(), &connector.Config{Name: "c", Type: "graphql", Driver: "client", Properties: props})
		},
		call: func(c connector.Connector) error {
			_, err := c.(connector.Reader).Read(context.Background(), connector.Query{Target: "query { ping }"})
			return err
		},
	},
	{
		name: "soap", contentType: "text/xml",
		body: `<?xml version="1.0"?><soap:Envelope xmlns:soap="http://schemas.xmlsoap.org/soap/envelope/"><soap:Body><PingResponse><ok>1</ok></PingResponse></soap:Body></soap:Envelope>`,
		build: func(url string, props map[string]interface{}) (connector.Connector, error) {
			props["endpoint"] = url
			return soap.NewFactory(quiet).Create(context.Background(), &connector.Config{Name: "c", Type: "soap", Properties: props})
		},
		call: func(c connector.Connector) error {
			_, err := c.(connector.Reader).Read(context.Background(), connector.Query{Operation: "Ping"})
			return err
		},
	},
	{
		name: "elasticsearch", contentType: "application/json", body: `{"status":"green"}`,
		build: func(url string, props map[string]interface{}) (connector.Connector, error) {
			props["url"] = url
			return elasticsearch.NewFactory(quiet).Create(context.Background(), &connector.Config{Name: "c", Type: "elasticsearch", Properties: props})
		},
		call: func(c connector.Connector) error { return c.Health(context.Background()) },
	},
	{
		name: "webhook", contentType: "application/json", body: `{}`,
		build: func(url string, props map[string]interface{}) (connector.Connector, error) {
			props["url"] = url
			props["mode"] = "outbound"
			return webhook.NewFactory().Create(context.Background(), &connector.Config{Name: "c", Type: "webhook", Properties: props})
		},
		call: func(c connector.Connector) error {
			_, err := c.(connector.Writer).Write(context.Background(), &connector.Data{Payload: map[string]interface{}{"x": 1}})
			return err
		},
	},
}

func TestEveryHTTPSClientTrustsThePrivateCAItIsGiven(t *testing.T) {
	for _, tc := range tlsClients {
		t.Run(tc.name, func(t *testing.T) {
			url, ca := privateCAServer(t, tc.contentType, tc.body)

			plain, err := tc.build(url, map[string]interface{}{})
			if err != nil {
				t.Fatalf("build without tls: %v", err)
			}
			if err := tc.call(plain); err == nil || !strings.Contains(err.Error(), "certificate") {
				t.Fatalf("without a tls block the call should fail on the certificate, got %v", err)
			}

			trusting, err := tc.build(url, map[string]interface{}{"tls": map[string]interface{}{"ca_cert": ca}})
			if err != nil {
				t.Fatalf("build with ca_cert: %v", err)
			}
			if err := tc.call(trusting); err != nil {
				t.Errorf("with the CA in ca_cert the call failed: %v", err)
			}

			skipping, err := tc.build(url, map[string]interface{}{"tls": map[string]interface{}{"insecure_skip_verify": true}})
			if err != nil {
				t.Fatalf("build with insecure_skip_verify: %v", err)
			}
			if err := tc.call(skipping); err != nil {
				t.Errorf("insecure_skip_verify = true still verified: %v", err)
			}
		})
	}
}

func TestEveryHTTPSClientRefusesACertificateItCannotRead(t *testing.T) {
	for _, tc := range tlsClients {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.build("https://example.invalid", map[string]interface{}{
				"tls": map[string]interface{}{"ca_cert": "/no/such/ca.pem"},
			})
			if err == nil || !strings.Contains(err.Error(), "ca_cert") {
				t.Errorf("a CA that cannot be read should stop the connector: %v", err)
			}
		})
	}
}

func TestClientTLS(t *testing.T) {
	dir := t.TempDir()
	garbage := filepath.Join(dir, "garbage.pem")
	if err := os.WriteFile(garbage, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name    string
		props   map[string]interface{}
		wantNil bool
		wantErr string
	}{
		{name: "no block", props: map[string]interface{}{}, wantNil: true},
		{name: "switched off", props: map[string]interface{}{"tls": map[string]interface{}{"enabled": false, "ca_cert": "/no/such"}}, wantNil: true},
		{name: "switched off from env", props: map[string]interface{}{"tls": map[string]interface{}{"enabled": "false", "ca_cert": "/no/such"}}, wantNil: true},
		{name: "empty block is still the opt-in", props: map[string]interface{}{"tls": map[string]interface{}{}}},
		{name: "a CA file that is not PEM", props: map[string]interface{}{"tls": map[string]interface{}{"ca_cert": garbage}}, wantErr: "no certificate"},
		{name: "cert without key", props: map[string]interface{}{"tls": map[string]interface{}{"cert": "/a.pem"}}, wantErr: "cert and key go together"},
		{name: "key without cert", props: map[string]interface{}{"tls": map[string]interface{}{"key": "/a.key"}}, wantErr: "cert and key go together"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := connector.ClientTLS(tc.props)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want one saying %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantNil != (cfg == nil) {
				t.Errorf("config = %v, want nil: %v", cfg, tc.wantNil)
			}
		})
	}

	if connector.TLSTransport(nil) != nil {
		t.Error("no TLS settings should leave the default transport in place")
	}
}
