package config

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/inventory"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/journal"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/streams"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/systemd"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/terminal/termconfig"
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
		{name: "services defaults", json: `{"panel": {"enroll_url": "https://deck", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + validFP + `"}}`,
			check: func(t *testing.T, c Config) {
				if !c.Policy.Services || !c.Policy.System || len(c.Policy.TerminalUsers) != 1 || c.Policy.TerminalUsers[0] != "root" {
					t.Fatalf("policy defaults %+v", c.Policy)
				}
				if c.Packages.Manager == "" || c.Sysctl.DropInPath == "" {
					t.Fatalf("package/sysctl defaults %+v %+v", c.Packages, c.Sysctl)
				}
			}},
		{name: "services overrides", json: `{"panel": {"enroll_url": "https://deck", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + validFP + `"}, "services": {"systemd": {"protected_units": [], "job_timeout_seconds": 60}, "journal": {"max_limit": 1000}, "streams": {"max_concurrent": 4}, "terminal": {"idle_timeout_seconds": 60}}, "policy": {"terminal_users": []}}`,
			check: func(t *testing.T, c Config) {
				if c.Services.Streams.MaxConcurrent != 4 || c.Services.Terminal.IdleTimeoutSeconds != 60 || len(c.Policy.TerminalUsers) != 0 {
					t.Fatalf("unexpected services %+v policy %+v", c.Services, c.Policy)
				}
			}},
		{name: "bad streams", json: `{"panel": {"enroll_url": "https://deck", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + validFP + `"}, "services": {"streams": {"max_concurrent": 5000}}}`, wantErr: "services.streams"},
		{name: "bad journal", json: `{"panel": {"enroll_url": "https://deck", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + validFP + `"}, "services": {"journal": {"default_limit": -1}}}`, wantErr: "services.journal"},
		{name: "bad terminal", json: `{"panel": {"enroll_url": "https://deck", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + validFP + `"}, "services": {"terminal": {"flush_millis": 5000}}}`, wantErr: "services.terminal"},
		{name: "bad terminal user", json: `{"panel": {"enroll_url": "https://deck", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + validFP + `"}, "policy": {"terminal_users": ["Root"]}}`, wantErr: "policy.terminal_users[0]"},
		{name: "bad package manager", json: `{"panel": {"enroll_url": "https://deck", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + validFP + `"}, "packages": {"manager": "yum"}}`, wantErr: "packages.manager"},
		{name: "bad sysctl deny", json: `{"panel": {"enroll_url": "https://deck", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + validFP + `"}, "sysctl": {"deny": ["../x"]}}`, wantErr: "sysctl.deny[0]"},
		{name: "bad time sync", json: `{"panel": {"enroll_url": "https://deck", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + validFP + `"}, "time_sync": {"chrony_configs": []}}`, wantErr: "time_sync.chrony_configs"},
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
	p := Policy{
		Terminal: false, Files: FilesPolicy{Enabled: true}, Firewall: true, Services: true, System: false,
		Containers: true, Gameservers: false, Backups: true, ClusterTools: false,
	}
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
		{CapabilityServices, true},
		{CapabilitySystem, false},
		{CapabilityContainers, true},
		{CapabilityGameservers, false},
		{CapabilityBackups, true},
		{CapabilityClusterTools, false},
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
// to the defaults (it documents them), apart from the panel section. The
// optional services and metrics fields are spelled out with their defaults.
func TestAgentExample(t *testing.T) {
	c, err := Load(agentExamplePath)
	if err != nil {
		t.Fatal(err)
	}
	want := Default()
	want.Panel = c.Panel
	want.Services = defaultServices()
	got, _ := json.Marshal(c)
	exp, _ := json.Marshal(want)
	if string(got) != string(exp) {
		t.Fatalf("agent.example.json differs from the defaults:\n got %s\nwant %s", got, exp)
	}
}

// jsonKeys lists the dotted JSON keys of all leaf fields of a struct type.
func jsonKeys(t reflect.Type, prefix string) []string {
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
		if f.Type.Kind() == reflect.Struct {
			keys = append(keys, jsonKeys(f.Type, prefix+name+".")...)
			continue
		}
		keys = append(keys, prefix+name)
	}
	return keys
}

// mapKeys lists the dotted keys of the map-typed fields of t; their JSON
// objects are free-form and count as one leaf.
func mapKeys(t reflect.Type, prefix string) map[string]bool {
	out := map[string]bool{}
	for i := range t.NumField() {
		f := t.Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if !f.IsExported() || name == "-" {
			continue
		}
		if name == "" {
			name = f.Name
		}
		switch f.Type.Kind() {
		case reflect.Struct:
			maps.Copy(out, mapKeys(f.Type, prefix+name+"."))
		case reflect.Map:
			out[prefix+name] = true
		}
	}
	return out
}

// docKeys lists the dotted keys of all leaves of a decoded JSON document.
// Objects at a key in leaves are reported as one leaf.
func docKeys(v any, prefix string, leaves map[string]bool) []string {
	m, ok := v.(map[string]any)
	if !ok || leaves[strings.TrimSuffix(prefix, ".")] {
		return []string{strings.TrimSuffix(prefix, ".")}
	}
	var keys []string
	for k, sub := range m {
		keys = append(keys, docKeys(sub, prefix+k+".", leaves)...)
	}
	return keys
}

// TestAgentExampleIsComplete keeps deploy/config/agent.example.json the
// complete field reference: every key reachable from Config must appear in
// it and it must not contain unknown keys.
func TestAgentExampleIsComplete(t *testing.T) {
	data, err := os.ReadFile(agentExamplePath)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	want := jsonKeys(reflect.TypeFor[Config](), "")
	if len(want) < 60 {
		t.Fatalf("only %d keys found by reflection: %v", len(want), want)
	}
	got := docKeys(doc, "", mapKeys(reflect.TypeFor[Config](), ""))
	tests := []struct {
		name     string
		from, in []string
		msg      string
	}{
		{"missing", want, got, "agent.example.json lacks %q"},
		{"unknown", got, want, "agent.example.json has unknown key %q"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, k := range tt.from {
				if !slices.Contains(tt.in, k) {
					t.Errorf(tt.msg, k)
				}
			}
		})
	}
}

// TestPolicyLaterCapabilities: capabilities added after the first release are
// only on by default for a configuration without a policy section; an
// existing policy that does not mention them keeps them off (SECURITY.md 4.2).
func TestPolicyLaterCapabilities(t *testing.T) {
	panel := `"panel": {"enroll_url": "https://deck", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + validFP + `"}`
	phase3 := []string{"containers", "gameservers", "backups", "self_update"}
	type policyState struct {
		services, system, containers, gameservers, backups, clustertools, selfUpdate bool
	}
	stateOf := func(p Policy) policyState {
		return policyState{p.Services, p.System, p.Containers, p.Gameservers, p.Backups, p.ClusterTools, p.SelfUpdate}
	}
	tests := []struct {
		name        string
		json        string
		want        policyState
		wantNotices []string
	}{
		{
			name: "no policy section",
			json: `{` + panel + `}`,
			// clustertools stays off even for a new installation.
			want: policyState{services: true, system: true, containers: true, gameservers: true, backups: true, selfUpdate: true},
		},
		{
			name:        "old restrictive policy",
			json:        `{` + panel + `, "policy": {"terminal": false, "firewall": false, "packages": false, "users": false}}`,
			wantNotices: append([]string{"services", "system"}, phase3...),
		},
		{
			name:        "old permissive policy written by enrollment",
			json:        `{` + panel + `, "policy": {"terminal": true, "files": {"enabled": true}, "firewall": true, "packages": true, "users": true, "kubernetes": true}}`,
			wantNotices: append([]string{"services", "system"}, phase3...),
		},
		{
			name: "explicit keys",
			json: `{` + panel + `, "policy": {"services": true, "system": false, "containers": true, "gameservers": false, "backups": true, "clustertools": true, "self_update": false}}`,
			want: policyState{services: true, containers: true, backups: true, clustertools: true},
		},
		{
			name:        "only one key set",
			json:        `{` + panel + `, "policy": {"system": true}}`,
			want:        policyState{system: true},
			wantNotices: append([]string{"services"}, phase3...),
		},
		{
			name:        "phase 1 policy without phase 3 keys",
			json:        `{` + panel + `, "policy": {"services": true, "system": true}}`,
			want:        policyState{services: true, system: true},
			wantNotices: phase3,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := Parse([]byte(tt.json))
			if err != nil {
				t.Fatal(err)
			}
			if got := stateOf(c.Policy); got != tt.want {
				t.Fatalf("policy = %+v, want %+v", got, tt.want)
			}
			if got := c.PolicyNotices(); !slices.Equal(got, tt.wantNotices) {
				t.Fatalf("notices = %v, want %v", got, tt.wantNotices)
			}
			// LoadForUpdate (enrollment) applies the same rule, and the saved
			// file then names the keys explicitly.
			path := filepath.Join(t.TempDir(), "agent.json")
			if err := os.WriteFile(path, []byte(tt.json), 0o600); err != nil {
				t.Fatal(err)
			}
			u, err := LoadForUpdate(path)
			if err != nil || stateOf(u.Policy) != tt.want {
				t.Fatalf("LoadForUpdate = %+v, %v", u.Policy, err)
			}
			if err := Save(path, u); err != nil {
				t.Fatal(err)
			}
			r, err := Load(path)
			if err != nil || stateOf(r.Policy) != tt.want || len(r.PolicyNotices()) != 0 {
				t.Fatalf("reloaded = %+v (%v), %v", r.Policy, r.PolicyNotices(), err)
			}
		})
	}
}

// defaultServices returns the services section with every default spelled
// out, as agent.example.json documents it.
func defaultServices() Services {
	return Services{
		Systemd:  systemd.Config{}.WithDefaults(),
		Journal:  journal.Config{}.WithDefaults(),
		Streams:  streams.Config{}.WithDefaults(),
		Terminal: termconfig.Config{}.WithDefaults(),
	}
}

func TestValidationEdgeCases(t *testing.T) {
	panel := `"panel": {"enroll_url": "https://deck", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + validFP + `"}`
	tooManyRoots := make([]string, maxFileRoots+1)
	for i := range tooManyRoots {
		tooManyRoots[i] = "/srv/r" + string(rune('a'+i%26)) + "/" + strings.Repeat("x", i/26+1)
	}
	tooManyRootsJSON, _ := json.Marshal(tooManyRoots)
	tooLongRoot := "/" + strings.Repeat("a", maxFileRootLen)

	tests := []struct {
		name    string
		json    string
		wantErr string
	}{
		// JSON decoding edge cases.
		{name: "null top level", json: `null`, wantErr: "expected JSON object"},
		{name: "trailing brace", json: `{` + panel + `}}`, wantErr: "trailing data"},
		{name: "trailing number", json: `{` + panel + `} 123`, wantErr: "trailing data"},
		{name: "trailing null", json: `{` + panel + `} null`, wantErr: "trailing data"},
		// IPv6 and URL/endpoint edge cases.
		{name: "ipv6 endpoint", json: `{"panel": {"enroll_url": "https://[::1]:8443", "agent_endpoint": "[::1]:8443", "ca_fingerprint": "` + validFP + `"}}`},
		{name: "ipv6 endpoint with zone", json: `{"panel": {"enroll_url": "https://[fe80::1%25eth0]:8443", "agent_endpoint": "[fe80::1%eth0]:8443", "ca_fingerprint": "` + validFP + `"}}`},
		{name: "ipv6 url without port", json: `{"panel": {"enroll_url": "https://[2001:db8::1]", "agent_endpoint": "[2001:db8::1]:8443", "ca_fingerprint": "` + validFP + `"}}`},
		{name: "unbracketed ipv6 endpoint", json: `{"panel": {"enroll_url": "https://deck", "agent_endpoint": "::1:8443", "ca_fingerprint": "` + validFP + `"}}`, wantErr: "panel.agent_endpoint"},
		{name: "bracketed hostname endpoint", json: `{"panel": {"enroll_url": "https://deck", "agent_endpoint": "[deck.example.org]:8443", "ca_fingerprint": "` + validFP + `"}}`, wantErr: "panel.agent_endpoint"},
		{name: "bracketed ipv4 endpoint", json: `{"panel": {"enroll_url": "https://deck", "agent_endpoint": "[127.0.0.1]:8443", "ca_fingerprint": "` + validFP + `"}}`, wantErr: "panel.agent_endpoint"},
		{name: "double bracket endpoint", json: `{"panel": {"enroll_url": "https://deck", "agent_endpoint": "[[::1]]:8443", "ca_fingerprint": "` + validFP + `"}}`, wantErr: "panel.agent_endpoint"},
		{name: "whitespace host endpoint", json: `{"panel": {"enroll_url": "https://deck", "agent_endpoint": " :8443", "ca_fingerprint": "` + validFP + `"}}`, wantErr: "panel.agent_endpoint"},
		{name: "plus port endpoint", json: `{"panel": {"enroll_url": "https://deck", "agent_endpoint": "deck:+8443", "ca_fingerprint": "` + validFP + `"}}`, wantErr: "panel.agent_endpoint"},
		{name: "leading zero port endpoint", json: `{"panel": {"enroll_url": "https://deck", "agent_endpoint": "deck:08443", "ca_fingerprint": "` + validFP + `"}}`, wantErr: "panel.agent_endpoint"},
		{name: "zero port endpoint", json: `{"panel": {"enroll_url": "https://deck", "agent_endpoint": "deck:0", "ca_fingerprint": "` + validFP + `"}}`, wantErr: "panel.agent_endpoint"},
		{name: "host with slash endpoint", json: `{"panel": {"enroll_url": "https://deck", "agent_endpoint": "deck/x:8443", "ca_fingerprint": "` + validFP + `"}}`, wantErr: "panel.agent_endpoint"},
		{name: "url missing hostname with port", json: `{"panel": {"enroll_url": "https://:8443", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + validFP + `"}}`, wantErr: "panel.enroll_url"},
		{name: "url empty ipv6 brackets", json: `{"panel": {"enroll_url": "https://[]:8443", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + validFP + `"}}`, wantErr: "panel.enroll_url"},
		{name: "url bad ipv6 host", json: `{"panel": {"enroll_url": "https://[not-ip]:8443", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + validFP + `"}}`, wantErr: "panel.enroll_url"},
		{name: "url trailing colon", json: `{"panel": {"enroll_url": "https://deck:", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + validFP + `"}}`, wantErr: "panel.enroll_url"},
		{name: "url port out of range", json: `{"panel": {"enroll_url": "https://deck:99999", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + validFP + `"}}`, wantErr: "panel.enroll_url"},
		{name: "url space in host", json: `{"panel": {"enroll_url": "https://deck example.org", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + validFP + `"}}`, wantErr: "panel.enroll_url"},
		{name: "url leading space", json: `{"panel": {"enroll_url": " https://deck", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + validFP + `"}}`, wantErr: "panel.enroll_url"},
		{name: "url trailing query mark", json: `{"panel": {"enroll_url": "https://deck?", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + validFP + `"}}`, wantErr: "panel.enroll_url"},
		{name: "url trailing hash", json: `{"panel": {"enroll_url": "https://deck#", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + validFP + `"}}`, wantErr: "panel.enroll_url"},
		// Duplicates and control characters.
		{name: "duplicate fs type", json: `{` + panel + `, "metrics": {"fs_types": ["ext4", "ext4"]}}`, wantErr: "metrics.fs_types[1]"},
		{name: "control char fs type", json: `{` + panel + `, "metrics": {"fs_types": ["ext4\r"]}}`, wantErr: "metrics.fs_types[0]"},
		{name: "duplicate net exclude", json: `{` + panel + `, "metrics": {"net_exclude": ["lo", "lo"]}}`, wantErr: "metrics.net_exclude[1]"},
		{name: "control char net exclude", json: `{` + panel + `, "metrics": {"net_exclude": ["lo\n"]}}`, wantErr: "metrics.net_exclude[0]"},
		{name: "duplicate disk device", json: `{` + panel + `, "metrics": {"disk_devices": ["^sd[a-z]+$", "^sd[a-z]+$"]}}`, wantErr: "metrics.disk_devices[1]"},
		{name: "nul disk device", json: `{` + panel + `, "metrics": {"disk_devices": ["sd\u0000a"]}}`, wantErr: "metrics.disk_devices[0]"},
		{name: "duplicate allowed root", json: `{` + panel + `, "policy": {"files": {"enabled": true, "allowed_roots": ["/srv", "/srv"]}}}`, wantErr: "allowed_roots[1]"},
		{name: "nul allowed root", json: `{` + panel + `, "policy": {"files": {"enabled": true, "allowed_roots": ["/srv\u0000/etc"]}}}`, wantErr: "allowed_roots[0]"},
		{name: "too many allowed roots", json: `{` + panel + `, "policy": {"files": {"enabled": true, "allowed_roots": ` + string(tooManyRootsJSON) + `}}}`, wantErr: "policy.files.allowed_roots"},
		{name: "too long allowed root", json: `{` + panel + `, "policy": {"files": {"enabled": true, "allowed_roots": ["` + tooLongRoot + `"]}}}`, wantErr: "allowed_roots[0]"},
		{name: "duplicate terminal user", json: `{` + panel + `, "policy": {"terminal_users": ["root", "root"]}}`, wantErr: "policy.terminal_users[1]"},
		// Negative timeouts.
		{name: "negative metrics interval", json: `{` + panel + `, "metrics": {"interval_seconds": -5}}`, wantErr: "metrics.interval_seconds"},
		{name: "negative metrics buffer", json: `{` + panel + `, "metrics": {"buffer_max_minutes": -1}}`, wantErr: "metrics.buffer_max_minutes"},
		{name: "negative systemd job timeout", json: `{` + panel + `, "services": {"systemd": {"job_timeout_seconds": -1}}}`, wantErr: "services.systemd"},
		{name: "negative journal query timeout", json: `{` + panel + `, "services": {"journal": {"query_timeout_seconds": -1}}}`, wantErr: "services.journal"},
		{name: "negative streams close timeout", json: `{` + panel + `, "services": {"streams": {"close_timeout_seconds": -1}}}`, wantErr: "services.streams"},
		{name: "negative terminal idle timeout", json: `{` + panel + `, "services": {"terminal": {"idle_timeout_seconds": -1}}}`, wantErr: "services.terminal"},
		{name: "negative time sync timeout", json: `{` + panel + `, "time_sync": {"command_timeout_seconds": -1}}`, wantErr: "time_sync"},
		{name: "negative self update confirm timeout", json: `{` + panel + `, "self_update": {"confirm_timeout_seconds": -1}}`, wantErr: "self_update"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(tt.json))
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestPolicyNullFailsClosed(t *testing.T) {
	raw := `{"panel": {"enroll_url": "https://deck", "agent_endpoint": "deck:8443", "ca_fingerprint": "` + validFP + `"}, "policy": {"services": null, "self_update": null}}`
	c, err := Parse([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if c.Policy.Services || c.Policy.SelfUpdate {
		t.Fatalf("expected null later capabilities to fail closed, got %+v", c.Policy)
	}
	if !slices.Contains(c.PolicyNotices(), "services") || !slices.Contains(c.PolicyNotices(), "self_update") {
		t.Fatalf("expected notices to contain services and self_update, got %v", c.PolicyNotices())
	}
}

func TestLoadForUpdateEmptyPath(t *testing.T) {
	if _, err := LoadForUpdate(""); err == nil {
		t.Fatal("expected error for empty path")
	}
}
