package metrics

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestParseDuration(t *testing.T) {
	tests := []struct {
		in      string
		want    time.Duration
		wantErr bool
	}{
		{"7d", 7 * day, false},
		{"400d", 400 * day, false},
		{"1d12h", 36 * time.Hour, false},
		{"90m", 90 * time.Minute, false},
		{" 2h ", 2 * time.Hour, false},
		{"0s", 0, false},
		{"", 0, true},
		{"d", 0, true},
		{"-1d", 0, true},
		{"1.5d", 0, true},
		{"1dx", 0, true},
		{"1d-1h", 0, true},
		{"65535d1000000h", 0, true},
		{"abc", 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got, err := ParseDuration(tt.in)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestDurationJSON(t *testing.T) {
	tests := []struct {
		d    time.Duration
		json string
	}{
		{7 * day, `"7d"`},
		{90 * time.Minute, `"1h30m0s"`},
		{36 * time.Hour, `"36h0m0s"`},
		{0, `"0s"`},
	}
	for _, tt := range tests {
		b, err := json.Marshal(Duration{tt.d})
		if err != nil {
			t.Fatal(err)
		}
		if string(b) != tt.json {
			t.Errorf("marshal %v = %s, want %s", tt.d, b, tt.json)
		}
		var back Duration
		if err := json.Unmarshal(b, &back); err != nil || back.Duration != tt.d {
			t.Errorf("round trip %s = %v, %v", b, back.Duration, err)
		}
	}
	var d Duration
	if err := json.Unmarshal([]byte(`10`), &d); err == nil {
		t.Error("numbers must be rejected")
	}
}

func TestConfigJSONOverridesDefaults(t *testing.T) {
	cfg := DefaultConfig()
	in := `{"retention_raw":"14d","retention_1h":"2y","max_samples_per_batch":100}`
	err := json.Unmarshal([]byte(in), &cfg)
	if err == nil {
		t.Fatal(`"2y" must be rejected`)
	}
	cfg = DefaultConfig()
	if err := json.Unmarshal([]byte(`{"retention_raw":"14d","max_samples_per_batch":100}`), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.RetentionRaw.Duration != 14*day || cfg.MaxSamplesPerBatch != 100 || cfg.Retention1h.Duration != 400*day {
		t.Fatalf("unexpected config %+v", cfg)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestConfigValidate(t *testing.T) {
	tests := []struct {
		name    string
		mod     func(*Config)
		wantErr string
	}{
		{"defaults", func(*Config) {}, ""},
		{"compression off", func(c *Config) { c.CompressAfter = Duration{} }, ""},
		{"raw too short", func(c *Config) { c.RetentionRaw = Duration{day} }, "retention_raw"},
		{"1m shorter than raw", func(c *Config) { c.Retention1m = Duration{3 * day} }, "retention_1m"},
		{"1h shorter than 1m", func(c *Config) { c.Retention1h = Duration{10 * day} }, "retention_1h"},
		{"negative compression", func(c *Config) { c.CompressAfter = Duration{-time.Hour} }, "compress_after"},
		{"cleanup interval", func(c *Config) { c.CleanupInterval = Duration{time.Second} }, "cleanup_interval"},
		{"batch size zero", func(c *Config) { c.MaxSamplesPerBatch = 0 }, "max_samples_per_batch"},
		{"disks zero", func(c *Config) { c.MaxDisks = 0 }, "max_disks"},
		{"interfaces zero", func(c *Config) { c.MaxInterfaces = 0 }, "max_interfaces"},
		{"sample age above raw retention", func(c *Config) { c.MaxSampleAge = Duration{30 * day} }, "max_sample_age"},
		{"latest age", func(c *Config) { c.LatestMaxAge = Duration{} }, "latest_max_age"},
		{"points", func(c *Config) { c.MaxPoints = 1 }, "max_points"},
		{"servers", func(c *Config) { c.MaxServersPerRequest = 0 }, "max_servers_per_request"},
		{"buffer", func(c *Config) { c.SubscriberBuffer = 0 }, "subscriber_buffer"},
		{"invalid batch avoids overflow", func(c *Config) { c.MaxSamplesPerBatch = -1; c.MaxDisks = 1 << 40; c.MaxInterfaces = 1 << 40 }, "max_samples_per_batch"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := DefaultConfig()
			tt.mod(&c)
			err := c.Validate()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want mention of %q", err, tt.wantErr)
			}
		})
	}
}
