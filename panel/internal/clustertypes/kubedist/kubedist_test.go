package kubedist

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes"
)

var update = flag.Bool("update", false, "rewrite golden files")

// fakeAgent records ops and answers from a table.
type fakeAgent struct {
	mu        sync.Mutex
	connected map[uuid.UUID]bool
	answer    func(id uuid.UUID, op NodeOp) (OpResult, error)
	calls     []string
}

func (f *fakeAgent) Connected(id uuid.UUID) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.connected[id]
}

func (f *fakeAgent) Run(_ context.Context, id uuid.UUID, op NodeOp, _ RunMeta) (OpResult, error) {
	f.mu.Lock()
	f.calls = append(f.calls, fmt.Sprintf("%s:%s", id, op.Kind))
	f.mu.Unlock()
	if f.answer == nil {
		return OpResult{}, nil
	}
	return f.answer(id, op)
}

func sid(n int) uuid.UUID { return uuid.MustParse(fmt.Sprintf("00000000-0000-0000-0000-%012d", n)) }

func testOptions() Options {
	return Options{
		Versions:           []string{"v1.30.8+k3s1", "v1.31.4+k3s1", "v1.32.1+k3s1", "v1.30.8+rke2r1", "v1.31.4+rke2r1"},
		ArtifactMirrorURL:  "https://mirror.example.org/k8s",
		SupportedOS:        []string{"ubuntu", "debian", "rocky"},
		SupportedArch:      []string{"amd64", "arm64"},
		MinControlPlaneCPU: 2, MinControlPlaneMemoryMiB: 2048, MinWorkerCPU: 1, MinWorkerMemoryMiB: 1024,
		MaxNodes: 20, PreflightTimeout: time.Second, PreflightConcurrency: 4, StatusTimeout: time.Second,
		InstallTimeout: 15 * time.Minute, UpgradeTimeout: 15 * time.Minute, NodeReadyTimeout: 10 * time.Minute,
		SnapshotTimeout: 10 * time.Minute, RestoreTimeout: 20 * time.Minute, BootstrapTimeout: 5 * time.Minute,
		UninstallTimeout: 10 * time.Minute, ActionTimeout: 2 * time.Minute,
	}
}

func newProvider(t *testing.T, d Distribution, ag *fakeAgent) *Provider {
	t.Helper()
	if ag == nil {
		ag = &fakeAgent{connected: map[uuid.UUID]bool{}}
	}
	p, err := New(d, optsFor(d), Deps{Agent: ag})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// optsFor keeps the versions of one distribution.
func optsFor(d Distribution) Options {
	o := testOptions()
	o.Versions = slices.DeleteFunc(o.Versions, func(v string) bool { _, err := d.ParseVersion(v); return err != nil })
	return o
}

// nodes builds nodes from a compact spec: "cp" / "w" per entry, names cp-1 ….
func nodes(spec ...string) []Node {
	out := make([]Node, len(spec))
	cp, w := 0, 0
	for i, s := range spec {
		n := Node{ServerID: sid(i + 1)}
		if s == "cp" {
			cp++
			n.Role, n.NodeName = RoleControlPlane, fmt.Sprintf("cp-%d", cp)
		} else {
			w++
			n.Role, n.NodeName = RoleWorker, fmt.Sprintf("w-%d", w)
		}
		n.ServerName = n.NodeName
		out[i] = n
	}
	return out
}

func offset(ns []Node, by int) []Node {
	out := slices.Clone(ns)
	for i := range out {
		out[i].ServerID = sid(by + i + 1)
		out[i].NodeName = "new-" + out[i].NodeName
	}
	return out
}

func cfgK3s(t *testing.T, mut func(*ClusterConfig)) ClusterConfig {
	t.Helper()
	c := ClusterConfig{Version: "v1.31.4+k3s1"}
	if mut != nil {
		mut(&c)
	}
	n, err := K3s().Normalize(c, testOptions().Versions)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// render is the golden representation: step order, batches, targets, ops,
// destructive flags and strategy parameters.
func render(p Plan) string {
	var b strings.Builder
	fmt.Fprintf(&b, "operation: %s\ntype: %s\ndestructive: %v\nmax_failures: %d\ntarget_version: %s\nsummary: %s\n",
		p.Operation, p.Type, p.Destructive, p.MaxFailures, p.TargetVersion, p.Summary)
	for _, w := range p.Warnings {
		fmt.Fprintf(&b, "warning: %s\n", w)
	}
	for i, s := range p.Steps {
		fmt.Fprintf(&b, "%02d batch=%02d %-17s server=%s %q", i, s.Batch, s.Kind, short(s.ServerID), s.Name)
		if s.Op != nil {
			op, _ := json.Marshal(s.Op)
			fmt.Fprintf(&b, " op=%s", op)
		}
		if s.Op == nil && s.NodeName != "" {
			fmt.Fprintf(&b, " role=%s node=%s", s.Role, s.NodeName)
		}
		fmt.Fprintf(&b, " timeout=%d", s.TimeoutSeconds)
		if s.Tolerable {
			b.WriteString(" tolerable")
		}
		if s.PauseAfterSeconds > 0 {
			fmt.Fprintf(&b, " pause_after=%d", s.PauseAfterSeconds)
		}
		b.WriteString("\n")
	}
	return b.String()
}

func short(id string) string {
	if id == "" {
		return "-"
	}
	return strings.TrimLeft(strings.TrimPrefix(id, "00000000-0000-0000-0000-"), "0")
}

func TestPlanGolden(t *testing.T) {
	ctx := context.Background()
	_ = ctx
	k3s := newProvider(t, K3s(), nil)
	rke2 := newProvider(t, RKE2(), nil)
	rkeCfg, err := RKE2().Normalize(ClusterConfig{Version: "v1.30.8+rke2r1", CNI: "cilium", ServerURL: "https://k8s.example.org:9345",
		TLSSANs: []string{"K8s.Example.org", "10.0.0.10", "10.0.0.10"}}, testOptions().Versions)
	if err != nil {
		t.Fatal(err)
	}
	strategy := clustertypes.RolloutStrategy{BatchSize: 2, MaxFailures: 1, PauseBetween: 30 * time.Second}
	s3 := &S3Target{Endpoint: "s3.example.org", Bucket: "etcd-backups", Region: "eu-central-1", Folder: "prod"}

	tests := []struct {
		name  string
		build func() (Plan, error)
	}{
		{"create_single", func() (Plan, error) { return k3s.BuildCreate(cfgK3s(t, nil), nodes("cp")) }},
		{"create_ha", func() (Plan, error) {
			return k3s.BuildCreate(cfgK3s(t, func(c *ClusterConfig) {
				c.AgentMode = AgentModeReadonly
				c.EtcdSnapshots = &EtcdConfig{Schedule: "0  */6 * * *", Retention: 12, S3: &S3Target{Endpoint: "S3.example.org:9000", Bucket: "etcd"}}
			}), nodes("cp", "cp", "cp", "w", "w"))
		}},
		{"create_rke2_fixed_url", func() (Plan, error) { return rke2.BuildCreate(rkeCfg, nodes("cp", "w")) }},
		{"join", func() (Plan, error) {
			return k3s.BuildJoin(cfgK3s(t, nil), nodes("cp", "w"), offset(nodes("cp", "cp", "w", "w"), 10))
		}},
		{"remove", func() (Plan, error) {
			ex := nodes("cp", "cp", "cp", "w", "w", "w")
			return k3s.BuildRemove(ex, []Node{{ServerID: sid(1)}, {ServerID: sid(5)}, {ServerID: sid(6)}})
		}},
		{"upgrade", func() (Plan, error) {
			return k3s.BuildUpgrade(cfgK3s(t, nil), nodes("cp", "cp", "cp", "w", "w", "w", "w", "w"), "v1.32.1+k3s1", strategy)
		}},
		{"upgrade_single", func() (Plan, error) {
			return k3s.BuildUpgrade(cfgK3s(t, nil), nodes("cp"), "v1.32.1+k3s1", clustertypes.RolloutStrategy{BatchSize: 1})
		}},
		{"backup_local", func() (Plan, error) {
			return k3s.BuildBackup(nodes("cp", "cp", "w"), SnapshotParams{Name: "manual", Storage: StorageLocal})
		}},
		{"backup_s3", func() (Plan, error) {
			return rke2.BuildBackup(nodes("cp"), SnapshotParams{Name: "manual", Storage: StorageS3, S3: s3})
		}},
		{"restore_local", func() (Plan, error) {
			return k3s.BuildRestore(nodes("cp", "cp", "cp", "w"), RestoreSource{ServerID: sid(1), Storage: StorageLocal,
				Snapshot: "manual-cp-1-1733500000"})
		}},
		{"restore_s3", func() (Plan, error) {
			return k3s.BuildRestore(nodes("cp", "w"), RestoreSource{Storage: StorageS3, Snapshot: "etcd-snapshot-cp-1-1733500000", S3: s3})
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := tt.build()
			if err != nil {
				t.Fatal(err)
			}
			checkInvariants(t, p)
			got := render(p)
			path := filepath.Join("testdata", tt.name+".golden")
			if *update {
				if err := os.MkdirAll("testdata", 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("%v (run go test -run TestPlanGolden -update)", err)
			}
			if got != string(want) {
				t.Errorf("plan differs from %s:\n--- got\n%s\n--- want\n%s", path, got, want)
			}
		})
	}
}

// checkInvariants: batches start at 1 and are contiguous and ascending,
// no secrets in the JSON form, every op valid.
func checkInvariants(t *testing.T, p Plan) {
	t.Helper()
	last := 0
	for _, s := range p.Steps {
		if s.Batch != last && s.Batch != last+1 {
			t.Fatalf("batch %d after %d (step %q)", s.Batch, last, s.Name)
		}
		last = s.Batch
		if s.Op != nil {
			if err := s.Op.Validate(); err != nil {
				t.Fatalf("step %q: %v", s.Name, err)
			}
		}
	}
	if last != p.Batches() {
		t.Fatalf("Batches() = %d, want %d", p.Batches(), last)
	}
	raw, _ := json.Marshal(p)
	for _, secret := range []string{"token\"", "agent_token", "secret_key", "access_key", "manifest"} {
		if strings.Contains(strings.ToLower(string(raw)), `"`+secret) {
			t.Fatalf("plan JSON contains %q: %s", secret, raw)
		}
	}
}

func TestPlanErrors(t *testing.T) {
	k3s := newProvider(t, K3s(), nil)
	cfg := cfgK3s(t, nil)
	st := clustertypes.RolloutStrategy{BatchSize: 1}
	tests := []struct {
		name  string
		build func() (Plan, error)
		want  string
	}{
		{"create without control plane", func() (Plan, error) { return k3s.BuildCreate(cfg, nodes("w")) }, "at least one control-plane"},
		{"create too large", func() (Plan, error) {
			spec := make([]string, 21)
			for i := range spec {
				spec[i] = "w"
			}
			spec[0] = "cp"
			return k3s.BuildCreate(cfg, nodes(spec...))
		}, "at most 20 nodes"},
		{"join nothing", func() (Plan, error) { return k3s.BuildJoin(cfg, nodes("cp"), nil) }, "no nodes"},
		{"join existing server", func() (Plan, error) { return k3s.BuildJoin(cfg, nodes("cp", "w"), nodes("cp")) }, "already a node"},
		{"remove all control planes", func() (Plan, error) {
			return k3s.BuildRemove(nodes("cp", "w"), []Node{{ServerID: sid(1)}})
		}, "at least one control-plane server must remain"},
		{"remove unknown", func() (Plan, error) { return k3s.BuildRemove(nodes("cp", "w"), []Node{{ServerID: sid(9)}}) }, "not a node"},
		{"remove twice", func() (Plan, error) {
			return k3s.BuildRemove(nodes("cp", "w", "w"), []Node{{ServerID: sid(2)}, {ServerID: sid(2)}})
		}, "twice"},
		{"upgrade downgrade", func() (Plan, error) { return k3s.BuildUpgrade(cfg, nodes("cp"), "v1.30.8+k3s1", st) }, "no downgrades"},
		{"upgrade same", func() (Plan, error) { return k3s.BuildUpgrade(cfg, nodes("cp"), "v1.31.4+k3s1", st) }, "newer"},
		{"upgrade not allowed", func() (Plan, error) { return k3s.BuildUpgrade(cfg, nodes("cp"), "v1.31.5+k3s1", st) }, "not allowed"},
		{"upgrade wrong distribution", func() (Plan, error) { return k3s.BuildUpgrade(cfg, nodes("cp"), "v1.31.4+rke2r1", st) }, "invalid k3s version"},
		{"upgrade skips minor", func() (Plan, error) {
			return k3s.BuildUpgrade(cfgK3s(t, func(c *ClusterConfig) { c.Version = "v1.30.8+k3s1" }), nodes("cp"), "v1.32.1+k3s1", st)
		}, "one minor version"},
		{"upgrade bad batch", func() (Plan, error) {
			return k3s.BuildUpgrade(cfg, nodes("cp"), "v1.32.1+k3s1", clustertypes.RolloutStrategy{})
		}, "batch_size"},
		{"restore local not on init server", func() (Plan, error) {
			return k3s.BuildRestore(nodes("cp", "cp", "w"), RestoreSource{ServerID: sid(2), Storage: StorageLocal, Snapshot: "snap"})
		}, "only be restored on the init server cp-1"},
		{"restore local foreign server", func() (Plan, error) {
			return k3s.BuildRestore(nodes("cp", "w"), RestoreSource{ServerID: sid(9), Storage: StorageLocal, Snapshot: "snap"})
		}, "no node of this cluster"},
		{"restore bad name", func() (Plan, error) {
			return k3s.BuildRestore(nodes("cp"), RestoreSource{ServerID: sid(1), Storage: StorageLocal, Snapshot: "../etc/shadow"})
		}, "invalid restore parameters"},
		{"restore s3 without target", func() (Plan, error) {
			return k3s.BuildRestore(nodes("cp"), RestoreSource{Storage: StorageS3, Snapshot: "snap"})
		}, "s3 target required"},
		{"backup bad name", func() (Plan, error) {
			return k3s.BuildBackup(nodes("cp"), SnapshotParams{Name: "Bad Name", Storage: StorageLocal})
		}, "invalid snapshot parameters"},
		{"backup no control plane", func() (Plan, error) {
			return k3s.BuildBackup(nodes("w"), SnapshotParams{Name: "x", Storage: StorageLocal})
		}, "no control-plane"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := tt.build()
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestNormalizeConfig(t *testing.T) {
	versions := testOptions().Versions
	tests := []struct {
		name string
		dist Distribution
		cfg  string
		want string // substring of the error, or "" for success
		chk  func(t *testing.T, c ClusterConfig)
	}{
		{"defaults k3s", K3s(), `{"version":"v1.31.4+k3s1"}`, "", func(t *testing.T, c ClusterConfig) {
			if c.CNI != "flannel" || c.Ingress != "traefik" || c.StorageClass != "local-path" || c.AgentMode != "full" ||
				c.ClusterCIDR != DefaultClusterCIDR || c.ServiceCIDR != DefaultServiceCIDR || !*c.SecretsEncryption {
				t.Fatalf("defaults: %+v", c)
			}
		}},
		{"defaults rke2", RKE2(), `{"version":"v1.31.4+rke2r1"}`, "", func(t *testing.T, c ClusterConfig) {
			if c.CNI != "canal" || c.Ingress != "ingress-nginx" || c.StorageClass != "none" {
				t.Fatalf("defaults: %+v", c)
			}
		}},
		{"sans normalized", K3s(), `{"version":"v1.31.4+k3s1","tls_sans":["API.Example.org","10.0.0.1","api.example.org"],"server_url":"https://API.example.org:6443/"}`, "",
			func(t *testing.T, c ClusterConfig) {
				if !reflect.DeepEqual(c.TLSSANs, []string{"api.example.org", "10.0.0.1"}) || c.ServerURL != "https://api.example.org:6443" {
					t.Fatalf("got %v %s", c.TLSSANs, c.ServerURL)
				}
			}},
		{"ipv6 server url", K3s(), `{"version":"v1.31.4+k3s1","server_url":"https://[fd00::1]:6443"}`, "", func(t *testing.T, c ClusterConfig) {
			if c.ServerURL != "https://[fd00::1]:6443" {
				t.Fatal(c.ServerURL)
			}
		}},
		{"missing version", K3s(), `{}`, "invalid k3s version", nil},
		{"empty", K3s(), ``, "required", nil},
		{"unknown field", K3s(), `{"version":"v1.31.4+k3s1","extra":1}`, "unknown field", nil},
		{"version not allowed", K3s(), `{"version":"v1.29.1+k3s1"}`, "not allowed", nil},
		{"rke2 version on k3s", K3s(), `{"version":"v1.31.4+rke2r1"}`, "invalid k3s version", nil},
		{"bad cni", K3s(), `{"version":"v1.31.4+k3s1","cni":"cilium"}`, "cni must be one of", nil},
		{"bad ingress", RKE2(), `{"version":"v1.31.4+rke2r1","ingress":"traefik"}`, "ingress must be one of", nil},
		{"overlap", K3s(), `{"version":"v1.31.4+k3s1","cluster_cidr":"10.0.0.0/16","service_cidr":"10.0.128.0/20"}`, "overlap", nil},
		{"host bits", K3s(), `{"version":"v1.31.4+k3s1","cluster_cidr":"10.42.0.1/16"}`, "host bits", nil},
		{"tiny pod net", K3s(), `{"version":"v1.31.4+k3s1","cluster_cidr":"10.42.0.0/24"}`, "prefix length", nil},
		{"dns outside", K3s(), `{"version":"v1.31.4+k3s1","cluster_dns":"10.44.0.10"}`, "inside service_cidr", nil},
		{"dns ok", K3s(), `{"version":"v1.31.4+k3s1","cluster_dns":"10.43.0.10"}`, "", nil},
		{"san injection", K3s(), `{"version":"v1.31.4+k3s1","tls_sans":["a.example.org --disable-agent"]}`, "invalid host", nil},
		{"san flag", K3s(), `{"version":"v1.31.4+k3s1","tls_sans":["--token=x"]}`, "invalid host", nil},
		{"url http", K3s(), `{"version":"v1.31.4+k3s1","server_url":"http://a.example.org:6443"}`, "https", nil},
		{"url no port", K3s(), `{"version":"v1.31.4+k3s1","server_url":"https://a.example.org"}`, "port", nil},
		{"url creds", K3s(), `{"version":"v1.31.4+k3s1","server_url":"https://u:p@a.example.org:6443"}`, "https", nil},
		{"bad agent mode", K3s(), `{"version":"v1.31.4+k3s1","agent_mode":"admin"}`, "agent_mode", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, out, err := tt.dist.ValidateConfig(json.RawMessage(tt.cfg), versions)
			if tt.want != "" {
				if err == nil || !strings.Contains(err.Error(), tt.want) {
					t.Fatalf("err = %v, want %q", err, tt.want)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			// Normalizing again is stable.
			c2, out2, err := tt.dist.ValidateConfig(out, versions)
			if err != nil || string(out2) != string(out) || !reflect.DeepEqual(c, c2) {
				t.Fatalf("not idempotent: %s vs %s (%v)", out, out2, err)
			}
			if tt.chk != nil {
				tt.chk(t, c)
			}
		})
	}
}

// TestSchemaMatchesConfig keeps the embedded JSON schemas in sync with
// ClusterConfig and the distribution enums.
func TestSchemaMatchesConfig(t *testing.T) {
	var fields []string
	rt := reflect.TypeOf(ClusterConfig{})
	for i := range rt.NumField() {
		fields = append(fields, strings.Split(rt.Field(i).Tag.Get("json"), ",")[0])
	}
	sort.Strings(fields)
	for _, d := range []Distribution{K3s(), RKE2()} {
		var s struct {
			AdditionalProperties bool `json:"additionalProperties"`
			Properties           map[string]struct {
				Enum    []string `json:"enum"`
				Default any      `json:"default"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(d.Schema(), &s); err != nil {
			t.Fatalf("%s schema: %v", d.Name, err)
		}
		var props []string
		for k := range s.Properties {
			props = append(props, k)
		}
		sort.Strings(props)
		if !reflect.DeepEqual(props, fields) || s.AdditionalProperties {
			t.Fatalf("%s schema properties %v, config fields %v", d.Name, props, fields)
		}
		for prop, enum := range map[string][]string{"cni": d.CNIs, "ingress": d.Ingresses, "storage_class": d.StorageClasses} {
			if !reflect.DeepEqual(s.Properties[prop].Enum, enum) || s.Properties[prop].Default != enum[0] {
				t.Fatalf("%s schema %s: %v (default %v), want %v", d.Name, prop, s.Properties[prop].Enum, s.Properties[prop].Default, enum)
			}
		}
	}
}

func TestVersions(t *testing.T) {
	d := K3s()
	a, _ := d.ParseVersion("v1.31.4+k3s1")
	b, _ := d.ParseVersion("v1.31.4+k3s2")
	a2, _ := d.ParseVersion("v1.31.4+k3s1")
	c, _ := d.ParseVersion("v1.31.10+k3s1")
	if a.Compare(b) != -1 || b.Compare(c) != -1 || c.Compare(a) != 1 || a.Compare(a2) != 0 {
		t.Fatal("compare")
	}
	for _, bad := range []string{"1.31.4+k3s1", "v1.31+k3s1", "v2.0.0+k3s1", "v1.31.4", "v1.31.4+k3s1; rm -rf /", "v1.31.4+rke2r1"} {
		if _, err := d.ParseVersion(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestLocations(t *testing.T) {
	id := sid(7)
	s3 := &S3Target{Endpoint: "minio.internal:9000", Bucket: "etcd", Region: "us-east-1", Folder: "prod/a"}
	tests := []struct {
		storage string
		s3      *S3Target
		name    string
		loc     string
	}{
		{StorageLocal, nil, "manual-cp-1-1733500000", "local://" + id.String() + "/manual-cp-1-1733500000"},
		{StorageS3, s3, "etcd-snapshot-cp-1-1733", "s3://minio.internal:9000/etcd/prod/a/etcd-snapshot-cp-1-1733?region=us-east-1"},
		{StorageS3, &S3Target{Endpoint: "s3.example.org", Bucket: "etcd"}, "snap-1", "s3://s3.example.org/etcd/snap-1"},
	}
	for _, tt := range tests {
		loc := SnapshotLocation(tt.storage, id, tt.s3, tt.name)
		if loc != tt.loc {
			t.Fatalf("location %q, want %q", loc, tt.loc)
		}
		src, err := ParseSnapshotLocation(loc)
		if err != nil {
			t.Fatal(err)
		}
		if src.Storage != tt.storage || src.Snapshot != tt.name {
			t.Fatalf("parsed %+v", src)
		}
		if tt.storage == StorageS3 && (*src.S3 != *tt.s3) {
			t.Fatalf("s3 %+v, want %+v", *src.S3, *tt.s3)
		}
		if tt.storage == StorageLocal && src.ServerID != id {
			t.Fatal("server id")
		}
	}
	for _, bad := range []string{"", "file:///etc/passwd", "local://x/y", "local://" + id.String() + "/../../etc/shadow",
		"local://" + id.String() + "/a/b", "s3://bad_host/b/x", "s3://h.example.org/B/x", "s3://h.example.org/bucket/"} {
		if _, err := ParseSnapshotLocation(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestOpValidate(t *testing.T) {
	ok := NodeOp{Kind: OpInstall, Distribution: TypeK3s, Version: "v1.31.4+k3s1", Role: RoleWorker, NodeName: "w-1", JoinServerID: sid(1).String()}
	tests := []struct {
		name string
		mut  func(*NodeOp)
		want bool
	}{
		{"ok", func(*NodeOp) {}, true},
		{"fixed url", func(o *NodeOp) { o.JoinServerID, o.ServerURL = "", "https://k8s.example.org:6443" }, true},
		{"join without address", func(o *NodeOp) { o.JoinServerID = "" }, false},
		{"bad join server", func(o *NodeOp) { o.JoinServerID = "x" }, false},
		{"bad distribution", func(o *NodeOp) { o.Distribution = "kubeadm" }, false},
		{"bad node name", func(o *NodeOp) { o.NodeName = "W_1" }, false},
		{"bad role", func(o *NodeOp) { o.Role = "etcd" }, false},
		{"init worker", func(o *NodeOp) { o.ClusterInit = true }, false},
		{"cp without config", func(o *NodeOp) { o.Role = RoleControlPlane }, false},
		{"worker with config", func(o *NodeOp) { o.Install = &InstallConfig{} }, false},
		{"bad cron", func(o *NodeOp) {
			o.Role, o.Install = RoleControlPlane, &InstallConfig{Etcd: &EtcdConfig{Schedule: "@daily; reboot"}}
		}, false},
		{"bad server url", func(o *NodeOp) { o.ServerURL = "https://x.example.org:6443/path" }, false},
		{"unknown kind", func(o *NodeOp) { o.Kind = "exec" }, false},
		{"s3 without target", func(o *NodeOp) {
			o.Kind, o.Snapshot = OpEtcdSnapshot, &SnapshotParams{Name: "x", Storage: StorageS3}
		}, false},
		{"s3 bad bucket", func(o *NodeOp) {
			o.Kind, o.Snapshot = OpEtcdSnapshot, &SnapshotParams{Name: "x", Storage: StorageS3, S3: &S3Target{Endpoint: "s3.example.org", Bucket: "A"}}
		}, false},
		{"preflight bad port", func(o *NodeOp) { o.Kind, o.Ports = OpPreflight, []Port{{From: 70000, Protocol: "tcp"}} }, false},
		{"preflight wide range", func(o *NodeOp) { o.Kind, o.Ports = OpPreflight, []Port{{From: 1000, To: 2000, Protocol: "tcp"}} }, false},
		{"preflight bad proto", func(o *NodeOp) { o.Kind, o.Ports = OpPreflight, []Port{{From: 22, Protocol: "sctp"}} }, false},
	}
	for _, tt := range tests {
		o := ok
		tt.mut(&o)
		if err := o.Validate(); (err == nil) != tt.want {
			t.Errorf("%s: err = %v", tt.name, err)
		}
	}

	creds := &S3Target{Endpoint: "s3.example.org", Bucket: "etcd", AccessKey: "AK", SecretKey: "SK"}
	rt := []struct {
		name string
		op   NodeOp
		want bool
	}{
		{"join with token", NodeOp{Kind: OpInstall, Role: RoleWorker, ServerURL: "https://a:6443", Token: "K10abc::server:0123456789abcdef"}, true},
		{"join without token", NodeOp{Kind: OpInstall, Role: RoleWorker, ServerURL: "https://a:6443"}, false},
		{"join without url", NodeOp{Kind: OpInstall, Role: RoleWorker, Token: "0123456789abcdef0"}, false},
		{"init needs nothing", NodeOp{Kind: OpInstall, Role: RoleControlPlane, ClusterInit: true}, true},
		{"token with shell", NodeOp{Kind: OpInstall, ServerURL: "https://a:6443", Token: "0123456789abcdef0;reboot"}, false},
		{"manifest", NodeOp{Kind: OpApplyBootstrapManifest, Manifest: []byte("apiVersion: v1")}, true},
		{"no manifest", NodeOp{Kind: OpApplyBootstrapManifest}, false},
		{"s3 creds missing", NodeOp{Kind: OpEtcdSnapshot, Snapshot: &SnapshotParams{S3: &S3Target{}}}, false},
		{"s3 creds", NodeOp{Kind: OpEtcdSnapshot, Snapshot: &SnapshotParams{S3: creds}}, true},
		{"install etcd s3 creds missing", NodeOp{Kind: OpInstall, ClusterInit: true, Install: &InstallConfig{Etcd: &EtcdConfig{S3: &S3Target{}}}}, false},
	}
	for _, tt := range rt {
		if err := tt.op.ValidateRuntime(); (err == nil) != tt.want {
			t.Errorf("runtime %s: err = %v", tt.name, err)
		}
	}
}

func member(n int, name, role string, f func(*clustertypes.ServerFacts)) clustertypes.Member {
	facts := clustertypes.ServerFacts{Name: name, OS: "ubuntu", Arch: "x86_64", CPUCount: 4, MemoryBytes: 8 << 30, Online: true}
	if f != nil {
		f(&facts)
	}
	return clustertypes.Member{ServerID: sid(n).String(), Role: role, Facts: facts}
}

type fakeMemberships map[uuid.UUID]uuid.UUID

func (f fakeMemberships) ServerMemberships(context.Context, []uuid.UUID) (map[uuid.UUID]uuid.UUID, error) {
	return f, nil
}

func TestPreflightAggregation(t *testing.T) {
	ag := &fakeAgent{connected: map[uuid.UUID]bool{sid(1): true, sid(2): true, sid(3): true, sid(5): true}}
	ag.answer = func(id uuid.UUID, op NodeOp) (OpResult, error) {
		if op.Kind != OpPreflight || op.Version != "v1.31.4+k3s1" || len(op.Ports) == 0 {
			return OpResult{}, fmt.Errorf("unexpected op %+v", op)
		}
		switch id {
		case sid(2):
			return OpResult{Preflight: []PreflightItem{{Name: "ports", Status: CheckStatusFailed, Message: "6443/tcp in use by nginx"},
				{Name: "swap", Status: CheckStatusWarning, Message: "swap enabled"}, {Name: "fancy_new\x00check", Status: "bogus", Message: "x"}}}, nil
		case sid(3):
			return OpResult{}, errors.New("rejected by local policy: kubernetes disabled")
		case sid(5):
			return OpResult{}, nil
		}
		return OpResult{Preflight: []PreflightItem{{Name: "ports", Status: CheckStatusOK}, {Name: "time_sync", Status: CheckStatusOK}}}, nil
	}
	p, err := New(K3s(), optsFor(K3s()), Deps{Agent: ag, Memberships: fakeMemberships{sid(6): uuid.New()}})
	if err != nil {
		t.Fatal(err)
	}
	members := []clustertypes.Member{
		member(1, "cp-1", RoleControlPlane, nil),
		member(2, "cp-2", RoleControlPlane, nil),
		member(3, "w-1", RoleWorker, func(f *clustertypes.ServerFacts) { f.InMaintenance = true }),
		member(4, "w-2", RoleWorker, func(f *clustertypes.ServerFacts) { f.Online = false }),
		member(5, "w-3", RoleWorker, func(f *clustertypes.ServerFacts) { f.OS, f.Arch, f.CPUCount = "gentoo", "riscv64", 0 }),
		member(6, "w-4", RoleWorker, nil),
	}
	spec := clustertypes.Spec{Name: "prod", Type: TypeK3s, Config: json.RawMessage(`{"version":"v1.31.4+k3s1"}`)}
	rep, err := p.Preflight(context.Background(), spec, members)
	if err != nil {
		t.Fatal(err)
	}
	type key struct{ server, name string }
	got := map[key]clustertypes.PreflightCheck{}
	for _, c := range rep.Checks {
		got[key{short(c.ServerID), c.Name}] = c
	}
	want := []struct {
		server, name string
		ok, blocking bool
	}{
		{"-", CheckControlPlaneCount, true, true},
		{"-", CheckEtcdQuorum, false, false}, // 2 servers
		{"-", CheckClusterSize, true, true},
		{"1", CheckAgentOnline, true, true},
		{"1", "agent.ports", true, false},
		{"1", CheckMembership, true, true},
		{"2", "agent.ports", false, true},
		{"2", "agent.swap", false, false},
		{"2", "agent.fancy_newcheck", false, true}, // unknown status: blocking, name sanitized
		{"3", CheckMaintenance, false, false},
		{"3", CheckAgentPreflight, false, true},
		{"4", CheckAgentOnline, false, true},
		{"5", CheckOS, false, true},
		{"5", CheckArch, false, true},
		{"5", CheckResources, false, false}, // worker: warning only
		{"5", CheckAgentPreflight, false, true},
		{"6", CheckMembership, false, true},
		{"6", CheckAgentOnline, false, true},
		{"1", CheckArch, true, true}, // x86_64 -> amd64
	}
	for _, w := range want {
		c, ok := got[key{w.server, w.name}]
		if !ok {
			t.Errorf("missing check %s/%s", w.server, w.name)
			continue
		}
		if c.OK != w.ok || c.Blocking != w.blocking {
			t.Errorf("check %s/%s: ok=%v blocking=%v, want %v/%v (%s)", w.server, w.name, c.OK, c.Blocking, w.ok, w.blocking, c.Message)
		}
	}
	if _, ok := got[key{"4", "agent.ports"}]; ok {
		t.Error("offline server must not be asked")
	}
	if rep.OK() {
		t.Fatal("report must be blocked")
	}

	// A clean single node passes.
	ag2 := &fakeAgent{connected: map[uuid.UUID]bool{sid(1): true}, answer: func(uuid.UUID, NodeOp) (OpResult, error) {
		return OpResult{Preflight: []PreflightItem{{Name: "ports", Status: CheckStatusOK}}}, nil
	}}
	p2 := newProvider(t, K3s(), ag2)
	rep, err = p2.Preflight(context.Background(), spec, members[:1])
	if err != nil || !rep.OK() {
		t.Fatalf("clean preflight: %v %+v", err, rep)
	}
	// Invalid input is an error.
	for _, bad := range [][]clustertypes.Member{
		{member(1, "CP_1", RoleControlPlane, nil)},
		{member(1, "cp-1", "etcd", nil)},
		{member(1, "cp-1", RoleControlPlane, nil), member(1, "cp-2", RoleWorker, nil)},
		{member(1, "cp-1", RoleControlPlane, nil), member(2, "CP-1", RoleWorker, nil)},
	} {
		if _, err := p2.Preflight(context.Background(), spec, bad); err == nil {
			t.Errorf("members %+v accepted", bad)
		}
	}
	if _, err := p2.Preflight(context.Background(), clustertypes.Spec{Type: TypeRKE2, Config: spec.Config}, members[:1]); err == nil {
		t.Error("wrong type accepted")
	}
}

func TestStatus(t *testing.T) {
	cluster := clustertypes.Cluster{Type: TypeK3s, Config: json.RawMessage(`{"version":"v1.29.0+k3s1"}`), Members: []clustertypes.Member{
		member(1, "cp-1", RoleControlPlane, nil), member(2, "cp-2", RoleControlPlane, nil), member(3, "w-1", RoleWorker, nil)}}
	up := &LocalStatus{Installed: true, UnitState: "active", APIReady: true}
	workerUp := &LocalStatus{Installed: true, UnitState: "active"}
	tests := []struct {
		name      string
		connected []int
		status    map[int]*LocalStatus
		errs      map[int]error
		want      clustertypes.State
		healthy   []bool
	}{
		{"healthy", []int{1, 2, 3}, map[int]*LocalStatus{1: up, 2: up, 3: workerUp}, nil, clustertypes.StateHealthy, []bool{true, true, true}},
		{"api not ready", []int{1, 2, 3}, map[int]*LocalStatus{1: up, 2: workerUp, 3: workerUp}, nil, clustertypes.StateDegraded, []bool{true, false, true}},
		{"worker failed unit", []int{1, 2, 3}, map[int]*LocalStatus{1: up, 2: up, 3: {Installed: true, UnitState: "failed"}}, nil, clustertypes.StateDegraded, []bool{true, true, false}},
		{"worker offline", []int{1, 2}, map[int]*LocalStatus{1: up, 2: up}, nil, clustertypes.StateDegraded, []bool{true, true, false}},
		{"not installed", []int{1, 2, 3}, map[int]*LocalStatus{1: up, 2: {}, 3: workerUp}, nil, clustertypes.StateDegraded, []bool{true, false, true}},
		{"no cp ready", []int{1, 2, 3}, map[int]*LocalStatus{1: workerUp, 3: workerUp}, map[int]error{2: errors.New("timeout")}, clustertypes.StateCritical, []bool{false, false, true}},
		{"unreachable", nil, nil, nil, clustertypes.StateCritical, []bool{false, false, false}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ag := &fakeAgent{connected: map[uuid.UUID]bool{}}
			idx := map[uuid.UUID]int{}
			for _, c := range tt.connected {
				ag.connected[sid(c)] = true
			}
			for i := 1; i <= 3; i++ {
				idx[sid(i)] = i
			}
			ag.answer = func(id uuid.UUID, op NodeOp) (OpResult, error) {
				if op.Kind != OpNodeStatus {
					return OpResult{}, fmt.Errorf("op %s", op.Kind)
				}
				return OpResult{Status: tt.status[idx[id]]}, tt.errs[idx[id]]
			}
			st, err := newProvider(t, K3s(), ag).Status(context.Background(), cluster)
			if err != nil {
				t.Fatal(err)
			}
			if st.State != tt.want || len(st.Members) != 3 {
				t.Fatalf("state %s (%v), want %s", st.State, st.Reasons, tt.want)
			}
			for i, m := range st.Members {
				if m.Healthy != tt.healthy[i] {
					t.Errorf("member %d healthy=%v (%v)", i+1, m.Healthy, m.Reasons)
				}
			}
		})
	}
	st, err := newProvider(t, K3s(), nil).Status(context.Background(), clustertypes.Cluster{Type: TypeK3s})
	if err != nil || st.State != clustertypes.StateEmpty {
		t.Fatalf("empty: %v %v", st, err)
	}
}

func TestRegistryAndInterface(t *testing.T) {
	r, err := clustertypes.NewRegistry(clustertypes.Generic{})
	if err != nil {
		t.Fatal(err)
	}
	ag := &fakeAgent{connected: map[uuid.UUID]bool{sid(1): true}}
	opts := optsFor(K3s())
	pk, pr, err := Register(r, opts, optsFor(RKE2()), Deps{Agent: ag})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := r.Get(TypeK3s); got != pk {
		t.Fatal("k3s not registered")
	}
	if got, _ := r.Get(TypeRKE2); got != pr {
		t.Fatal("rke2 not registered")
	}
	if _, _, err := Register(r, opts, optsFor(RKE2()), Deps{Agent: ag}); err == nil {
		t.Fatal("double registration accepted")
	}
	caps := pk.Capabilities().List()
	if !slices.Contains(caps, "restore") || slices.Contains(caps, "shared_members") {
		t.Fatalf("caps %v", caps)
	}
	bad := opts
	bad.Versions = []string{"v1.31.4+rke2r1"}
	if _, err := New(K3s(), bad, Deps{Agent: ag}); err == nil {
		t.Fatal("rke2 version accepted for k3s")
	}
	bad = opts
	bad.ArtifactMirrorURL = "http://mirror"
	if _, err := New(K3s(), bad, Deps{Agent: ag}); err == nil {
		t.Fatal("http mirror accepted")
	}

	// Interface methods convert plans; destructive flags are kept.
	ctx := context.Background()
	c := clustertypes.Cluster{Type: TypeK3s, Config: json.RawMessage(`{"version":"v1.31.4+k3s1"}`), Members: []clustertypes.Member{
		member(1, "cp-1", RoleControlPlane, nil), member(2, "w-1", RoleWorker, nil)}}
	spec := clustertypes.Spec{Type: TypeK3s, Config: c.Config}
	cp, err := pk.PlanCreate(ctx, spec, c.Members)
	if err != nil || cp.Destructive || len(cp.Steps) == 0 || cp.Steps[0].Target.Kind != clustertypes.TargetServer {
		t.Fatalf("create: %v %+v", err, cp)
	}
	rm, err := pk.PlanRemove(ctx, c, []clustertypes.Member{{ServerID: sid(2).String()}})
	if err != nil || !rm.Destructive {
		t.Fatalf("remove: %v %+v", err, rm)
	}
	rs, err := pk.PlanRestore(ctx, c, clustertypes.BackupRef{Location: "local://" + sid(1).String() + "/manual-cp-1-1733500000"})
	if err != nil || !rs.Destructive {
		t.Fatalf("restore: %v %+v", err, rs)
	}
	bk, err := pk.PlanBackup(ctx, c, clustertypes.BackupTarget{Kind: StorageS3, Location: "s3://s3.example.org/etcd/prod"})
	if err != nil || bk.Destructive || len(bk.Steps) != 1 {
		t.Fatalf("backup: %v %+v", err, bk)
	}
	up, err := pk.PlanUpgrade(ctx, c, "v1.32.1+k3s1", clustertypes.RolloutStrategy{BatchSize: 1})
	if err != nil || up.Destructive {
		t.Fatalf("upgrade: %v", err)
	}
	var waits int
	for _, s := range up.Steps {
		if s.K8sOp != nil && s.K8sOp.Op == "wait-node-ready" {
			waits++
		}
	}
	if waits != 2 { // one per node
		t.Fatalf("upgrade health checks %d", waits)
	}
	jn, err := pk.PlanJoin(ctx, c, []clustertypes.Member{member(3, "w-2", RoleWorker, nil)})
	if err != nil || len(jn.Steps) == 0 {
		t.Fatalf("join: %v", err)
	}
	// An existing cluster may run a version that is no longer offered.
	old := c
	old.Config = json.RawMessage(`{"version":"v1.29.0+k3s1"}`)
	if _, err := pk.PlanBackup(ctx, old, clustertypes.BackupTarget{Kind: StorageLocal}); err != nil {
		t.Fatalf("old version: %v", err)
	}
	if _, err := pk.PlanCreate(ctx, clustertypes.Spec{Type: TypeK3s, Config: old.Config}, c.Members); err == nil {
		t.Fatal("create with a version that is not offered accepted")
	}
	if _, err := pk.ValidateConfig(json.RawMessage(`{"version":"v1.31.4+k3s1"}`)); err != nil {
		t.Fatal(err)
	}
}

func TestPrimaryPrefersConnected(t *testing.T) {
	ag := &fakeAgent{connected: map[uuid.UUID]bool{sid(2): true}}
	p := newProvider(t, K3s(), ag)
	ns := p.preferConnected(nodes("cp", "cp", "w"))
	if ns[0].ServerID != sid(2) || ns[1].ServerID != sid(1) || ns[2].ServerID != sid(3) {
		t.Fatalf("order %v", ns)
	}
}
