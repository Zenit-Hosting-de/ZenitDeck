package accounts

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/drift"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// memStore is an in-memory SyncStore.
type memStore struct {
	mu          sync.Mutex
	names       map[uuid.UUID]string
	members     map[uuid.UUID][]uuid.UUID // cluster -> servers
	assignments []Assignment
	inline      map[uuid.UUID][]InlineKey
	state       map[uuid.UUID]map[string][]string
}

func newMemStore() *memStore {
	return &memStore{names: map[uuid.UUID]string{}, members: map[uuid.UUID][]uuid.UUID{}, inline: map[uuid.UUID][]InlineKey{}, state: map[uuid.UUID]map[string][]string{}}
}

func (m *memStore) clustersOf(server uuid.UUID) []uuid.UUID {
	var out []uuid.UUID
	for c, ss := range m.members {
		if slices.Contains(ss, server) {
			out = append(out, c)
		}
	}
	return out
}

func (m *memStore) ListSSHKeyRowsForServer(_ context.Context, server uuid.UUID) ([]sqlc.ListSSHKeyRowsForServerRow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cl := m.clustersOf(server)
	var out []sqlc.ListSSHKeyRowsForServerRow
	for _, a := range m.assignments {
		if (a.TargetKind == TargetServer && a.TargetID == server) || (a.TargetKind == TargetCluster && slices.Contains(cl, a.TargetID)) {
			k := a.Key
			out = append(out, sqlc.ListSSHKeyRowsForServerRow{TargetKind: a.TargetKind, TargetID: a.TargetID, UnixUser: a.UnixUser,
				KeyID: k.ID, KeyName: k.Name, Type: k.Type, PublicKey: k.PublicKey, Fingerprint: k.Fingerprint, Comment: k.Comment, ExpiresAt: k.ExpiresAt})
		}
	}
	return out, nil
}

func (m *memStore) ListSSHClusterIDsOfServer(_ context.Context, server uuid.UUID) ([]uuid.UUID, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.clustersOf(server), nil
}

func (m *memStore) ListSSHInlineKeys(_ context.Context, arg sqlc.ListSSHInlineKeysParams) ([]sqlc.SshInlineKey, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []sqlc.SshInlineKey
	for _, k := range m.inline[arg.ServerID] {
		out = append(out, sqlc.SshInlineKey{ServerID: arg.ServerID, UnixUser: k.UnixUser, Fingerprint: k.Key.Fingerprint, Type: k.Key.Type, PublicKey: k.Key.PublicKey, Comment: k.Key.Comment})
	}
	return out, nil
}

func (m *memStore) ListSSHKeySyncState(_ context.Context, server uuid.UUID) ([]sqlc.SshKeySyncState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []sqlc.SshKeySyncState
	for u, fps := range m.state[server] {
		out = append(out, sqlc.SshKeySyncState{ServerID: server, UnixUser: u, Fingerprints: fps})
	}
	return out, nil
}

func (m *memStore) ListSSHTargetServers(_ context.Context, arg sqlc.ListSSHTargetServersParams) ([]sqlc.ListSSHTargetServersRow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var ids []uuid.UUID
	if arg.TargetKind == TargetServer {
		if _, ok := m.names[arg.TargetID]; ok {
			ids = []uuid.UUID{arg.TargetID}
		}
	} else {
		ids = m.members[arg.TargetID]
	}
	var out []sqlc.ListSSHTargetServersRow
	for _, id := range ids {
		out = append(out, sqlc.ListSSHTargetServersRow{ID: id, Name: m.names[id]})
	}
	return out, nil
}

func (m *memStore) UpsertSSHKeySyncState(_ context.Context, arg sqlc.UpsertSSHKeySyncStateParams) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.state[arg.ServerID] == nil {
		m.state[arg.ServerID] = map[string][]string{}
	}
	m.state[arg.ServerID][arg.UnixUser] = arg.Fingerprints
	return nil
}

func (m *memStore) DeleteSSHKeySyncState(_ context.Context, arg sqlc.DeleteSSHKeySyncStateParams) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.state[arg.ServerID], arg.UnixUser)
	return 1, nil
}

func libKey(t *testing.T, line string, exp *time.Time) Key {
	t.Helper()
	pk, err := ParsePublicKey(line, DefaultConfig().KeyPolicy())
	if err != nil {
		t.Fatal(err)
	}
	return Key{ID: uuid.New(), Name: pk.Comment + "-key", Type: pk.Type, PublicKey: pk.Key(), Fingerprint: pk.Fingerprint, Comment: pk.Comment, ExpiresAt: exp}
}

type syncFixture struct {
	store        *memStore
	gw           *fakeGateway
	syncer       *Syncer
	s1, s2, s3   uuid.UUID
	cluster      uuid.UUID
	kA, kB, kExp Key
}

func newSyncFixture(t *testing.T) *syncFixture {
	t.Helper()
	loadTestKeys(t)
	f := &syncFixture{store: newMemStore(), gw: newFakeGateway(), s1: uuid.New(), s2: uuid.New(), s3: uuid.New(), cluster: uuid.New()}
	past := time.Now().Add(-time.Minute)
	f.kA, f.kB, f.kExp = libKey(t, tkEd1, nil), libKey(t, tkEd2, nil), libKey(t, tkECDSA, &past)
	f.store.names[f.s1], f.store.names[f.s2], f.store.names[f.s3] = "web-1", "web-2", "db-1"
	f.store.members[f.cluster] = []uuid.UUID{f.s1, f.s2, f.s3}
	f.gw.add(f.s1, true)
	f.gw.add(f.s2, true)
	f.gw.add(f.s3, false) // offline
	agent, err := NewAgent(f.gw, fakeProto{})
	if err != nil {
		t.Fatal(err)
	}
	f.syncer, err = NewSyncer(f.store, agent, DefaultConfig(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestSyncCluster(t *testing.T) {
	f := newSyncFixture(t)
	f.store.assignments = []Assignment{
		{TargetCluster, f.cluster, "deploy", f.kA},
		{TargetCluster, f.cluster, "deploy", f.kExp},
		{TargetServer, f.s1, "deploy", f.kB},
	}
	// web-2 previously had "ops" managed; it must be cleared.
	f.store.state[f.s2] = map[string][]string{"ops": {f.kB.Fingerprint}}
	f.gw.server(f.s2).managed["ops"] = []string{f.kB.Line()}

	out := &discardOutput{}
	res, err := f.syncer.Sync(context.Background(), SyncPayload{TargetKind: TargetCluster, TargetID: f.cluster}, Meta{RequestedBy: "test"}, out)
	if err != nil {
		t.Fatal(err)
	}
	if res.OK != 2 || res.Offline != 1 || res.Failed != 0 {
		t.Fatalf("result %+v", res)
	}
	byName := map[string]ServerSyncResult{}
	for _, r := range res.Servers {
		byName[r.ServerName] = r
	}
	if byName["db-1"].Status != StatusOffline {
		t.Fatalf("db-1 %+v", byName["db-1"])
	}
	if got := f.gw.server(f.s1).managed["deploy"]; !slices.Equal(got, sortedLines(f.kA, f.kB)) {
		t.Fatalf("web-1 deploy = %v", got)
	}
	if got := f.gw.server(f.s2).managed["deploy"]; !slices.Equal(got, []string{f.kA.Line()}) {
		t.Fatalf("web-2 deploy = %v (expired key must be excluded)", got)
	}
	if _, still := f.gw.server(f.s2).managed["ops"]; still {
		t.Fatal("web-2 ops block not cleared")
	}
	if _, still := f.store.state[f.s2]["ops"]; still {
		t.Fatal("sync state of cleared user not deleted")
	}
	if fps := f.store.state[f.s1]["deploy"]; len(fps) != 2 {
		t.Fatalf("sync state web-1 = %v", fps)
	}
	if f.gw.server(f.s3).opCount("set_keys") != 0 {
		t.Fatal("offline server contacted")
	}
}

func sortedLines(keys ...Key) []string {
	eff := make([]EffectiveKey, len(keys))
	for i, k := range keys {
		eff[i] = EffectiveKey{Key: k}
	}
	slices.SortFunc(eff, func(a, b EffectiveKey) int { return strings.Compare(a.Fingerprint, b.Fingerprint) })
	return Lines(eff)
}

func TestSyncServerUserRestrictionAndErrors(t *testing.T) {
	tests := []struct {
		name       string
		setup      func(f *syncFixture)
		users      []string
		wantStatus string
		wantSet    int // number of set_keys calls on web-1
	}{
		{
			name: "only requested users",
			setup: func(f *syncFixture) {
				f.store.assignments = []Assignment{{TargetServer, f.s1, "deploy", f.kA}, {TargetServer, f.s1, "ops", f.kB}}
			},
			users:      []string{"ops"},
			wantStatus: StatusOK, wantSet: 1,
		},
		{
			name:       "never managed user without keys is skipped",
			setup:      func(f *syncFixture) {},
			users:      []string{"nobody"},
			wantStatus: StatusOK, wantSet: 0,
		},
		{
			name: "one user fails: partial",
			setup: func(f *syncFixture) {
				f.store.assignments = []Assignment{{TargetServer, f.s1, "deploy", f.kA}, {TargetServer, f.s1, "ghost", f.kB}}
				f.gw.server(f.s1).failUser["ghost"] = "user ghost does not exist"
			},
			wantStatus: StatusPartial, wantSet: 2,
		},
		{
			name: "all users fail: error",
			setup: func(f *syncFixture) {
				f.store.assignments = []Assignment{{TargetServer, f.s1, "ghost", f.kB}}
				f.gw.server(f.s1).failUser["ghost"] = "user ghost does not exist"
			},
			wantStatus: StatusError, wantSet: 1,
		},
		{
			name: "users capability disabled",
			setup: func(f *syncFixture) {
				f.store.assignments = []Assignment{{TargetServer, f.s1, "deploy", f.kA}}
				f.gw.server(f.s1).usersCap = false
			},
			wantStatus: StatusError, wantSet: 0,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newSyncFixture(t)
			tc.setup(f)
			r := f.syncer.SyncServer(context.Background(), f.s1, "web-1", tc.users, Meta{})
			if r.Status != tc.wantStatus {
				t.Fatalf("status %q (%+v)", r.Status, r)
			}
			if n := f.gw.server(f.s1).opCount("set_keys"); n != tc.wantSet {
				t.Fatalf("set_keys calls = %d, want %d", n, tc.wantSet)
			}
		})
	}
}

func TestSyncTooManyKeys(t *testing.T) {
	f := newSyncFixture(t)
	cfg := DefaultConfig()
	cfg.MaxKeysPerUser, cfg.MaxInlineKeys = 1, 1
	agent, _ := NewAgent(f.gw, fakeProto{})
	s, err := NewSyncer(f.store, agent, cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.store.assignments = []Assignment{{TargetServer, f.s1, "deploy", f.kA}, {TargetServer, f.s1, "deploy", f.kB}}
	r := s.SyncServer(context.Background(), f.s1, "web-1", nil, Meta{})
	if r.Status != StatusError || !strings.Contains(r.Users[0].Error, "exceed") {
		t.Fatalf("%+v", r)
	}
}

func TestDriftKind(t *testing.T) {
	f := newSyncFixture(t)
	f.store.assignments = []Assignment{{TargetCluster, f.cluster, "deploy", f.kA}, {TargetServer, f.s1, "deploy", f.kB}}
	k, err := NewDriftKind(fakeProto{}, f.syncer.Resolver(), DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	reg := drift.DefaultRegistry()
	if err := reg.Register(k); err != nil {
		t.Fatal(err)
	}
	if _, ok := reg.Get(DriftKindName); !ok {
		t.Fatal("kind not registered")
	}

	t.Run("validate", func(t *testing.T) {
		tests := []struct {
			spec string
			ok   bool
		}{
			{`{"unix_user":"deploy"}`, true},
			{`{"unix_user":"Deploy"}`, false},
			{`{"unix_user":"deploy","extra":1}`, false},
			{`{}`, false},
			{``, false},
			{`{"unix_user":"deploy"} {}`, false},
		}
		for _, tc := range tests {
			out, err := k.Validate(json.RawMessage(tc.spec), drift.Limits{})
			if (err == nil) != tc.ok {
				t.Errorf("Validate(%s) = %s, %v", tc.spec, out, err)
			}
		}
	})

	spec := json.RawMessage(`{"unix_user":"deploy"}`)
	observe := func(server uuid.UUID) (json.RawMessage, []drift.Diff) {
		t.Helper()
		act, decode, err := k.ObserveAction(spec)
		if err != nil {
			t.Fatal(err)
		}
		agent, _ := NewAgent(f.gw, fakeProto{})
		call := Call[json.RawMessage]{Set: act.Set, Decode: decode}
		obs, err := Run(context.Background(), agent, server, Meta{}, time.Second, call)
		if err != nil {
			t.Fatal(err)
		}
		diffs, err := k.Compare(spec, obs)
		if err != nil {
			t.Fatal(err)
		}
		return obs, diffs
	}

	// web-1 has a foreign key and an unexpected managed key.
	f.gw.server(f.s1).managed["deploy"] = []string{f.kA.Line(), libKey(t, tkEd3, nil).Line()}
	f.gw.server(f.s1).foreign["deploy"] = 2
	obs, diffs := observe(f.s1)
	var o SSHKeysObserved
	_ = json.Unmarshal(obs, &o)
	if o.ServerID != f.s1 || o.ForeignCount != 2 || len(o.Expected) != 2 || len(o.Managed) != 2 {
		t.Fatalf("observed %+v", o)
	}
	if len(diffs) != 2 {
		t.Fatalf("diffs %+v", diffs)
	}

	// Reconcile pushes the effective keys of web-1 and the drift is gone.
	act, err := k.ReconcileAction(spec, obs, drift.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	agent, _ := NewAgent(f.gw, fakeProto{})
	if _, err := Run(context.Background(), agent, f.s1, Meta{}, time.Second, Call[Nothing]{Set: act.Set, Decode: func(r *agentv1.ActionResult) (Nothing, error) { return Nothing{}, act.Check(r) }}); err != nil {
		t.Fatal(err)
	}
	if _, diffs := observe(f.s1); len(diffs) != 0 {
		t.Fatalf("still drifted: %+v", diffs)
	}
	// web-2 only gets the cluster key.
	f.gw.server(f.s2).managed["deploy"] = []string{f.kA.Line()}
	if _, diffs := observe(f.s2); len(diffs) != 0 {
		t.Fatalf("web-2 drifted: %+v", diffs)
	}

	// The reconcile action resolved for web-1 must never be sent to web-2.
	if _, err := Run(context.Background(), agent, f.s2, Meta{}, time.Second, Call[Nothing]{Set: act.Set, Decode: func(*agentv1.ActionResult) (Nothing, error) { return Nothing{}, nil }}); err == nil {
		t.Fatal("reconcile action of web-1 executed on web-2")
	}
}

func TestCompareFingerprints(t *testing.T) {
	tests := []struct {
		name              string
		expected, managed []string
		want              []drift.Diff
	}{
		{"equal", []string{"b", "a"}, []string{"a", "b"}, nil},
		{"both empty", nil, nil, nil},
		{"missing", []string{"a", "b"}, []string{"a"}, []drift.Diff{{Path: "keys.b", Expected: "present", Actual: "<missing>"}}},
		{"unexpected", []string{}, []string{"x"}, []drift.Diff{{Path: "keys.x", Expected: "<absent>", Actual: "present"}}},
		{"mixed", []string{"a"}, []string{"x"}, []drift.Diff{
			{Path: "keys.a", Expected: "present", Actual: "<missing>"},
			{Path: "keys.x", Expected: "<absent>", Actual: "present"},
		}},
	}
	for _, tc := range tests {
		got := CompareFingerprints(tc.expected, tc.managed)
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: got %+v", tc.name, got)
		}
	}
}

// TestSyncServerSerialized checks that a sync started while another one of
// the same server is pushing waits and resolves the keys afresh: a revoked
// key must not be pushed again by the older sync.
func TestSyncServerSerialized(t *testing.T) {
	f := newSyncFixture(t)
	f.store.assignments = []Assignment{
		{TargetServer, f.s1, "deploy", f.kA},
		{TargetServer, f.s1, "ops", f.kA},
	}
	blocked, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	f.gw.beforeExec = func(op fakeOp) {
		if op.Op == "set_keys" {
			once.Do(func() {
				close(blocked)
				<-release
			})
		}
	}
	first := make(chan ServerSyncResult, 1)
	go func() { first <- f.syncer.SyncServer(context.Background(), f.s1, "web-1", nil, Meta{RequestedBy: "a"}) }()
	<-blocked // the first sync resolved kA and is pushing

	f.store.mu.Lock()
	f.store.assignments = nil // kA unassigned (revoked)
	f.store.mu.Unlock()
	second := make(chan ServerSyncResult, 1)
	go func() {
		second <- f.syncer.SyncServer(context.Background(), f.s1, "web-1", nil, Meta{RequestedBy: "b"})
	}()
	select {
	case r := <-second:
		t.Fatalf("second sync ran while the first was pushing: %+v", r)
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	if r := <-first; r.Status != StatusOK {
		t.Fatalf("first %+v", r)
	}
	if r := <-second; r.Status != StatusOK {
		t.Fatalf("second %+v", r)
	}
	for _, u := range []string{"deploy", "ops"} {
		if got := f.gw.server(f.s1).managed[u]; len(got) != 0 {
			t.Fatalf("%s still has %v after the key was unassigned", u, got)
		}
	}

	// A sync whose context ends while waiting gives up.
	unlock, err := f.syncer.lockServer(context.Background(), f.s1)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if r := f.syncer.SyncServer(ctx, f.s1, "web-1", nil, Meta{}); r.Status != StatusError {
		t.Fatalf("canceled %+v", r)
	}
	unlock()
}
