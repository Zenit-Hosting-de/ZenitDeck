package helm

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/crypto"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
)

func TestConfigValidate(t *testing.T) {
	tests := []struct {
		name    string
		mod     func(*Config)
		wantErr string
	}{
		{"defaults", func(*Config) {}, ""},
		{"refresh off", func(c *Config) { c.IndexRefreshInterval = D(0) }, ""},
		{"refresh too often", func(c *Config) { c.IndexRefreshInterval = D(time.Minute) }, "index_refresh_interval"},
		{"tiny chart limit", func(c *Config) { c.MaxChartBytes = 10 }, "max_chart_bytes"},
		{"decompressed below compressed", func(c *Config) { c.MaxChartDecompressedBytes = c.MaxChartBytes - 1 }, "max_chart_decompressed_bytes"},
		{"max timeout below default", func(c *Config) { c.MaxTimeout = D(time.Minute) }, "max_timeout"},
		{"values limit", func(c *Config) { c.MaxValuesBytes = 100 << 20 }, "max_values_bytes"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := DefaultConfig()
			tt.mod(&c)
			err := c.Validate()
			if tt.wantErr == "" && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("error %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestConfigJSON(t *testing.T) {
	c := DefaultConfig()
	if err := json.Unmarshal([]byte(`{"allow_http":true,"index_refresh_interval":"1h","max_values_bytes":2048}`), &c); err != nil {
		t.Fatal(err)
	}
	if !c.AllowHTTP || c.IndexRefreshInterval.Duration != time.Hour || c.MaxValuesBytes != 2048 || !c.AllowOCI {
		t.Fatalf("unexpected config %+v", c)
	}
	if err := json.Unmarshal([]byte(`{"http_timeout":5}`), &c); err == nil {
		t.Fatal("numeric duration accepted")
	}
}

func TestNames(t *testing.T) {
	tests := []struct {
		name string
		fn   func(string) error
		in   string
		ok   bool
	}{
		{"repo ok", ValidateRepositoryName, "bitnami", true},
		{"repo upper", ValidateRepositoryName, "Bitnami", false},
		{"repo dash end", ValidateRepositoryName, "repo-", false},
		{"release ok", ValidateReleaseName, "my-app", true},
		{"release too long", ValidateReleaseName, strings.Repeat("a", 54), false},
		{"release dot", ValidateReleaseName, "my.app", false},
		{"namespace ok", ValidateNamespace, "kube-system", true},
		{"namespace empty", ValidateNamespace, "", false},
		{"chart ok", ValidateChartName, "ingress-nginx", true},
		{"chart dots", ValidateChartName, "a..b", false},
		{"chart path", ValidateChartName, "../etc", false},
		{"chart slash", ValidateChartName, "a/b", false},
		{"version ok", ValidateVersion, "1.2.3", true},
		{"version pre", ValidateVersion, "1.2.3-rc.1+build", true},
		{"version v", ValidateVersion, "v1.2.3", true},
		{"version bad", ValidateVersion, "latest", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.fn(tt.in)
			if (err == nil) != tt.ok {
				t.Fatalf("%q: err=%v, want ok=%v", tt.in, err, tt.ok)
			}
			if err != nil && !errors.Is(err, ErrInvalid) {
				t.Fatalf("error not ErrInvalid: %v", err)
			}
		})
	}
}

func TestNormalizeRepositoryURL(t *testing.T) {
	def := DefaultConfig()
	withHTTP := def
	withHTTP.AllowHTTP = true
	noOCI := def
	noOCI.AllowOCI = false
	tests := []struct {
		name    string
		cfg     Config
		url     string
		oci     bool
		want    string
		wantErr error
	}{
		{"https", def, "https://Charts.Example.com/stable/", false, "https://charts.example.com/stable", nil},
		{"http refused", def, "http://charts.example.com", false, "", ErrInvalid},
		{"http allowed", withHTTP, "http://charts.example.com", false, "http://charts.example.com", nil},
		{"file refused", def, "file:///etc/charts", false, "", ErrInvalid},
		{"userinfo refused", def, "https://user:pw@charts.example.com", false, "", ErrInvalid},
		{"query refused", def, "https://charts.example.com/?token=x", false, "", ErrInvalid},
		{"dotdot refused", def, "https://charts.example.com/a/../b", false, "", ErrInvalid},
		{"oci", def, "oci://ghcr.io/org/charts", true, "oci://ghcr.io/org/charts", nil},
		{"oci without flag", def, "oci://ghcr.io/org/charts", false, "", ErrInvalid},
		{"https with oci flag", def, "https://ghcr.io/org", true, "", ErrInvalid},
		{"oci disabled", noOCI, "oci://ghcr.io/org/charts", true, "", ErrOCIDisabled},
		{"oci bad path", def, "oci://ghcr.io/Org/Charts", true, "", ErrInvalid},
		{"empty", def, "", false, "", ErrInvalid},
		{"no host", def, "https:///x", false, "", ErrInvalid},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.cfg.NormalizeRepositoryURL(tt.url, tt.oci)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("err %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("got %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}

func TestParseValues(t *testing.T) {
	deep := ""
	for i := range 70 {
		deep += strings.Repeat("  ", i) + "a:\n"
	}
	deep += strings.Repeat("  ", 70) + "x: 1\n"
	tests := []struct {
		name     string
		in       string
		max      int
		wantErr  error
		wantKeys []string
	}{
		{"empty", "", 1024, nil, nil},
		{"simple", "a: 1\nb:\n  c: [x, {d: 2}]\n", 1024, nil, []string{"a", "b.c[]", "b.c[].d"}},
		{"not a mapping", "- a\n- b\n", 1024, ErrInvalid, nil},
		{"invalid", "a: [\n", 1024, ErrInvalid, nil},
		{"too large", strings.Repeat("a", 2000), 1024, ErrTooLarge, nil},
		{"too deep", deep, 1 << 20, ErrInvalid, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v, err := ParseValues(tt.in, tt.max)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("err %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if strings.Join(v.Keys, ",") != strings.Join(tt.wantKeys, ",") {
				t.Fatalf("keys %v, want %v", v.Keys, tt.wantKeys)
			}
			if len(v.SHA256) != 64 || v.Map == nil {
				t.Fatalf("bad values %+v", v)
			}
		})
	}
}

func TestParseValuesErrorDoesNotLeak(t *testing.T) {
	_, err := ParseValues("password: supersecret\n  broken: [", 1024)
	if err == nil {
		t.Fatal("no error")
	}
	if strings.Contains(err.Error(), "supersecret") {
		t.Fatalf("error leaks the input: %v", err)
	}
}

func TestValuesAuditDetails(t *testing.T) {
	v, err := ParseValues("db:\n  password: hunter2\n", 1024)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(v.AuditDetails())
	if strings.Contains(string(b), "hunter2") {
		t.Fatalf("audit details contain the value: %s", b)
	}
	if !strings.Contains(string(b), "db.password") || !strings.Contains(string(b), v.SHA256) {
		t.Fatalf("audit details miss keys or hash: %s", b)
	}
}

func TestKeyPathsLimit(t *testing.T) {
	m := map[string]any{}
	for i := range 300 {
		m[strings.Repeat("k", 1+i%5)+string(rune('a'+i%26))+strings.Repeat("x", i/26)] = i
	}
	keys, truncated := KeyPaths(m, 50)
	if len(keys) != 50 || !truncated {
		t.Fatalf("got %d keys, truncated=%v", len(keys), truncated)
	}
}

func testSealer(t *testing.T) *crypto.Sealer {
	t.Helper()
	s, err := crypto.GenerateKEKString()
	if err != nil {
		t.Fatal(err)
	}
	k, err := crypto.ParseKEK(s)
	if err != nil {
		t.Fatal(err)
	}
	return crypto.NewSealer(k)
}

func TestCredentialsRoundtrip(t *testing.T) {
	s := testSealer(t)
	id, other := uuid.New(), uuid.New()
	tests := []struct {
		name    string
		cred    *Credentials
		openAs  uuid.UUID
		wantNil bool
		wantErr bool
	}{
		{"roundtrip", &Credentials{Username: "bot", Password: "s3cr3t"}, id, false, false},
		{"none", nil, id, true, false},
		{"empty", &Credentials{}, id, true, false},
		{"moved to another row", &Credentials{Username: "bot", Password: "s3cr3t"}, other, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			enc, err := SealCredentials(s, id, tt.cred)
			if err != nil {
				t.Fatal(err)
			}
			if tt.cred != nil && !tt.cred.Empty() && strings.Contains(string(enc), tt.cred.Password) {
				t.Fatal("password stored in clear")
			}
			got, err := OpenCredentials(s, sqlc.HelmRepository{ID: tt.openAs, Name: "r", CredentialsEnc: enc})
			if tt.wantErr {
				if err == nil {
					t.Fatal("opened with the wrong associated data")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tt.wantNil != (got == nil) {
				t.Fatalf("got %+v", got)
			}
			if got != nil && *got != *tt.cred {
				t.Fatalf("got %+v, want %+v", got, tt.cred)
			}
		})
	}
}

func TestValidateCredentials(t *testing.T) {
	tests := []struct {
		name string
		c    *Credentials
		ok   bool
	}{
		{"nil", nil, true},
		{"ok", &Credentials{Username: "u", Password: "p"}, true},
		{"token only", &Credentials{Password: "tok"}, true},
		{"empty", &Credentials{}, false},
		{"colon in user", &Credentials{Username: "a:b", Password: "p"}, false},
		{"newline", &Credentials{Username: "a", Password: "p\n"}, false},
		{"too long", &Credentials{Username: "a", Password: strings.Repeat("x", 5000)}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := validateCredentials(tt.c); (err == nil) != tt.ok {
				t.Fatalf("err=%v want ok=%v", err, tt.ok)
			}
		})
	}
}

func TestPlanDigest(t *testing.T) {
	base := PlanInput{Op: OpInstall, Target: Target{ClusterID: uuid.MustParse("01890000-0000-7000-8000-000000000001"), Namespace: "ns", Release: "r"},
		RepositoryID: uuid.MustParse("01890000-0000-7000-8000-000000000002"), Chart: "c", Version: "1.0.0", ChartDigest: "sha256:aa", ValuesSHA256: "bb"}
	d := base.Digest()
	if len(d) != 64 || d != base.Digest() {
		t.Fatalf("digest not stable: %s", d)
	}
	mods := map[string]func(*PlanInput){
		"version":   func(p *PlanInput) { p.Version = "1.0.1" },
		"chart":     func(p *PlanInput) { p.ChartDigest = "sha256:ab" },
		"values":    func(p *PlanInput) { p.ValuesSHA256 = "bc" },
		"revision":  func(p *PlanInput) { p.CurrentRevision = 2 },
		"namespace": func(p *PlanInput) { p.Target.Namespace = "other" },
		"create ns": func(p *PlanInput) { p.CreateNamespace = true },
		"op":        func(p *PlanInput) { p.Op = OpUpgrade },
	}
	for name, m := range mods {
		p := base
		m(&p)
		if p.Digest() == d {
			t.Errorf("%s does not change the digest", name)
		}
	}
}

func TestApplyOptions(t *testing.T) {
	c := DefaultConfig()
	tests := []struct {
		name string
		in   ApplyOptions
		want ApplyOptions
		ok   bool
	}{
		{"defaults", ApplyOptions{}, ApplyOptions{Timeout: c.DefaultTimeout.Duration}, true},
		{"atomic implies wait", ApplyOptions{Atomic: true, Timeout: time.Minute}, ApplyOptions{Atomic: true, Wait: true, Timeout: time.Minute}, true},
		{"too long", ApplyOptions{Timeout: 48 * time.Hour}, ApplyOptions{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.in.Normalize(c)
			if (err == nil) != tt.ok {
				t.Fatalf("err %v", err)
			}
			if tt.ok && got != tt.want {
				t.Fatalf("got %+v want %+v", got, tt.want)
			}
		})
	}
}
