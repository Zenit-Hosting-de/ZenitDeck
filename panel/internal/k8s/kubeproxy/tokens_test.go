package kubeproxy

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"sigs.k8s.io/yaml"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/k8sconfig"
)

func TestTokenFormat(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 20; i++ {
		tok, err := NewToken()
		if err != nil {
			t.Fatal(err)
		}
		if !ValidTokenFormat(tok) || seen[tok] || !strings.HasPrefix(tok, TokenPrefix) {
			t.Fatalf("token %q", tok)
		}
		seen[tok] = true
	}
	for _, s := range []string{"", "zdk_", "zdi_" + strings.Repeat("a", 43), "zdk_" + strings.Repeat("a", 42), "zdk_" + strings.Repeat("a", 42) + "="} {
		if ValidTokenFormat(s) {
			t.Errorf("accepted %q", s)
		}
	}
}

func TestTTL(t *testing.T) {
	tk := NewTokens(k8sconfig.Default())
	tests := []struct {
		in   time.Duration
		want time.Duration
		ok   bool
	}{
		{0, 8 * time.Hour, true},
		{time.Hour, time.Hour, true},
		{7 * 24 * time.Hour, 7 * 24 * time.Hour, true},
		{7*24*time.Hour + time.Second, 0, false},
		{30 * time.Second, 0, false},
		{-time.Hour, 0, false},
	}
	for _, tc := range tests {
		got, err := tk.TTL(tc.in)
		if (err == nil) != tc.ok || got != tc.want {
			t.Errorf("TTL(%s) = %s, %v", tc.in, got, err)
		}
	}
}

func TestValidateName(t *testing.T) {
	for _, tc := range []struct {
		name string
		ok   bool
	}{{"", true}, {"laptop", true}, {"CI runner #2", true}, {"a\nb", false}, {strings.Repeat("a", 65), false}} {
		if (ValidateName(tc.name) == nil) != tc.ok {
			t.Errorf("ValidateName(%q)", tc.name)
		}
	}
}

func TestKubeconfig(t *testing.T) {
	tok, _ := NewToken()
	id := uuid.MustParse("01938f2e-7c1a-7d3e-9b4f-2a6c8d0e1f23")
	y, err := Kubeconfig(KubeconfigParams{PublicURL: "https://deck.example.org/", ClusterID: id, ClusterName: "prod", Username: "alice", Token: tok})
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		CurrentContext string `json:"current-context"`
		Clusters       []struct {
			Cluster struct{ Server string }
		}
		Users []struct {
			User struct{ Token string }
		}
	}
	if err := yaml.Unmarshal(y, &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.CurrentContext != "zenitdeck-prod" || cfg.Clusters[0].Cluster.Server != "https://deck.example.org/k8s/clusters/"+id.String() ||
		cfg.Users[0].User.Token != tok {
		t.Errorf("kubeconfig:\n%s", y)
	}
	for _, p := range []KubeconfigParams{
		{PublicURL: "http://deck.example.org", ClusterID: id, ClusterName: "prod", Username: "alice", Token: tok},
		{PublicURL: "https://deck.example.org", ClusterID: id, ClusterName: "prod", Username: "alice", Token: "x"},
		{PublicURL: "https://deck.example.org", ClusterName: "prod", Username: "alice", Token: tok},
	} {
		if _, err := Kubeconfig(p); err == nil {
			t.Errorf("accepted %+v", p)
		}
	}
}
