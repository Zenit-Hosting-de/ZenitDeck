package textutil

import (
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestClean(t *testing.T) {
	tests := []struct {
		name  string
		in    string
		limit int
		want  string
	}{
		{"ascii unchanged", "zenitdeck-agent/1.2.3", 64, "zenitdeck-agent/1.2.3"},
		{"no limit", strings.Repeat("a", 1000), 0, strings.Repeat("a", 1000)},
		{"ascii cut", "abcdef", 4, "abcd"},
		{"multibyte not split", "ääää", 5, "ää"},
		{"multibyte exact", "ääää", 4, "ää"},
		{"four byte rune not split", "a😀b", 4, "a"},
		{"invalid byte replaced", "a\xffb", 0, "a�b"},
		{"invalid run replaced once", "a\xff\xfeb", 0, "a�b"},
		{"truncated multibyte sequence replaced", "x\xc3", 0, "x�"},
		{"NUL removed", "a\x00b\x00", 0, "ab"},
		{"NUL and invalid", "\x00\xff", 10, "�"},
		{"replacement counted in limit", "\xffabc", 4, "�a"},
		{"empty", "", 5, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Clean(tt.in, tt.limit)
			if got != tt.want {
				t.Fatalf("Clean(%q, %d) = %q, want %q", tt.in, tt.limit, got, tt.want)
			}
			if !IsClean(got) {
				t.Fatalf("result %q is not clean", got)
			}
			if tt.limit > 0 && len(got) > tt.limit {
				t.Fatalf("result has %d bytes, limit %d", len(got), tt.limit)
			}
		})
	}
}

func TestCleanLongInputs(t *testing.T) {
	// Every cut position of a mixed string yields valid UTF-8 within the limit.
	s := "\xff" + strings.Repeat("ä😀x", 50) + "\x00"
	for limit := 1; limit < len(s)+5; limit++ {
		got := Clean(s, limit)
		if !utf8.ValidString(got) || strings.Contains(got, "\x00") || len(got) > limit {
			t.Fatalf("limit %d: %q", limit, got)
		}
	}
}

func TestIsClean(t *testing.T) {
	tests := []struct {
		in   string
		want bool
	}{
		{"admin", true},
		{"jürgen", true},
		{"a\x00b", false},
		{"\xff", false},
		{"", true},
	}
	for _, tt := range tests {
		if got := IsClean(tt.in); got != tt.want {
			t.Errorf("IsClean(%q) = %v, want %v", tt.in, got, tt.want)
		}
	}
}

func TestCleanValue(t *testing.T) {
	tests := []struct {
		name string
		in   any
		want any
	}{
		{"string", "a\x00b", "ab"},
		{"string cut", "abcdef", "abcd"},
		{"int unchanged", 42, 42},
		{"nil", nil, nil},
		{"string slice", []string{"\xff", "ok"}, []string{"�", "ok"}},
		{"string map keys and values", map[string]string{"k\x00": "v\xff"}, map[string]string{"k": "v�"}},
		{"nested", map[string]any{"outer": map[string]any{"inner": []any{"x\x00", 1, true}}},
			map[string]any{"outer": map[string]any{"inner": []any{"x", 1, true}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := CleanValue(tt.in, 4); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("CleanValue = %#v, want %#v", got, tt.want)
			}
		})
	}
	if CleanMap(nil, 4) != nil {
		t.Fatal("CleanMap(nil) must stay nil")
	}
}
