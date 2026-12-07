package alerts

import (
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestConfigValidate(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(c *Config)
		wantErr string
	}{
		{name: "defaults"},
		{name: "interval", mutate: func(c *Config) { c.EvaluationInterval.Duration = 0 }, wantErr: "evaluation_interval"},
		{name: "lookback", mutate: func(c *Config) { c.MetricLookback.Duration = time.Second }, wantErr: "metric_lookback"},
		{name: "time zone", mutate: func(c *Config) { c.TimeZone = "Mars/Olympus" }, wantErr: "time_zone"},
		{name: "workers", mutate: func(c *Config) { c.Notify.Workers = 0 }, wantErr: "notify.workers"},
		{name: "attempts", mutate: func(c *Config) { c.Notify.MaxAttempts = 21 }, wantErr: "max_attempts"},
		{name: "backoff", mutate: func(c *Config) { c.Notify.BackoffMax.Duration = time.Millisecond }, wantErr: "backoff_max"},
		{name: "repeat bounds", mutate: func(c *Config) { c.MaxRepeatInterval.Duration = time.Minute }, wantErr: "max_repeat_interval"},
		{name: "discord hosts", mutate: func(c *Config) { c.Discord.AllowedHosts = nil }, wantErr: "allowed_hosts"},
		{name: "discord host invalid", mutate: func(c *Config) { c.Discord.AllowedHosts = []string{"https://x"} }, wantErr: "allowed_hosts"},
		{name: "telegram http", mutate: func(c *Config) { c.Telegram.APIBaseURL = "http://api.telegram.org" }, wantErr: "api_base_url"},
		{name: "telegram credentials", mutate: func(c *Config) { c.Telegram.APIBaseURL = "https://u:p@api.telegram.org" }, wantErr: "api_base_url"},
		{name: "helo", mutate: func(c *Config) { c.SMTP.HeloName = "bad name" }, wantErr: "helo_name"},
		{name: "template syntax", mutate: func(c *Config) { c.Templates.FiringTitle = "{{.Rule" }, wantErr: "templates"},
		{name: "template unknown field", mutate: func(c *Config) { c.Templates.FiringBody = "{{.Nope}}" }, wantErr: "templates"},
		{name: "custom template ok", mutate: func(c *Config) { c.Templates.FiringTitle = "ALARM {{.Rule}}" }},
		{name: "ca file relative", mutate: func(c *Config) { c.Notify.CAFile = "ca.pem" }, wantErr: "ca_file"},
		{name: "ca file absolute", mutate: func(c *Config) { c.Notify.CAFile = "/etc/zenitdeck/notify-ca.pem" }},
		{name: "shutdown grace negative", mutate: func(c *Config) { c.Notify.ShutdownGrace.Duration = -time.Second }, wantErr: "shutdown_grace"},
		{name: "shutdown grace too long", mutate: func(c *Config) { c.Notify.ShutdownGrace.Duration = time.Hour }, wantErr: "shutdown_grace"},
		{name: "shutdown grace zero", mutate: func(c *Config) { c.Notify.ShutdownGrace.Duration = 0 }},
		{name: "watch buffer", mutate: func(c *Config) { c.WatchBuffer = 0 }, wantErr: "watch_buffer"},
		{name: "security channels", mutate: func(c *Config) { c.SecurityNotifications.Channels = []uuid.UUID{uuid.New(), uuid.New()} }},
		{name: "security channel nil", mutate: func(c *Config) { c.SecurityNotifications.Channels = []uuid.UUID{uuid.Nil} }, wantErr: "security_notifications"},
		{name: "security channel twice", mutate: func(c *Config) {
			id := uuid.New()
			c.SecurityNotifications.Channels = []uuid.UUID{id, id}
		}, wantErr: "twice"},
		{name: "security channels above limit", mutate: func(c *Config) {
			c.MaxChannelsPerRule = 1
			c.SecurityNotifications.Channels = []uuid.UUID{uuid.New(), uuid.New()}
		}, wantErr: "max_channels_per_rule"},
		{name: "security template syntax", mutate: func(c *Config) { c.Templates.SecurityBody = "{{.Rule" }, wantErr: "security_body"},
		{name: "security template ok", mutate: func(c *Config) { c.Templates.SecurityTitle = `Gesperrt: {{index .Details "username"}}` }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := DefaultConfig()
			if tc.mutate != nil {
				tc.mutate(&c)
			}
			err := c.Validate()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestConfigJSONOverDefaults(t *testing.T) {
	c := DefaultConfig()
	in := `{"evaluation_interval": "1m", "notify": {"max_attempts": 3}, "telegram": {"api_base_url": "https://tg.internal"}}`
	if err := json.Unmarshal([]byte(in), &c); err != nil {
		t.Fatal(err)
	}
	if c.EvaluationInterval.Duration != time.Minute || c.Notify.MaxAttempts != 3 || c.Notify.Workers != 4 ||
		c.Telegram.APIBaseURL != "https://tg.internal" || len(c.Discord.AllowedHosts) != 2 {
		t.Errorf("config = %+v", c)
	}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestNotifyRootCAs(t *testing.T) {
	dir := t.TempDir()
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	defer srv.Close()
	good := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(good, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(dir, "bad.pem")
	if err := os.WriteFile(bad, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name     string
		file     string
		wantPool bool
		wantErr  string
	}{
		{name: "system roots", file: ""},
		{name: "bundle", file: good, wantPool: true},
		{name: "no certificates", file: bad, wantErr: "no PEM certificates"},
		{name: "missing", file: filepath.Join(dir, "missing.pem"), wantErr: "ca_file"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pool, err := NotifyConfig{CAFile: tc.file}.RootCAs()
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if (pool != nil) != tc.wantPool {
				t.Fatalf("pool = %v, want pool %v", pool, tc.wantPool)
			}
			if pool == nil {
				return
			}
			c := NewHTTPClient(5*time.Second, pool)
			res, err := c.Get(srv.URL)
			if err != nil {
				t.Fatalf("request with bundle: %v", err)
			}
			_ = res.Body.Close()
		})
	}
}
