package audit

import (
	"context"
	"log/slog"
	"reflect"
	"testing"
)

func TestWithAPIToken(t *testing.T) {
	tests := []struct {
		name    string
		ctx     context.Context
		details map[string]any
		want    map[string]any
	}{
		{"session request", context.Background(), map[string]any{"a": 1}, map[string]any{"a": 1}},
		{"token request", WithAPIToken(context.Background(), "tok-1"), map[string]any{"a": 1}, map[string]any{"a": 1, DetailViaAPIToken: "tok-1"}},
		{"token request without details", WithAPIToken(context.Background(), "tok-1"), nil, map[string]any{DetailViaAPIToken: "tok-1"}},
		{"explicit value wins", WithAPIToken(context.Background(), "tok-1"), map[string]any{DetailViaAPIToken: "tok-0"}, map[string]any{DetailViaAPIToken: "tok-0"}},
		{"empty token id", WithAPIToken(context.Background(), ""), map[string]any{"a": 1}, map[string]any{"a": 1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var orig map[string]any
			if tt.details != nil {
				orig = map[string]any{}
				for k, v := range tt.details {
					orig[k] = v
				}
			}
			got := withAPIToken(tt.ctx, Entry{Details: tt.details})
			if !reflect.DeepEqual(nonNil(got.Details), tt.want) {
				t.Fatalf("details %v, want %v", got.Details, tt.want)
			}
			if !reflect.DeepEqual(tt.details, orig) {
				t.Fatalf("caller's details modified: %v", tt.details)
			}
		})
	}
}

type noopCounter struct{ n int }

func (c *noopCounter) Inc() { c.n++ }

func TestCountFailuresNil(t *testing.T) {
	l := New(nil, slog.New(slog.DiscardHandler))
	c := &noopCounter{}
	l.CountFailures(c)
	l.CountFailures(nil)
	if err := l.failed(Entry{Action: "test.nil"}, context.Canceled); err == nil {
		t.Fatal("expected error")
	}
	if c.n != 0 {
		t.Fatalf("counter incremented %d times after CountFailures(nil)", c.n)
	}
}
