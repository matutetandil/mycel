package connectors

import "github.com/matutetandil/mycel/v3/pkg/schema"

// RESTSchema implements ConnectorSchemaProvider for REST server.
type RESTSchema struct{}

func (RESTSchema) ConnectorSchema() schema.Block {
	return schema.Block{
		Attrs: []schema.Attr{
			{Name: "port", Doc: "HTTP server port", Type: schema.TypeNumber, Required: true},
			{Name: "format", Doc: "Default response format", Type: schema.TypeString, Values: []string{"json", "xml"}},
			{Name: "read_timeout", Doc: "how long a request may take to arrive, body included (default 15s, \"0s\" for no limit)", Type: schema.TypeDuration},
			{Name: "write_timeout", Doc: "how long a request may take to be answered (default 15s, \"0s\" for no limit). Shortly before it, a request still running is answered with a timeout and its flow cancelled", Type: schema.TypeDuration},
			{Name: "idle_timeout", Doc: "how long a kept-alive connection may wait for its next request (default 60s). Connectors sharing a port must agree on it", Type: schema.TypeDuration},
			{Name: "expose_headers", Doc: "Server: the request headers a flow reads as input.headers (e.g. [\"user-agent\", \"cf-ipcountry\"]); without it, every header", Type: schema.TypeList},
		},
		Children: []schema.Block{
			{Type: "cors", Doc: "CORS settings", Attrs: []schema.Attr{
				{Name: "origins", Doc: "Allowed origins", Type: schema.TypeList},
				{Name: "methods", Doc: "Allowed HTTP methods", Type: schema.TypeList},
				{Name: "headers", Doc: "Allowed headers", Type: schema.TypeList},
			}},
			{Type: "auth", Doc: "Authentication", Open: true, Attrs: []schema.Attr{
				{Name: "type", Doc: "Auth type (jwt, api_key, basic)", Type: schema.TypeString, Values: []string{"jwt", "api_key", "basic"}},
				{Name: "public", Doc: "Paths served without any check at all, e.g. /health", Type: schema.TypeList},
				{Name: "required_headers", Doc: "Headers every request must carry, public paths excepted", Type: schema.TypeList},
				{Name: "response_headers", Doc: "Headers added to every response, refusals included", Type: schema.TypeMap},
			}},
		},
	}
}

func (RESTSchema) SourceSchema() *schema.Block {
	return &schema.Block{
		Open: true,
		Attrs: []schema.Attr{
			{Name: "operation", Doc: "HTTP method + path (e.g., GET /users)", Type: schema.TypeString, Required: true},
		},
	}
}

func (RESTSchema) TargetSchema() *schema.Block { return nil }
