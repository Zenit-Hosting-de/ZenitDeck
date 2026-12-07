package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoad(t *testing.T) {
	base := map[string]string{"ZENITDECK_DATABASE_URL": "postgres://localhost/zd"}
	tests := []struct {
		name    string
		file    string
		env     map[string]string
		wantErr bool
		check   func(t *testing.T, c Config)
	}{
		{name: "defaults", env: base, check: func(t *testing.T, c Config) {
			if c.Agent.Endpoint != "localhost:8443" || c.Auth.LoginRateLimit.Burst != 10 || c.HTTP.MaxBodyBytes != 1<<20 {
				t.Fatalf("unexpected defaults %+v", c)
			}
		}},
		{name: "file overrides nested fields", env: base,
			file: `{"public_url":"https://deck.example.org/","auth":{"session_max_age":"8h","login_rate_limit":{"every":"1s","burst":3}}}`,
			check: func(t *testing.T, c Config) {
				if c.PublicURL != "https://deck.example.org" || c.Auth.SessionMaxAge.Duration != 8*time.Hour ||
					c.Auth.LoginRateLimit.Burst != 3 || c.Auth.SessionIdleTimeout.Duration != 30*time.Minute {
					t.Fatalf("unexpected config %+v", c.Auth)
				}
				if c.Agent.Hostnames[0] != "deck.example.org" {
					t.Fatalf("hostnames %v", c.Agent.Hostnames)
				}
			}},
		{name: "env overrides file", file: `{"log":{"level":"info"}}`,
			env: map[string]string{"ZENITDECK_DATABASE_URL": "x", "ZENITDECK_LOG_LEVEL": "debug", "ZENITDECK_HTTP_INSECURE": "true"},
			check: func(t *testing.T, c Config) {
				if c.Log.Level != "debug" || !c.HTTP.Insecure {
					t.Fatalf("env not applied %+v", c)
				}
			}},
		{name: "unknown field", env: base, file: `{"nope":1}`, wantErr: true},
		{name: "missing database", env: map[string]string{}, wantErr: true},
		{name: "bad duration", env: base, file: `{"auth":{"session_max_age":5}}`, wantErr: true},
		{name: "bad public url", env: base, file: `{"public_url":"deck"}`, wantErr: true},
		{name: "ttl above max", env: base, file: `{"enroll":{"token_ttl":"48h"}}`, wantErr: true},
		{name: "half tls config", env: base, file: `{"http":{"tls_cert_file":"/x"}}`, wantErr: true},
		{name: "bad log format", env: base, file: `{"log":{"format":"xml"}}`, wantErr: true},
		{name: "metrics section", env: base, file: `{"metrics":{"retention_raw":"3d","retention_1m":"10d","cleanup_interval":"30m"}}`,
			check: func(t *testing.T, c Config) {
				if c.Metrics.RetentionRaw.Duration != 72*time.Hour || c.Metrics.Retention1h.Duration != 400*24*time.Hour ||
					c.Metrics.CleanupInterval.Duration != 30*time.Minute || c.Metrics.MaxPoints != 500 {
					t.Fatalf("unexpected metrics config %+v", c.Metrics)
				}
			}},
		{name: "metrics retention too short", env: base, file: `{"metrics":{"retention_raw":"1d"}}`, wantErr: true},
		{name: "metrics unknown field", env: base, file: `{"metrics":{"retention":"1d"}}`, wantErr: true},
		{name: "zero metrics interval", env: base, file: `{"agent":{"metrics_interval_seconds":0}}`, wantErr: true},
		{name: "zero heartbeat interval", env: base, file: `{"agent":{"heartbeat_interval_seconds":0}}`, wantErr: true},
		{name: "zero cert validity", env: base, file: `{"agent":{"cert_validity":"0s"}}`, wantErr: true},
		{name: "cert validity in minutes", env: base, file: `{"agent":{"cert_validity":"90m"}}`, wantErr: true},
		{name: "cert validity one day", env: base, file: `{"agent":{"cert_validity":"24h"}}`},
		{name: "stream recheck above idle timeout", env: base, file: `{"auth":{"stream_recheck_interval":"31m"}}`, wantErr: true},
		{name: "stream duration above session age", env: base, file: `{"auth":{"max_stream_duration":"13h"}}`, wantErr: true},
		{name: "no streams per user", env: base, file: `{"auth":{"max_streams_per_user":0}}`, wantErr: true},
		{name: "zero rate burst", env: base, file: `{"auth":{"login_rate_limit":{"every":"1s","burst":0}}}`, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := ""
			if tt.file != "" {
				path = filepath.Join(t.TempDir(), "panel.json")
				if err := os.WriteFile(path, []byte(tt.file), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			c, err := Load(path, func(k string) string { return tt.env[k] })
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if err == nil && tt.check != nil {
				tt.check(t, c)
			}
		})
	}
}

// TestDeployExamples keeps the shipped example configuration loadable (unknown
// fields are rejected, so renamed or removed settings break this test).
func TestDeployExamples(t *testing.T) {
	tests := []struct {
		name string
		path string
	}{
		{"panel.example.json", filepath.Join("..", "..", "..", "deploy", "config", "panel.example.json")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := Load(tt.path, func(k string) string {
				return map[string]string{"ZENITDECK_DATABASE_URL": "postgres://localhost/zd"}[k]
			})
			if err != nil {
				t.Fatal(err)
			}
			if c.Metrics.RetentionRaw.Duration != 7*24*time.Hour || c.Metrics.IngestTimeout.Duration != 10*time.Second {
				t.Fatalf("metrics section not applied: %+v", c.Metrics)
			}
		})
	}
}
