package config

import (
	"encoding/json"
	"strings"
	"testing"
)

const validJSON = `{
  "panel_url": "https://deck.example.org",
  "ca_fingerprint": "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
  "enroll_token": "zdt_abcdefghijklmnopqrstuvwxyz",
  "cluster_id": "0190a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b",
  "mode": "full"
}`

func TestParse(t *testing.T) {
	mod := func(f func(m map[string]any)) string {
		var m map[string]any
		if err := json.Unmarshal([]byte(validJSON), &m); err != nil {
			t.Fatal(err)
		}
		f(m)
		b, _ := json.Marshal(m)
		return string(b)
	}
	tests := []struct {
		name    string
		in      string
		wantErr string
	}{
		{"valid", validJSON, ""},
		{"readonly", mod(func(m map[string]any) { m["mode"] = "readonly" }), ""},
		{"no token after registration", mod(func(m map[string]any) { delete(m, "enroll_token") }), ""},
		{"http panel", mod(func(m map[string]any) { m["panel_url"] = "http://deck" }), "panel_url"},
		{"panel with query", mod(func(m map[string]any) { m["panel_url"] = "https://deck/?x=1" }), "panel_url"},
		{"uppercase fingerprint", mod(func(m map[string]any) { m["ca_fingerprint"] = strings.ToUpper(m["ca_fingerprint"].(string)) }), "ca_fingerprint"},
		{"bad cluster id", mod(func(m map[string]any) { m["cluster_id"] = "../../etc" }), "cluster_id"},
		{"bad mode", mod(func(m map[string]any) { m["mode"] = "admin" }), "mode"},
		{"token with space", mod(func(m map[string]any) { m["enroll_token"] = "abc def ghi jkl mno" }), "enroll_token"},
		{"bad endpoint", mod(func(m map[string]any) { m["agent_endpoint"] = "deck" }), "agent_endpoint"},
		{"bad secret name", mod(func(m map[string]any) {
			m["secret"] = map[string]any{"namespace": "zenitdeck-system", "name": "Bad_Name"}
		}), "secret.name"},
		{"unknown field", mod(func(m map[string]any) { m["shell"] = "/bin/sh" }), "unknown field"},
		{"ttl too long", mod(func(m map[string]any) { m["tunnel"] = map[string]any{"max_header_ttl_seconds": 3600} }), "tunnel.max_header_ttl_seconds"},
		{"shutdown grace off", mod(func(m map[string]any) { m["tunnel"] = map[string]any{"shutdown_grace_seconds": 0} }), ""},
		{"shutdown grace too long", mod(func(m map[string]any) { m["tunnel"] = map[string]any{"shutdown_grace_seconds": 601} }), "tunnel.shutdown_grace_seconds"},
		{"negative shutdown grace", mod(func(m map[string]any) { m["tunnel"] = map[string]any{"shutdown_grace_seconds": -1} }), "tunnel.shutdown_grace_seconds"},
		{"relative token file", mod(func(m map[string]any) {
			m["kubernetes"] = map[string]any{"api_server_url": DefaultAPIServerURL, "ca_file": DefaultCAFile, "token_file": "token", "token_reload_seconds": 60}
		}), "kubernetes.token_file"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := Parse([]byte(tt.in))
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if cfg.Secret.Name != DefaultSecretName || cfg.Tunnel.MaxHeaderTTLSeconds != 60 {
					t.Fatalf("defaults not applied: %+v", cfg)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestShutdownGraceDefault(t *testing.T) {
	cfg, err := Parse([]byte(validJSON))
	if err != nil {
		t.Fatal(err)
	}
	// Below the default pod terminationGracePeriodSeconds (30).
	if got := cfg.ShutdownGrace(); got.Seconds() != DefaultShutdownGraceSeconds || DefaultShutdownGraceSeconds >= 30 {
		t.Fatalf("shutdown grace %s", got)
	}
}

func TestWithoutEnrollToken(t *testing.T) {
	out, err := WithoutEnrollToken([]byte(validJSON))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "enroll_token") || strings.Contains(string(out), "zdt_") {
		t.Fatalf("token not removed: %s", out)
	}
	cfg, err := Parse(out)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Mode != ModeFull || cfg.ClusterID != "0190a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b" {
		t.Fatalf("fields lost: %+v", cfg)
	}
	if _, err := WithoutEnrollToken([]byte("{")); err == nil {
		t.Fatal("invalid JSON accepted")
	}
}
