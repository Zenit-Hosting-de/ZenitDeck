package config

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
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
		{name: "migration url from env only", env: map[string]string{"ZENITDECK_DATABASE_URL": "postgres://app@db/zd",
			"ZENITDECK_MIGRATION_DATABASE_URL": "postgres://owner@db/zd"},
			check: func(t *testing.T, c Config) {
				if c.DB.URL != "postgres://app@db/zd" || c.DB.MigrationURL != "postgres://owner@db/zd" {
					t.Fatalf("database %+v", c.DB)
				}
			}},
		{name: "no migration url by default", env: base, check: func(t *testing.T, c Config) {
			if c.DB.MigrationURL != "" {
				t.Fatalf("migration url %q", c.DB.MigrationURL)
			}
		}},
		// The owner password never belongs into panel.json.
		{name: "migration url in file", env: base, file: `{"database":{"migration_url":"postgres://owner@db/zd"}}`, wantErr: true},
		{name: "missing database", env: map[string]string{}, wantErr: true},
		{name: "bad duration", env: base, file: `{"auth":{"session_max_age":5}}`, wantErr: true},
		{name: "bad public url", env: base, file: `{"public_url":"deck"}`, wantErr: true},
		{name: "ttl above max", env: base, file: `{"enroll":{"token_ttl":"48h"}}`, wantErr: true},
		{name: "half tls config", env: base, file: `{"http":{"tls_cert_file":"/x"}}`, wantErr: true},
		{name: "bad log format", env: base, file: `{"log":{"format":"xml"}}`, wantErr: true},
		// Cross-section limits: the terminal must fit into the data stream
		// limits, a rollout step must outlast the delegated update job.
		{name: "terminal longer than stream", env: base, file: `{"terminal":{"max_duration":"24h"}}`, wantErr: true},
		{name: "terminal without idle timeout under stream idle timeout", env: base, file: `{"terminal":{"idle_timeout":"0s"}}`, wantErr: true},
		{name: "terminal idle above stream idle", env: base, file: `{"terminal":{"idle_timeout":"45m"}}`, wantErr: true},
		{name: "terminal limits within stream limits", env: base,
			file: `{"terminal":{"max_duration":"24h","idle_timeout":"0s"},"streams":{"max_duration":"0s","idle_timeout":"0s"}}`},
		{name: "disabled terminal not checked", env: base, file: `{"terminal":{"enabled":false,"max_duration":"24h"}}`},
		// Listener limits and the feature limits they must carry.
		{name: "http limits", env: base,
			file: `{"http":{"max_large_body_bytes":8388608,"max_header_bytes":32768,"read_header_timeout":"5s","idle_timeout":"30s","max_concurrent_streams":100}}`,
			check: func(t *testing.T, c Config) {
				if c.HTTP.MaxLargeBodyBytes != 8<<20 || c.HTTP.MaxHeaderBytes != 32<<10 || c.HTTP.ReadHeaderTimeout.Duration != 5*time.Second ||
					c.HTTP.IdleTimeout.Duration != 30*time.Second || c.HTTP.MaxConcurrentStreams != 100 || c.HTTP.MaxResponseBytes != 128<<20 {
					t.Fatalf("http %+v", c.HTTP)
				}
			}},
		{name: "body limit too small", env: base, file: `{"http":{"max_body_bytes":100}}`, wantErr: true},
		{name: "large body below body limit", env: base, file: `{"http":{"max_body_bytes":2097152,"max_large_body_bytes":1048576}}`, wantErr: true},
		{name: "large body below twice the apply limit", env: base, file: `{"kubernetes_resources":{"max_apply_bytes":4194304}}`, wantErr: true},
		{name: "large body raised with the apply limit", env: base,
			file: `{"kubernetes_resources":{"max_apply_bytes":4194304},"http":{"max_large_body_bytes":8388608}}`},
		{name: "large body below twice the playbook limit", env: base, file: `{"playbooks":{"max_definition_bytes":4194304}}`, wantErr: true},
		{name: "response limit below helm manifests", env: base, file: `{"helm":{"max_manifest_bytes":67108864},"http":{"max_response_bytes":104857600}}`, wantErr: true},
		{name: "response limit below kubernetes lists", env: base, file: `{"http":{"max_response_bytes":33554432}}`, wantErr: true},
		{name: "header limit too large", env: base, file: `{"http":{"max_header_bytes":2097152}}`, wantErr: true},
		{name: "no read header timeout", env: base, file: `{"http":{"read_header_timeout":"0s"}}`, wantErr: true},
		{name: "idle timeout too long", env: base, file: `{"http":{"idle_timeout":"2h"}}`, wantErr: true},
		{name: "too few http2 streams", env: base, file: `{"http":{"max_concurrent_streams":1}}`, wantErr: true},
		{name: "agent send limit above agent receive limit", env: base, file: `{"agent":{"max_send_message_bytes":16777216}}`, wantErr: true},
		{name: "agent header list too small", env: base, file: `{"agent":{"max_header_list_bytes":1024}}`, wantErr: true},
		{name: "agent keepalive min time above agent ping interval", env: base, file: `{"agent":{"keepalive_min_time":"1m"}}`, wantErr: true},
		{name: "agent transport limits", env: base,
			file: `{"agent":{"max_send_message_bytes":4194304,"max_header_list_bytes":8192,"keepalive_min_time":"20s"}}`,
			check: func(t *testing.T, c Config) {
				if c.Agent.MaxSendMessageBytes != 4<<20 || c.Agent.MaxHeaderListBytes != 8<<10 || c.Agent.KeepaliveMinTime.Duration != 20*time.Second {
					t.Fatalf("agent %+v", c.Agent)
				}
			}},
		{name: "rollout step shorter than install job", env: base, file: `{"rollout":{"step_timeout":"2h"}}`, wantErr: true},
		{name: "rollout step fits shorter update timeouts", env: base,
			file: `{"rollout":{"step_timeout":"2h"},"updates":{"upgrade_timeout":"30m","hook_timeout":"5m","max_reboot_delay":"30m"}}`},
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
		{name: "telemetry default", env: base, check: func(t *testing.T, c Config) {
			if c.Telemetry.Listen != "127.0.0.1:9100" {
				t.Fatalf("telemetry.listen %q", c.Telemetry.Listen)
			}
		}},
		{name: "telemetry disabled in file", env: base, file: `{"telemetry":{"listen":""}}`, check: func(t *testing.T, c Config) {
			if c.Telemetry.Listen != "" {
				t.Fatalf("telemetry.listen %q", c.Telemetry.Listen)
			}
		}},
		{name: "telemetry env override", env: map[string]string{"ZENITDECK_DATABASE_URL": "x", "ZENITDECK_TELEMETRY_LISTEN": "127.0.0.1:0"},
			check: func(t *testing.T, c Config) {
				if c.Telemetry.Listen != "127.0.0.1:0" {
					t.Fatalf("telemetry.listen %q", c.Telemetry.Listen)
				}
			}},
		{name: "telemetry disabled by env", env: map[string]string{"ZENITDECK_DATABASE_URL": "x", "ZENITDECK_TELEMETRY_LISTEN": "off"},
			check: func(t *testing.T, c Config) {
				if c.Telemetry.Listen != "" {
					t.Fatalf("telemetry.listen %q", c.Telemetry.Listen)
				}
			}},
		{name: "telemetry without port", env: base, file: `{"telemetry":{"listen":"localhost"}}`, wantErr: true},
		{name: "renewal fraction too low", env: base, file: `{"agent":{"renewal_fraction":0.1}}`, wantErr: true},
		{name: "renewal slack negative", env: base, file: `{"agent":{"renewal_slack":"-1h"}}`, wantErr: true},
		{name: "renewal interval beyond window", env: base, file: `{"agent":{"cert_validity":"24h","renewal_min_interval":"5h"}}`, wantErr: true},
		{name: "renewal settings", env: base, file: `{"agent":{"renewal_fraction":0.75,"renewal_slack":"10m","renewal_min_interval":"10m"}}`,
			check: func(t *testing.T, c Config) {
				if c.Agent.RenewalFraction != 0.75 || c.Agent.RenewalMinInterval.Duration != 10*time.Minute {
					t.Fatalf("renewal settings %+v", c.Agent)
				}
			}},
		{name: "no event log budget", env: base, file: `{"agent":{"event_log_per_minute":0}}`, wantErr: true},
		{name: "zero key reload interval", env: base, file: `{"agent":{"signing_keys_reload_interval":"0s"}}`, wantErr: true},
		{name: "zero rate limit audit interval", env: base, file: `{"enroll":{"rate_limit_audit_interval":"0s"}}`, wantErr: true},
		{name: "token cleanup too often", env: base, file: `{"enroll":{"token_cleanup_interval":"1s"}}`, wantErr: true},
		{name: "negative token retention", env: base, file: `{"enroll":{"token_retention":"-1h"}}`, wantErr: true},
		{name: "zero token retention", env: base, file: `{"enroll":{"token_retention":"0s"}}`},
		{name: "db timeout too short", env: base, file: `{"agent":{"db_timeout":"1ms"}}`, wantErr: true},
		{name: "db timeout too long", env: base, file: `{"agent":{"db_timeout":"2m"}}`, wantErr: true},
		{name: "trusted proxies valid", env: base,
			file: `{"http":{"trusted_proxies":["10.0.0.1","10.0.0.0/8","2001:db8::1","2001:db8::/32","::ffff:10.0.0.2"]}}`,
			check: func(t *testing.T, c Config) {
				if len(c.HTTP.TrustedProxies) != 5 {
					t.Fatalf("trusted proxies %v", c.HTTP.TrustedProxies)
				}
			}},
		{name: "trusted proxy octet out of range", env: base, file: `{"http":{"trusted_proxies":["10.0.0.300"]}}`, wantErr: true},
		{name: "trusted proxy hostname", env: base, file: `{"http":{"trusted_proxies":["foo"]}}`, wantErr: true},
		{name: "trusted proxy prefix too long", env: base, file: `{"http":{"trusted_proxies":["10.0.0.0/33"]}}`, wantErr: true},
		{name: "trusted proxy empty entry", env: base, file: `{"http":{"trusted_proxies":[""]}}`, wantErr: true},
		{name: "tls reload interval zero", env: base, file: `{"http":{"tls_reload_interval":"0s"}}`, wantErr: true},
		{name: "rate limit keys too few", env: base, file: `{"auth":{"login_rate_limit":{"every":"1s","burst":1,"max_keys":1}}}`, wantErr: true},
		{name: "enroll rate limit keys", env: base, file: `{"enroll":{"rate_limit":{"every":"1s","burst":1,"max_keys":500}}}`,
			check: func(t *testing.T, c Config) {
				if c.Enroll.RateLimit.MaxKeys != 500 || c.Auth.LoginRateLimit.MaxKeys != DefaultRateLimitMaxKeys {
					t.Fatalf("max keys %d %d", c.Enroll.RateLimit.MaxKeys, c.Auth.LoginRateLimit.MaxKeys)
				}
			}},
		{name: "inventory interval zero", env: base, file: `{"agent":{"inventory_min_interval":"0s"}}`, wantErr: true},
		{name: "cert request interval too long", env: base, file: `{"agent":{"cert_request_min_interval":"2h"}}`, wantErr: true},
		{name: "handshake timeout too long", env: base, file: `{"agent":{"handshake_timeout":"5m"}}`, wantErr: true},
		{name: "no connections", env: base, file: `{"agent":{"max_connections":0}}`, wantErr: true},
		{name: "no streams per connection", env: base, file: `{"agent":{"max_streams_per_connection":0}}`, wantErr: true},
		{name: "message size below metrics batch", env: base, file: `{"agent":{"max_message_bytes":1048576}}`, wantErr: true},
		{name: "keepalive below enforcement minimum", env: base, file: `{"agent":{"keepalive_time":"5s"}}`, wantErr: true},
		{name: "server cert renew beyond half validity", env: base,
			file: `{"agent":{"server_cert_validity":"720h","server_cert_renew_before":"500h"}}`, wantErr: true},
		{name: "no events kept", env: base, file: `{"agent":{"events_keep":0}}`, wantErr: true},
		{name: "agent limits", env: base,
			file: `{"agent":{"inventory_min_interval":"1m","cert_request_min_interval":"5m","handshake_timeout":"5s","max_connections":100,"max_streams_per_connection":1,"events_keep":10}}`,
			check: func(t *testing.T, c Config) {
				a := c.Agent
				if a.InventoryMinInterval.Duration != time.Minute || a.MaxStreamsPerConnection != 1 || a.EventsKeep != 10 ||
					a.MaxMessageBytes != 8<<20 || a.ServerCertValidity.Duration != 365*24*time.Hour {
					t.Fatalf("agent limits %+v", a)
				}
			}},
		{name: "ipv6 public url brackets agent endpoint", env: base,
			file: `{"public_url":"https://[::1]:8080"}`,
			check: func(t *testing.T, c Config) {
				if c.Agent.Endpoint != "[::1]:8443" || len(c.Agent.Hostnames) != 1 || c.Agent.Hostnames[0] != "::1" {
					t.Fatalf("endpoint=%q hostnames=%v", c.Agent.Endpoint, c.Agent.Hostnames)
				}
			}},
		{name: "ipv6 public url and listen port", env: base,
			file: `{"public_url":"https://[::1]:8080","agent":{"listen":"[::1]:9443"}}`,
			check: func(t *testing.T, c Config) {
				if c.Agent.Endpoint != "[::1]:9443" || len(c.Agent.Hostnames) != 1 || c.Agent.Hostnames[0] != "::1" {
					t.Fatalf("endpoint=%q hostnames=%v", c.Agent.Endpoint, c.Agent.Hostnames)
				}
			}},
		{name: "explicit ipv6 agent endpoint", env: base,
			file: `{"agent":{"endpoint":"[2001:db8::1]:9443"}}`,
			check: func(t *testing.T, c Config) {
				if len(c.Agent.Hostnames) != 1 || c.Agent.Hostnames[0] != "2001:db8::1" {
					t.Fatalf("hostnames=%v", c.Agent.Hostnames)
				}
			}},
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
		{"panel.example.json", examplePath},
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

var examplePath = filepath.Join("..", "..", "..", "deploy", "config", "panel.example.json")

// jsonKeys returns the dotted JSON keys reachable from t. Structs that decode
// themselves (durations) and non-struct types are leaves; fields tagged
// json:"-" are skipped.
func jsonKeys(t reflect.Type, prefix string) []string {
	unmarshaler := reflect.TypeFor[json.Unmarshaler]()
	var keys []string
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "-" {
			continue
		}
		if name == "" {
			name = f.Name
		}
		key := prefix + name
		ft := f.Type
		if ft.Kind() == reflect.Struct && !reflect.PointerTo(ft).Implements(unmarshaler) {
			keys = append(keys, jsonKeys(ft, key+".")...)
			continue
		}
		keys = append(keys, key)
	}
	return keys
}

// TestExampleIsComplete keeps deploy/config/panel.example.json the complete
// field reference (docs/DEVELOPMENT.md 2.2): every key reachable from Config
// must appear in it.
func TestExampleIsComplete(t *testing.T) {
	data, err := os.ReadFile(examplePath)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	keys := jsonKeys(reflect.TypeFor[Config](), "")
	sort.Strings(keys)
	if len(keys) < 50 {
		t.Fatalf("only %d keys found by reflection: %v", len(keys), keys)
	}
	for _, key := range keys {
		t.Run(key, func(t *testing.T) {
			var cur any = doc
			for _, part := range strings.Split(key, ".") {
				m, ok := cur.(map[string]any)
				if !ok {
					t.Fatalf("%s: parent of %q is not an object", key, part)
				}
				if cur, ok = m[part]; !ok {
					t.Fatalf("panel.example.json lacks %q", key)
				}
			}
		})
	}
}

// TestExampleDecodesStrictly decodes the example with unknown fields
// rejected and validates it once the required secrets are set.
func TestExampleDecodesStrictly(t *testing.T) {
	data, err := os.ReadFile(examplePath)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name    string
		env     map[string]string
		wantErr bool
	}{
		{"with secrets", map[string]string{"ZENITDECK_DATABASE_URL": "postgres://localhost/zd", "ZENITDECK_MASTER_KEY": "x"}, false},
		{"without database url", map[string]string{}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Default()
			dec := json.NewDecoder(bytes.NewReader(data))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&cfg); err != nil {
				t.Fatalf("strict decode: %v", err)
			}
			applyEnv(&cfg, func(k string) string { return tt.env[k] })
			if err := cfg.finalize(); (err != nil) != tt.wantErr {
				t.Fatalf("finalize: %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestMasterKeyFilePermissions(t *testing.T) {
	tests := []struct {
		name    string
		mode    os.FileMode
		envKey  string
		wantErr bool
	}{
		{"0600 allowed", 0o600, "", false},
		{"0640 allowed (setup.SecretFileMode)", 0o640, "", false},
		{"0644 rejected", 0o644, "", true},
		{"0660 rejected", 0o660, "", true},
		{"0604 rejected", 0o604, "", true},
		{"0644 ignored when ZENITDECK_MASTER_KEY set", 0o644, "dummymasterkey", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			keyPath := filepath.Join(dir, "master.key")
			if err := os.WriteFile(keyPath, []byte("secret\n"), tt.mode); err != nil {
				t.Fatal(err)
			}
			// Explicit chmod bypasses process umask.
			if err := os.Chmod(keyPath, tt.mode); err != nil {
				t.Fatal(err)
			}
			cfgPath := filepath.Join(dir, "panel.json")
			cfgJSON, err := json.Marshal(map[string]any{"secrets": map[string]any{"master_key_file": keyPath}})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(cfgPath, cfgJSON, 0o600); err != nil {
				t.Fatal(err)
			}
			env := map[string]string{
				"ZENITDECK_DATABASE_URL": "postgres://localhost/zd",
				"ZENITDECK_MASTER_KEY":   tt.envKey,
			}
			_, err = Load(cfgPath, func(k string) string { return env[k] })
			if (err != nil) != tt.wantErr {
				t.Fatalf("mode %04o envKey=%q: err = %v, wantErr %v", tt.mode, tt.envKey, err, tt.wantErr)
			}
		})
	}
}
