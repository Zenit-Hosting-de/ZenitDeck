package informers

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestConfigValidate(t *testing.T) {
	tests := []struct {
		name    string
		mod     func(*Config)
		wantErr string
	}{
		{"defaults", func(*Config) {}, ""},
		{"idle too short", func(c *Config) { c.IdleTimeout = D(time.Second) }, "idle_timeout"},
		{"buffer", func(c *Config) { c.SubscriberBuffer = 1 }, "subscriber_buffer"},
		{"always-on secrets", func(c *Config) { c.AlwaysOn = append(c.AlwaysOn, GVRConfig{Version: "v1", Resource: "secrets"}) }, "never cached"},
		{"always-on invalid", func(c *Config) { c.AlwaysOn = []GVRConfig{{Version: "", Resource: "pods"}} }, "always_on[0]"},
		{"informers below always-on", func(c *Config) { c.MaxInformersPerCluster = 4 }, "max_informers_per_cluster"},
		{"access ttl", func(c *Config) { c.AccessCacheTTL = D(time.Hour) }, "access_cache_ttl"},
		{"resync", func(c *Config) { c.ResyncPeriod = D(time.Second) }, "resync_period"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := DefaultConfig()
			tc.mod(&c)
			err := c.Validate()
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestConfigJSON(t *testing.T) {
	c := DefaultConfig()
	if err := json.Unmarshal([]byte(`{"idle_timeout":"10m","always_on":[{"version":"v1","resource":"nodes"}]}`), &c); err != nil {
		t.Fatal(err)
	}
	if c.IdleTimeout.Duration != 10*time.Minute || len(c.AlwaysOn) != 1 || c.Validate() != nil {
		t.Fatalf("decoded %+v", c)
	}
}

func TestValidators(t *testing.T) {
	gvrs := []struct {
		gvr schema.GroupVersionResource
		ok  bool
	}{
		{schema.GroupVersionResource{Version: "v1", Resource: "pods"}, true},
		{schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}, true},
		{schema.GroupVersionResource{Group: "cert-manager.io", Version: "v1alpha2", Resource: "certificates"}, true},
		{schema.GroupVersionResource{Group: "Apps", Version: "v1", Resource: "deployments"}, false},
		{schema.GroupVersionResource{Version: "v1", Resource: "pods/log"}, false},
		{schema.GroupVersionResource{Version: "../v1", Resource: "pods"}, false},
		{schema.GroupVersionResource{Version: "v1", Resource: ""}, false},
		{schema.GroupVersionResource{Group: "a..b", Version: "v1", Resource: "x"}, false},
	}
	for _, g := range gvrs {
		if err := ValidateGVR(g.gvr); (err == nil) != g.ok || (err != nil && !errors.Is(err, ErrInvalidGVR)) {
			t.Errorf("ValidateGVR(%v) = %v", g.gvr, err)
		}
	}
	names := []struct {
		s  string
		ok bool
	}{
		{"web-1", true}, {"system:controller:job", true}, {"a.b.c", true}, {"x", true},
		{"", false}, {"..", false}, {"a/b", false}, {"a%2Fb", false}, {"-a", false}, {"a b", false}, {strings.Repeat("a", 254), false},
	}
	for _, n := range names {
		if err := ValidateName(n.s); (err == nil) != n.ok {
			t.Errorf("ValidateName(%q) = %v", n.s, err)
		}
	}
	nss := []struct {
		s     string
		empty bool
		ok    bool
	}{
		{"default", false, true}, {"", true, true}, {"", false, false}, {"Kube", false, false}, {"a.b", false, false}, {strings.Repeat("a", 64), false, false},
	}
	for _, n := range nss {
		if err := ValidateNamespace(n.s, n.empty); (err == nil) != n.ok {
			t.Errorf("ValidateNamespace(%q, %v) = %v", n.s, n.empty, err)
		}
	}
	sels := []struct {
		s  string
		ok bool
	}{{"", true}, {"app=web,tier!=db", true}, {"app in (a,b)", true}, {"app==", true}, {"!!", false}, {strings.Repeat("a", 1100), false}}
	for _, s := range sels {
		if _, err := ParseLabelSelector(s.s); (err == nil) != s.ok {
			t.Errorf("ParseLabelSelector(%q) = %v", s.s, err)
		}
	}
	if _, err := ParseFieldSelector("status.phase=Running"); err != nil {
		t.Error(err)
	}
	if _, err := ParseFieldSelector("a=b=c=("); err == nil {
		t.Error("bad field selector accepted")
	}
}
