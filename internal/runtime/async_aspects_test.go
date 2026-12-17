package runtime

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// async = true on an aspect, end to end through the parser and the runtime:
// what a configuration that misuses it is told, and what a reload does to the
// runs a replaced configuration still had pending.

const asyncAspectConfig = workingConfig + `
aspect "listing_served" {
  when    = "after"
  on      = ["list_*"]
  async   = true
  timeout = "2s"

  action {
    connector = "db"
    target    = "events"
    transform {
      flow = "input._flow"
    }
  }
}
`

func TestAnAsyncAspectIsParsedAndRegistered(t *testing.T) {
	r, _ := reloadableRuntime(t, asyncAspectConfig)
	all := r.aspectRegistry.All()
	if len(all) != 1 || !all[0].Async || all[0].Timeout != "2s" {
		t.Fatalf("aspects = %+v, want one async aspect with its timeout", all)
	}
}

func TestAMisusedAsyncAspectIsRefusedByName(t *testing.T) {
	for name, aspectBlock := range map[string]string{
		"async before aspect": `
aspect "stamp" {
  when  = "before"
  on    = ["*"]
  async = true
  action {
    connector = "db"
    target    = "events"
  }
}`,
		"async aspect with a response block": `
aspect "stamp" {
  when  = "after"
  on    = ["*"]
  async = true
  response {
    headers = { "X-Served" = "yes" }
  }
}`,
		"timeout on a synchronous aspect": `
aspect "stamp" {
  when    = "after"
  on      = ["*"]
  timeout = "2s"
  action {
    connector = "db"
    target    = "events"
  }
}`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "config.mycel"), []byte(workingConfig+aspectBlock), 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := New(Options{ConfigDir: dir, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			if err == nil {
				t.Fatal("the configuration was accepted")
			}
			if !strings.Contains(err.Error(), `"stamp"`) {
				t.Errorf("error = %q, want it to name the aspect", err)
			}
		})
	}
}

func TestAReloadThatRemovesEveryAspectStopsRunningThem(t *testing.T) {
	// initAspects returned early when there was nothing to build, so the
	// executor of the previous configuration stayed — with the aspects just
	// deleted and the connectors the reload closes — and the flows registered
	// next were handed it.
	r, path := reloadableRuntime(t, asyncAspectConfig)
	if err := r.initAspects(); err != nil {
		t.Fatalf("initAspects: %v", err)
	}
	if r.aspectExecutor == nil {
		t.Fatal("no executor for a configuration with an aspect")
	}

	rewrite(t, path, workingConfig)
	if err := r.hotReloadSwitch(context.Background()); err != nil {
		t.Fatalf("hotReloadSwitch: %v", err)
	}
	if r.aspectExecutor != nil {
		t.Error("the executor of the replaced configuration is still installed")
	}
}

func TestAReloadDrainsTheReplacedAsyncAspects(t *testing.T) {
	r, path := reloadableRuntime(t, asyncAspectConfig)
	if err := r.initAspects(); err != nil {
		t.Fatalf("initAspects: %v", err)
	}
	old := r.aspectExecutor

	rewrite(t, path, strings.Replace(asyncAspectConfig, `timeout = "2s"`, `timeout = "3s"`, 1))
	if err := r.hotReloadSwitch(context.Background()); err != nil {
		t.Fatalf("hotReloadSwitch: %v", err)
	}
	if r.aspectExecutor == old {
		t.Fatal("the reload kept the old executor")
	}
	if !old.Drained() {
		t.Error("the replaced configuration's async aspects were not drained")
	}
}
