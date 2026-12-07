// Package textutil makes strings that come from clients and agents safe to
// store in PostgreSQL text and jsonb columns. PostgreSQL rejects invalid UTF-8
// (SQLSTATE 22021) and the NUL character in text, and jsonb rejects the
// escaped form \u0000; a cut in the middle of a multibyte character produces
// invalid UTF-8 as well. Every untrusted string that reaches the database
// (user agent, agent version, audited usernames and hostnames, agent errors,
// audit details) goes through Clean.
package textutil

import (
	"strings"
	"unicode/utf8"
)

// MaxKeyLen bounds map keys in CleanValue.
const MaxKeyLen = 128

// Replacement is substituted for invalid UTF-8 byte sequences.
const Replacement = "�"

// Clean returns s as valid UTF-8 without NUL characters, cut to at most limit
// bytes without splitting a character. Invalid byte sequences are replaced by
// U+FFFD. limit <= 0 means no length limit.
func Clean(s string, limit int) string {
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, Replacement)
	}
	if strings.IndexByte(s, 0) >= 0 {
		s = strings.ReplaceAll(s, "\x00", "")
	}
	return Truncate(s, limit)
}

// IsClean reports whether s is valid UTF-8 and contains no NUL character.
func IsClean(s string) bool {
	return utf8.ValidString(s) && strings.IndexByte(s, 0) < 0
}

// Truncate cuts s to at most limit bytes without splitting a UTF-8 encoded
// character. limit <= 0 means no limit.
func Truncate(s string, limit int) string {
	if limit <= 0 || len(s) <= limit {
		return s
	}
	n := limit
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// CleanValue returns v with every string it contains (map keys included)
// passed through Clean: values cut to limit bytes, map keys to MaxKeyLen.
// Maps and slices of the types used in audit details (map[string]any, []any,
// []string, map[string]string) are copied; other values are returned
// unchanged.
func CleanValue(v any, limit int) any {
	switch t := v.(type) {
	case string:
		return Clean(t, limit)
	case []string:
		out := make([]string, len(t))
		for i, s := range t {
			out[i] = Clean(s, limit)
		}
		return out
	case map[string]string:
		out := make(map[string]string, len(t))
		for k, s := range t {
			out[Clean(k, MaxKeyLen)] = Clean(s, limit)
		}
		return out
	case map[string]any:
		return CleanMap(t, limit)
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = CleanValue(e, limit)
		}
		return out
	}
	return v
}

// CleanMap is CleanValue for a map[string]any; nil stays nil.
func CleanMap(m map[string]any, limit int) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, e := range m {
		out[Clean(k, MaxKeyLen)] = CleanValue(e, limit)
	}
	return out
}
