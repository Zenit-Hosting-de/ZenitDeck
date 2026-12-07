package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/inventory"
)

const validFP = "sha256:3f1c000000000000000000000000000000000000000000000000000000000abc"

func TestParse(t *testing.T) {
	tests := []struct {
		name    string
		json    string
		wantErr string
		check   func(t *testing.T, c Config)
	}{
		{
			name: "architecture example",
			json: `{
  "panel": {"enroll_url": "https://deck.example.org", "agent_endpoint": "deck.example.org:8443", "ca_fingerprint": "` + validFP + `"},
  "metrics": {"interval_seconds": 10, "buffer_max_minutes": 60},
  "policy": {"terminal": true, "files": {"enabled": true, "allowed_roots": ["/etc", "/srv", "/var/log", "/home"]},
             "firewall": true, "packages": true, "users": true, "kubernetes": true},
  "log": {"level": "info"}
}`,
			check: func(t *testing.T, c Config) {
				if c.Panel.AgentEndpoint != "deck.example.org:8443" || len(c.Policy.Files.AllowedRoots) != 4 {
					t.Fatalf("unexpected config %+v", c)
				}
			},
		},
		{
			name: "defaults fill missing sections",
			json: `{"panel": {"enroll_url": "https://deck", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + strings.ToUpper(validFP) + `"},
			        "policy": {"terminal": false}}`,
			check: func(t *testing.T, c Config) {
				if c.Metrics.IntervalSeconds != 10 || c.Log.Level != "info" {
					t.Fatalf("defaults not applied: %+v", c)
				}
				if c.Policy.Terminal || !c.Policy.Firewall {
					t.Fatalf("policy merge wrong: %+v", c.Policy)
				}
			},
		},
		{name: "unknown field", json: `{"panel": {"enroll_url": "https://deck", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + validFP + `", "extra": 1}}`, wantErr: "unknown field"},
		{name: "http url", json: `{"panel": {"enroll_url": "http://deck", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + validFP + `"}}`, wantErr: "panel.enroll_url"},
		{name: "endpoint without port", json: `{"panel": {"enroll_url": "https://deck", "agent_endpoint": "deck", "ca_fingerprint": "` + validFP + `"}}`, wantErr: "panel.agent_endpoint"},
		{name: "bad port", json: `{"panel": {"enroll_url": "https://deck", "agent_endpoint": "deck:99999", "ca_fingerprint": "` + validFP + `"}}`, wantErr: "panel.agent_endpoint"},
		{name: "bad fingerprint", json: `{"panel": {"enroll_url": "https://deck", "agent_endpoint": "deck:8443", "ca_fingerprint": "sha1:abcd"}}`, wantErr: "panel.ca_fingerprint"},
		{name: "relative root", json: `{"panel": {"enroll_url": "https://deck", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + validFP + `"}, "policy": {"files": {"enabled": true, "allowed_roots": ["etc"]}}}`, wantErr: "allowed_roots[0]"},
		{name: "unclean root", json: `{"panel": {"enroll_url": "https://deck", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + validFP + `"}, "policy": {"files": {"enabled": true, "allowed_roots": ["/etc/../root"]}}}`, wantErr: "allowed_roots[0]"},
		{name: "bad interval", json: `{"panel": {"enroll_url": "https://deck", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + validFP + `"}, "metrics": {"interval_seconds": 0}}`, wantErr: "metrics.interval_seconds"},
		{name: "metrics overrides", json: `{"panel": {"enroll_url": "https://deck", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + validFP + `"}, "metrics": {"batch_max_samples": 30, "fs_types": ["ext4"], "net_exclude": ["lo", "veth*"], "disk_devices": ["^sd[a-z]+$"]}}`,
			check: func(t *testing.T, c Config) {
				if c.Metrics.BatchMaxSamples != 30 || len(c.Metrics.FSTypes) != 1 || len(c.Metrics.NetExclude) != 2 || c.Metrics.IntervalSeconds != 10 {
					t.Fatalf("metrics %+v", c.Metrics)
				}
			}},
		{name: "bad batch size", json: `{"panel": {"enroll_url": "https://deck", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + validFP + `"}, "metrics": {"batch_max_samples": 721}}`, wantErr: "metrics.batch_max_samples"},
		{name: "bad fs type", json: `{"panel": {"enroll_url": "https://deck", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + validFP + `"}, "metrics": {"fs_types": ["a b"]}}`, wantErr: "metrics.fs_types[0]"},
		{name: "bad net glob", json: `{"panel": {"enroll_url": "https://deck", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + validFP + `"}, "metrics": {"net_exclude": ["["]}}`, wantErr: "metrics.net_exclude[0]"},
		{name: "bad disk regexp", json: `{"panel": {"enroll_url": "https://deck", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + validFP + `"}, "metrics": {"disk_devices": ["("]}}`, wantErr: "metrics.disk_devices[0]"},
		{name: "clock correction", json: `{"panel": {"enroll_url": "https://deck", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + validFP + `"}, "clock": {"max_correction_seconds": 0}}`,
			check: func(t *testing.T, c Config) {
				if c.Clock.MaxCorrectionSeconds != 0 {
					t.Fatalf("clock %+v", c.Clock)
				}
			}},
		{name: "clock default", json: `{"panel": {"enroll_url": "https://deck", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + validFP + `"}}`,
			check: func(t *testing.T, c Config) {
				if c.Clock.MaxCorrectionSeconds != DefaultClockMaxCorrectionSeconds {
					t.Fatalf("clock %+v", c.Clock)
				}
			}},
		{name: "negative clock correction", json: `{"panel": {"enroll_url": "https://deck", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + validFP + `"}, "clock": {"max_correction_seconds": -1}}`, wantErr: "clock.max_correction_seconds"},
		{name: "too large clock correction", json: `{"panel": {"enroll_url": "https://deck", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + validFP + `"}, "clock": {"max_correction_seconds": 86401}}`, wantErr: "clock.max_correction_seconds"},
		{name: "outbox default", json: `{"panel": {"enroll_url": "https://deck", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + validFP + `"}}`,
			check: func(t *testing.T, c Config) {
				if c.Outbox.MaxEntries != DefaultOutboxMaxEntries || c.Outbox.MaxBytes != DefaultOutboxMaxBytes {
					t.Fatalf("outbox %+v", c.Outbox)
				}
			}},
		{name: "outbox overrides", json: `{"panel": {"enroll_url": "https://deck", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + validFP + `"}, "outbox": {"max_entries": 10, "max_bytes": 1048576}}`,
			check: func(t *testing.T, c Config) {
				if c.Outbox.MaxEntries != 10 || c.Outbox.MaxBytes != 1<<20 {
					t.Fatalf("outbox %+v", c.Outbox)
				}
			}},
		{name: "inventory default", json: `{"panel": {"enroll_url": "https://deck", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + validFP + `"}}`,
			check: func(t *testing.T, c Config) {
				if c.Inventory.MaxInterfaces != DefaultInventoryMaxInterfaces || c.Inventory.MaxAddressesPerInterface != DefaultInventoryMaxAddressesPerInterface {
					t.Fatalf("inventory %+v", c.Inventory)
				}
			}},
		{name: "inventory overrides", json: `{"panel": {"enroll_url": "https://deck", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + validFP + `"}, "inventory": {"max_interfaces": 8, "max_addresses_per_interface": 2}}`,
			check: func(t *testing.T, c Config) {
				if c.Inventory.MaxInterfaces != 8 || c.Inventory.MaxAddressesPerInterface != 2 {
					t.Fatalf("inventory %+v", c.Inventory)
				}
			}},
		{name: "inventory without interfaces", json: `{"panel": {"enroll_url": "https://deck", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + validFP + `"}, "inventory": {"max_interfaces": 0}}`, wantErr: "inventory.max_interfaces"},
		{name: "inventory too many addresses", json: `{"panel": {"enroll_url": "https://deck", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + validFP + `"}, "inventory": {"max_addresses_per_interface": 257}}`, wantErr: "inventory.max_addresses_per_interface"},
		{name: "outbox without entries", json: `{"panel": {"enroll_url": "https://deck", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + validFP + `"}, "outbox": {"max_entries": 0}}`, wantErr: "outbox.max_entries"},
		{name: "outbox too small", json: `{"panel": {"enroll_url": "https://deck", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + validFP + `"}, "outbox": {"max_bytes": 1024}}`, wantErr: "outbox.max_bytes"},
		{name: "bad level", json: `{"panel": {"enroll_url": "https://deck", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + validFP + `"}, "log": {"level": "loud"}}`, wantErr: "log.level"},
		{name: "trailing data", json: `{"panel": {"enroll_url": "https://deck", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + validFP + `"}} {}`, wantErr: "trailing"},
		{name: "not json", json: `nope`, wantErr: "parse config"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := Parse([]byte(tt.json))
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tt.check != nil {
				tt.check(t, c)
			}
		})
	}
}

func TestSaveLoadRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "agent.json")
	c := Default()
	c.Panel = Panel{EnrollURL: "https://deck.example.org", AgentEndpoint: "deck.example.org:8443", CAFingerprint: validFP}
	c.Policy.Terminal = false
	if err := Save(path, c); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.Panel != c.Panel || got.Policy.Terminal {
		t.Fatalf("round trip mismatch: %+v", got)
	}
	if err := Save(path, Default()); err == nil {
		t.Fatal("saving an invalid config must fail")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
}

func TestPolicyAllows(t *testing.T) {
	p := Policy{Terminal: false, Files: FilesPolicy{Enabled: true}, Firewall: true}
	tests := []struct {
		c    Capability
		want bool
	}{
		{CapabilityNone, true},
		{CapabilityTerminal, false},
		{CapabilityFiles, true},
		{CapabilityFirewall, true},
		{CapabilityPackages, false},
		{CapabilityUsers, false},
		{CapabilityKubernetes, false},
		{Capability("bogus"), false},
	}
	for _, tt := range tests {
		t.Run(string(tt.c), func(t *testing.T) {
			if got := p.Allows(tt.c); got != tt.want {
				t.Fatalf("Allows(%q) = %v, want %v", tt.c, got, tt.want)
			}
		})
	}
}

func TestLoadForUpdate(t *testing.T) {
	dir := t.TempDir()
	preseeded := filepath.Join(dir, "preseeded.json")
	_ = os.WriteFile(preseeded, []byte(`{"policy": {"terminal": false, "files": {"enabled": false}}}`), 0o644)
	unknown := filepath.Join(dir, "unknown.json")
	_ = os.WriteFile(unknown, []byte(`{"polcy": {}}`), 0o644)
	tests := []struct {
		name    string
		path    string
		wantErr bool
		check   func(t *testing.T, c Config)
	}{
		{name: "missing file yields defaults", path: filepath.Join(dir, "missing.json"), check: func(t *testing.T, c Config) {
			if !c.Policy.Terminal || c.Metrics.IntervalSeconds != 10 {
				t.Fatalf("%+v", c)
			}
		}},
		{name: "preseeded policy kept", path: preseeded, check: func(t *testing.T, c Config) {
			if c.Policy.Terminal || c.Policy.Files.Enabled || !c.Policy.Packages {
				t.Fatalf("%+v", c.Policy)
			}
		}},
		{name: "unknown field rejected", path: unknown, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := LoadForUpdate(tt.path)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v", err)
			}
			if tt.check != nil {
				tt.check(t, c)
			}
		})
	}
}

// TestInventoryDefaultsMatch keeps the documented config defaults and the
// fallbacks of the inventory package in sync.
func TestInventoryDefaultsMatch(t *testing.T) {
	if DefaultInventoryMaxInterfaces != inventory.DefaultMaxInterfaces ||
		DefaultInventoryMaxAddressesPerInterface != inventory.DefaultMaxAddressesPerInterface ||
		MaxInventoryMaxInterfaces != inventory.MaxMaxInterfaces ||
		MaxInventoryMaxAddressesPerInterface != inventory.MaxMaxAddressesPerInterface {
		t.Fatal("inventory limits in config and inventory package differ")
	}
}

var agentExamplePath = filepath.Join("..", "..", "..", "deploy", "config", "agent.example.json")

// TestAgentExample keeps deploy/config/agent.example.json loadable and equal
// to the defaults (it documents them), apart from the panel section.
func TestAgentExample(t *testing.T) {
	c, err := Load(agentExamplePath)
	if err != nil {
		t.Fatal(err)
	}
	want := Default()
	want.Panel = c.Panel
	got, _ := json.Marshal(c)
	exp, _ := json.Marshal(want)
	if string(got) != string(exp) {
		t.Fatalf("agent.example.json differs from the defaults:\n got %s\nwant %s", got, exp)
	}
}
