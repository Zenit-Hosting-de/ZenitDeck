package helm

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/google/uuid"
	"helm.sh/helm/v3/pkg/action"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/kube"
	kubefake "helm.sh/helm/v3/pkg/kube/fake"
	"helm.sh/helm/v3/pkg/release"
	"helm.sh/helm/v3/pkg/storage"
	"helm.sh/helm/v3/pkg/storage/driver"
)

// fakeConfigs returns Helm configurations backed by helm's fake kube client
// and a shared memory storage driver.
type fakeConfigs struct {
	mem   *driver.Memory
	kube  kube.Interface
	err   error
	users []User
}

func newFakeConfigs() *fakeConfigs {
	return &fakeConfigs{mem: driver.NewMemory(), kube: &kubefake.PrintingKubeClient{Out: io.Discard}}
}

func (f *fakeConfigs) For(_ context.Context, _ uuid.UUID, namespace string, user User, log action.DebugLog) (*action.Configuration, error) {
	f.users = append(f.users, user)
	if f.err != nil {
		return nil, f.err
	}
	f.mem.SetNamespace(namespace)
	return &action.Configuration{Releases: storage.Init(f.mem), KubeClient: f.kube,
		Capabilities: chartutil.DefaultCapabilities, Log: log}, nil
}

var (
	testCluster = uuid.MustParse("01890000-0000-7000-8000-0000000000c1")
	testRepo    = uuid.MustParse("01890000-0000-7000-8000-0000000000a1")
	alice       = User{Name: "alice", Role: "operator"}
)

func loaded(t *testing.T, version string) *LoadedChart {
	t.Helper()
	return &LoadedChart{Chart: demoChart(version), RepositoryID: testRepo, Repository: "repo", Name: "demo", Version: version,
		Digest: "sha256:" + strings.Repeat("a", 63) + version[:1]}
}

func mustValues(t *testing.T, y string) Values {
	t.Helper()
	v, err := ParseValues(y, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestReleaseLifecycle(t *testing.T) {
	ctx := context.Background()
	fc := newFakeConfigs()
	r := &Releases{Configs: fc, Config: DefaultConfig()}
	tgt := Target{ClusterID: testCluster, Namespace: "apps", Release: "web"}
	opts, _ := ApplyOptions{}.Normalize(r.Config)
	vals := mustValues(t, "password: s3cret-pw\ngreeting: hi\n")

	// Plan install: two new resources, Secret redacted, notes rendered.
	plan, err := r.PlanInstall(ctx, InstallRequest{Target: tgt}, loaded(t, "1.0.0"), vals, alice)
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, c := range plan.Changes {
		kinds = append(kinds, string(c.Action)+" "+c.Kind)
		if strings.Contains(c.Diff, "s3cret-pw") {
			t.Fatalf("secret value in plan diff:\n%s", c.Diff)
		}
	}
	if strings.Join(kinds, ",") != "create ConfigMap,create Secret" {
		t.Fatalf("changes %v", kinds)
	}
	if strings.Contains(plan.Manifest, "s3cret-pw") || !strings.Contains(plan.Manifest, "greeting: hi") {
		t.Fatalf("plan manifest:\n%s", plan.Manifest)
	}
	if !strings.Contains(plan.Notes, "Installed web") {
		t.Fatalf("notes %q", plan.Notes)
	}
	if rels, _, _ := r.List(ctx, testCluster, "", alice, true); len(rels) != 0 {
		t.Fatal("dry run stored a release")
	}

	// Apply with a wrong digest, other values or another chart: refused.
	applyTests := []struct {
		name   string
		lc     *LoadedChart
		vals   Values
		digest string
	}{
		{"wrong digest", loaded(t, "1.0.0"), vals, strings.Repeat("0", 64)},
		{"other values", loaded(t, "1.0.0"), mustValues(t, "password: other\n"), plan.Digest},
		{"other chart", loaded(t, "2.0.0"), vals, plan.Digest},
	}
	for _, tt := range applyTests {
		t.Run("install refused: "+tt.name, func(t *testing.T) {
			_, err := r.Install(ctx, InstallRequest{Target: tgt}, tt.lc, tt.vals, alice, tt.digest, opts, nil)
			if !errors.Is(err, ErrPlanChanged) {
				t.Fatalf("err %v", err)
			}
		})
	}

	rel, err := r.Install(ctx, InstallRequest{Target: tgt}, loaded(t, "1.0.0"), vals, alice, plan.Digest, opts, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rel.Version != 1 || rel.Info.Status != release.StatusDeployed || rel.Labels[RepositoryLabel] != testRepo.String() {
		t.Fatalf("release %d %s labels %v", rel.Version, rel.Info.Status, rel.Labels)
	}

	// Installing again is a Helm user error at plan time.
	if _, err := r.PlanInstall(ctx, InstallRequest{Target: tgt}, loaded(t, "1.0.0"), vals, alice); err == nil ||
		!strings.Contains(err.Error(), "cannot re-use a name") {
		t.Fatalf("second install plan: %v", err)
	}

	// Plan upgrade: ConfigMap changes, Secret unchanged (same values).
	up1 := mustValues(t, "password: s3cret-pw\ngreeting: servus\n")
	uplan, err := r.PlanUpgrade(ctx, UpgradeRequest{Target: tgt}, loaded(t, "1.0.0"), up1, alice)
	if err != nil {
		t.Fatal(err)
	}
	if len(uplan.Changes) != 1 || uplan.Changes[0].Kind != "ConfigMap" || uplan.Changes[0].Action != ChangeUpdate ||
		uplan.Unchanged != 1 || uplan.Input.CurrentRevision != 1 {
		t.Fatalf("upgrade plan %+v", uplan)
	}
	if !strings.Contains(uplan.Changes[0].Diff, "+  greeting: servus") {
		t.Fatalf("diff:\n%s", uplan.Changes[0].Diff)
	}

	// A concurrent upgrade (revision 2) invalidates the plan.
	other := mustValues(t, "greeting: other\n")
	oplan, err := r.PlanUpgrade(ctx, UpgradeRequest{Target: tgt}, loaded(t, "1.0.0"), other, alice)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Upgrade(ctx, UpgradeRequest{Target: tgt}, loaded(t, "1.0.0"), other, alice, oplan.Digest, opts, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Upgrade(ctx, UpgradeRequest{Target: tgt}, loaded(t, "1.0.0"), up1, alice, uplan.Digest, opts, nil); !errors.Is(err, ErrPlanChanged) {
		t.Fatalf("stale upgrade plan accepted: %v", err)
	}

	// Values of revision 2 are the given ones only (reset, not merged).
	cur, hist, err := r.Get(ctx, tgt, 0, alice)
	if err != nil {
		t.Fatal(err)
	}
	if y, _ := ValuesYAML(cur); cur.Version != 2 || strings.TrimSpace(y) != "greeting: other" {
		t.Fatalf("revision %d values %q", cur.Version, y)
	}
	if len(hist) != 2 || hist[0].Version != 2 || hist[1].Info.Status != release.StatusSuperseded {
		t.Fatalf("history %v", hist)
	}

	// Rollback to 1 creates revision 3 with the values of revision 1.
	if _, err := r.Rollback(ctx, tgt, 9, alice, opts, nil); err == nil {
		t.Fatal("rollback to a missing revision accepted")
	}
	rb, err := r.Rollback(ctx, tgt, 1, alice, opts, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rb.Version != 3 || rb.Config["greeting"] != "hi" {
		t.Fatalf("rollback result %d %v", rb.Version, rb.Config)
	}

	// List: per namespace and all namespaces.
	for _, ns := range []string{"apps", ""} {
		rels, truncated, err := r.List(ctx, testCluster, ns, alice, false)
		if err != nil || truncated || len(rels) != 1 || rels[0].Version != 3 {
			t.Fatalf("list %q: %v %v %d", ns, err, truncated, len(rels))
		}
	}
	if rels, _, _ := r.List(ctx, testCluster, "other", alice, false); len(rels) != 0 {
		t.Fatalf("release listed in another namespace: %v", rels)
	}

	// Uninstall with history kept, then without.
	if _, err := r.Uninstall(ctx, tgt, true, opts.Timeout, alice, nil); err != nil {
		t.Fatal(err)
	}
	if rels, _, _ := r.List(ctx, testCluster, "apps", alice, false); len(rels) != 0 {
		t.Fatalf("uninstalled release listed: %v", rels)
	}
	if rels, _, _ := r.List(ctx, testCluster, "apps", alice, true); len(rels) != 1 || rels[0].Info.Status != release.StatusUninstalled {
		t.Fatalf("kept history not listed: %v", rels)
	}
	if _, err := r.Uninstall(ctx, tgt, false, opts.Timeout, alice, nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.Get(ctx, tgt, 0, alice); !IsNotFound(err) {
		t.Fatalf("get after uninstall: %v", err)
	}

	// Every action impersonated the acting user.
	for _, u := range fc.users {
		if u != alice {
			t.Fatalf("action ran as %+v", u)
		}
	}
}

func TestReleaseValidation(t *testing.T) {
	ctx := context.Background()
	r := &Releases{Configs: newFakeConfigs(), Config: DefaultConfig()}
	vals := mustValues(t, "")
	lib := loaded(t, "1.0.0")
	lib.Chart.Metadata.Type = "library"
	tests := []struct {
		name string
		run  func() error
	}{
		{"bad namespace", func() error {
			_, err := r.PlanInstall(ctx, InstallRequest{Target: Target{ClusterID: testCluster, Namespace: "Bad_NS", Release: "x"}}, loaded(t, "1.0.0"), vals, alice)
			return err
		}},
		{"bad release", func() error {
			_, err := r.PlanInstall(ctx, InstallRequest{Target: Target{ClusterID: testCluster, Namespace: "ns", Release: strings.Repeat("x", 60)}}, loaded(t, "1.0.0"), vals, alice)
			return err
		}},
		{"no cluster", func() error {
			_, err := r.PlanInstall(ctx, InstallRequest{Target: Target{Namespace: "ns", Release: "x"}}, loaded(t, "1.0.0"), vals, alice)
			return err
		}},
		{"library chart", func() error {
			_, err := r.PlanInstall(ctx, InstallRequest{Target: Target{ClusterID: testCluster, Namespace: "ns", Release: "x"}}, lib, vals, alice)
			return err
		}},
		{"rollback revision 0", func() error {
			_, err := r.Rollback(ctx, Target{ClusterID: testCluster, Namespace: "ns", Release: "x"}, 0, alice, ApplyOptions{}, nil)
			return err
		}},
		{"list bad namespace", func() error {
			_, _, err := r.List(ctx, testCluster, "NS!", alice, false)
			return err
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.run(); !errors.Is(err, ErrInvalid) {
				t.Fatalf("err %v, want ErrInvalid", err)
			}
		})
	}
}

func TestReleaseConfigError(t *testing.T) {
	fc := newFakeConfigs()
	fc.err = errors.New("cluster agent not connected")
	r := &Releases{Configs: fc, Config: DefaultConfig()}
	if _, _, err := r.List(context.Background(), testCluster, "", alice, false); err == nil {
		t.Fatal("config error swallowed")
	}
}
