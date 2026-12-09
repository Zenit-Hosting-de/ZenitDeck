package main

import (
	"os"
	"strings"
	"testing"
)

func TestReadPasswordStdin(t *testing.T) {
	pipe := func(t *testing.T, s string) *os.File {
		t.Helper()
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.WriteString(s); err != nil {
			t.Fatal(err)
		}
		_ = w.Close()
		t.Cleanup(func() { _ = r.Close() })
		return r
	}
	e, _, _ := newTestEnv("/nonexistent/panel.json", map[string]string{adminPasswordEnv: "from-env"})
	for in, want := range map[string]string{"pw one\r\nignored\n": "pw one", "no-newline": "no-newline"} {
		e.stdin = pipe(t, in)
		if got, err := e.readPassword(true); err != nil || got != want {
			t.Fatalf("%q: got %q, %v", in, got, err)
		}
	}
	e.stdin = pipe(t, "\n")
	if _, err := e.readPassword(true); err == nil || !strings.Contains(err.Error(), "no password") {
		t.Fatalf("empty line: %v", err)
	}
	// Without the flag the environment still works.
	if got, err := e.readPassword(false); err != nil || got != "from-env" {
		t.Fatalf("env: %q %v", got, err)
	}
}
