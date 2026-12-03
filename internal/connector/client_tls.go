package connector

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log/slog"
	"net/http"
	"os"
)

// ClientTLS builds the TLS settings a client connector uses to call a server,
// from the shared `tls` block (see core-concepts/connectors.md):
//
//   - ca_cert: CA used to verify the server, for a private CA;
//   - cert and key: the client certificate, for mutual TLS;
//   - insecure_skip_verify: skip verification (development only).
//
// It returns nil when the block is absent or says enabled = false, so the
// caller keeps its defaults. Writing the block is the opt-in. A certificate
// that cannot be read is an error: TLS that could not be built is not in force,
// and is never quietly replaced by the defaults.
func ClientTLS(props map[string]interface{}) (*tls.Config, error) {
	block, ok := props["tls"].(map[string]interface{})
	if !ok {
		return nil, nil
	}
	if enabled, set := BoolFromPropsStrict(block, "enabled"); set && !enabled {
		return nil, nil
	}

	cfg := &tls.Config{}
	if insecure, set := BoolFromPropsStrict(block, "insecure_skip_verify"); set {
		cfg.InsecureSkipVerify = insecure
	}

	if path, _ := block["ca_cert"].(string); path != "" {
		pem, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("tls ca_cert: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("tls ca_cert %s: no certificate could be read from it", path)
		}
		cfg.RootCAs = pool
	}

	cert, _ := block["cert"].(string)
	key, _ := block["key"].(string)
	switch {
	case cert != "" && key != "":
		pair, err := tls.LoadX509KeyPair(cert, key)
		if err != nil {
			return nil, fmt.Errorf("tls cert/key: %w", err)
		}
		cfg.Certificates = []tls.Certificate{pair}
	case cert != "" || key != "":
		return nil, fmt.Errorf("tls: cert and key go together; only one of them is set")
	}

	return cfg, nil
}

// TLSTransport is the default transport carrying cfg, or nil (which an
// http.Client reads as the default transport) when cfg is nil.
func TLSTransport(cfg *tls.Config) http.RoundTripper {
	if cfg == nil {
		return nil
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = cfg.Clone()
	return transport
}

// WarnInsecureTLS says, once at startup, that a client does not verify the
// server it calls. It is easy to leave on by accident and invisible otherwise.
func WarnInsecureTLS(logger *slog.Logger, cfg *tls.Config, name, connectorType string) {
	if cfg == nil || !cfg.InsecureSkipVerify {
		return
	}
	if logger == nil {
		logger = slog.Default()
	}
	logger.Warn("TLS verification disabled — never use in production",
		"connector", name, "type", connectorType)
}
