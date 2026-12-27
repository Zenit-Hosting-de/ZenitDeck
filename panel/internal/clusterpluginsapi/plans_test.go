package clusterpluginsapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/clustertools"
	ct "github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/clustertools/clustertoolstest"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/plugins"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/proxmox"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

var pve3ID = uuid.MustParse("c0000000-0000-0000-0000-000000000010")

// fakeMembers is the server table and the membership rows.
type fakeMembers struct {
	mu      sync.Mutex
	servers map[uuid.UUID]clustertypes.Member
	changes []string
}

func (f *fakeMembers) ServerMember(_ context.Context, id uuid.UUID, roles []string) (clustertypes.Member, error) {
	m, ok := f.servers[id]
	if !ok {
		return m, ErrServerNotFound
	}
	m.Roles = roles
	return m, nil
}

func (f *fakeMembers) UpsertMember(_ context.Context, c, s uuid.UUID, _ []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.changes = append(f.changes, "upsert "+c.String()+" "+s.String())
	return nil
}

func (f *fakeMembers) DeleteMember(_ context.Context, c, s uuid.UUID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.changes = append(f.changes, "delete "+c.String()+" "+s.String())
	return nil
}

// fakeQueue records enqueued jobs instead of running them.
type fakeQueue struct {
	mu   sync.Mutex
	jobs []queued
	kind string
	err  error
}

type queued struct {
	kind    string
	opts    jobs.EnqueueOptions
	payload []byte
}

func (f *fakeQueue) Enqueue(_ context.Context, _ sqlc.DBTX, kind string, payload any, o jobs.EnqueueOptions) (jobs.Record, error) {
	if f.err != nil {
		return jobs.Record{}, f.err
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return jobs.Record{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.jobs = append(f.jobs, queued{kind: kind, opts: o, payload: b})
	return jobs.Record{ID: o.ID, Kind: kind}, nil
}

func (f *fakeQueue) Register(kind string, _ jobs.HandlerFunc, _ jobs.KindOptions) error {
	f.kind = kind
	return nil
}

func pveResult(t *testing.T, file string) *agentv1.ActionResult {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "clustertypes", "proxmox", "testdata", file))
	if err != nil {
		t.Fatal(err)
	}
	var r agentv1.ActionResult
	if err := protojson.Unmarshal(b, &r); err != nil {
		t.Fatal(err)
	}
	return &r
}

type planEnv struct {
	svc     *Service
	agent   *ct.Fake
	members *fakeMembers
	queue   *fakeQueue
	audit   *fakeAudit
}

// newPlanEnv returns a service with the real plugin providers on a fake
// agent and the three node Proxmox VE cluster "pve-lab" (pve3 offline).
func newPlanEnv(t *testing.T, cfg string) *planEnv {
	t.Helper()
	agent := ct.NewFake()
	agent.Set(uuid.Nil, "pve_status", pveResult(t, "status_one_offline.json"))
	providers, err := plugins.New(clustertools.DefaultConfig(), agent)
	if err != nil {
		t.Fatal(err)
	}
	ms := []clustertypes.Member{ct.Member(1, "pve1"), ct.Member(2, "pve2"), ct.Member(3, "pve3")}
	ms[2].Facts.Online = false
	env := &planEnv{agent: agent, queue: &fakeQueue{}, audit: &fakeAudit{},
		members: &fakeMembers{servers: map[uuid.UUID]clustertypes.Member{ct.ID(4): ct.Member(4, "pve4")}}}
	env.svc, err = New(Deps{
		Clusters: fakeLoader{clusters: map[uuid.UUID]clustertypes.Cluster{
			pve3ID:    {ID: pve3ID.String(), Name: "pve-lab", Type: proxmox.Type, Config: json.RawMessage(cfg), Members: ms},
			genericID: {ID: genericID.String(), Name: "web", Type: clustertypes.TypeGeneric, Members: []clustertypes.Member{ct.Member(1, "web1")}},
		}},
		Plugins: &fakePlugins{}, Audit: env.audit, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		FreshMFAWindow: 10 * time.Minute, Now: func() time.Time { return now },
		Plans: &PlanDeps{Planner: providers, Members: env.members, Jobs: env.queue, JobsDB: noDB{}, Agent: agent,
			SecretTTL: time.Hour, Sleep: func(context.Context, time.Duration) error { return nil }},
	})
	if err != nil {
		t.Fatal(err)
	}
	return env
}

// noDB is a placeholder handle (the fake queue ignores it).
type noDB struct{ sqlc.DBTX }

// runQueued runs the last queued job like the jobs engine would.
func (e *planEnv) runQueued(t *testing.T) error {
	t.Helper()
	if len(e.queue.jobs) == 0 {
		t.Fatal("no job queued")
	}
	q := e.queue.jobs[len(e.queue.jobs)-1]
	var p planPayload
	if err := json.Unmarshal(q.payload, &p); err != nil {
		t.Fatal(err)
	}
	var logs []string
	return e.svc.runPlan(context.Background(), q.opts.ID, p, func(s string) { logs = append(logs, s) })
}

func removeReq(confirm string) *apiv1.ExecutePluginPlanRequest {
	return &apiv1.ExecutePluginPlanRequest{ClusterId: pve3ID.String(), Operation: apiv1.PluginMemberOperation_PLUGIN_MEMBER_OPERATION_REMOVE,
		Members: []*apiv1.PluginPlanMember{{ServerId: ct.ID(3).String()}}, ConfirmName: confirm}
}

func apiToken(role auth.Role, dangerous bool) context.Context {
	p := auth.Principal{UserID: uuid.MustParse("dddddddd-dddd-dddd-dddd-dddddddddddd"), Username: "ci", Role: role, MFA: true}
	if dangerous {
		p.MFAAt = now
	}
	return auth.WithAPIToken(auth.WithPrincipal(context.Background(), p), auth.APITokenInfo{ID: uuid.New(), Dangerous: dangerous})
}

func TestExecutePlanProxmoxRemove(t *testing.T) {
	tests := []struct {
		name     string
		ctx      context.Context
		confirm  string
		wantCode connect.Code
		wantMsg  string
	}{
		{"operator is denied", as(auth.RoleOperator, time.Minute), "pve-lab", connect.CodePermissionDenied, "role admin"},
		{"admin without fresh MFA is denied", as(auth.RoleAdmin, time.Hour), "pve-lab", connect.CodePermissionDenied, "fresh second factor"},
		{"plain admin API token is denied", apiToken(auth.RoleAdmin, false), "pve-lab", connect.CodePermissionDenied, "fresh second factor"},
		{"wrong confirmation", as(auth.RoleAdmin, time.Minute), "pve", connect.CodeFailedPrecondition, "confirm_name"},
		{"missing confirmation", as(auth.RoleAdmin, time.Minute), "", connect.CodeFailedPrecondition, "confirm_name"},
		{"admin with fresh MFA", as(auth.RoleAdmin, time.Minute), "pve-lab", 0, ""},
		{"dangerous admin API token", apiToken(auth.RoleAdmin, true), "pve-lab", 0, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newPlanEnv(t, `{}`)
			res, err := env.svc.ExecutePlan(tt.ctx, connect.NewRequest(removeReq(tt.confirm)))
			last := env.audit.last(t)
			if last.Action != ActionPlanExecute || last.Details["destructive"] != true {
				t.Fatalf("audit %+v", last)
			}
			if tt.wantCode != 0 {
				if code(err) != tt.wantCode || !strings.Contains(err.Error(), tt.wantMsg) {
					t.Fatalf("err = %v, want %s containing %q", err, tt.wantCode, tt.wantMsg)
				}
				if last.Result != audit.ResultDenied {
					t.Fatalf("audit result %s", last.Result)
				}
				if len(env.queue.jobs) != 0 || len(env.agent.Calls()) > 1 {
					t.Fatalf("a denied plan ran: jobs %d, agent calls %v", len(env.queue.jobs), env.agent.Calls())
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if last.Result != audit.ResultOK || res.Msg.JobId == "" || !res.Msg.Plan.Destructive || res.Msg.AuditId != last.Details[audit.DetailAuditID] {
				t.Fatalf("response %v, audit %+v", res.Msg, last)
			}
			q := env.queue.jobs[0]
			if q.kind != JobPlan || q.opts.ID.String() != res.Msg.JobId || q.opts.TargetID != pve3ID.String() {
				t.Fatalf("queued %+v", q)
			}
			// The job deletes the node on a remaining node, then the membership.
			before := len(env.agent.Calls())
			if err := env.runQueued(t); err != nil {
				t.Fatal(err)
			}
			var del []ct.Call
			for _, c := range env.agent.Calls()[before:] {
				if c.Op == "pve_del_node" {
					del = append(del, c)
				}
			}
			if len(del) != 1 || del[0].Server != ct.ID(1) || del[0].Action.GetClustertools().GetPveDelNode().GetNode() != "pve3" ||
				del[0].Meta.AuditID != res.Msg.AuditId {
				t.Fatalf("delnode calls %+v", del)
			}
			want := []string{"delete " + pve3ID.String() + " " + ct.ID(3).String()}
			if !slices.Equal(env.members.changes, want) {
				t.Fatalf("membership changes %v, want %v", env.members.changes, want)
			}
		})
	}
}

func TestExecutePlanRefusals(t *testing.T) {
	admin := as(auth.RoleAdmin, time.Minute)
	tests := []struct {
		name string
		req  *apiv1.ExecutePluginPlanRequest
		want connect.Code
	}{
		{"no operation", &apiv1.ExecutePluginPlanRequest{ClusterId: pve3ID.String(), Members: removeReq("").Members}, connect.CodeInvalidArgument},
		{"no members", &apiv1.ExecutePluginPlanRequest{ClusterId: pve3ID.String(), Operation: apiv1.PluginMemberOperation_PLUGIN_MEMBER_OPERATION_REMOVE}, connect.CodeInvalidArgument},
		{"remove a non member", &apiv1.ExecutePluginPlanRequest{ClusterId: pve3ID.String(), Operation: apiv1.PluginMemberOperation_PLUGIN_MEMBER_OPERATION_REMOVE,
			Members: []*apiv1.PluginPlanMember{{ServerId: ct.ID(4).String()}}}, connect.CodeFailedPrecondition},
		{"join a member again", &apiv1.ExecutePluginPlanRequest{ClusterId: pve3ID.String(), Operation: apiv1.PluginMemberOperation_PLUGIN_MEMBER_OPERATION_JOIN,
			Members: []*apiv1.PluginPlanMember{{ServerId: ct.ID(1).String()}}}, connect.CodeFailedPrecondition},
		{"join an unknown server", &apiv1.ExecutePluginPlanRequest{ClusterId: pve3ID.String(), Operation: apiv1.PluginMemberOperation_PLUGIN_MEMBER_OPERATION_JOIN,
			Members: []*apiv1.PluginPlanMember{{ServerId: ct.ID(9).String()}}}, connect.CodeNotFound},
		{"server listed twice", &apiv1.ExecutePluginPlanRequest{ClusterId: pve3ID.String(), Operation: apiv1.PluginMemberOperation_PLUGIN_MEMBER_OPERATION_REMOVE,
			Members: []*apiv1.PluginPlanMember{{ServerId: ct.ID(3).String()}, {ServerId: ct.ID(3).String()}}}, connect.CodeInvalidArgument},
		{"remove would lose quorum", &apiv1.ExecutePluginPlanRequest{ClusterId: pve3ID.String(), Operation: apiv1.PluginMemberOperation_PLUGIN_MEMBER_OPERATION_REMOVE,
			Members: []*apiv1.PluginPlanMember{{ServerId: ct.ID(2).String()}}, ConfirmName: "pve-lab"}, connect.CodeFailedPrecondition},
		{"not a plugin cluster", &apiv1.ExecutePluginPlanRequest{ClusterId: genericID.String(), Operation: apiv1.PluginMemberOperation_PLUGIN_MEMBER_OPERATION_REMOVE,
			Members: []*apiv1.PluginPlanMember{{ServerId: ct.ID(1).String()}}}, connect.CodeFailedPrecondition},
		{"unknown cluster", &apiv1.ExecutePluginPlanRequest{ClusterId: uuid.NewString(), Operation: apiv1.PluginMemberOperation_PLUGIN_MEMBER_OPERATION_REMOVE,
			Members: []*apiv1.PluginPlanMember{{ServerId: ct.ID(1).String()}}}, connect.CodeNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newPlanEnv(t, `{}`)
			_, err := env.svc.ExecutePlan(admin, connect.NewRequest(tt.req))
			if code(err) != tt.want {
				t.Fatalf("err = %v, want %s", err, tt.want)
			}
			if r := env.audit.last(t).Result; r != audit.ResultDenied {
				t.Fatalf("audit result %s", r)
			}
			if len(env.queue.jobs) != 0 {
				t.Fatal("job queued")
			}
		})
	}

	t.Run("second plan while one is queued", func(t *testing.T) {
		env := newPlanEnv(t, `{}`)
		env.queue.err = &jobs.DuplicateError{}
		if _, err := env.svc.ExecutePlan(admin, connect.NewRequest(removeReq("pve-lab"))); code(err) != connect.CodeFailedPrecondition {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestExecutePlanProxmoxJoinPasswordSecret(t *testing.T) {
	const password = "s3cret-root-pw" //nolint:gosec // test value
	cfg := `{"join_mode":"password","peer_fingerprint":"AB:AB:AB:AB:AB:AB:AB:AB:AB:AB:AB:AB:AB:AB:AB:AB:AB:AB:AB:AB:AB:AB:AB:AB:AB:AB:AB:AB:AB:AB:AB:AB"}`
	op := as(auth.RoleOperator, time.Hour)
	join := func(pw string) *apiv1.ExecutePluginPlanRequest {
		return &apiv1.ExecutePluginPlanRequest{ClusterId: pve3ID.String(), Operation: apiv1.PluginMemberOperation_PLUGIN_MEMBER_OPERATION_JOIN,
			Members: []*apiv1.PluginPlanMember{{ServerId: ct.ID(4).String()}}, PveRootPassword: pw}
	}
	setup := func(t *testing.T) *planEnv {
		env := newPlanEnv(t, cfg)
		env.agent.Set(uuid.Nil, "pve_status", pveResult(t, "status_healthy.json"))
		env.agent.Set(ct.ID(4), "pve_status", pveResult(t, "status_unclustered.json"))
		return env
	}

	t.Run("plan shows the secret need", func(t *testing.T) {
		env := setup(t)
		res, err := env.svc.PlanMembers(op, connect.NewRequest(&apiv1.PlanPluginMembersRequest{ClusterId: pve3ID.String(),
			Operation: apiv1.PluginMemberOperation_PLUGIN_MEMBER_OPERATION_JOIN, Members: join("").Members}))
		if err != nil {
			t.Fatal(err)
		}
		p := res.Msg.Plan
		if p.Destructive || p.ClusterType != proxmox.Type || p.Operation != "join" {
			t.Fatalf("plan %v", p)
		}
		needs := false
		for _, s := range p.Steps {
			needs = needs || s.NeedsSecret
		}
		if !needs {
			t.Fatal("no step needs the root password")
		}
		if len(env.queue.jobs) != 0 || len(env.audit.entries) != 0 {
			t.Fatal("planning executed or audited something")
		}
	})
	t.Run("missing password", func(t *testing.T) {
		env := setup(t)
		if _, err := env.svc.ExecutePlan(op, connect.NewRequest(join(""))); code(err) != connect.CodeInvalidArgument {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("operator joins; the password is used once and never stored", func(t *testing.T) {
		env := setup(t)
		res, err := env.svc.ExecutePlan(op, connect.NewRequest(join(password)))
		if err != nil {
			t.Fatal(err)
		}
		if res.Msg.Plan.Destructive {
			t.Fatal("join must not be destructive")
		}
		b, _ := json.Marshal(env.audit.entries)
		if strings.Contains(string(env.queue.jobs[0].payload), password) || strings.Contains(string(b), password) {
			t.Fatal("password in the job payload or the audit log")
		}
		if err := env.runQueued(t); err != nil {
			t.Fatal(err)
		}
		var joined bool
		for _, c := range env.agent.Calls() {
			if c.Op == "pve_join" {
				joined = c.Server == ct.ID(4) && c.Action.GetClustertools().GetPveJoin().GetPassword() == password
			}
		}
		if !joined {
			t.Fatal("pve_join with the password not sent to pve4")
		}
		if want := []string{"upsert " + pve3ID.String() + " " + ct.ID(4).String()}; !slices.Equal(env.members.changes, want) {
			t.Fatalf("membership changes %v", env.members.changes)
		}
		// The secret is gone: running the job again fails before the join.
		if err := env.runQueued(t); err == nil || !strings.Contains(err.Error(), "pve_root_password") {
			t.Fatalf("second run: %v", err)
		}
	})
}

func TestSecretStoreExpiry(t *testing.T) {
	st := &secretStore{ttl: time.Minute, m: map[uuid.UUID]storedSecret{}}
	a, b := uuid.New(), uuid.New()
	st.put(a, map[string]string{"k": "v"}, now)
	if v, ok := st.take(a, now.Add(30*time.Second)); !ok || v["k"] != "v" {
		t.Fatal("secret not returned within its TTL")
	}
	if _, ok := st.take(a, now); ok {
		t.Fatal("secret returned twice")
	}
	st.put(b, map[string]string{"k": "v"}, now)
	if _, ok := st.take(b, now.Add(2*time.Minute)); ok {
		t.Fatal("expired secret returned")
	}
	st.put(a, map[string]string{"k": "v"}, now)
	st.put(b, map[string]string{"k": "v"}, now.Add(2*time.Minute)) // sweeps a
	if _, ok := st.m[a]; ok {
		t.Fatal("expired secret not swept")
	}
}

func TestPlansDisabled(t *testing.T) {
	s := newService(t, &fakePlugins{}, &fakeAudit{})
	if _, err := s.PlanMembers(as(auth.RoleAdmin, 0), connect.NewRequest(&apiv1.PlanPluginMembersRequest{})); code(err) != connect.CodeUnimplemented {
		t.Fatalf("err = %v", err)
	}
	if err := s.RegisterJobs(&fakeQueue{}); err == nil {
		t.Fatal("RegisterJobs without plans")
	}
	env := newPlanEnv(t, `{}`)
	if err := env.svc.RegisterJobs(env.queue); err != nil || env.queue.kind != JobPlan {
		t.Fatalf("register: %v %q", err, env.queue.kind)
	}
	if _, err := New(Deps{Clusters: loader(), Plugins: &fakePlugins{}, Audit: &fakeAudit{}, Log: slog.Default(), FreshMFAWindow: time.Minute,
		Plans: &PlanDeps{}}); err == nil {
		t.Fatal("incomplete plan deps accepted")
	}
}

type countingLoader struct {
	calls int
}

func (c *countingLoader) LoadCluster(context.Context, uuid.UUID) (clustertypes.Cluster, error) {
	c.calls++
	return clustertypes.Cluster{}, ErrClusterNotFound
}

type countingPlanner struct {
	calls int
}

func (c *countingPlanner) BuildMembers(context.Context, clustertypes.Cluster, plugins.MemberOp, []clustertypes.Member) (clustertools.Plan, error) {
	c.calls++
	return clustertools.Plan{}, nil
}

type countingMembers struct {
	calls int
}

func (c *countingMembers) ServerMember(context.Context, uuid.UUID, []string) (clustertypes.Member, error) {
	c.calls++
	return clustertypes.Member{}, ErrServerNotFound
}

func (c *countingMembers) UpsertMember(context.Context, uuid.UUID, uuid.UUID, []string) error {
	return nil
}

func (c *countingMembers) DeleteMember(context.Context, uuid.UUID, uuid.UUID) error {
	return nil
}

func TestPlanMembersBoundsAndValidation(t *testing.T) {
	op := as(auth.RoleOperator, time.Hour)
	cl, cp, cm, fa, fq := &countingLoader{}, &countingPlanner{}, &countingMembers{}, &fakeAudit{}, &fakeQueue{}
	svc, err := New(Deps{
		Clusters: cl, Plugins: &fakePlugins{}, Audit: fa, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		FreshMFAWindow: 10 * time.Minute, Now: func() time.Time { return now },
		Plans: &PlanDeps{Planner: cp, Members: cm, Jobs: fq, JobsDB: noDB{}, Agent: ct.NewFake(), SecretTTL: time.Hour},
	})
	if err != nil {
		t.Fatal(err)
	}

	tooMany := make([]*apiv1.PluginPlanMember, maxPlanMembers+1)
	tooManyPayload := make([]payloadMember, maxPlanMembers+1)
	for i := range tooMany {
		id := uuid.NewString()
		tooMany[i] = &apiv1.PluginPlanMember{ServerId: id}
		tooManyPayload[i] = payloadMember{ServerID: id}
	}
	dupID := uuid.NewString()
	cases := []struct {
		name    string
		cluster string
		members []*apiv1.PluginPlanMember
		confirm string
		pw      string
	}{
		{"too many members", pve3ID.String(), tooMany, "", ""},
		{"duplicate members", pve3ID.String(), []*apiv1.PluginPlanMember{{ServerId: dupID}, {ServerId: dupID}}, "", ""},
		{"NUL in cluster id", pve3ID.String() + "\x00", []*apiv1.PluginPlanMember{{ServerId: dupID}}, "", ""},
		{"NUL in server id", pve3ID.String(), []*apiv1.PluginPlanMember{{ServerId: dupID + "\x00"}}, "", ""},
		{"NUL in role", pve3ID.String(), []*apiv1.PluginPlanMember{{ServerId: dupID, Roles: []string{"mon\x00"}}}, "", ""},
		{"NUL in confirm name", pve3ID.String(), []*apiv1.PluginPlanMember{{ServerId: dupID}}, "pve\x00", ""},
		{"NUL in password", pve3ID.String(), []*apiv1.PluginPlanMember{{ServerId: dupID}}, "", "pw\x00"},
		{"non-canonical server id", pve3ID.String(), []*apiv1.PluginPlanMember{{ServerId: "{" + dupID + "}"}}, "", ""},
		{"invalid role", pve3ID.String(), []*apiv1.PluginPlanMember{{ServerId: dupID, Roles: []string{"Bad Role"}}}, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.confirm == "" && tc.pw == "" {
				_, err := svc.PlanMembers(op, connect.NewRequest(&apiv1.PlanPluginMembersRequest{
					ClusterId: tc.cluster, Operation: apiv1.PluginMemberOperation_PLUGIN_MEMBER_OPERATION_JOIN, Members: tc.members,
				}))
				if code(err) != connect.CodeInvalidArgument {
					t.Fatalf("PlanMembers: got %v, want InvalidArgument", err)
				}
			}
			_, err := svc.ExecutePlan(op, connect.NewRequest(&apiv1.ExecutePluginPlanRequest{
				ClusterId: tc.cluster, Operation: apiv1.PluginMemberOperation_PLUGIN_MEMBER_OPERATION_JOIN,
				Members: tc.members, ConfirmName: tc.confirm, PveRootPassword: tc.pw,
			}))
			if code(err) != connect.CodeInvalidArgument {
				t.Fatalf("ExecutePlan: got %v, want InvalidArgument", err)
			}
			e := fa.last(t)
			if e.Result != audit.ResultDenied {
				t.Fatalf("audit result %s", e.Result)
			}
			b, _ := json.Marshal(e)
			if strings.Contains(string(b), `\u0000`) || strings.ContainsRune(e.TargetID, 0) {
				t.Fatalf("NUL byte leaked into audit entry: %s", string(b))
			}
			if tc.pw != "" && strings.Contains(string(b), "pw") {
				t.Fatalf("password leaked into audit entry: %s", string(b))
			}
		})
	}
	if cl.calls != 0 || cp.calls != 0 || cm.calls != 0 || len(fq.jobs) != 0 {
		t.Fatalf("validation hit backend: loader=%d planner=%d members=%d jobs=%d", cl.calls, cp.calls, cm.calls, len(fq.jobs))
	}

	// s.members (called by runPlan) also enforces the member slice bound and roles.
	if _, err := svc.members(context.Background(), clustertypes.Cluster{}, plugins.MemberJoin, tooManyPayload); code(err) != connect.CodeInvalidArgument {
		t.Fatalf("s.members too many: %v", err)
	}
	if _, err := svc.members(context.Background(), clustertypes.Cluster{}, plugins.MemberJoin, []payloadMember{{ServerID: dupID, Roles: []string{"bad\x00"}}}); code(err) != connect.CodeInvalidArgument {
		t.Fatalf("s.members NUL role: %v", err)
	}
	if cm.calls != 0 {
		t.Fatalf("s.members hit store: %d", cm.calls)
	}
}

func TestExecutePlanSecurityAndFailClosedAudit(t *testing.T) {
	t.Run("non-dangerous admin token with fresh MFAAt is denied", func(t *testing.T) {
		env := newPlanEnv(t, `{}`)
		ctx := auth.WithAPIToken(as(auth.RoleAdmin, 0), auth.APITokenInfo{ID: uuid.New(), Dangerous: false})
		_, err := env.svc.ExecutePlan(ctx, connect.NewRequest(removeReq("pve-lab")))
		if code(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), auth.FreshMFAMessage) {
			t.Fatalf("got %v, want FreshMFA error", err)
		}
		if len(env.queue.jobs) != 0 || env.audit.last(t).Result != audit.ResultDenied {
			t.Fatalf("jobs=%d audit=%+v", len(env.queue.jobs), env.audit.last(t))
		}
	})

	t.Run("readonly denied in PlanMembers and ExecutePlan", func(t *testing.T) {
		env := newPlanEnv(t, `{}`)
		ro := as(auth.RoleReadonly, 0)
		if _, err := env.svc.PlanMembers(ro, connect.NewRequest(&apiv1.PlanPluginMembersRequest{
			ClusterId: pve3ID.String(), Operation: apiv1.PluginMemberOperation_PLUGIN_MEMBER_OPERATION_REMOVE, Members: removeReq("pve-lab").Members,
		})); code(err) != connect.CodePermissionDenied {
			t.Fatalf("PlanMembers: %v", err)
		}
		if _, err := env.svc.ExecutePlan(ro, connect.NewRequest(removeReq("pve-lab"))); code(err) != connect.CodePermissionDenied {
			t.Fatalf("ExecutePlan: %v", err)
		}
		if len(env.queue.jobs) != 0 || env.audit.last(t).Result != audit.ResultDenied {
			t.Fatalf("jobs=%d audit=%+v", len(env.queue.jobs), env.audit.last(t))
		}
	})

	t.Run("fail closed on audit error", func(t *testing.T) {
		env := newPlanEnv(t, `{}`)
		env.audit.err = errors.New("audit db down")
		_, err := env.svc.ExecutePlan(as(auth.RoleAdmin, 0), connect.NewRequest(removeReq("pve-lab")))
		if code(err) != connect.CodeInternal {
			t.Fatalf("ok path: got %v, want Internal", err)
		}
		_, err = env.svc.ExecutePlan(as(auth.RoleOperator, 0), connect.NewRequest(removeReq("pve-lab")))
		if code(err) != connect.CodeInternal {
			t.Fatalf("denied path: got %v, want Internal", err)
		}
	})
}
