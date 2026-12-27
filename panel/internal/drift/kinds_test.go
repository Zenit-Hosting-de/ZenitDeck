package drift

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

var testLimits = Limits{MaxSysctlKeys: 3, MaxPackages: 4, MaxNTPServers: 2, PackagesTimeout: 10 * time.Minute}

func TestValidate(t *testing.T) {
	tests := []struct {
		name    string
		kind    Kind
		spec    string
		want    string // normalized JSON; "" = error expected
		wantErr string
	}{
		{"sysctl ok normalized", Sysctl{}, `{"values":{"net/ipv4/ip_forward":" 1 ","net.core.rmem":"4096\t87380  6291456"}}`,
			`{"values":{"net.core.rmem":"4096 87380 6291456","net.ipv4.ip_forward":"1"}}`, ""},
		{"sysctl empty", Sysctl{}, `{"values":{}}`, "", "must not be empty"},
		{"sysctl too many", Sysctl{}, `{"values":{"a.b":"1","a.c":"1","a.d":"1","a.e":"1"}}`, "", "at most 3"},
		{"sysctl bad key", Sysctl{}, `{"values":{"Net.IPv4":"1"}}`, "", "invalid sysctl key"},
		{"sysctl traversal", Sysctl{}, `{"values":{"net..x":"1"}}`, "", "invalid sysctl key"},
		{"sysctl single segment", Sysctl{}, `{"values":{"kernel":"1"}}`, "", "invalid sysctl key"},
		{"sysctl duplicate after normalization", Sysctl{}, `{"values":{"a.b":"1","a/b":"2"}}`, "", "duplicate"},
		{"sysctl newline", Sysctl{}, `{"values":{"a.b":"1\n2"}}`, "", "printable"},
		{"sysctl unknown field", Sysctl{}, `{"values":{"a.b":"1"},"x":1}`, "", "unknown field"},
		{"sysctl trailing", Sysctl{}, `{"values":{"a.b":"1"}} {}`, "", "trailing"},

		{"ntp ok", NTP{}, `{"servers":["0.POOL.ntp.org.","10.0.0.1"],"require_synchronized":true}`,
			`{"servers":["0.pool.ntp.org","10.0.0.1"],"require_synchronized":true,"max_offset_seconds":0}`, ""},
		{"ntp only sync", NTP{}, `{"require_synchronized":true}`,
			`{"servers":[],"require_synchronized":true,"max_offset_seconds":0}`, ""},
		{"ntp nothing", NTP{}, `{}`, "", "checks nothing"},
		{"ntp bad host", NTP{}, `{"servers":["-bad"]}`, "", "invalid time server"},
		{"ntp shell chars", NTP{}, `{"servers":["a;rm -rf /"]}`, "", "invalid time server"},
		{"ntp ipv6 zone", NTP{}, `{"servers":["fe80::1%eth0"]}`, "", "invalid time server"},
		{"ntp too many", NTP{}, `{"servers":["a.de","b.de","c.de"]}`, "", "at most 2"},
		{"ntp duplicate", NTP{}, `{"servers":["a.de","A.de"]}`, "", "duplicate"},
		{"ntp offset negative", NTP{}, `{"servers":["a.de"],"max_offset_seconds":-1}`, "", "max_offset_seconds"},

		{"packages ok sorted", Packages{}, `{"installed":["vim","htop"],"absent":["telnet"]}`,
			`{"installed":["htop","vim"],"absent":["telnet"]}`, ""},
		{"packages empty", Packages{}, `{"installed":[],"absent":[]}`, "", "must not both be empty"},
		{"packages conflict", Packages{}, `{"installed":["htop"],"absent":["htop"]}`, "", "installed and absent"},
		{"packages duplicate", Packages{}, `{"installed":["htop","htop"]}`, "", "duplicate"},
		{"packages invalid", Packages{}, `{"installed":["-rf"]}`, "", "invalid package name"},
		{"packages option injection", Packages{}, `{"installed":["a b"]}`, "", "invalid package name"},
		{"packages too many", Packages{}, `{"installed":["a","b","c"],"absent":["d","e"]}`, "", "at most 4"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.kind.Validate(json.RawMessage(tt.spec), testLimits)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tt.want {
				t.Fatalf("normalized = %s, want %s", got, tt.want)
			}
			// Normalized specs validate to themselves.
			again, err := tt.kind.Validate(got, testLimits)
			if err != nil || string(again) != string(got) {
				t.Fatalf("not idempotent: %s, %v", again, err)
			}
		})
	}
}

func TestCompare(t *testing.T) {
	tests := []struct {
		name     string
		kind     Kind
		spec     string
		observed string
		want     []Diff
	}{
		{"sysctl in sync", Sysctl{}, `{"values":{"a.b":"1"}}`, `{"values":{"a.b":"1"}}`, nil},
		{"sysctl differs and missing", Sysctl{}, `{"values":{"a.b":"1","a.c":"x y"}}`, `{"values":{"a.b":"0"}}`,
			[]Diff{{"values.a.b", "1", "0"}, {"values.a.c", "x y", "<missing>"}}},

		{"ntp in sync, order ignored", NTP{}, `{"servers":["a.de","b.de"],"require_synchronized":true}`,
			`{"service":"chrony","synchronized":true,"servers":["b.de","a.de"]}`, nil},
		{"ntp wrong servers", NTP{}, `{"servers":["a.de"]}`, `{"service":"chrony","synchronized":true,"servers":["pool.ntp.org"]}`,
			[]Diff{{"servers", "a.de", "pool.ntp.org"}}},
		{"ntp servers not managed", NTP{}, `{"servers":[],"require_synchronized":true}`,
			`{"service":"systemd-timesyncd","synchronized":true,"servers":["x.de"]}`, nil},
		{"ntp no service", NTP{}, `{"servers":[],"require_synchronized":true}`, `{"service":"none","servers":[]}`,
			[]Diff{{"service", "active time service", "none"}, {"synchronized", "true", "false"}}},
		{"ntp offset", NTP{}, `{"servers":[],"max_offset_seconds":0.5}`, `{"service":"chrony","synchronized":true,"offset_seconds":-0.75,"servers":[]}`,
			[]Diff{{"offset_seconds", "<= 0.5", "-0.75"}}},
		{"ntp offset ok", NTP{}, `{"servers":[],"max_offset_seconds":0.5}`, `{"service":"chrony","offset_seconds":0.4,"servers":[]}`, nil},

		{"packages in sync", Packages{}, `{"installed":["htop"],"absent":["telnet"]}`, `{"versions":{"htop":"3.2","telnet":""}}`, nil},
		{"packages drift", Packages{}, `{"installed":["htop","vim"],"absent":["telnet"]}`, `{"versions":{"htop":"3.2","telnet":"0.17"}}`,
			[]Diff{{"installed.vim", "installed", "absent"}, {"absent.telnet", "absent", "installed 0.17"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.kind.Compare(json.RawMessage(tt.spec), json.RawMessage(tt.observed))
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("diffs = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestReconcileAction(t *testing.T) {
	tests := []struct {
		name     string
		kind     Kind
		spec     string
		observed string
		wantErr  error
		check    func(t *testing.T, e *agentv1.ActionEnvelope)
	}{
		{"sysctl applies all values persistently", Sysctl{}, `{"values":{"a.b":"1","a.c":"2"}}`, `{"values":{"a.b":"1"}}`, nil,
			func(t *testing.T, e *agentv1.ActionEnvelope) {
				ap := e.GetSysctl().GetApply()
				if !ap.GetPersist() || len(ap.GetValues()) != 2 || ap.GetValues()["a.c"] != "2" {
					t.Fatalf("apply = %v", ap)
				}
			}},
		{"ntp configures servers", NTP{}, `{"servers":["a.de","b.de"]}`, `{"service":"chrony","servers":[]}`, nil,
			func(t *testing.T, e *agentv1.ActionEnvelope) {
				if got := e.GetTimeSyncConfigure().GetServers(); !reflect.DeepEqual(got, []string{"a.de", "b.de"}) {
					t.Fatalf("servers = %v", got)
				}
			}},
		{"ntp without servers", NTP{}, `{"servers":[],"require_synchronized":true}`, `{"service":"none"}`, ErrNotReconcilable, nil},
		{"ntp with ntpd", NTP{}, `{"servers":["a.de"]}`, `{"service":"ntpd"}`, ErrNotReconcilable, nil},
		{"packages ensure", Packages{}, `{"installed":["htop","vim"],"absent":["telnet"]}`, `{"versions":{"htop":"1","vim":"","telnet":"2"}}`, nil,
			func(t *testing.T, e *agentv1.ActionEnvelope) {
				en := e.GetPackageState().GetEnsure()
				if !reflect.DeepEqual(en.GetInstall(), []string{"vim"}) || !reflect.DeepEqual(en.GetRemove(), []string{"telnet"}) ||
					en.GetTimeoutSeconds() != 600 {
					t.Fatalf("ensure = %v", en)
				}
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			act, err := tt.kind.ReconcileAction(json.RawMessage(tt.spec), json.RawMessage(tt.observed), testLimits)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("err = %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			e := &agentv1.ActionEnvelope{}
			act.Set(e)
			tt.check(t, e)
		})
	}
}

func TestPackagesEnsureCheck(t *testing.T) {
	act, err := Packages{}.ReconcileAction(json.RawMessage(`{"installed":["vim"]}`), json.RawMessage(`{"versions":{"vim":""}}`), testLimits)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		rep  *agentv1.UpgradeReport
		ok   bool
	}{
		{"ok", &agentv1.UpgradeReport{Upgraded: []string{"vim"}}, true},
		{"failed", &agentv1.UpgradeReport{Failed: []string{"vim"}}, false},
		{"error", &agentv1.UpgradeReport{Error: "dpkg lock"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := act.Check(&agentv1.ActionResult{Result: &agentv1.ActionResult_UpgradeReport{UpgradeReport: tt.rep}})
			if (err == nil) != tt.ok {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestObserveDecoders(t *testing.T) {
	sysAct, sysDec, err := Sysctl{}.ObserveAction(json.RawMessage(`{"values":{"a.b":"1","a.c":"2"}}`))
	if err != nil {
		t.Fatal(err)
	}
	e := &agentv1.ActionEnvelope{}
	sysAct.Set(e)
	if got := e.GetSysctl().GetGet().GetKeys(); !reflect.DeepEqual(got, []string{"a.b", "a.c"}) {
		t.Fatalf("keys = %v", got)
	}
	obs, err := sysDec(&agentv1.ActionResult{Result: &agentv1.ActionResult_SysctlValues{SysctlValues: &agentv1.SysctlValues{
		Values: map[string]string{"a/b": " 1 ", "x.y": "unrequested"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if string(obs) != `{"values":{"a.b":"1"}}` {
		t.Fatalf("observed = %s", obs)
	}
	if _, err := sysDec(&agentv1.ActionResult{}); err == nil {
		t.Fatal("missing result accepted")
	}

	_, pkgDec, err := Packages{}.ObserveAction(json.RawMessage(`{"installed":["htop"],"absent":["telnet"]}`))
	if err != nil {
		t.Fatal(err)
	}
	obs, err = pkgDec(&agentv1.ActionResult{Result: &agentv1.ActionResult_PackageStates{PackageStates: &agentv1.PackageStates{
		InstalledVersions: map[string]string{"htop": "3.2"}, Manager: "apt"}}})
	if err != nil {
		t.Fatal(err)
	}
	if string(obs) != `{"versions":{"htop":"3.2","telnet":""},"manager":"apt"}` {
		t.Fatalf("observed = %s", obs)
	}

	obs, err = decodeTimeSync(&agentv1.ActionResult{Result: &agentv1.ActionResult_TimeSyncStatus{TimeSyncStatus: &agentv1.TimeSyncStatus{
		Service: "chrony", Synchronized: true, Servers: []string{"Pool.NTP.org"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if string(obs) != `{"service":"chrony","synchronized":true,"offset_seconds":0,"servers":["pool.ntp.org"]}` {
		t.Fatalf("observed = %s", obs)
	}
}

func TestRegistry(t *testing.T) {
	r := DefaultRegistry()
	var names []string
	for _, k := range r.Kinds() {
		names = append(names, k.Name())
		var schema map[string]any
		if err := json.Unmarshal(k.Schema(), &schema); err != nil {
			t.Fatalf("%s schema: %v", k.Name(), err)
		}
	}
	if !reflect.DeepEqual(names, []string{"ntp", "packages", "sysctl"}) {
		t.Fatalf("kinds = %v", names)
	}
	if err := r.Register(Sysctl{}); err == nil {
		t.Fatal("duplicate registration accepted")
	}
}

func TestApplies(t *testing.T) {
	tests := []struct {
		item, member []string
		want         bool
	}{
		{nil, nil, true},
		{nil, []string{"web"}, true},
		{[]string{"web"}, nil, false},
		{[]string{"web", "db"}, []string{"db"}, true},
		{[]string{"web"}, []string{"db"}, false},
	}
	for _, tt := range tests {
		if got := Applies(tt.item, tt.member); got != tt.want {
			t.Errorf("Applies(%v, %v) = %v", tt.item, tt.member, got)
		}
	}
}

func TestSanitizeAndUTF8Bounds(t *testing.T) {
	// truncate strips NUL/invalid UTF-8 and cuts on a rune boundary <= n bytes.
	got := truncate(strings.Repeat("a", 9)+"é\x00\xff", 10)
	if !utf8.ValidString(got) || strings.ContainsRune(got, 0) || got != strings.Repeat("a", 9) {
		t.Fatalf("truncate = %q (len %d)", got, len(got))
	}

	// Sysctl decoder cleans invalid value strings without \u0000.
	_, sysDec, err := Sysctl{}.ObserveAction(json.RawMessage(`{"values":{"a.b":"1"}}`))
	if err != nil {
		t.Fatal(err)
	}
	obs, err := sysDec(&agentv1.ActionResult{Result: &agentv1.ActionResult_SysctlValues{SysctlValues: &agentv1.SysctlValues{
		Values: map[string]string{"a.b": strings.Repeat("v", 255) + "é\n\x00\xff"},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(obs), `\u0000`) || !utf8.Valid(obs) {
		t.Fatalf("dirty sysctl observed = %s", obs)
	}
	if _, err := NormalizeSysctlKey(strings.Repeat("x", 63) + "é\x00\xff"); err == nil || !utf8.ValidString(err.Error()) || strings.ContainsRune(err.Error(), 0) {
		t.Fatalf("NormalizeSysctlKey err = %v", err)
	}

	// NTP decoder and Compare sanitize service, timezone, and servers.
	if _, err := ValidateTimeServer(strings.Repeat("h", 63) + "é\x00\xff"); err == nil || !utf8.ValidString(err.Error()) || strings.ContainsRune(err.Error(), 0) {
		t.Fatalf("ValidateTimeServer err = %v", err)
	}
	obs, err = decodeTimeSync(&agentv1.ActionResult{Result: &agentv1.ActionResult_TimeSyncStatus{TimeSyncStatus: &agentv1.TimeSyncStatus{
		Service:  strings.Repeat("s", 63) + "é\x00\xff",
		Timezone: strings.Repeat("z", 63) + "é\x00\xff",
		Servers:  []string{strings.Repeat("n", 63) + "é\x00\xff"},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(obs), `\u0000`) || !utf8.Valid(obs) {
		t.Fatalf("dirty ntp observed = %s", obs)
	}
	diffs, err := NTP{}.Compare(json.RawMessage(`{"servers":["a.de"]}`), json.RawMessage(`{"service":"chrony","servers":["bad\u0000srv"]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(diffs) != 1 || strings.ContainsRune(diffs[0].Actual, 0) || !utf8.ValidString(diffs[0].Actual) {
		t.Fatalf("dirty ntp diffs = %+v", diffs)
	}
	ntpAct, err := NTP{}.ReconcileAction(json.RawMessage(`{"servers":["a.de\u0000"]}`), json.RawMessage(`{"service":"chrony"}`), testLimits)
	if err != nil {
		t.Fatal(err)
	}
	if strings.ContainsRune(ntpAct.Summary, 0) || !utf8.ValidString(ntpAct.Summary) {
		t.Fatalf("dirty ntp summary = %q", ntpAct.Summary)
	}

	// Packages decoder, Compare, and ReconcileAction Check bound and clean strings.
	_, pkgDec, err := Packages{}.ObserveAction(json.RawMessage(`{"installed":["vim"],"absent":["telnet"]}`))
	if err != nil {
		t.Fatal(err)
	}
	obs, err = pkgDec(&agentv1.ActionResult{Result: &agentv1.ActionResult_PackageStates{PackageStates: &agentv1.PackageStates{
		Manager:           strings.Repeat("m", 31) + "é\x00\xff",
		InstalledVersions: map[string]string{"telnet": strings.Repeat("1", 127) + "é\x00\xff"},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(obs), `\u0000`) || !utf8.Valid(obs) {
		t.Fatalf("dirty pkg observed = %s", obs)
	}
	act, err := Packages{}.ReconcileAction(json.RawMessage(`{"installed":["vim"]}`), json.RawMessage(`{"versions":{"vim":""}}`), testLimits)
	if err != nil {
		t.Fatal(err)
	}
	manyFailed := make([]string, 5000)
	for i := range manyFailed {
		manyFailed[i] = "pkg\x00\xff"
	}
	if err := act.Check(&agentv1.ActionResult{Result: &agentv1.ActionResult_UpgradeReport{UpgradeReport: &agentv1.UpgradeReport{Failed: manyFailed}}}); err == nil || len(err.Error()) > 560 || !utf8.ValidString(err.Error()) || strings.ContainsRune(err.Error(), 0) {
		t.Fatalf("huge Failed check err = %v", err)
	}
	if err := act.Check(&agentv1.ActionResult{Result: &agentv1.ActionResult_UpgradeReport{UpgradeReport: &agentv1.UpgradeReport{Failed: []string{"\x00"}}}}); err == nil || err.Error() != "packages not in the desired state" {
		t.Fatalf("NUL-only Failed check err = %v", err)
	}
	if err := act.Check(&agentv1.ActionResult{Result: &agentv1.ActionResult_UpgradeReport{UpgradeReport: &agentv1.UpgradeReport{Error: "\x00\xff"}}}); err == nil || err.Error() != "package reconcile failed" {
		t.Fatalf("NUL-only Error check err = %v", err)
	}
	if err := act.Check(&agentv1.ActionResult{Result: &agentv1.ActionResult_UpgradeReport{UpgradeReport: &agentv1.UpgradeReport{Error: strings.Repeat("e", 499) + "é\x00\xff"}}}); err == nil || len(err.Error()) != 499 || !utf8.ValidString(err.Error()) {
		t.Fatalf("dirty boundary Error check err = %v", err)
	}
}
