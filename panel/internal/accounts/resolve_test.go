package accounts

import (
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
)

func TestResolve(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	past, future := now.Add(-time.Hour), now.Add(time.Hour)
	srv, other := uuid.MustParse("00000000-0000-7000-8000-000000000001"), uuid.MustParse("00000000-0000-7000-8000-000000000002")
	c1, c2, c3 := uuid.MustParse("00000000-0000-7000-8000-0000000000c1"), uuid.MustParse("00000000-0000-7000-8000-0000000000c2"), uuid.MustParse("00000000-0000-7000-8000-0000000000c3")
	key := func(fp string, exp *time.Time) Key {
		return Key{ID: uuid.NewSHA1(uuid.Nil, []byte(fp)), Name: "k-" + fp, Type: "ssh-ed25519", PublicKey: "ssh-ed25519 " + fp, Fingerprint: fp, Comment: "c", ExpiresAt: exp}
	}
	kA, kB, kC := key("A", nil), key("B", &future), key("C", &past)
	inl := func(user, fp string) InlineKey {
		return InlineKey{UnixUser: user, Key: Key{Type: "ssh-ed25519", PublicKey: "ssh-ed25519 " + fp, Fingerprint: fp}}
	}

	type want map[string][]string // user -> fingerprints
	tests := []struct {
		name     string
		clusters []uuid.UUID
		as       []Assignment
		inline   []InlineKey
		want     want
		sources  map[string][]Source // "user/fp" -> sources
	}{
		{name: "nothing", want: want{}},
		{
			name: "server assignment",
			as:   []Assignment{{TargetServer, srv, "deploy", kA}},
			want: want{"deploy": {"A"}},
		},
		{
			name: "assignment to another server ignored",
			as:   []Assignment{{TargetServer, other, "deploy", kA}},
			want: want{},
		},
		{
			name:     "cluster assignment only for member clusters",
			clusters: []uuid.UUID{c1, c2},
			as: []Assignment{
				{TargetCluster, c1, "deploy", kA},
				{TargetCluster, c3, "deploy", kB},
			},
			want:    want{"deploy": {"A"}},
			sources: map[string][]Source{"deploy/A": {SourceCluster}},
		},
		{
			name:     "union of server, clusters and inline, deduplicated",
			clusters: []uuid.UUID{c1, c2},
			as: []Assignment{
				{TargetServer, srv, "deploy", kA},
				{TargetCluster, c1, "deploy", kA},
				{TargetCluster, c2, "deploy", kA},
				{TargetCluster, c2, "deploy", kB},
				{TargetCluster, c1, "root", kB},
			},
			inline:  []InlineKey{inl("deploy", "A"), inl("deploy", "Z")},
			want:    want{"deploy": {"A", "B", "Z"}, "root": {"B"}},
			sources: map[string][]Source{"deploy/A": {SourceServer, SourceCluster, SourceInline}, "deploy/Z": {SourceInline}, "root/B": {SourceCluster}},
		},
		{
			name:     "expired keys excluded everywhere",
			clusters: []uuid.UUID{c1},
			as: []Assignment{
				{TargetServer, srv, "deploy", kC},
				{TargetCluster, c1, "deploy", kC},
				{TargetCluster, c1, "ops", kC},
				{TargetServer, srv, "deploy", kB},
			},
			want: want{"deploy": {"B"}},
		},
		{
			name: "expiry exactly now counts as expired",
			as:   []Assignment{{TargetServer, srv, "deploy", key("N", &now)}},
			want: want{},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := Resolve(srv, tc.clusters, tc.as, tc.inline, now)
			gotFP := want{}
			for u, keys := range got {
				gotFP[u] = Fingerprints(keys)
				for _, k := range keys {
					if exp, ok := tc.sources[u+"/"+k.Fingerprint]; ok && !reflect.DeepEqual(k.Sources, exp) {
						t.Errorf("%s/%s sources = %v, want %v", u, k.Fingerprint, k.Sources, exp)
					}
				}
			}
			if !reflect.DeepEqual(gotFP, tc.want) {
				t.Fatalf("got %v, want %v", gotFP, tc.want)
			}
		})
	}
}

func TestResolveClusterIDsAndLibraryPreferred(t *testing.T) {
	now := time.Now()
	srv := uuid.New()
	c1, c2 := uuid.New(), uuid.New()
	lib := Key{ID: uuid.New(), Name: "lib", Type: "ssh-ed25519", PublicKey: "ssh-ed25519 X", Fingerprint: "X", Comment: "library"}
	got := Resolve(srv, []uuid.UUID{c1, c2},
		[]Assignment{{TargetCluster, c2, "u", lib}, {TargetCluster, c1, "u", lib}},
		[]InlineKey{{UnixUser: "u", Key: Key{Type: "ssh-ed25519", PublicKey: "ssh-ed25519 X", Fingerprint: "X", Comment: "inline"}}}, now)
	k := got["u"][0]
	if k.ID != lib.ID || k.Comment != "library" {
		t.Fatalf("library entry not preferred: %+v", k)
	}
	if len(k.ClusterIDs) != 2 {
		t.Fatalf("cluster ids %v", k.ClusterIDs)
	}
	if l := Lines(got["u"]); len(l) != 1 || l[0] != "ssh-ed25519 X library" {
		t.Fatalf("lines %v", l)
	}
}

func TestGroupTargets(t *testing.T) {
	s1 := uuid.MustParse("00000000-0000-7000-8000-000000000001")
	c1 := uuid.MustParse("00000000-0000-7000-8000-0000000000c1")
	rows := []sqlc.ListSSHKeyAssignmentTargetsRow{
		{TargetKind: TargetServer, TargetID: s1, UnixUser: "root"},
		{TargetKind: TargetCluster, TargetID: c1, UnixUser: "deploy"},
		{TargetKind: TargetServer, TargetID: s1, UnixUser: "deploy"},
		{TargetKind: TargetServer, TargetID: s1, UnixUser: "deploy"},
	}
	got := GroupTargets(rows, "r")
	want := []SyncPayload{
		{TargetKind: TargetCluster, TargetID: c1, UnixUsers: []string{"deploy"}, Reason: "r"},
		{TargetKind: TargetServer, TargetID: s1, UnixUsers: []string{"deploy", "root"}, Reason: "r"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
	if GroupTargets(nil, "r") != nil {
		t.Fatal("expected nil for no rows")
	}
}

func TestSyncPayloadValidate(t *testing.T) {
	id := uuid.New()
	tests := []struct {
		name string
		p    SyncPayload
		ok   bool
	}{
		{"server", SyncPayload{TargetKind: TargetServer, TargetID: id}, true},
		{"cluster with users", SyncPayload{TargetKind: TargetCluster, TargetID: id, UnixUsers: []string{"deploy", "_svc"}}, true},
		{"bad kind", SyncPayload{TargetKind: "k8s", TargetID: id}, false},
		{"nil id", SyncPayload{TargetKind: TargetServer}, false},
		{"bad user", SyncPayload{TargetKind: TargetServer, TargetID: id, UnixUsers: []string{"Root"}}, false},
		{"injection user", SyncPayload{TargetKind: TargetServer, TargetID: id, UnixUsers: []string{"a;rm -rf /"}}, false},
	}
	for _, tc := range tests {
		if err := tc.p.Validate(); (err == nil) != tc.ok {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}
