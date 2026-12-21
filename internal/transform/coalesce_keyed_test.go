package transform

import "testing"

// A header with a hyphen can only be read by index — input.headers['cf-ipcountry']
// — and `??` guarded only dotted paths. Indexed, the operand went to plain
// coalesce(), which reads the key first, so a request without the header
// failed with "no such key" instead of taking the default.
func TestCoalesceGuardsAKeyReadByIndex(t *testing.T) {
	tr, err := NewCELTransformer()
	if err != nil {
		t.Fatal(err)
	}
	headers := func(kv ...string) map[string]interface{} {
		h := map[string]interface{}{}
		for i := 0; i+1 < len(kv); i += 2 {
			h[kv[i]] = kv[i+1]
		}
		return map[string]interface{}{"headers": h}
	}
	for _, tc := range []struct {
		name  string
		expr  string
		input map[string]interface{}
		want  interface{}
	}{
		{"present", "input.headers['cf-ipcountry'] ?? 'none'", headers("cf-ipcountry", "AR"), "AR"},
		{"absent", "input.headers['cf-ipcountry'] ?? 'none'", headers(), "none"},
		{"double quotes", `input.headers["x-id"] ?? "none"`, headers(), "none"},
		{"present but empty", "input.headers['x-id'] ?? 'none'", headers("x-id", ""), "none"},
		{"the map itself absent", "input.headers['x-id'] ?? 'none'", map[string]interface{}{}, "none"},
		{"chained", "input.headers['a'] ?? input.headers['b'] ?? 'none'", headers("b", "B"), "B"},
		{"a field after the key", "input.items['first'].name ?? 'none'", map[string]interface{}{"items": map[string]interface{}{}}, "none"},
		{"index at the root", "input['x-y'] ?? 'none'", map[string]interface{}{}, "none"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prog, err := tr.Compile(tc.expr)
			if err != nil {
				t.Fatalf("compile %q: %v", tc.expr, err)
			}
			out, _, err := prog.Eval(map[string]interface{}{"input": tc.input})
			if err != nil {
				t.Fatalf("eval %q: %v", tc.expr, err)
			}
			if out.Value() != tc.want {
				t.Errorf("%q = %v, want %v", tc.expr, out.Value(), tc.want)
			}
		})
	}
}

func TestAnIndexThatIsNotALiteralKeepsPlainCoalesce(t *testing.T) {
	// A computed index or a list position is not something `in` can check
	// safely; those keep the behaviour they had.
	for _, expr := range []string{"input.list[0] ?? 'x'", "input.m[input.k] ?? 'x'", "f(input)['k'] ?? 'x'"} {
		if _, ok := keyedPathGuard(expr[:len(expr)-len(" ?? 'x'")]); ok {
			t.Errorf("%q was guarded", expr)
		}
	}
}
