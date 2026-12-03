package runtime

import (
	"context"
	"sync"
	"testing"

	"github.com/matutetandil/mycel/v3/internal/connector"
	"github.com/matutetandil/mycel/v3/internal/flow"
)

// The first requests to a freshly started flow created its CEL transformer
// lazily, each of them, with no synchronization: every one wrote the field the
// others were reading. Found by a flow step calling one flow concurrently
// (#147), but any two concurrent requests to a new flow did it. Run under
// -race, as CI runs it.
func TestConcurrentFirstRequestsShareOneTransformer(t *testing.T) {
	h := &FlowHandler{Connectors: connector.NewRegistry(), Config: &flow.Config{
		Name:  "item",
		Cache: &flow.CacheConfig{Storage: "mem", KeyFrom: "'item:' + input.id"},
		Steps: []*flow.StepConfig{{
			Name: "pick", Connector: "db", When: "input.id != ''",
			// A connector that does not exist, skipped: the step loop still
			// creates the transformer to evaluate when.
			OnError: "skip",
		}},
	}}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			if _, err := h.cacheKey(context.Background(), map[string]interface{}{"id": "1"}); err != nil {
				t.Error(err)
			}
		}()
		go func() {
			defer wg.Done()
			if _, err := h.executeStepsCore(context.Background(), map[string]interface{}{"id": "1"}); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if h.Transformer == nil {
		t.Fatal("no transformer was created")
	}
}
