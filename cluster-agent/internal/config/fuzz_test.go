package config

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestWithoutEnrollTokenCaseInsensitive(t *testing.T) {
	// U+212A KELVIN SIGN folds to "k" in encoding/json as in strings.EqualFold.
	for _, key := range []string{"enroll_token", "ENROLL_TOKEN", "Enroll_Token", "enroll_to\u212aen"} {
		t.Run(key, func(t *testing.T) {
			var m map[string]any
			if err := json.Unmarshal([]byte(validJSON), &m); err != nil {
				t.Fatal(err)
			}
			delete(m, "enroll_token")
			m[key] = "tok_abcdefghijklmnopqrstuvwxyz"
			data, _ := json.Marshal(m)
			cfg, err := Parse(data)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.EnrollToken == "" {
				if strings.IndexFunc(key, func(r rune) bool { return r > 0x7f }) < 0 {
					t.Fatalf("Parse ignored ASCII key %q", key)
				}
				t.Skip("encoding/json does not match this key")
			}
			out, err := WithoutEnrollToken(data)
			if err != nil {
				t.Fatal(err)
			}
			cfg, err = Parse(out)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.EnrollToken != "" || strings.Contains(string(out), "tok_abcdefghijklmnopqrstuvwxyz") {
				t.Fatalf("token kept: %s", out)
			}
		})
	}
}

// FuzzParse checks that Parse never panics, that an accepted configuration
// validates, and that WithoutEnrollToken always yields a document whose
// parsed form has no token and is otherwise unchanged.
func FuzzParse(f *testing.F) {
	f.Add([]byte(validJSON))
	f.Add([]byte(`{}`))
	f.Add([]byte(`{"ENROLL_TOKEN":"abcdefghijklmnop"}`))
	f.Add([]byte(`{"enroll_token":"a","enroll_token":"b"}`))
	f.Add([]byte(`[]`))
	f.Fuzz(func(t *testing.T, data []byte) {
		cfg, err := Parse(data)
		if err != nil {
			return
		}
		if err := cfg.Validate(); err != nil {
			t.Fatalf("accepted config does not validate: %v", err)
		}
		out, err := WithoutEnrollToken(data)
		if err != nil {
			t.Fatalf("WithoutEnrollToken on accepted config: %v", err)
		}
		stripped, err := Parse(out)
		if err != nil {
			t.Fatalf("stripped config rejected: %v\n%s", err, out)
		}
		if stripped.EnrollToken != "" {
			t.Fatalf("enroll token survived: %s", out)
		}
		cfg.EnrollToken = ""
		a, _ := json.Marshal(cfg)
		b, _ := json.Marshal(stripped)
		if string(a) != string(b) {
			t.Fatalf("stripping changed other fields:\n%s\n%s", a, b)
		}
	})
}
