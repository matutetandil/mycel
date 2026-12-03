package cache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strings"
	"time"
)

// Answers that depend on what a GraphQL request selected (#146).
//
// A GraphQL request carries its selection, and the answer is computed for it:
// steps whose output nobody asked for are skipped, and a read asks the
// database only for the requested columns. That answer is partial by design,
// so caching it under the entity's key served the missing fields as null to
// the next request that asked for them — no error, no log line.
//
// Such an answer is stored as one field of a hash under the key the author
// wrote: the key stays the unit of invalidation (deleting it drops every
// selection of the entity at once), and each selection gets the answer that
// was computed for it.

// FieldCache is a cache that can hold several values under one key. The memory
// and Redis drivers implement it.
type FieldCache interface {
	// GetField returns the value stored under field of key. A key that holds a
	// plain value, or no such field, is a miss.
	GetField(ctx context.Context, key, field string) ([]byte, bool, error)

	// SetField stores value under field of key. The TTL applies to the key and
	// is set when the key is created; later fields do not extend it, so no
	// answer outlives the TTL it was stored with. A plain value under the key
	// is replaced.
	SetField(ctx context.Context, key, field string, value []byte, ttl time.Duration) error
}

// The fields the GraphQL resolver adds to a request's input.
var selectionInputs = []string{"__requested_fields", "__requested_top_fields", "__requested_columns"}

// Selection identifies what a request asked for, or is "" when it carries no
// selection (anything that is not a GraphQL field). Two requests with the same
// selection get the same answer computed, so they share an entry.
func Selection(input map[string]interface{}) string {
	var parts []string
	found := false
	for _, name := range selectionInputs {
		fields := stringList(input[name])
		if fields == nil {
			parts = append(parts, name+"=")
			continue
		}
		found = true
		sorted := append([]string(nil), fields...)
		sort.Strings(sorted)
		parts = append(parts, name+"="+strings.Join(sorted, ","))
	}
	if !found {
		return ""
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "|")))
	return "sel:" + hex.EncodeToString(sum[:8])
}

func stringList(v interface{}) []string {
	switch list := v.(type) {
	case []string:
		return list
	case []interface{}:
		out := make([]string, 0, len(list))
		for _, item := range list {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// GetFor reads the entry for key as a request with this selection sees it.
// With no selection it is a plain Get. With one, a cache that cannot hold
// fields is a miss: serving its plain entry is the bug this exists to avoid.
func GetFor(ctx context.Context, c Cache, key, selection string) ([]byte, bool, error) {
	if selection == "" {
		return c.Get(ctx, key)
	}
	fc, ok := c.(FieldCache)
	if !ok {
		return nil, false, nil
	}
	return fc.GetField(ctx, key, selection)
}

// SetFor stores value for key as computed for this selection. A cache that
// cannot hold fields stores nothing for a request with a selection.
func SetFor(ctx context.Context, c Cache, key, selection string, value []byte, ttl time.Duration) error {
	if selection == "" {
		return c.Set(ctx, key, value, ttl)
	}
	fc, ok := c.(FieldCache)
	if !ok {
		return nil
	}
	return fc.SetField(ctx, key, selection, value, ttl)
}
