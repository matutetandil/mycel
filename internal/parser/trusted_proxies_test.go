package parser

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func parseService(t *testing.T, files map[string]string) (*Configuration, error) {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return NewHCLParser().Parse(context.Background(), dir)
}

func TestTheServiceNamesItsTrustedProxies(t *testing.T) {
	cfg, err := parseService(t, map[string]string{"config.mycel": `
service {
  name            = "api"
  trusted_proxies = ["10.0.0.0/8", "192.168.1.9", "fd00::/8"]
}
`})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"10.0.0.0/8", "192.168.1.9", "fd00::/8"}
	if !reflect.DeepEqual(cfg.ServiceConfig.TrustedProxies, want) {
		t.Fatalf("trusted_proxies = %v", cfg.ServiceConfig.TrustedProxies)
	}
}

func TestATrustedProxyThatIsNotAnAddressIsRejected(t *testing.T) {
	_, err := parseService(t, map[string]string{"config.mycel": `
service {
  name            = "api"
  trusted_proxies = ["10.0.0.0/8", "cosmo-router"]
}
`})
	if err == nil || !strings.Contains(err.Error(), "cosmo-router") {
		t.Fatalf("err = %v, want one naming the bad entry", err)
	}
}

func TestTrustedProxiesSurviveASplitServiceBlock(t *testing.T) {
	cfg, err := parseService(t, map[string]string{
		"a.mycel": `
service {
  trusted_proxies = ["10.0.0.0/8"]
}
`,
		"b.mycel": `
service {
  name = "api"
}
`})
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.ServiceConfig.TrustedProxies; len(got) != 1 || got[0] != "10.0.0.0/8" {
		t.Fatalf("trusted_proxies = %v", got)
	}
}
