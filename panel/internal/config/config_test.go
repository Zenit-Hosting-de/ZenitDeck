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
