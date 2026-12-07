package k8sconfig

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestDefaultValid(t *testing.T) {
	if err := Default().Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestValidate(t *testing.T) {
	digest := "registry.example.org/zenitdeck/cluster-agent@sha256:" + strings.Repeat("0a", 32)
	tests := []struct {
		name   string
		mutate func(*Config)
		field  string // "" = valid
	}{
		{"image by digest", func(c *Config) { c.ClusterAgentImage = digest }, ""},
		{"image by tag", func(c *Config) { c.ClusterAgentImage = "registry.example.org/agent:1.0" }, "cluster_agent_image"},
		{"image with uppercase digest", func(c *Config) { c.ClusterAgentImage = strings.ToUpper(digest) }, "cluster_agent_image"},
		{"bad pull secret", func(c *Config) { c.ImagePullSecret = "Bad_Name" }, "image_pull_secret"},
		{"bad quantity", func(c *Config) { c.AgentResources.LimitsMemory = "lots" }, "limits_memory"},
		{"bad api group", func(c *Config) { c.ReadonlyExtraAPIGroups = []string{"nodots"} }, "readonly_extra_api_groups"},
		{"bad cidr", func(c *Config) { c.NetworkPolicy.PanelCIDRs = []string{"10.0.0.0/33"} }, "network_policy"},
		{"bad port", func(c *Config) { c.NetworkPolicy.APIServerPorts = []int{0} }, "network_policy"},
		{"bad dns label", func(c *Config) { c.NetworkPolicy.DNSPodLabels = map[string]string{"k8s-app": "bad value"} }, "dns_pod_labels"},
		{"import ttl too long", func(c *Config) { c.ImportTokenTTL = D(48 * time.Hour) }, "import_token_ttl"},
		{"kubeconfig ttl above max", func(c *Config) { c.KubeconfigTokenTTL = D(8 * 24 * time.Hour) }, "kubeconfig_token_ttl"},
		{"header ttl above 60s", func(c *Config) { c.TunnelHeaderTTL = D(2 * time.Minute) }, "tunnel_header_ttl"},
		{"no rate limit", func(c *Config) { c.ProxyAuthRateLimit.Burst = 0 }, "proxy_auth_rate_limit"},
		{"tiny body limit", func(c *Config) { c.ProxyMaxRequestBytes = 10 }, "proxy_max_request_bytes"},
		{"recheck zero", func(c *Config) { c.ProxyRecheckInterval = D(0) }, "proxy_recheck_interval"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := Default()
			tc.mutate(&c)
			err := c.Validate()
			if tc.field == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.field) {
				t.Fatalf("error %v, want field %s", err, tc.field)
			}
		})
	}
}

func TestJSON(t *testing.T) {
	c := Default()
	if err := json.Unmarshal([]byte(`{"kubeconfig_token_ttl":"4h","import_token_ttl":"30m","cluster_agent_image":"r.example.org/a@sha256:`+strings.Repeat("1", 64)+`"}`), &c); err != nil {
		t.Fatal(err)
	}
	if c.KubeconfigTokenTTL.Duration != 4*time.Hour || c.ImportTokenTTL.Duration != 30*time.Minute || c.Validate() != nil {
		t.Fatalf("config %+v", c)
	}
	if err := json.Unmarshal([]byte(`{"import_token_ttl":"soon"}`), &c); err == nil {
		t.Fatal("invalid duration accepted")
	}
	b, _ := json.Marshal(Default())
	var back Config
	if err := json.Unmarshal(b, &back); err != nil || back.KubeconfigTokenTTL != Default().KubeconfigTokenTTL {
		t.Fatalf("round trip: %v", err)
	}
}
