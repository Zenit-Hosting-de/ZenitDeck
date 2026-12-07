package firewall

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"testing"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

type wantWarn struct {
	kind     agentv1.FirewallWarningKind
	port     uint32
	blocking bool
	certain  bool
	ruleID   string
}

func TestAnalyze(t *testing.T) {
	ssh := agentv1.FirewallWarningKind_FIREWALL_WARNING_KIND_SSH
	panel := agentv1.FirewallWarningKind_FIREWALL_WARNING_KIND_PANEL
	k8s := agentv1.FirewallWarningKind_FIREWALL_WARNING_KIND_KUBERNETES
	panelIP := netip.MustParseAddr("198.51.100.10")
	baseEnv := Environment{SSHPorts: []int{22}, PanelHost: "panel.example.com", PanelPort: 8443, PanelAddrs: []netip.Addr{panelIP}}
	k8sEnv := baseEnv
	k8sEnv.Kubernetes = DistroK3s
	rke2Env := baseEnv
	rke2Env.Kubernetes = DistroRKE2
	cfg := DefaultConfig()

	allK3sPorts := []uint32{6443, 10250, 2379, 2380, 8472, 51820, 51821, 4789, 179}

	tests := []struct {
		name string
		rs   *agentv1.FirewallRuleset
		env  Environment
		want []wantWarn
	}{
		{"empty accept", &agentv1.FirewallRuleset{}, baseEnv, nil},
		{"drop policy without ssh rule", &agentv1.FirewallRuleset{InputPolicy: pDrop}, baseEnv,
			[]wantWarn{{kind: ssh, port: 22, certain: true}}},
		{"drop policy with ssh allowed", &agentv1.FirewallRuleset{InputPolicy: pDrop, Rules: []*agentv1.FirewallRule{
			rule("ssh", in, accept, tcp, ports(22, 0)),
		}}, baseEnv, nil},
		{"drop policy ssh allowed from some sources", &agentv1.FirewallRuleset{InputPolicy: pDrop, Rules: []*agentv1.FirewallRule{
			rule("ssh", in, accept, tcp, ports(22, 0), "10.0.0.0/8"),
		}}, baseEnv, nil},
		{"explicit ssh drop", &agentv1.FirewallRuleset{Rules: []*agentv1.FirewallRule{
			rule("nossh", in, drop, tcp, ports(20, 25)),
		}}, baseEnv, []wantWarn{{kind: ssh, port: 22, certain: true, ruleID: "nossh"}}},
		{"ssh drop after accept from lan", &agentv1.FirewallRuleset{Rules: []*agentv1.FirewallRule{
			rule("lan", in, accept, anyP, nil, "192.168.0.0/16"),
			rule("nossh", in, drop, tcp, ports(22, 0)),
		}}, baseEnv, nil},
		{"ssh drop on other interface is uncertain", &agentv1.FirewallRuleset{Rules: []*agentv1.FirewallRule{
			with(rule("nossh", in, drop, tcp, ports(22, 0)), func(r *agentv1.FirewallRule) { r.Interface = "eth1" }),
		}}, baseEnv, nil},
		{"custom ssh port", &agentv1.FirewallRuleset{InputPolicy: pDrop, Rules: []*agentv1.FirewallRule{
			rule("ssh", in, accept, tcp, ports(22, 0)),
		}}, Environment{SSHPorts: []int{22, 2222}}, []wantWarn{{kind: ssh, port: 2222, certain: true}}},
		{"udp rule does not affect ssh", &agentv1.FirewallRuleset{Rules: []*agentv1.FirewallRule{
			rule("u", in, drop, udp, nil),
		}}, baseEnv, nil},
		{"panel blocked by all outbound drop", &agentv1.FirewallRuleset{Rules: []*agentv1.FirewallRule{
			rule("noout", out, drop, anyP, nil),
		}}, baseEnv, []wantWarn{{kind: panel, port: 8443, blocking: true, certain: true, ruleID: "noout"}}},
		{"panel allowed before outbound drop", &agentv1.FirewallRuleset{Rules: []*agentv1.FirewallRule{
			with(rule("panel", out, accept, tcp, ports(8443, 0)), func(r *agentv1.FirewallRule) { r.Destinations = []string{"198.51.100.10"} }),
			rule("noout", out, drop, anyP, nil),
		}}, baseEnv, nil},
		{"panel blocked by destination", &agentv1.FirewallRuleset{Rules: []*agentv1.FirewallRule{
			with(rule("nopanel", out, reject, tcp, nil), func(r *agentv1.FirewallRule) { r.Destinations = []string{"198.51.100.0/24"} }),
		}}, baseEnv, []wantWarn{{kind: panel, port: 8443, blocking: true, certain: true, ruleID: "nopanel"}}},
		{"other destination does not block panel", &agentv1.FirewallRuleset{Rules: []*agentv1.FirewallRule{
			with(rule("nosmtp", out, reject, tcp, nil), func(r *agentv1.FirewallRule) { r.Destinations = []string{"203.0.113.0/24"} }),
		}}, baseEnv, nil},
		{"unresolved panel with destination rule is uncertain", &agentv1.FirewallRuleset{Rules: []*agentv1.FirewallRule{
			with(rule("nopanel", out, reject, tcp, nil), func(r *agentv1.FirewallRule) { r.Destinations = []string{"198.51.100.0/24"} }),
		}}, Environment{PanelHost: "panel.example.com", PanelPort: 8443}, []wantWarn{{kind: panel, port: 8443, ruleID: "nopanel"}}},
		{"outbound drop on interface is uncertain", &agentv1.FirewallRuleset{Rules: []*agentv1.FirewallRule{
			with(rule("noout", out, drop, anyP, nil), func(r *agentv1.FirewallRule) { r.Interface = "eth0" }),
		}}, baseEnv, []wantWarn{{kind: panel, port: 8443, ruleID: "noout"}}},
		{"input drop does not block panel", &agentv1.FirewallRuleset{InputPolicy: pDrop, Rules: []*agentv1.FirewallRule{
			rule("ssh", in, accept, tcp, ports(22, 0)),
		}}, baseEnv, nil},
		{"no k8s, no k8s warnings", &agentv1.FirewallRuleset{InputPolicy: pDrop, Rules: []*agentv1.FirewallRule{
			rule("ssh", in, accept, tcp, ports(22, 0)),
		}}, baseEnv, nil},
		{"k3s with drop policy", &agentv1.FirewallRuleset{InputPolicy: pDrop, Rules: []*agentv1.FirewallRule{
			rule("ssh", in, accept, tcp, ports(22, 0)),
		}}, k8sEnv, k8sWarnings(allK3sPorts)},
		{"k3s with cluster network allowed", &agentv1.FirewallRuleset{InputPolicy: pDrop, Rules: []*agentv1.FirewallRule{
			rule("ssh", in, accept, tcp, ports(22, 0)),
			rule("cluster", in, accept, anyP, nil, "10.0.0.0/8"),
		}}, k8sEnv, nil},
		{"rke2 includes 9345", &agentv1.FirewallRuleset{InputPolicy: pDrop, Rules: []*agentv1.FirewallRule{
			rule("ssh", in, accept, tcp, ports(22, 0)),
			rule("k8s", in, accept, tcp, ports(6443, 0, 10250, 0, 2379, 2380, 179, 0)),
			rule("k8su", in, accept, udp, ports(8472, 0, 51820, 51821, 4789, 0)),
		}}, rke2Env, []wantWarn{{kind: k8s, port: 9345, certain: true}}},
		{"k3s forward drop", &agentv1.FirewallRuleset{ForwardPolicy: pDrop}, k8sEnv, []wantWarn{{kind: k8s, certain: true}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := ValidateRuleset(tt.rs); err != nil {
				t.Fatal(err)
			}
			got := Analyze(tt.rs, tt.env, cfg.KubernetesPorts)
			var gotW []wantWarn
			for _, w := range got {
				if w.GetMessage() == "" {
					t.Errorf("warning without message: %v", w)
				}
				gotW = append(gotW, wantWarn{kind: w.GetKind(), port: w.GetPort(), blocking: w.GetBlocking(), certain: w.GetCertain(), ruleID: w.GetRuleId()})
			}
			if !slices.Equal(gotW, tt.want) {
				t.Errorf("warnings:\n got %+v\nwant %+v\n(%q)", gotW, tt.want, WarningTexts(got))
			}
		})
	}
}

func k8sWarnings(ports []uint32) []wantWarn {
	var out []wantWarn
	for _, p := range ports {
		out = append(out, wantWarn{kind: agentv1.FirewallWarningKind_FIREWALL_WARNING_KIND_KUBERNETES, port: p, certain: true})
	}
	return out
}

func TestParseSSHDPorts(t *testing.T) {
	tests := []struct {
		name string
		text string
		want []int
	}{
		{"sshd -T", fixture(t, "sshd/sshd_T.txt"), []int{2022, 2023}},
		{"none", "PermitRootLogin no\n", nil},
		{"comment", "#Port 23\nPort 24\n", []int{24}},
		{"match ignored", "Port 25\nMatch User x\nPort 26\n", []int{25}},
		{"invalid", "Port 0\nPort abc\nPort 70000\n", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := parseSSHDPorts(tt.text, nil); !slices.Equal(got, tt.want) {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestEnvProbe(t *testing.T) {
	tests := []struct {
		name     string
		setup    func(t *testing.T, root string, r *fakeRunner)
		cfg      func(c *Config)
		endpoint string
		resolve  func(context.Context, string) ([]netip.Addr, error)
		want     Environment
	}{
		{
			name: "sshd -T and k3s",
			setup: func(t *testing.T, root string, r *fakeRunner) {
				writeFile(t, root, "/usr/sbin/sshd", "", 0o755)
				writeFile(t, root, "/usr/local/bin/k3s", "", 0o755)
				r.on("sshd -T", ok(fixture(t, "sshd/sshd_T.txt")))
			},
			endpoint: "203.0.113.5:8443",
			want:     Environment{SSHPorts: []int{2022, 2023}, PanelHost: "203.0.113.5", PanelPort: 8443, PanelAddrs: []netip.Addr{netip.MustParseAddr("203.0.113.5")}, Kubernetes: DistroK3s},
		},
		{
			name: "sshd config with include, rke2, resolved panel",
			setup: func(t *testing.T, root string, r *fakeRunner) {
				writeFile(t, root, "/usr/sbin/sshd", "", 0o755)
				writeFile(t, root, "/etc/ssh/sshd_config", fixture(t, "sshd/sshd_config"), 0o644)
				writeFile(t, root, "/etc/ssh/sshd_config.d/10-extra.conf", fixture(t, "sshd/sshd_config.d/10-extra.conf"), 0o644)
				writeFile(t, root, "/usr/lib/systemd/system/rke2-server.service", "", 0o644)
				r.on("sshd -T", exit(255, "no hostkeys available"))
			},
			endpoint: "panel.example.com:8443",
			resolve: func(context.Context, string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr("::ffff:198.51.100.1")}, nil
			},
			want: Environment{SSHPorts: []int{22, 2222}, PanelHost: "panel.example.com", PanelPort: 8443, PanelAddrs: []netip.Addr{netip.MustParseAddr("198.51.100.1")}, Kubernetes: DistroRKE2},
		},
		{
			name:     "defaults, unresolvable panel",
			endpoint: "panel.invalid:8443",
			resolve:  func(context.Context, string) ([]netip.Addr, error) { return nil, errors.New("nxdomain") },
			want:     Environment{SSHPorts: []int{22}, PanelHost: "panel.invalid", PanelPort: 8443},
		},
		{
			name:     "configured ssh ports",
			cfg:      func(c *Config) { c.SSHPorts = []int{2200} },
			endpoint: "bad endpoint",
			want:     Environment{SSHPorts: []int{2200}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newFakeRunner(t)
			h := testHost(t, r)
			if tt.setup != nil {
				tt.setup(t, h.sys.Root, r)
			}
			cfg := DefaultConfig()
			if tt.cfg != nil {
				tt.cfg(&cfg)
			}
			p := &EnvProbe{h: h, cfg: cfg, PanelEndpoint: tt.endpoint, Resolve: tt.resolve}
			got := p.Collect(context.Background())
			if !slices.Equal(got.SSHPorts, tt.want.SSHPorts) || got.PanelHost != tt.want.PanelHost || got.PanelPort != tt.want.PanelPort ||
				!slices.Equal(got.PanelAddrs, tt.want.PanelAddrs) || got.Kubernetes != tt.want.Kubernetes {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}
