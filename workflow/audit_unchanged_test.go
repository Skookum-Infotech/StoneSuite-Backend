package workflow

import "testing"

func TestUnchangedSave(t *testing.T) {
	line := func(id string, price int) map[string]any {
		return map[string]any{"items": []map[string]any{{"id": id, "unitPrice": price}}, "updatedAt": id}
	}
	cases := []struct {
		name, action, resource string
		old, new               map[string]any
		meta                   map[string]any
		want                   bool
	}{
		{"same record, new line ids", "update", "quote", line("a", 5), line("b", 5), nil, true},
		{"price changed", "update", "quote", line("a", 5), line("a", 6), nil, false},
		{"partial snapshot resource", "update", "employee", line("a", 5), line("a", 5), nil, false},
		{"not an update", "transition", "quote", line("a", 5), line("a", 5), nil, false},
		{"no before value", "update", "quote", nil, line("a", 5), nil, false},
		{"has extra detail", "update", "quote", line("a", 5), line("a", 5), map[string]any{"reason": "x"}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := unchangedSave(c.action, c.resource, c.old, c.new, c.meta); got != c.want {
				t.Errorf("unchangedSave = %v, want %v", got, c.want)
			}
		})
	}
}
