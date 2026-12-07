package playbooks

import (
	"encoding/json"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

const testKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl alice@example"

func TestSubstitute(t *testing.T) {
	vals := Values{"port": int64(2222), "name": "web", "list": []string{"a", "b"}, "flag": true}
	tests := []struct {
		name, in, want, wantErr string
	}{
		{"typed int", `{"p":"${port}"}`, `{"p":2222}`, ""},
		{"typed list", `{"p":"${list}"}`, `{"p":["a","b"]}`, ""},
		{"typed bool", `{"p":"${flag}"}`, `{"p":true}`, ""},
		{"interpolation", `{"p":"srv-${name}-${port}"}`, `{"p":"srv-web-2222"}`, ""},
		{"splice list into list", `{"p":["x","${list}"]}`, `{"p":["x","a","b"]}`, ""},
		{"int in list", `{"p":["${port}",80]}`, `{"p":[2222,80]}`, ""},
		{"escape", `{"p":"$${name}"}`, `{"p":"${name}"}`, ""},
		{"map key", `{"m":{"k.${name}":"v"}}`, `{"m":{"k.web":"v"}}`, ""},
		{"list in string", `{"p":"x ${list}"}`, "", "list cannot be embedded"},
		{"unknown", `{"p":"${nope}"}`, "", "unknown parameter"},
		{"no refs", `{"p":"plain","n":1}`, `{"n":1,"p":"plain"}`, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out, err := substitute([]byte(tc.in), vals)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if string(out) != tc.want {
				t.Fatalf("got %s, want %s", out, tc.want)
			}
		})
	}
}

func TestReferences(t *testing.T) {
	refs, err := references([]byte(`{"a":"${x}","b":["${y}","$${z}"],"c":{"${k}":"v ${x}"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(refs, ",") != "k,x,y" {
		t.Fatalf("refs = %v", refs)
	}
	if _, err := references([]byte(`{"a":"${Bad Name}"}`)); err == nil {
		t.Fatal("expected invalid reference error")
	}
}

// TestRender renders each kind, checks validation and the agent envelope.
func TestRender(t *testing.T) {
	tests := []struct {
		name     string
		kind     ActionKind
		action   string
		vals     Values
		wantErr  string
		summary  string
		envelope string // protojson substring of the envelope
	}{
		{name: "packages", kind: KindPackages, action: `{"install":"${pkgs}"}`, vals: Values{"pkgs": []string{"chrony", "curl"}},
			summary: "install chrony, curl", envelope: `"ensure":{"install":["chrony","curl"]}`},
		{name: "packages bad name", kind: KindPackages, action: `{"install":["curl; rm -rf /"]}`, wantErr: "invalid package name"},
		{name: "packages empty", kind: KindPackages, action: `{}`, wantErr: "install or remove"},
		{name: "packages overlap", kind: KindPackages, action: `{"install":["a"],"remove":["a"]}`, wantErr: "both"},
		{name: "upgrade security", kind: KindPackageUpgrade, action: `{"mode":"security"}`, summary: "upgrade security packages",
			envelope: `"mode":"MODE_SECURITY"`},
		{name: "upgrade names without names", kind: KindPackageUpgrade, action: `{"mode":"names"}`, wantErr: "names"},
		{name: "upgrade bad mode", kind: KindPackageUpgrade, action: `{"mode":"dist"}`, wantErr: "mode must be"},
		{name: "service", kind: KindService, action: `{"unit":"${u}","operation":"enable"}`, vals: Values{"u": "chrony.service"},
			summary: "enable chrony.service", envelope: `"op":"UNIT_OPERATION_ENABLE"`},
		{name: "service injection", kind: KindService, action: `{"unit":"${u}","operation":"start"}`, vals: Values{"u": "x.service; reboot"},
			wantErr: "unit"},
		{name: "sysctl", kind: KindSysctl, action: `{"values":{"net/ipv4/ip_forward":" 0 "}}`, summary: "sysctl net.ipv4.ip_forward=0",
			envelope: `"persist":true`},
		{name: "sysctl bad key", kind: KindSysctl, action: `{"values":{"../etc":"1"}}`, wantErr: "sysctl key"},
		{name: "sysctl newline", kind: KindSysctl, action: `{"values":{"kernel.x":"1\n2"}}`, wantErr: "printable"},
		{name: "time sync", kind: KindTimeSync, action: `{"servers":"${ntp}"}`, vals: Values{"ntp": []string{"Pool.NTP.org", "10.0.0.1"}},
			summary: "time sync via pool.ntp.org, 10.0.0.1", envelope: `"timeSyncConfigure":{"servers":["pool.ntp.org","10.0.0.1"]}`},
		{name: "time sync bad", kind: KindTimeSync, action: `{"servers":["bad host!"]}`, wantErr: "time server"},
		{name: "user", kind: KindUser, action: `{"name":"${u}","groups":["sudo"],"shell":"/bin/bash"}`, vals: Values{"u": "deploy"},
			summary: "create user deploy (sudo)", envelope: `"createHome":true`},
		{name: "user bad name", kind: KindUser, action: `{"name":"Root!"}`, wantErr: "invalid name"},
		{name: "user shell not allowed", kind: KindUser, action: `{"name":"a","shell":"/tmp/evil"}`, wantErr: "not allowed"},
		{name: "sudo", kind: KindSudo, action: `{"user":"deploy","level":"nopasswd"}`, summary: "sudo nopasswd for deploy",
			envelope: `"level":"SUDO_LEVEL_NOPASSWD"`},
		{name: "sudo bad level", kind: KindSudo, action: `{"user":"deploy","level":"root"}`, wantErr: "level must be"},
		{name: "ssh keys", kind: KindSSHKeys, action: `{"user":"deploy","keys":"${keys}"}`, vals: Values{"keys": []string{testKey}},
			summary: "set 1 SSH key(s) for deploy", envelope: `"type":"ssh-ed25519"`},
		{name: "ssh keys garbage", kind: KindSSHKeys, action: `{"user":"deploy","keys":["not a key"]}`, wantErr: "key 1"},
		{name: "firewall", kind: KindFirewall, action: `{"input_policy":"drop","rules":[{"action":"accept","protocol":"tcp","ports":["${port}","8000-8080"]}]}`,
			vals: Values{"port": int64(22)}, summary: "firewall policy drop, allow tcp/22,8000-8080"},
		{name: "firewall bad policy", kind: KindFirewall, action: `{"input_policy":"maybe"}`, wantErr: "input_policy"},
		{name: "firewall bad port", kind: KindFirewall, action: `{"input_policy":"drop","rules":[{"action":"accept","protocol":"tcp","ports":[0]}]}`,
			wantErr: "invalid port"},
		{name: "firewall bad source", kind: KindFirewall, action: `{"input_policy":"drop","rules":[{"action":"accept","protocol":"tcp","ports":[22],"sources":["x"]}]}`,
			wantErr: "sources"},
		{name: "unknown field after substitution", kind: KindService, action: `{"unit":"a.service","operation":"start","cmd":"x"}`, wantErr: "unknown field"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r, err := Render(Step{ID: "s", Name: "s", Kind: tc.kind, Action: json.RawMessage(tc.action)}, tc.vals, lim())
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if r.Summary != tc.summary {
				t.Fatalf("summary = %q, want %q", r.Summary, tc.summary)
			}
			sp, err := r.decode()
			if err != nil {
				t.Fatalf("decode rendered: %v", err)
			}
			if err := sp.validate(lim()); err != nil {
				t.Fatalf("rendered action does not validate again: %v", err)
			}
			if tc.envelope == "" {
				return
			}
			aa, ok := sp.(agentAction)
			if !ok {
				t.Fatalf("%s is not an agent action", tc.kind)
			}
			env := &agentv1.ActionEnvelope{}
			aa.set(env)
			b, _ := protojson.Marshal(env)
			compact := strings.ReplaceAll(string(b), " ", "")
			if !strings.Contains(compact, tc.envelope) {
				t.Fatalf("envelope %s does not contain %s", compact, tc.envelope)
			}
		})
	}
}

func TestWhenEval(t *testing.T) {
	facts := Facts{"os_family": "debian", "os_id": "ubuntu", "os_version": "24.04", "arch": "x86_64"}
	tests := []struct {
		name   string
		when   *When
		vals   Values
		want   bool
		reason string
	}{
		{"nil", nil, nil, true, ""},
		{"family match", &When{Facts: map[string][]string{"os_family": {"rhel", "debian"}}}, nil, true, ""},
		{"family mismatch", &When{Facts: map[string][]string{"os_family": {"rhel"}}}, nil, false, "os_family is debian, not rhel"},
		{"case insensitive", &When{Facts: map[string][]string{"os_id": {"Ubuntu"}}}, nil, true, ""},
		{"version prefix", &When{Facts: map[string][]string{"os_version": {"24"}}}, nil, true, ""},
		{"version no partial", &When{Facts: map[string][]string{"os_version": {"2"}}}, nil, false, "os_version"},
		{"unknown fact value", &When{Facts: map[string][]string{"virtualization": {"kvm"}}}, nil, false, "virtualization is unknown"},
		{"param true", &When{Param: "p"}, Values{"p": true}, true, ""},
		{"param false", &When{Param: "p"}, Values{"p": false}, false, "parameter p is false"},
		{"all must hold", &When{Param: "p", Facts: map[string][]string{"arch": {"aarch64"}}}, Values{"p": true}, false, "arch"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ok, why := tc.when.Eval(facts, tc.vals)
			if ok != tc.want || !strings.Contains(why, tc.reason) {
				t.Fatalf("got %v %q, want %v %q", ok, why, tc.want, tc.reason)
			}
		})
	}
}

func TestFactsFrom(t *testing.T) {
	tests := []struct {
		name, inv, caps string
		want            Facts
	}{
		{"ubuntu", `{"osId":"ubuntu","osVersion":"24.04","arch":"x86_64","virtualization":"kvm"}`, `{"packageManager":"apt","firewallBackend":"nftables"}`,
			Facts{"os_id": "ubuntu", "os_family": "debian", "os_version": "24.04", "arch": "x86_64", "virtualization": "kvm",
				"package_manager": "apt", "firewall_backend": "nftables"}},
		{"rocky", `{"osId":"rocky","osVersion":"9.4"}`, ``, Facts{"os_id": "rocky", "os_family": "rhel", "os_version": "9.4"}},
		{"unknown os", `{"osId":"plan9"}`, ``, Facts{"os_id": "plan9"}},
		{"empty", `{}`, `{}`, Facts{}},
		{"garbage", `not json`, `x`, Facts{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := FactsFrom([]byte(tc.inv), []byte(tc.caps))
			if string(mustJSON(got)) != string(mustJSON(tc.want)) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}
