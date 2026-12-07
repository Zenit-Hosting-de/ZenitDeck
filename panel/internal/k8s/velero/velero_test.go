package velero

import (
	"context"
	"errors"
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
	installed bool
	dyn       *fakedyn.FakeDynamicClient
	users     []Actor
}

func (f *fakeClients) Discovery(uuid.UUID) (discovery.DiscoveryInterface, error) {
	d := &fakedisc.FakeDiscovery{Fake: &k8stesting.Fake{}}
	if f.installed {
		d.Resources = []*metav1.APIResourceList{{GroupVersion: GroupVersion, APIResources: []metav1.APIResource{
			{Name: "backups", Namespaced: true, Kind: "Backup"}, {Name: "restores", Namespaced: true, Kind: "Restore"},
		}}}
	}
	return d, nil
}

func (f *fakeClients) ForUser(_ uuid.UUID, a Actor) (dynamic.Interface, error) {
	f.users = append(f.users, a)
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
}
