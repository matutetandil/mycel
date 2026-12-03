package cache_test

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"github.com/matutetandil/mycel/v3/internal/connector/cache"
	"github.com/matutetandil/mycel/v3/internal/connector/cache/memory"
	"github.com/matutetandil/mycel/v3/internal/connector/cache/redis"
	"github.com/matutetandil/mycel/v3/internal/connector/cache/types"
)

// Answers stored per GraphQL selection under one key (#146), held to the same
// contract by both drivers.

type driver struct {
	name    string
	cache   cache.Cache
	advance func(time.Duration) // moves the clock the driver expires by
}

func drivers(t *testing.T) []driver {
	t.Helper()
	ctx := context.Background()

	mem := memory.New("mem", &types.Config{MaxItems: 100, Eviction: "lru"})
	if err := mem.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mem.Close(ctx) })

	server := miniredis.RunT(t)
	rds := redis.New("rds", &types.Config{URL: "redis://" + server.Addr()})
	if err := rds.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rds.Close(ctx) })

	return []driver{
		{"memory", mem, time.Sleep},
		{"redis", rds, server.FastForward},
	}
}

func TestSelectionsShareAKeyAndKeepTheirOwnAnswers(t *testing.T) {
	ctx := context.Background()
	for _, d := range drivers(t) {
		t.Run(d.name, func(t *testing.T) {
			c := d.cache
			if _, ok := c.(cache.FieldCache); !ok {
				t.Fatal("the driver cannot hold an answer per selection")
			}

			if err := cache.SetFor(ctx, c, "item:1", "sel:a", []byte(`{"name":"Widget"}`), time.Minute); err != nil {
				t.Fatal(err)
			}
			if _, hit, _ := cache.GetFor(ctx, c, "item:1", "sel:b"); hit {
				t.Fatal("a selection that was never stored was served another one's answer")
			}
			if err := cache.SetFor(ctx, c, "item:1", "sel:b", []byte(`{"extra":"X","name":"Widget"}`), time.Minute); err != nil {
				t.Fatal(err)
			}
			for sel, want := range map[string]string{"sel:a": `{"name":"Widget"}`, "sel:b": `{"extra":"X","name":"Widget"}`} {
				got, hit, err := cache.GetFor(ctx, c, "item:1", sel)
				if err != nil || !hit || string(got) != want {
					t.Errorf("%s: got %q hit=%v err=%v, want %s", sel, got, hit, err, want)
				}
			}

			// A plain read of a key holding selections is a miss, not one of
			// them.
			if _, hit, err := c.Get(ctx, "item:1"); hit || err != nil {
				t.Errorf("a plain Get found a value under a key of selections: hit=%v err=%v", hit, err)
			}

			// Deleting the key drops every selection.
			if err := c.Delete(ctx, "item:1"); err != nil {
				t.Fatal(err)
			}
			for _, sel := range []string{"sel:a", "sel:b"} {
				if _, hit, _ := cache.GetFor(ctx, c, "item:1", sel); hit {
					t.Errorf("%s survived deleting the key", sel)
				}
			}
		})
	}
}

func TestALaterSelectionDoesNotExtendTheKeysLife(t *testing.T) {
	ctx := context.Background()
	for _, d := range drivers(t) {
		t.Run(d.name, func(t *testing.T) {
			c := d.cache
			ttl := 300 * time.Millisecond
			if err := cache.SetFor(ctx, c, "item:1", "sel:a", []byte("a"), ttl); err != nil {
				t.Fatal(err)
			}
			d.advance(200 * time.Millisecond)
			if err := cache.SetFor(ctx, c, "item:1", "sel:b", []byte("b"), ttl); err != nil {
				t.Fatal(err)
			}
			d.advance(150 * time.Millisecond)

			// 350ms after the first answer was stored, past its TTL: it must
			// be gone, and the second goes with the key.
			if _, hit, _ := cache.GetFor(ctx, c, "item:1", "sel:a"); hit {
				t.Error("the first answer outlived its TTL because a later selection was stored")
			}
		})
	}
}

func TestAPlainEntryUnderTheKeyIsReplaced(t *testing.T) {
	// What an earlier version left under the key: a miss for a request with a
	// selection, and overwritten by the next write.
	ctx := context.Background()
	for _, d := range drivers(t) {
		t.Run(d.name, func(t *testing.T) {
			c := d.cache
			if err := c.Set(ctx, "item:1", []byte(`{"name":"Widget"}`), time.Minute); err != nil {
				t.Fatal(err)
			}
			if _, hit, err := cache.GetFor(ctx, c, "item:1", "sel:b"); hit || err != nil {
				t.Fatalf("a plain entry was served to a selection: hit=%v err=%v", hit, err)
			}
			if err := cache.SetFor(ctx, c, "item:1", "sel:b", []byte("full"), time.Minute); err != nil {
				t.Fatalf("storing a selection over a plain entry: %v", err)
			}
			if got, hit, _ := cache.GetFor(ctx, c, "item:1", "sel:b"); !hit || string(got) != "full" {
				t.Errorf("got %q hit=%v", got, hit)
			}
			ttl, err := c.TTL(ctx, "item:1")
			if err != nil || ttl <= 0 || ttl > time.Minute {
				t.Errorf("the replaced key has ttl %v (err %v), want the minute it was stored with", ttl, err)
			}
		})
	}
}

func TestSelection(t *testing.T) {
	if got := cache.Selection(map[string]interface{}{"id": "1"}); got != "" {
		t.Errorf("a request with no selection got %q", got)
	}

	a := cache.Selection(map[string]interface{}{
		"__requested_fields": []string{"name", "extra"}, "__requested_top_fields": []string{"name", "extra"},
	})
	b := cache.Selection(map[string]interface{}{
		"__requested_fields": []interface{}{"extra", "name"}, "__requested_top_fields": []string{"extra", "name"},
	})
	if a == "" || a != b {
		t.Errorf("the same selection in another order or type gave %q and %q", a, b)
	}

	narrow := cache.Selection(map[string]interface{}{
		"__requested_fields": []string{"name"}, "__requested_top_fields": []string{"name"},
	})
	if narrow == a {
		t.Error("two different selections share an entry")
	}

	// A nested field changes the answer even when the top-level fields match.
	nested := cache.Selection(map[string]interface{}{
		"__requested_fields": []string{"name", "extra", "extra.code"}, "__requested_top_fields": []string{"name", "extra"},
	})
	if nested == a {
		t.Error("a nested selection shares an entry with the flat one")
	}
}

func TestACacheThatCannotHoldSelectionsServesNoneOfThem(t *testing.T) {
	ctx := context.Background()
	plain := plainOnly{store: map[string][]byte{"item:1": []byte("partial")}}
	if _, hit, _ := cache.GetFor(ctx, plain, "item:1", "sel:a"); hit {
		t.Error("a cache without fields served its plain entry to a request with a selection")
	}
	if err := cache.SetFor(ctx, plain, "item:2", "sel:a", []byte("x"), time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, stored := plain.store["item:2"]; stored {
		t.Error("an answer for one selection was stored as the key's plain value")
	}
}

// plainOnly is a cache with no field support, as a plugin's might be.
type plainOnly struct {
	cache.Cache
	store map[string][]byte
}

func (p plainOnly) Get(_ context.Context, key string) ([]byte, bool, error) {
	v, ok := p.store[key]
	return v, ok, nil
}

func (p plainOnly) Set(_ context.Context, key string, value []byte, _ time.Duration) error {
	p.store[key] = value
	return nil
}
