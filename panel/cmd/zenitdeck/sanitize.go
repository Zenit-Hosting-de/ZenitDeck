package main

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Text from the panel (names, descriptions, labels, error messages of agents
// and of the panel) is untrusted: it must not be able to send escape
// sequences to the terminal (colors, cursor movement, window titles, OSC 52
// clipboard writes, hyperlinks) or reorder what is shown (bidi controls).
// Every table and text line the CLI prints from server-provided strings goes
// through safe (one line, per field) and the finished table additionally
// through safeBlock. JSON output (-o json) keeps the data: protojson escapes
// C0 controls, and writeJSON (escapeJSONText) escapes DEL, C1 and bidi
// controls, which protojson leaves raw.

// isBidiControl reports the Unicode bidirectional formatting characters
// (embeddings, overrides, isolates and marks) that can make a terminal show
// text in a different order than it is stored ("Trojan Source").
func isBidiControl(r rune) bool {
	switch {
	case r >= 0x202A && r <= 0x202E, r >= 0x2066 && r <= 0x2069:
		return true
	case r == 0x200E, r == 0x200F, r == 0x061C:
		return true
	}
	return false
}

// unsafeRune reports runes that are dropped from terminal output: C0
// controls, DEL, C1 controls (U+0080..U+009F, among them the 8-bit CSI U+009B)
// and bidi controls. All other Unicode (umlauts, CJK, emoji) is kept.
func unsafeRune(r rune) bool {
	return unicode.IsControl(r) || isBidiControl(r)
}

// safe makes a server-provided string fit for one table cell or log line:
// whitespace (newlines, tabs, also Unicode spaces) collapses to single spaces,
// other control and bidi characters are dropped and invalid UTF-8 becomes
// U+FFFD (a raw 0x9B byte is the 8-bit CSI on some terminals).
func safe(s string) string {
	clean := true
	for i := 0; i < len(s); i++ {
		if b := s[i]; b < 0x20 || b >= 0x7F {
			clean = false
			break
		}
	}
	if clean && !strings.Contains(s, "  ") && strings.TrimSpace(s) == s {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	space := false
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		i += n
		switch {
		case r == utf8.RuneError && n <= 1:
			r = utf8.RuneError
		case unicode.IsSpace(r):
			space = b.Len() > 0
			continue
		case unsafeRune(r):
			continue
		}
		if space {
			b.WriteByte(' ')
			space = false
		}
		b.WriteRune(r)
	}
	return b.String()
}

// safeBlock sanitizes multi-line text that is already laid out (a rendered
// table): it keeps newlines and tabs and drops all other control and bidi
// characters; invalid UTF-8 becomes U+FFFD. It is the safety net behind safe
// for fields a command forgot to clean.
func safeBlock(s string) string {
	ok := true
	for i := 0; i < len(s); i++ {
		if b := s[i]; (b < 0x20 && b != '\n' && b != '\t') || b >= 0x7F {
			ok = false
			break
		}
	}
	if ok {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		i += n
		switch {
		case r == '\n' || r == '\t':
		case r == utf8.RuneError && n <= 1:
		case unsafeRune(r):
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// escapeJSONText makes JSON text (e.g. an indented definition) safe for a
// terminal without changing its meaning: control characters may only occur
// inside strings in valid JSON, so every unsafe rune is written as a \uXXXX
// escape and invalid UTF-8 as the escape of U+FFFD. Newlines and tabs of the layout stay.
func escapeJSONText(s string) string {
	if safeBlock(s) == s {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 16)
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		i += n
		switch {
		case r == '\n' || r == '\t':
			b.WriteRune(r)
		case r == utf8.RuneError && n <= 1:
			b.WriteString(`\ufffd`)
		case unsafeRune(r):
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}
