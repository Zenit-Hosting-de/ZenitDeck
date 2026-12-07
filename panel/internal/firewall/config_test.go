package firewall

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestConfigDefaultsValid(t *testing.T) {
	if err := DefaultConfig().Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestConfigJSONOverlay(t *testing.T) {
	cfg := DefaultConfig()
	if err := json.Unmarshal([]byte(`{"default_rollback_after":"90s","ssh_ports":[22,2222],"panel_addresses":["203.0.113.10"]}`), &cfg); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	if cfg.DefaultRollbackAfter.Duration != 90*time.Second || len(cfg.SSHPorts) != 2 || cfg.MaxRules != 200 {
		t.Fatalf("overlay not applied: %+v", cfg)
	}
}

func TestConfigValidate(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"rollback below agent minimum", func(c *Config) { c.MinRollbackAfter.Duration = 10 * time.Second }, "min_rollback_after"},
		{"rollback above agent maximum", func(c *Config) { c.MaxRollbackAfter.Duration = time.Hour }, "max_rollback_after"},
		{"default outside range", func(c *Config) { c.DefaultRollbackAfter.Duration = 700 * time.Second }, "default_rollback_after"},
		{"fractional seconds", func(c *Config) { c.DefaultRollbackAfter.Duration = 60500 * time.Millisecond }, "whole seconds"},
		{"margin too large", func(c *Config) { c.ConfirmMargin.Duration = 20 * time.Second }, "confirm_margin"},
		{"max rules", func(c *Config) { c.MaxRules = 501 }, "max_rules"},
		{"ports per rule", func(c *Config) { c.MaxPortsPerRule = 16 }, "max_ports_per_rule"},
		{"addresses", func(c *Config) { c.MaxAddressesPerRule = 33 }, "max_addresses_per_rule"},
		{"comment", func(c *Config) { c.MaxCommentLength = 65 }, "max_comment_length"},
		{"ssh port", func(c *Config) { c.SSHPorts = []int{0} }, "ssh_ports"},
		{"panel port", func(c *Config) { c.PanelPort = 70000 }, "panel_port"},
		{"panel address", func(c *Config) { c.PanelAddresses = []string{"panel.example.com"} }, "panel_addresses"},
		{"kubernetes port", func(c *Config) { c.KubernetesPorts = []string{"6443"} }, "kubernetes_ports"},
		{"kubernetes range too wide", func(c *Config) { c.KubernetesPorts = []string{"1000-2000/tcp"} }, "kubernetes_ports"},
		{"kubernetes check", func(c *Config) { c.KubernetesCheck = "sometimes" }, "kubernetes_check"},
		{"label key", func(c *Config) { c.KubernetesNodeLabels = []string{"bad key"} }, "kubernetes_node_labels"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := DefaultConfig()
			tc.mutate(&c)
			err := c.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate() = %v, want error containing %q", err, tc.want)
			}
		})
	}
}

func TestRollbackAfter(t *testing.T) {
	c := DefaultConfig()
	tests := []struct {
		in   uint32
		want time.Duration
		err  bool
	}{
		{0, 60 * time.Second, false},
		{30, 30 * time.Second, false},
		{600, 600 * time.Second, false},
		{29, 0, true},
		{601, 0, true},
	}
	for _, tc := range tests {
		got, err := c.RollbackAfter(tc.in)
		if (err != nil) != tc.err || got != tc.want {
			t.Errorf("RollbackAfter(%d) = %v, %v", tc.in, got, err)
		}
	}
}

func TestParsePortSpec(t *testing.T) {
	tests := []struct {
		in   string
		want PortSpec
		err  bool
	}{
		{"6443/tcp", PortSpec{ProtocolTCP, PortRange{From: 6443}}, false},
		{"2379-2380/tcp", PortSpec{ProtocolTCP, PortRange{From: 2379, To: 2380}}, false},
		{"51820-51821/udp", PortSpec{ProtocolUDP, PortRange{From: 51820, To: 51821}}, false},
		{"0/tcp", PortSpec{}, true},
		{"10-5/udp", PortSpec{}, true},
		{"80/icmp", PortSpec{}, true},
		{"65536/tcp", PortSpec{}, true},
	}
	for _, tc := range tests {
		got, err := ParsePortSpec(tc.in)
		if (err != nil) != tc.err || got != tc.want {
			t.Errorf("ParsePortSpec(%q) = %+v, %v", tc.in, got, err)
		}
	}
}

func TestWithAgentEndpoint(t *testing.T) {
	c, err := DefaultConfig().WithAgentEndpoint("203.0.113.10:9443")
	if err != nil || c.PanelPort != 9443 || len(c.PanelAddresses) != 1 || c.PanelAddresses[0] != "203.0.113.10" {
		t.Fatalf("%+v %v", c, err)
	}
	set := DefaultConfig()
	set.PanelPort, set.PanelAddresses = 443, []string{"198.51.100.0/24"}
	c, err = set.WithAgentEndpoint("203.0.113.10:9443")
	if err != nil || c.PanelPort != 443 || c.PanelAddresses[0] != "198.51.100.0/24" {
		t.Fatalf("explicit values overwritten: %+v", c)
	}
	if _, err := DefaultConfig().WithAgentEndpoint("no-port"); err == nil {
		t.Fatal("endpoint without port accepted")
	}
	if _, err := NewManager(DefaultConfig(), Deps{}); err == nil || !strings.Contains(err.Error(), "panel_port") {
		t.Fatalf("NewManager without panel port: %v", err)
	}
}

func TestEndpointHelpers(t *testing.T) {
	tests := []struct {
		endpoint string
		port     int
		addr     string
	}{
		{"panel.example.com:8443", 8443, ""},
		{"203.0.113.10:443", 443, "203.0.113.10"},
		{"[2001:db8::1]:8443", 8443, "2001:db8::1"},
	}
	for _, tc := range tests {
		p, err := PanelPortFromEndpoint(tc.endpoint)
		if err != nil || p != tc.port {
			t.Errorf("PanelPortFromEndpoint(%q) = %d, %v", tc.endpoint, p, err)
		}
		a, ok := PanelAddressFromEndpoint(tc.endpoint)
		if a != tc.addr || ok != (tc.addr != "") {
			t.Errorf("PanelAddressFromEndpoint(%q) = %q, %v", tc.endpoint, a, ok)
		}
	}
	if _, err := PanelPortFromEndpoint("nohost"); err == nil {
		t.Error("endpoint without port accepted")
	}
}
