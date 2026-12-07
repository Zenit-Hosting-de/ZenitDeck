package clustertools

import (
	"strings"
	"testing"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

const testFP = "AB:CD:EF:01:23:45:67:89:AB:CD:EF:01:23:45:67:89:AB:CD:EF:01:23:45:67:89:AB:CD:EF:01:23:45:67:89"

func pveJoin(j *agentv1.PveJoin) *agentv1.ClusterToolAction {
	return &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PveJoin{PveJoin: j}}
}

func vrrp(mod func(*agentv1.VrrpInstance)) *agentv1.ClusterToolAction {
	in := &agentv1.VrrpInstance{
		Name: "VI_1", State: "MASTER", Interface: "eth0", VirtualRouterId: 51, Priority: 150,
		AuthPass: "s3cret", VirtualIpaddresses: []string{"10.0.0.100/24"},
	}
	if mod != nil {
		mod(in)
	}
	return &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_KeepalivedRender{KeepalivedRender: &agentv1.KeepalivedRender{
		Config: &agentv1.KeepalivedConfig{Instances: []*agentv1.VrrpInstance{in}},
	}}}
}

func TestValidateAction(t *testing.T) {
	ro := DefaultConfig()
	ro.ReadOnly = true
	noCeph := DefaultConfig()
	noCeph.Ceph.Enabled = false

	tests := []struct {
		name    string
		cfg     *Config
		a       *agentv1.ClusterToolAction
		wantErr string
	}{
		{name: "nil", a: nil, wantErr: "missing"},
		{name: "no op", a: &agentv1.ClusterToolAction{}, wantErr: "without operation"},
		{name: "pve status", a: &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PveStatus{PveStatus: &agentv1.PveStatus{}}}},
		{name: "pve create ok", a: &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PveCreate{PveCreate: &agentv1.PveCreate{ClusterName: "pve-prod", Link0Address: "10.0.0.1"}}}},
		{name: "pve create too long", a: &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PveCreate{PveCreate: &agentv1.PveCreate{ClusterName: "abcdefghijklmnop"}}}, wantErr: "cluster name"},
		{name: "pve create option injection", a: &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PveCreate{PveCreate: &agentv1.PveCreate{ClusterName: "--votes"}}}, wantErr: "cluster name"},
		{name: "pve create bad link", a: &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PveCreate{PveCreate: &agentv1.PveCreate{ClusterName: "c", Link0Address: "10.0.0.1;reboot"}}}, wantErr: "link0"},
		{name: "pve create read-only", cfg: &ro, a: &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PveCreate{PveCreate: &agentv1.PveCreate{ClusterName: "c"}}}, wantErr: "read-only"},
		{name: "pve status read-only ok", cfg: &ro, a: &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PveStatus{PveStatus: &agentv1.PveStatus{}}}},
		{name: "join password ok", a: pveJoin(&agentv1.PveJoin{PeerAddress: "pve1.example.org", Fingerprint: testFP, Password: "p@ss word!"})},
		{name: "join lowercase fp ok", a: pveJoin(&agentv1.PveJoin{PeerAddress: "10.0.0.1", Fingerprint: strings.ToLower(testFP), Password: "x"})},
		{name: "join without fingerprint", a: pveJoin(&agentv1.PveJoin{PeerAddress: "10.0.0.1", Password: "x"}), wantErr: "fingerprint"},
		{name: "join short fingerprint", a: pveJoin(&agentv1.PveJoin{PeerAddress: "10.0.0.1", Fingerprint: "AB:CD", Password: "x"}), wantErr: "fingerprint"},
		{name: "join without password", a: pveJoin(&agentv1.PveJoin{PeerAddress: "10.0.0.1", Fingerprint: testFP}), wantErr: "password"},
		{name: "join password newline", a: pveJoin(&agentv1.PveJoin{PeerAddress: "10.0.0.1", Fingerprint: testFP, Password: "a\nb"}), wantErr: "line breaks"},
		{name: "join ssh ok", a: pveJoin(&agentv1.PveJoin{PeerAddress: "10.0.0.1", UseSsh: true})},
		{name: "join ssh with password", a: pveJoin(&agentv1.PveJoin{PeerAddress: "10.0.0.1", UseSsh: true, Password: "x"}), wantErr: "empty with use_ssh"},
		{name: "join peer option injection", a: pveJoin(&agentv1.PveJoin{PeerAddress: "--force", UseSsh: true}), wantErr: "peer"},
		{name: "join peer with port", a: pveJoin(&agentv1.PveJoin{PeerAddress: "10.0.0.1:8006", UseSsh: true}), wantErr: "peer"},
		{name: "join peer numeric garbage", a: pveJoin(&agentv1.PveJoin{PeerAddress: "999.1.1.1", UseSsh: true}), wantErr: "peer"},
		{name: "delnode ok", a: &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PveDelNode{PveDelNode: &agentv1.PveDelNode{Node: "pve4", Confirm: "pve4"}}}},
		{name: "delnode confirm mismatch", a: &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PveDelNode{PveDelNode: &agentv1.PveDelNode{Node: "pve4", Confirm: "pve3"}}}, wantErr: "confirmation"},
		{name: "delnode bad name", a: &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PveDelNode{PveDelNode: &agentv1.PveDelNode{Node: "-pve", Confirm: "-pve"}}}, wantErr: "node name"},
		{name: "osd out ok", a: &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_CephOsdOut{CephOsdOut: &agentv1.CephOsdOut{Id: 12}}}},
		{name: "osd out too large", a: &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_CephOsdOut{CephOsdOut: &agentv1.CephOsdOut{Id: 70000}}}, wantErr: "max_osd_id"},
		{name: "ceph disabled", cfg: &noCeph, a: &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_CephStatus{CephStatus: &agentv1.CephStatus{}}}, wantErr: "disabled"},
		{name: "purge ok", a: &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_CephOsdPurge{CephOsdPurge: &agentv1.CephOsdPurge{Id: 3, Confirm: "osd.3"}}}},
		{name: "purge confirm bare id", a: &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_CephOsdPurge{CephOsdPurge: &agentv1.CephOsdPurge{Id: 3, Confirm: "3"}}}, wantErr: "confirmation"},
		{name: "purge read-only", cfg: &ro, a: &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_CephOsdPurge{CephOsdPurge: &agentv1.CephOsdPurge{Id: 3, Confirm: "osd.3"}}}, wantErr: "read-only"},
		{name: "safe-to-destroy read-only ok", cfg: &ro, a: &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_CephOsdSafeToDestroy{CephOsdSafeToDestroy: &agentv1.CephOsdSafeToDestroy{Id: 3}}}},
		{name: "keepalived ok", a: vrrp(nil)},
		{name: "keepalived dry run read-only ok", cfg: &ro, a: func() *agentv1.ClusterToolAction {
			a := vrrp(nil)
			a.GetKeepalivedRender().DryRun = true
			return a
		}()},
		{name: "keepalived write read-only", cfg: &ro, a: vrrp(nil), wantErr: "read-only"},
		{name: "patroni default url", a: &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PatroniStatus{PatroniStatus: &agentv1.PatroniStatus{}}}},
		{name: "patroni url not allowed", a: &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PatroniStatus{PatroniStatus: &agentv1.PatroniStatus{RestUrl: "http://169.254.169.254"}}}, wantErr: "allowed_urls"},
		{name: "switchover ok", a: &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PatroniSwitchover{PatroniSwitchover: &agentv1.PatroniSwitchover{Leader: "pg1", Candidate: "pg2"}}}},
		{name: "switchover same", a: &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PatroniSwitchover{PatroniSwitchover: &agentv1.PatroniSwitchover{Leader: "pg1", Candidate: "pg1"}}}, wantErr: "differ"},
		{name: "switchover bad leader", a: &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PatroniSwitchover{PatroniSwitchover: &agentv1.PatroniSwitchover{Leader: "pg1\"}"}}}, wantErr: "leader"},
		{name: "failover no candidate", a: &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PatroniFailover{PatroniFailover: &agentv1.PatroniFailover{}}}, wantErr: "candidate"},
		{name: "sentinel failover ok", a: &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_RedisSentinelFailover{RedisSentinelFailover: &agentv1.RedisSentinelFailover{MasterName: "mymaster"}}}},
		{name: "sentinel failover injection", a: &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_RedisSentinelFailover{RedisSentinelFailover: &agentv1.RedisSentinelFailover{MasterName: "mymaster\nFLUSHALL"}}}, wantErr: "master name"},
		{name: "sentinel failover space", a: &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_RedisSentinelFailover{RedisSentinelFailover: &agentv1.RedisSentinelFailover{MasterName: "a b"}}}, wantErr: "master name"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DefaultConfig()
			if tt.cfg != nil {
				cfg = *tt.cfg
			}
			err := cfg.ValidateAction(tt.a)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
			for _, s := range Secrets(tt.a) {
				if strings.Contains(err.Error(), s) {
					t.Fatalf("error leaks secret: %v", err)
				}
			}
		})
	}
}

func TestConfigValidate(t *testing.T) {
	tests := []struct {
		name    string
		mod     func(*Config)
		wantErr string
	}{
		{name: "defaults", mod: func(*Config) {}},
		{name: "relative path", mod: func(c *Config) { c.Pve.PvecmPath = "pvecm" }, wantErr: "pvecm_path"},
		{name: "unclean path", mod: func(c *Config) { c.Ceph.CephPath = "/usr/bin/../bin/ceph" }, wantErr: "ceph_path"},
		{name: "disabled tool skips paths", mod: func(c *Config) { c.Pve.Enabled = false; c.Pve.PvecmPath = "" }},
		{name: "timeout", mod: func(c *Config) { c.CommandTimeoutSeconds = 0 }, wantErr: "command_timeout"},
		{name: "patroni non-loopback", mod: func(c *Config) { c.Patroni.AllowedURLs = []string{"http://10.0.0.1:8008"} }, wantErr: "loopback"},
		{name: "patroni non-loopback allowed", mod: func(c *Config) {
			c.Patroni.AllowedURLs = []string{"https://10.0.0.1:8008"}
			c.Patroni.AllowNonLoopback = true
		}},
		{name: "patroni path", mod: func(c *Config) { c.Patroni.AllowedURLs = []string{"http://127.0.0.1:8008/cluster"} }, wantErr: "only scheme"},
		{name: "patroni userinfo", mod: func(c *Config) { c.Patroni.AllowedURLs = []string{"http://u:p@127.0.0.1:8008"} }, wantErr: "only scheme"},
		{name: "patroni user without file", mod: func(c *Config) { c.Patroni.Username = "admin" }, wantErr: "together"},
		{name: "unit template", mod: func(c *Config) { c.Ceph.OsdUnitTemplate = "ceph-osd.service" }, wantErr: "osd_unit_template"},
		{name: "keepalived unit", mod: func(c *Config) { c.Keepalived.Unit = "keepalived; reboot" }, wantErr: "unit"},
		{name: "sentinel port", mod: func(c *Config) { c.RedisSentinel.Port = 0 }, wantErr: "port"},
		{name: "sentinel host", mod: func(c *Config) { c.RedisSentinel.Host = "-h" }, wantErr: "host"},
		{name: "ceph client id", mod: func(c *Config) { c.Ceph.ClientID = "admin --foo" }, wantErr: "client_id"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := DefaultConfig()
			tt.mod(&c)
			err := c.Validate()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestSecretsAndRedact(t *testing.T) {
	a := pveJoin(&agentv1.PveJoin{PeerAddress: "10.0.0.1", Fingerprint: testFP, Password: "TopSecret1"})
	if got := Redact("failed with TopSecret1 here", Secrets(a)); strings.Contains(got, "TopSecret1") {
		t.Fatalf("Redact = %q", got)
	}
	k := vrrp(nil)
	if s := Secrets(k); len(s) != 1 || s[0] != "s3cret" {
		t.Fatalf("Secrets = %v", s)
	}
}
