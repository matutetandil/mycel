package graphql

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/matutetandil/mycel/v3/internal/connector"
)

// The tls block on a GraphQL client (#138).
//
// It was parsed and never read, so a client calling an endpoint signed by an
// internal CA failed on every request with "certificate signed by unknown
// authority", and the only way round it was SSL_CERT_FILE, which changes the
// trust of every outgoing connection the service makes.

// tlsGraphQL serves a GraphQL answer over HTTPS with a certificate no system
// trusts, and writes its CA to a file a tls block can point at.
func tlsGraphQL(t *testing.T, handler http.Handler) (*httptest.Server, string) {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)

	caFile := filepath.Join(t.TempDir(), "ca.pem")
	block := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	if err := os.WriteFile(caFile, block, 0o600); err != nil {
		t.Fatal(err)
	}
	return server, caFile
}

// clientFor builds the client the way a configuration does, through the
// factory, so the tls block is read by the code that reads it in production.
func clientFor(t *testing.T, endpoint string, tlsBlock map[string]interface{}) *ClientConnector {
	t.Helper()
	props := map[string]interface{}{"endpoint": endpoint, "retry_count": 1, "retry_delay": "1ms"}
	if tlsBlock != nil {
		props["tls"] = tlsBlock
	}
	f := NewFactory(slog.New(slog.NewTextHandler(io.Discard, nil)))
	conn, err := f.Create(context.Background(), &connector.Config{Name: "upstream", Type: "graphql", Driver: "client", Properties: props})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	return conn.(*ClientConnector)
}

func queryOnce(client *ClientConnector) error {
	_, err := client.Read(context.Background(), connector.Query{Target: `query { ping }`})
	return err
}

func TestAGraphQLClientTrustsThePrivateCAItIsGiven(t *testing.T) {
	server, caFile := tlsGraphQL(t, answers(`{"data":{"ping":"pong"}}`))

	// Without the block the call fails as it always did: the system does not
	// trust this certificate.
	err := queryOnce(clientFor(t, server.URL, nil))
	if err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("without a tls block the call should fail on the certificate, got %v", err)
	}

	if err := queryOnce(clientFor(t, server.URL, map[string]interface{}{"ca_cert": caFile})); err != nil {
		t.Errorf("with the CA in ca_cert the call failed: %v", err)
	}

	// enabled = false switches the block off without deleting the paths.
	err = queryOnce(clientFor(t, server.URL, map[string]interface{}{"ca_cert": caFile, "enabled": false}))
	if err == nil {
		t.Error("enabled = false still trusted the CA")
	}
}

func TestAGraphQLClientCanSkipVerification(t *testing.T) {
	server, _ := tlsGraphQL(t, answers(`{"data":{"ping":"pong"}}`))
	if err := queryOnce(clientFor(t, server.URL, map[string]interface{}{"insecure_skip_verify": true})); err != nil {
		t.Errorf("insecure_skip_verify = true still verified: %v", err)
	}
}

func TestAGraphQLClientPresentsItsCertificate(t *testing.T) {
	// The server requires a client certificate: mutual TLS.
	server := httptest.NewUnstartedServer(answers(`{"data":{"ping":"pong"}}`))
	server.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert}
	server.StartTLS()
	t.Cleanup(server.Close)

	if err := queryOnce(clientFor(t, server.URL, map[string]interface{}{"insecure_skip_verify": true})); err == nil {
		t.Fatal("the server accepted a client with no certificate; the test proves nothing")
	}

	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "client.pem"), filepath.Join(dir, "client.key")
	writeKeyPair(t, certFile, keyFile)

	err := queryOnce(clientFor(t, server.URL, map[string]interface{}{"insecure_skip_verify": true, "cert": certFile, "key": keyFile}))
	if err != nil {
		t.Errorf("with a client certificate the call failed: %v", err)
	}
}

// writeKeyPair writes a self-signed certificate and its key.
func writeKeyPair(t *testing.T, certFile, keyFile string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "mycel-client"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestAGraphQLSubscriptionTrustsThePrivateCA(t *testing.T) {
	// The subscription transport makes its own handshake request; it needs
	// the CA as much as a query does. The server here acknowledges and then
	// completes, which is enough to show the TLS handshake went through.
	server, caFile := tlsGraphQL(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"graphql-transport-ws"}})
		if err != nil {
			return
		}
		defer conn.CloseNow()
		ctx := r.Context()
		var msg wsMessage
		_ = wsjson.Read(ctx, conn, &msg) // connection_init
		_ = wsjson.Write(ctx, conn, wsMessage{Type: msgConnectionAck})
		_ = wsjson.Read(ctx, conn, &msg) // subscribe
		_ = wsjson.Write(ctx, conn, wsMessage{ID: msg.ID, Type: msgComplete_})
		time.Sleep(100 * time.Millisecond)
	}))

	run := func(client *ClientConnector) error {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return client.runSubscription(ctx, "Subscription.ping", "subscription { ping }",
			func(context.Context, map[string]interface{}) (interface{}, error) { return nil, nil })
	}

	if err := run(clientFor(t, server.URL, nil)); err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("without a tls block the handshake should fail on the certificate, got %v", err)
	}

	err := run(clientFor(t, server.URL, map[string]interface{}{"ca_cert": caFile}))
	if err == nil || !strings.Contains(err.Error(), "server completed subscription") {
		t.Errorf("with the CA the subscription did not get through the handshake: %v", err)
	}
}

func TestATLSBlockThatCannotBeReadStopsTheClient(t *testing.T) {
	f := NewFactory(slog.New(slog.NewTextHandler(io.Discard, nil)))
	_, err := f.Create(context.Background(), &connector.Config{Name: "upstream", Type: "graphql", Driver: "client",
		Properties: map[string]interface{}{
			"endpoint": "https://example.invalid/graphql",
			"tls":      map[string]interface{}{"ca_cert": "/no/such/ca.pem"},
		}})
	if err == nil || !strings.Contains(err.Error(), "ca_cert") || !strings.Contains(err.Error(), "upstream") {
		t.Errorf("a CA that cannot be read should stop the connector, naming it: %v", err)
	}
}
