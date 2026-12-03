package connectors

import "github.com/matutetandil/mycel/v3/pkg/schema"

// clientTLSBlock is the shared tls block as a client connector reads it:
// what it trusts and what it presents when it calls a server over HTTPS.
func clientTLSBlock(doc string) schema.Block {
	return schema.Block{Type: "tls", Doc: doc, Attrs: []schema.Attr{
		{Name: "enabled", Doc: "Enable TLS (default true when the block is present)", Type: schema.TypeBool},
		{Name: "cert", Doc: "Client certificate file, for mutual TLS", Type: schema.TypeString},
		{Name: "key", Doc: "Private key for cert", Type: schema.TypeString},
		{Name: "ca_cert", Doc: "CA certificate file used to verify the server, for a private CA", Type: schema.TypeString},
		{Name: "insecure_skip_verify", Doc: "Skip certificate verification (development only)", Type: schema.TypeBool},
	}}
}
