package runtime

import (
	"testing"

	"github.com/matutetandil/mycel/v3/internal/connector"
	"github.com/matutetandil/mycel/v3/pkg/connectors"
	"github.com/matutetandil/mycel/v3/pkg/schema"
)

// A tls block on a client that reads it is not reported as a setting nobody
// reads (#138). The GraphQL client was, and correctly: it did not read it.
func TestATLSBlockOnAnHTTPSClientIsNotReportedAsUnread(t *testing.T) {
	reg := schema.NewRegistryWith(connectors.RegisterAll)
	base := map[string]bool{}
	for _, a := range schema.BaseConnectorSchema().Attrs {
		base[a.Name] = true
	}
	for _, c := range schema.BaseConnectorSchema().Children {
		base[c.Type] = true
	}

	tlsBlock := map[string]interface{}{"ca_cert": "/certs/ca.pem"}
	for _, cfg := range []*connector.Config{
		{Name: "gql", Type: "graphql", Driver: "client", Properties: map[string]interface{}{"endpoint": "https://x", "tls": tlsBlock}},
		{Name: "erp", Type: "soap", Properties: map[string]interface{}{"endpoint": "https://x", "tls": tlsBlock}},
		{Name: "es", Type: "elasticsearch", Properties: map[string]interface{}{"url": "https://x", "tls": tlsBlock}},
		{Name: "hook", Type: "webhook", Properties: map[string]interface{}{"url": "https://x", "tls": tlsBlock}},
	} {
		for _, name := range unreadAttributes(cfg, reg, base) {
			if name == "tls" {
				t.Errorf("%s connector: tls reported as a setting it does not read", cfg.Type)
			}
		}
	}
}
