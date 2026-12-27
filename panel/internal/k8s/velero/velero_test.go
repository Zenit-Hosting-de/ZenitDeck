package velero

import (
	"context"
	"errors"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	fakedisc "k8s.io/client-go/discovery/fake"
	"k8s.io/client-go/dynamic"
	fakedyn "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

type fakeClients struct {
	mu        sync.Mutex
	installed bool
	nilRes    bool
	dyn       *fakedyn.FakeDynamicClient
	users     []Actor
}

func (f *fakeClients) Discovery(uuid.UUID) (discovery.DiscoveryInterface, error) {
	d := &fakedisc.FakeDiscovery{Fake: &k8stesting.Fake{}}
	if f.nilRes {
		d.PrependReactor("get", "resource", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, nil
		})
		return d, nil
	}
	if f.installed {
		d.Resources = []*metav1.APIResourceList{{GroupVersion: GroupVersion, APIResources: []metav1.APIResource{
			{Name: "backups", Namespaced: true, Kind: "Backup"}, {Name: "restores", Namespaced: true, Kind: "Restore"},
		}}}
	}
	return d, nil
}

func (f *fakeClients) ForUser(_ uuid.UUID, a Actor) (dynamic.Interface, error) {
	f.mu.Lock()
	f.users = append(f.users, a)
	f.mu.Unlock()
	return f.dyn, nil
}

func obj(kind, name string, spec, status map[string]any, created time.Time) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{"apiVersion": GroupVersion, "kind": kind,
		"metadata": map[string]any{"name": name, "namespace": "velero"}, "spec": spec}}
	if status != nil {
		u.Object["status"] = status
	}
	u.SetCreationTimestamp(metav1.NewTime(created))
	return u
}

func newFake(installed bool, objs ...runtime.Object) *fakeClients {
	lk := map[schema.GroupVersionResource]string{BackupsGVR: "BackupList", SchedulesGVR: "ScheduleList", RestoresGVR: "RestoreList"}
	return &fakeClients{installed: installed, dyn: fakedyn.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), lk, objs...)}
}

func newSvc(c Clients) *Service {
	cfg := DefaultConfig()
	s := New(cfg, c)
	s.now = func() time.Time { return time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC) }
	return s
}

var user = Actor{Username: "alice", Role: "operator"}

func TestNotInstalled(t *testing.T) {
	s := newSvc(newFake(false))
	b, installed, err := s.ListBackups(context.Background(), uuid.New(), user)
	if err != nil || installed || b != nil {
		t.Fatalf("ListBackups = %v %v %v", b, installed, err)
	}
	if _, err := s.CreateBackup(context.Background(), uuid.New(), user, BackupInput{}); !errors.Is(err, ErrNotInstalled) {
		t.Fatalf("CreateBackup: %v", err)
	}
}

func TestListBackupsAndSchedules(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	old := obj("Backup", "old", map[string]any{"includedNamespaces": []any{"shop"}, "ttl": "720h0m0s"},
		map[string]any{"phase": "Completed", "errors": int64(0), "warnings": int64(2), "completionTimestamp": "2026-12-01T00:05:00Z"}, t0)
	newer := obj("Backup", "newer", map[string]any{}, map[string]any{"phase": "InProgress"}, t0.Add(time.Hour))
	newer.SetLabels(map[string]string{"velero.io/schedule-name": "daily"})
	sched := obj("Schedule", "daily", map[string]any{"schedule": "0 1 * * *", "paused": true,
		"template": map[string]any{"includedNamespaces": []any{"*"}, "ttl": "24h0m0s"}}, map[string]any{"phase": "Enabled", "lastBackup": "2026-12-06T01:00:00Z"}, t0)
	f := newFake(true, old, newer, sched)
	s := newSvc(f)
	list, installed, err := s.ListBackups(context.Background(), uuid.New(), user)
	if err != nil || !installed || len(list) != 2 {
		t.Fatalf("ListBackups = %+v %v %v", list, installed, err)
	}
	if list[0].Name != "newer" || list[0].ScheduleName != "daily" || list[1].Warnings != 2 || list[1].TTL != "720h0m0s" ||
		list[1].CompletedAt.IsZero() || list[1].IncludedNamespaces[0] != "shop" {
		t.Fatalf("backups = %+v", list)
	}
	sc, _, err := s.ListSchedules(context.Background(), uuid.New(), user)
	if err != nil || len(sc) != 1 || !sc[0].Paused || sc[0].Schedule != "0 1 * * *" || sc[0].LastBackupAt.IsZero() || sc[0].IncludedNamespaces[0] != "*" {
		t.Fatalf("schedules = %+v %v", sc, err)
	}
	if len(f.users) == 0 || f.users[0] != user {
		t.Fatalf("not impersonated: %v", f.users)
	}
}

func TestCreateBackupValidation(t *testing.T) {
	tests := []struct {
		name    string
		in      BackupInput
		wantErr bool
	}{
		{"defaults", BackupInput{}, false},
		{"full", BackupInput{Name: "pre-upgrade", IncludedNamespaces: []string{"shop"}, ExcludedNamespaces: []string{"kube-system"}, TTLHours: 48, StorageLocation: "default", SnapshotVolumes: true}, false},
		{"bad name", BackupInput{Name: "Bad_Name"}, true},
		{"bad namespace", BackupInput{IncludedNamespaces: []string{"../x"}}, true},
		{"star excluded", BackupInput{ExcludedNamespaces: []string{"*"}}, true},
		{"ttl", BackupInput{TTLHours: 1 << 20}, true},
		{"location", BackupInput{StorageLocation: "a b"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newSvc(newFake(true))
			b, err := s.CreateBackup(context.Background(), uuid.New(), user, tt.in)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v", err)
			}
			if err != nil {
				return
			}
			if tt.in.Name == "" && b.Name != "zenitdeck-20261207080000" {
				t.Fatalf("name = %s", b.Name)
			}
			if tt.in.TTLHours == 48 && (b.TTL != "48h0m0s" || b.StorageLocation != "default") {
				t.Fatalf("backup = %+v", b)
			}
		})
	}
}

func TestRestore(t *testing.T) {
	bk := obj("Backup", "nightly", map[string]any{}, map[string]any{"phase": "Completed"}, time.Now())
	tests := []struct {
		name    string
		in      RestoreInput
		wantErr error
	}{
		{"ok", RestoreInput{BackupName: "nightly", NamespaceMapping: map[string]string{"shop": "shop-restored"}}, nil},
		{"named", RestoreInput{BackupName: "nightly", RestoreName: "r1", IncludedNamespaces: []string{"shop"}}, nil},
		{"unknown backup", RestoreInput{BackupName: "missing"}, ErrNotFound},
		{"bad mapping", RestoreInput{BackupName: "nightly", NamespaceMapping: map[string]string{"shop": "Shop!"}}, ErrInvalid},
		{"bad backup name", RestoreInput{BackupName: "a/b"}, ErrInvalid},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFake(true, bk.DeepCopy())
			s := newSvc(f)
			r, err := s.Restore(context.Background(), uuid.New(), user, tt.in)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("err = %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if r.BackupName != "nightly" || (tt.in.RestoreName == "" && r.Name != "nightly-restore-20261207080000") {
				t.Fatalf("restore = %+v", r)
			}
			got, err := f.dyn.Resource(RestoresGVR).Namespace("velero").Get(context.Background(), r.Name, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if m, _, _ := unstructured.NestedStringMap(got.Object, "spec", "namespaceMapping"); tt.in.NamespaceMapping != nil && m["shop"] != "shop-restored" {
				t.Fatalf("mapping = %v", m)
			}
		})
	}
}

func TestConfigValidate(t *testing.T) {
	var c Config
	c.ApplyDefaults()
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	c.Namespace = "Velero NS"
	if c.Validate() == nil {
		t.Fatal("invalid namespace accepted")
	}
	c.Namespace = "velero"
	c.MaxItems = 10001
	if c.Validate() == nil {
		t.Fatal("excessive max_items accepted")
	}
	c.MaxItems = 100
	c.RequestTimeoutSeconds = 601
	if c.Validate() == nil {
		t.Fatal("excessive timeout accepted")
	}
}

func TestEdgeCasesAndConcurrency(t *testing.T) {
	var tc TunnelClients
	if _, err := tc.Discovery(uuid.New()); err == nil {
		t.Fatal("nil Factory Discovery must error")
	}
	if _, err := tc.ForUser(uuid.New(), user); err == nil {
		t.Fatal("nil Factory ForUser must error")
	}

	// nil discovery resource list does not panic.
	fc := newFake(false)
	fc.nilRes = true
	if ok, err := newSvc(fc).Installed(context.Background(), uuid.New()); err != nil || ok {
		t.Fatalf("nilRes Installed = (%v, %v)", ok, err)
	}

	// num clamps negative, NaN, Inf, and overflowing values; backupFrom cleans UTF-8/NUL.
	dirty := obj("Backup", "bk\x00\xff", map[string]any{
		"storageLocation":    "loc\x00\xff",
		"includedNamespaces": []any{"ns\x00\xff"},
	}, map[string]any{
		"phase":    "Completed\x00\xff" + strings.Repeat("ä", 300),
		"errors":   int64(math.MaxInt64),
		"warnings": float64(-5),
	}, time.Now())
	dirty.SetLabels(map[string]string{"velero.io/schedule-name": "sched\x00\xff"})
	b := backupFrom(dirty)
	if b.Errors != math.MaxInt32 || b.Warnings != 0 {
		t.Fatalf("num clamping failed: errors=%d warnings=%d", b.Errors, b.Warnings)
	}
	if strings.ContainsRune(b.Name, 0) || strings.ContainsRune(b.Phase, 0) || len(b.Phase) > 512 ||
		strings.ContainsRune(b.StorageLocation, 0) || strings.ContainsRune(b.ScheduleName, 0) ||
		strings.ContainsRune(b.IncludedNamespaces[0], 0) {
		t.Fatalf("dirty fields not cleaned: %+v", b)
	}
	for name, val := range map[string]any{"nan": math.NaN(), "pinf": math.Inf(1), "ninf": math.Inf(-1), "bigf": float64(1e20)} {
		u := &unstructured.Unstructured{Object: map[string]any{"n": val}}
		got := num(u, "n")
		if (name == "pinf" || name == "bigf") && got != math.MaxInt32 {
			t.Errorf("%s: got %d, want MaxInt32", name, got)
		}
		if (name == "nan" || name == "ninf") && got != 0 {
			t.Errorf("%s: got %d, want 0", name, got)
		}
	}

	// Long backup name restore truncation keeps valid DNS-1123 name <= 63 chars.
	longName := strings.Repeat("a", 39) + "-extra-suffix"
	bk := obj("Backup", longName, map[string]any{}, map[string]any{"phase": "Completed"}, time.Now())
	rf := newFake(true, bk)
	rs, err := newSvc(rf).Restore(context.Background(), uuid.New(), user, RestoreInput{BackupName: longName})
	if err != nil {
		t.Fatalf("Restore long name: %v", err)
	}
	if len(rs.Name) > 63 || !dns1123Subdomain.MatchString(rs.Name) {
		t.Fatalf("bad truncated restore name: %q", rs.Name)
	}

	// Concurrent reads against the same Service are race-free.
	f := newFake(true, dirty)
	s := newSvc(f)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if _, _, err := s.ListBackups(context.Background(), uuid.New(), user); err != nil {
					t.Errorf("ListBackups: %v", err)
				}
				if _, _, err := s.ListSchedules(context.Background(), uuid.New(), user); err != nil {
					t.Errorf("ListSchedules: %v", err)
				}
			}
		}()
	}
	wg.Wait()
}
