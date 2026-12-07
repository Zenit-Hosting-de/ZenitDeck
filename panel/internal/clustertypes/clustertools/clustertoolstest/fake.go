// Package clustertoolstest provides a fake clustertools.Agent and golden
// file helpers for the plugin provider tests.
package clustertoolstest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/clustertools"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Call is one recorded Run.
type Call struct {
	Server uuid.UUID
	Op     string
	Action *agentv1.ActionEnvelope
	Meta   clustertools.RunMeta
}

// Fake implements clustertools.Agent. Results are keyed by "<server>/<op>"
// or "*/<op>" (any server); op is the oneof field name, e.g. "pve_status",
// or "service_control" for unit control.
type Fake struct {
	mu      sync.Mutex
	Offline map[uuid.UUID]bool
	Results map[string]*agentv1.ActionResult
	Errors  map[string]error
	calls   []Call
}

// NewFake returns an empty fake (all servers connected).
func NewFake() *Fake {
	return &Fake{Offline: map[uuid.UUID]bool{}, Results: map[string]*agentv1.ActionResult{}, Errors: map[string]error{}}
}

// OpName returns the operation name of an envelope.
func OpName(env *agentv1.ActionEnvelope) string {
	if ct := env.GetClustertools(); ct != nil {
		if fd := ct.ProtoReflect().WhichOneof(ct.ProtoReflect().Descriptor().Oneofs().ByName("op")); fd != nil {
			return string(fd.Name())
		}
		return "none"
	}
	if env.GetService().GetControl() != nil {
		return "service_control"
	}
	return "unknown"
}

// Set registers a result for server (uuid.Nil = any server).
func (f *Fake) Set(server uuid.UUID, op string, res *agentv1.ActionResult) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if res.Status == agentv1.ResultStatus_RESULT_STATUS_UNSPECIFIED {
		res.Status = agentv1.ResultStatus_RESULT_STATUS_OK
	}
	f.Results[key(server, op)] = res
}

// Fail registers an error for server (uuid.Nil = any server).
func (f *Fake) Fail(server uuid.UUID, op string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Errors[key(server, op)] = err
}

func key(server uuid.UUID, op string) string {
	if server == uuid.Nil {
		return "*/" + op
	}
	return server.String() + "/" + op
}

// Connected implements clustertools.Agent.
func (f *Fake) Connected(id uuid.UUID) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.Offline[id]
}

// Run implements clustertools.Agent.
func (f *Fake) Run(_ context.Context, id uuid.UUID, env *agentv1.ActionEnvelope, meta clustertools.RunMeta) (*agentv1.ActionResult, error) {
	op := OpName(env)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, Call{Server: id, Op: op, Action: env, Meta: meta})
	if f.Offline[id] {
		return nil, clustertools.ErrNotConnected
	}
	for _, k := range []string{key(id, op), key(uuid.Nil, op)} {
		if err, ok := f.Errors[k]; ok {
			return nil, err
		}
		if r, ok := f.Results[k]; ok {
			return clustertools.CheckResult(r)
		}
	}
	if op == "service_control" || isCommand(op) {
		return &agentv1.ActionResult{Status: agentv1.ResultStatus_RESULT_STATUS_OK,
			Result: &agentv1.ActionResult_ClusterToolCommand{ClusterToolCommand: &agentv1.ClusterToolCommandResult{Operation: op}}}, nil
	}
	return nil, errors.New("fake: no result for " + op)
}

func isCommand(op string) bool {
	switch op {
	case "pve_create", "pve_join", "pve_del_node", "ceph_osd_out", "ceph_osd_in", "ceph_osd_purge",
		"patroni_switchover", "patroni_failover", "redis_sentinel_failover":
		return true
	}
	return false
}

// Calls returns the recorded calls.
func (f *Fake) Calls() []Call {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Call(nil), f.calls...)
}

// Ops returns "<server index>:<op>" per call, using ids for the index.
func (f *Fake) Ops(ids []uuid.UUID) []string {
	var out []string
	for _, c := range f.Calls() {
		n := c.Server.String()
		for i, id := range ids {
			if id == c.Server {
				n = fmt.Sprint(i + 1)
			}
		}
		out = append(out, n+":"+c.Op)
	}
	return out
}

// ID returns a deterministic server id for index i (1-based).
func ID(i int) uuid.UUID {
	return uuid.MustParse(fmt.Sprintf("00000000-0000-0000-0000-%012d", i))
}

// Member returns a member with id ID(i), name, roles and online facts.
func Member(i int, name string, roles ...string) clustertypes.Member {
	return clustertypes.Member{ServerID: ID(i).String(), Roles: roles,
		Facts: clustertypes.ServerFacts{Name: name, Online: true, OS: "Debian GNU/Linux 12 (bookworm)", Arch: "amd64", CPUCount: 4, MemoryBytes: 8 << 30}}
}

// IDNames maps ID(1..n) to "1".."n" for clustertools.Render.
func IDNames(n int) map[string]string {
	m := map[string]string{}
	for i := 1; i <= n; i++ {
		m[ID(i).String()] = fmt.Sprint(i)
	}
	return m
}

// Golden compares got with testdata/<name>.golden (rewrite with update).
func Golden(t *testing.T, name, got string, update bool) {
	t.Helper()
	path := filepath.Join("testdata", name+".golden")
	if update {
		if err := os.MkdirAll("testdata", 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run go test -update)", err)
	}
	if string(want) != got {
		t.Errorf("golden %s mismatch (run go test -update)\n--- got\n%s\n--- want\n%s", name, got, want)
	}
}

// LoadResult reads a protojson ActionResult fixture from testdata.
func LoadResult(t *testing.T, file string) *agentv1.ActionResult {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", file))
	if err != nil {
		t.Fatal(err)
	}
	var r agentv1.ActionResult
	if err := protojson.Unmarshal(b, &r); err != nil {
		t.Fatalf("%s: %v", file, err)
	}
	if r.Status == agentv1.ResultStatus_RESULT_STATUS_UNSPECIFIED {
		r.Status = agentv1.ResultStatus_RESULT_STATUS_OK
	}
	return &r
}
