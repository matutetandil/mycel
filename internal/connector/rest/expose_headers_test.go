package rest

import (
	"context"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/matutetandil/mycel/v3/internal/connector"
)

func headersRoute(t *testing.T, props map[string]interface{}) (*Connector, *map[string]interface{}) {
	t.Helper()
	c, err := NewFactory(nil).Create(context.Background(), &connector.Config{Name: "api", Type: "rest", Properties: props})
	if err != nil {
		t.Fatal(err)
	}
	conn := c.(*Connector)
	var got map[string]interface{}
	conn.RegisterRoute("GET /whoami", func(ctx context.Context, input map[string]interface{}) (interface{}, error) {
		got = input
		return map[string]interface{}{"ok": true}, nil
	})
	conn.setupRoutes()
	return conn, &got
}

func callWhoami(conn *Connector) {
	req := httptest.NewRequest("GET", "/whoami", nil)
	req.Header.Set("Authorization", "Bearer secret")
	req.Header.Set("Cookie", "s=1")
	req.Header.Set("CF-IPCountry", "AR")
	conn.mux.ServeHTTP(httptest.NewRecorder(), req)
}

func TestARESTFlowSeesEveryHeaderByDefault(t *testing.T) {
	conn, got := headersRoute(t, map[string]interface{}{"port": 3000})
	callWhoami(conn)
	h, _ := (*got)["headers"].(map[string]interface{})
	if h["authorization"] != "Bearer secret" || h["cf-ipcountry"] != "AR" || h["cookie"] != "s=1" {
		t.Errorf("headers = %v", h)
	}
}

func TestExposeHeadersNarrowsWhatARESTFlowSees(t *testing.T) {
	conn, got := headersRoute(t, map[string]interface{}{"port": 3000, "expose_headers": []interface{}{"CF-IPCountry"}})
	callWhoami(conn)
	h, _ := (*got)["headers"].(map[string]interface{})
	if !reflect.DeepEqual(h, map[string]interface{}{"cf-ipcountry": "AR"}) {
		t.Errorf("headers = %v, want only cf-ipcountry", h)
	}
}

func TestAnExposeHeadersThatIsNotAListIsRefused(t *testing.T) {
	_, err := NewFactory(nil).Create(context.Background(), &connector.Config{
		Name: "api", Type: "rest", Properties: map[string]interface{}{"port": 3000, "expose_headers": "user-agent"},
	})
	if err == nil {
		t.Fatal("expose_headers = \"user-agent\" was accepted")
	}
}
