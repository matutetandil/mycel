package runtime

import (
	"context"
	"strings"
	"testing"

	"github.com/matutetandil/mycel/v3/internal/parser"
)

// A reload with a configuration written for a newer binary is refused, and
// the service keeps running the one it had (#187).
func TestAReloadAskingForANewerMycelIsRefused(t *testing.T) {
	previous := parser.RunningVersion
	parser.RunningVersion = "3.17.0"
	t.Cleanup(func() { parser.RunningVersion = previous })

	r, path := reloadableRuntime(t, workingConfig)
	before := r.config

	rewrite(t, path, `
service {
  name             = "orders"
  required_version = ">= 3.18"
}
`+workingConfig)

	for name, step := range map[string]func(context.Context) error{
		"validate": r.hotReloadValidate,
		"switch":   r.hotReloadSwitch,
	} {
		err := step(context.Background())
		if err == nil || !strings.Contains(err.Error(), "requires mycel >= 3.18") {
			t.Errorf("%s: %v, want the version refused", name, err)
		}
	}
	if err := r.hotReloadLoad(context.Background(), r.configDir); err == nil {
		t.Error("load accepted it")
	}
	if r.config != before {
		t.Error("a refused reload replaced the running configuration")
	}
}
