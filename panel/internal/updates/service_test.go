package updates

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

type svcEnv struct {
	s     *Service
	store *fakeStore
	queue *fakeQueue
	audit *fakeAudit
	agent *fakeAgent
	srv   uuid.UUID
	now   time.Time
}

func newSvcEnv(t *testing.T) *svcEnv {
	t.Helper()
	env := &svcEnv{store: newFakeStore(), queue: newFakeQueue(), audit: &fakeAudit{}, agent: newFakeAgent(), now: time.Now()}
	env.srv = env.store.addServer("web-1", time.Time{})
	s := &Service{
		store: env.store, jobs: env.queue, agents: env.agent, audit: env.audit, cfg: DefaultConfig(),
		opts: ServiceOptions{FreshMFAWindow: 10 * time.Minute}, log: quietLog(), now: func() time.Time { return env.now },
		inTx: func(ctx context.Context, fn func(pgx.Tx) error) error { return fn(nil) },
	}
	env.s = s
	return env
}

func (e *svcEnv) ctx(role auth.Role, mfaAgo time.Duration) context.Context {
	p := auth.Principal{UserID: uuid.New(), Username: "alice", Role: role, MFA: true, MFAAt: e.now.Add(-mfaAgo)}
	return auth.WithPrincipal(context.Background(), p)
}

func code(err error) connect.Code {
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce.Code()
	}
	return 0
}

func TestInstallUpdatesValidation(t *testing.T) {
	env0 := newSvcEnv(t)
	valid := func(m *apiv1.InstallUpdatesRequest) {}
	tests := []struct {
		name       string
		mutate     func(*apiv1.InstallUpdatesRequest)
		role       auth.Role
		mfaAgo     time.Duration
		wantCode   connect.Code
		wantAudit  string // expected audit result; "" = none
		wantRunAt  bool
		wantPolicy string
	}{
		{name: "operator, never reboot", mutate: valid, role: auth.RoleOperator, mfaAgo: time.Hour, wantAudit: audit.ResultOK, wantPolicy: RebootNever},
		{name: "bad server id", mutate: func(m *apiv1.InstallUpdatesRequest) { m.ServerId = "x" }, role: auth.RoleOperator, wantCode: connect.CodeInvalidArgument},
		{name: "unknown server", mutate: func(m *apiv1.InstallUpdatesRequest) { m.ServerId = uuid.NewString() }, role: auth.RoleOperator,
			wantCode: connect.CodeNotFound, wantAudit: audit.ResultError},
		{name: "mode missing", mutate: func(m *apiv1.InstallUpdatesRequest) { m.Mode = 0 }, role: auth.RoleOperator, wantCode: connect.CodeInvalidArgument},
		{name: "reboot policy missing", mutate: func(m *apiv1.InstallUpdatesRequest) { m.RebootPolicy = 0 }, role: auth.RoleOperator, wantCode: connect.CodeInvalidArgument},
		{name: "names with mode all", mutate: func(m *apiv1.InstallUpdatesRequest) { m.Names = []string{"curl"} }, role: auth.RoleOperator, wantCode: connect.CodeInvalidArgument},
		{name: "mode names without names", mutate: func(m *apiv1.InstallUpdatesRequest) { m.Mode = apiv1.InstallMode_INSTALL_MODE_NAMES },
			role: auth.RoleOperator, wantCode: connect.CodeInvalidArgument},
		{name: "invalid name", mutate: func(m *apiv1.InstallUpdatesRequest) {
			m.Mode, m.Names = apiv1.InstallMode_INSTALL_MODE_NAMES, []string{"$(reboot)"}
		}, role: auth.RoleOperator, wantCode: connect.CodeInvalidArgument},
		{name: "option injection", mutate: func(m *apiv1.InstallUpdatesRequest) {
			m.Mode, m.Names = apiv1.InstallMode_INSTALL_MODE_NAMES, []string{"--allow-unauthenticated"}
		}, role: auth.RoleOperator, wantCode: connect.CodeInvalidArgument},
		{name: "duplicate names", mutate: func(m *apiv1.InstallUpdatesRequest) {
			m.Mode, m.Names = apiv1.InstallMode_INSTALL_MODE_NAMES, []string{"curl", "curl"}
		}, role: auth.RoleOperator, wantCode: connect.CodeInvalidArgument},
		{name: "too many names", mutate: func(m *apiv1.InstallUpdatesRequest) {
			m.Mode = apiv1.InstallMode_INSTALL_MODE_NAMES
			for i := range 501 {
				m.Names = append(m.Names, "pkg"+strings.Repeat("a", i%5)+string(rune('a'+i%26))+uuid.NewString()[:6])
			}
		}, role: auth.RoleOperator, wantCode: connect.CodeInvalidArgument},
		{name: "valid names", mutate: func(m *apiv1.InstallUpdatesRequest) {
			m.Mode, m.Names = apiv1.InstallMode_INSTALL_MODE_NAMES, []string{"openssl", "libc6:amd64", "python3.11", "g++"}
		}, role: auth.RoleOperator, wantAudit: audit.ResultOK, wantPolicy: RebootNever},
		{name: "schedule in the past", mutate: func(m *apiv1.InstallUpdatesRequest) {
			m.ScheduleAt = timestamppb.New(env0.now.Add(-time.Hour))
		}, role: auth.RoleOperator, wantCode: connect.CodeInvalidArgument},
		{name: "schedule too far ahead", mutate: func(m *apiv1.InstallUpdatesRequest) {
			m.ScheduleAt = timestamppb.New(env0.now.Add(365 * 24 * time.Hour))
		}, role: auth.RoleOperator, wantCode: connect.CodeInvalidArgument},
		{name: "scheduled", mutate: func(m *apiv1.InstallUpdatesRequest) {
			m.ScheduleAt = timestamppb.New(env0.now.Add(8 * time.Hour))
		}, role: auth.RoleOperator, wantAudit: audit.ResultOK, wantRunAt: true, wantPolicy: RebootNever},
		{name: "reboot policy needs admin", mutate: func(m *apiv1.InstallUpdatesRequest) {
			m.RebootPolicy = apiv1.RebootPolicy_REBOOT_POLICY_IF_REQUIRED
		}, role: auth.RoleOperator, wantCode: connect.CodePermissionDenied, wantAudit: audit.ResultDenied},
		{name: "reboot policy needs fresh mfa", mutate: func(m *apiv1.InstallUpdatesRequest) {
			m.RebootPolicy = apiv1.RebootPolicy_REBOOT_POLICY_ALWAYS
		}, role: auth.RoleAdmin, mfaAgo: time.Hour, wantCode: connect.CodePermissionDenied, wantAudit: audit.ResultDenied},
		{name: "admin with fresh mfa may reboot", mutate: func(m *apiv1.InstallUpdatesRequest) {
			m.RebootPolicy = apiv1.RebootPolicy_REBOOT_POLICY_IF_REQUIRED
		}, role: auth.RoleAdmin, mfaAgo: time.Minute, wantAudit: audit.ResultOK, wantPolicy: RebootIfRequired},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newSvcEnv(t)
			env.now = env0.now
			req := &apiv1.InstallUpdatesRequest{ServerId: env.srv.String(), Mode: apiv1.InstallMode_INSTALL_MODE_ALL,
				RebootPolicy: apiv1.RebootPolicy_REBOOT_POLICY_NEVER, Autoremove: true}
			tt.mutate(req)
			resp, err := env.s.InstallUpdates(env.ctx(tt.role, tt.mfaAgo), connect.NewRequest(req))
			if tt.wantCode != 0 {
				if code(err) != tt.wantCode {
					t.Fatalf("err = %v, want code %v", err, tt.wantCode)
				}
				if len(env.queue.enqueued) != 0 {
					t.Fatal("job enqueued despite error")
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if len(env.queue.enqueued) != 1 {
					t.Fatal("no job enqueued")
				}
				e := env.queue.enqueued[0]
				p := e.payload.(InstallPayload)
				if e.kind != KindInstall || p.RebootPolicy != tt.wantPolicy || p.RequestedBy != "alice" || !p.Autoremove ||
					e.opts.TargetKind != "server" || e.opts.TargetID != env.srv.String() || e.opts.CreatedBy != "alice" {
					t.Fatalf("enqueued %+v", e)
				}
				if tt.wantRunAt == e.opts.RunAt.IsZero() {
					t.Fatalf("run_at = %v", e.opts.RunAt)
				}
				if resp.Msg.GetJobId() == "" {
					t.Fatal("no job id")
				}
			}
			if tt.wantAudit == "" {
				if len(env.audit.entries) != 0 {
					t.Fatalf("unexpected audit %+v", env.audit.entries)
				}
				return
			}
			a := env.audit.last()
			if a.Result != tt.wantAudit || a.Action != "updates.install" || a.Actor != "alice" {
				t.Fatalf("audit = %+v", a)
			}
		})
	}
}

func TestRebootServer(t *testing.T) {
	tests := []struct {
		name      string
		confirm   string
		delay     uint32
		mfaAgo    time.Duration
		server    func(env *svcEnv) string
		wantCode  connect.Code
		wantAudit string
	}{
		{name: "ok", confirm: "web-1", mfaAgo: time.Minute, wantAudit: audit.ResultOK},
		{name: "ok with delay", confirm: "web-1", delay: 60, mfaAgo: time.Minute, wantAudit: audit.ResultOK},
		{name: "stale mfa", confirm: "web-1", mfaAgo: 11 * time.Minute, wantCode: connect.CodePermissionDenied, wantAudit: audit.ResultDenied},
		{name: "wrong confirm name", confirm: "web-2", mfaAgo: time.Minute, wantCode: connect.CodeFailedPrecondition, wantAudit: audit.ResultDenied},
		{name: "empty confirm name", confirm: "", mfaAgo: time.Minute, wantCode: connect.CodeFailedPrecondition, wantAudit: audit.ResultDenied},
		{name: "delay too short", confirm: "web-1", delay: 1, mfaAgo: time.Minute, wantCode: connect.CodeInvalidArgument},
		{name: "delay too long", confirm: "web-1", delay: 4000, mfaAgo: time.Minute, wantCode: connect.CodeInvalidArgument},
		{name: "unknown server", confirm: "web-1", mfaAgo: time.Minute, server: func(*svcEnv) string { return uuid.NewString() },
			wantCode: connect.CodeNotFound, wantAudit: audit.ResultError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newSvcEnv(t)
			id := env.srv.String()
			if tt.server != nil {
				id = tt.server(env)
			}
			_, err := env.s.RebootServer(env.ctx(auth.RoleAdmin, tt.mfaAgo), connect.NewRequest(&apiv1.RebootServerRequest{
				ServerId: id, ConfirmName: tt.confirm, DelaySeconds: tt.delay,
			}))
			if code(err) != tt.wantCode {
				t.Fatalf("err = %v, want %v", err, tt.wantCode)
			}
			if (tt.wantCode == 0) != (len(env.queue.enqueued) == 1) {
				t.Fatalf("enqueued = %d", len(env.queue.enqueued))
			}
			if tt.wantCode == 0 {
				p := env.queue.enqueued[0].payload.(RebootPayload)
				if env.queue.enqueued[0].kind != KindReboot || p.DelaySeconds != tt.delay || p.RequestedBy != "alice" {
					t.Fatalf("payload %+v", p)
				}
			}
			if tt.wantAudit == "" {
				if len(env.audit.entries) != 0 {
					t.Fatal("unexpected audit")
				}
				return
			}
			if a := env.audit.last(); a.Action != "server.reboot" || a.Result != tt.wantAudit {
				t.Fatalf("audit = %+v", a)
			}
		})
	}
}

func TestRefreshUpdates(t *testing.T) {
	tests := []struct {
		name     string
		dup      bool
		id       func(env *svcEnv) string
		wantCode connect.Code
		reused   bool
	}{
		{name: "new job"},
		{name: "reuses active job", dup: true, reused: true},
		{name: "invalid id", id: func(*svcEnv) string { return "nope" }, wantCode: connect.CodeInvalidArgument},
		{name: "unknown server", id: func(*svcEnv) string { return uuid.NewString() }, wantCode: connect.CodeNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newSvcEnv(t)
			existing := uuid.New()
			if tt.dup {
				env.queue.dupOf = existing
			}
			id := env.srv.String()
			if tt.id != nil {
				id = tt.id(env)
			}
			resp, err := env.s.RefreshUpdates(env.ctx(auth.RoleOperator, time.Hour), connect.NewRequest(&apiv1.RefreshUpdatesRequest{ServerId: id}))
			if code(err) != tt.wantCode {
				t.Fatalf("err = %v", err)
			}
			if err != nil {
				return
			}
			a := env.audit.last()
			if a.Action != "updates.refresh" || a.Result != audit.ResultOK || a.Details["job_id"] != resp.Msg.GetJobId() {
				t.Fatalf("audit = %+v", a)
			}
			if tt.reused {
				if resp.Msg.GetJobId() != existing.String() || a.Details["reused_job"] != true {
					t.Fatalf("job id = %s", resp.Msg.GetJobId())
				}
			} else if env.queue.enqueued[0].opts.DedupeKey != refreshDedupeKey(env.srv.String()) {
				t.Fatalf("dedupe key = %q", env.queue.enqueued[0].opts.DedupeKey)
			}
		})
	}
}

func TestListUpdates(t *testing.T) {
	env := newSvcEnv(t)
	a, b := uuid.New(), uuid.New()
	now := time.Now()
	ups, _ := json.Marshal([]storedUpdate{{Name: "openssl", New: "3", Security: true}, {Name: "curl", New: "2"}})
	lu, _ := json.Marshal(lastUpgrade{JobID: "j", Status: "succeeded", UpgradedCount: 3, Rebooted: true})
	env.store.rows = []sqlc.ListServerUpdatesRow{
		{ServerID: a, ServerName: "a", Manager: "apt", Updates: ups, SecurityCount: 1, TotalCount: 2, RebootRequired: true,
			RebootReasons: []byte(`["linux-image"]`), RefreshedAt: &now, LastUpgrade: lu, SecurityInfoAvailable: true},
		{ServerID: b, ServerName: "b", Updates: []byte(`[]`), RebootReasons: []byte(`[]`)},
	}
	env.store.labels = []sqlc.ServerLabel{{ServerID: a, Key: "env", Value: "prod"}, {ServerID: b, Key: "env", Value: "dev"}}
	env.agent.setConnected(a, true)
	tests := []struct {
		name     string
		req      *apiv1.ListUpdatesRequest
		wantIDs  []uuid.UUID
		wantCode connect.Code
		wantPkgs int
	}{
		{name: "all", req: &apiv1.ListUpdatesRequest{}, wantIDs: []uuid.UUID{a, b}, wantPkgs: 2},
		{name: "by id", req: &apiv1.ListUpdatesRequest{ServerIds: []string{b.String()}}, wantIDs: []uuid.UUID{b}},
		{name: "by label", req: &apiv1.ListUpdatesRequest{Labels: map[string]string{"env": "prod"}}, wantIDs: []uuid.UUID{a}, wantPkgs: 2},
		{name: "id and label", req: &apiv1.ListUpdatesRequest{ServerIds: []string{b.String()}, Labels: map[string]string{"env": "prod"}}},
		{name: "summary only", req: &apiv1.ListUpdatesRequest{SummaryOnly: true}, wantIDs: []uuid.UUID{a, b}},
		{name: "bad id", req: &apiv1.ListUpdatesRequest{ServerIds: []string{"x"}}, wantCode: connect.CodeInvalidArgument},
		{name: "bad label", req: &apiv1.ListUpdatesRequest{Labels: map[string]string{"Bad Key!": "x"}}, wantCode: connect.CodeInvalidArgument},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, err := env.s.ListUpdates(env.ctx(auth.RoleReadonly, time.Hour), connect.NewRequest(tt.req))
			if code(err) != tt.wantCode {
				t.Fatalf("err = %v", err)
			}
			if err != nil {
				return
			}
			got := resp.Msg.GetServers()
			if len(got) != len(tt.wantIDs) {
				t.Fatalf("got %d servers, want %d", len(got), len(tt.wantIDs))
			}
			for i, s := range got {
				if s.GetServerId() != tt.wantIDs[i].String() {
					t.Fatalf("server %d = %s", i, s.GetServerId())
				}
				if s.GetServerId() == a.String() {
					if !s.GetConnected() || s.GetSecurityCount() != 1 || !s.GetRebootRequired() || s.GetRebootReasons()[0] != "linux-image" ||
						s.GetLastUpgrade().GetUpgradedCount() != 3 || !s.GetLastUpgrade().GetRebooted() || len(s.GetUpdates()) != tt.wantPkgs ||
						s.GetRefreshedAt() == nil {
						t.Fatalf("server a = %v", s)
					}
					if tt.wantPkgs > 0 && !s.GetUpdates()[0].GetSecurity() {
						t.Fatal("security flag lost")
					}
				}
			}
		})
	}
}

func TestListJobsPaging(t *testing.T) {
	env := newSvcEnv(t)
	var recs []jobs.Record
	for range 5 {
		id, _ := uuid.NewV7()
		recs = append([]jobs.Record{{ID: id, Kind: KindInstall, State: "succeeded", Percent: 100, Result: []byte(`{"a":1}`)}}, recs...)
	}
	env.queue.list = recs
	tests := []struct {
		name      string
		req       *apiv1.ListJobsRequest
		wantCode  connect.Code
		wantN     int
		wantToken bool
		check     func(t *testing.T, f jobs.ListFilter)
	}{
		{name: "page of 2", req: &apiv1.ListJobsRequest{PageSize: 2}, wantN: 2, wantToken: true},
		{name: "default page", req: &apiv1.ListJobsRequest{}, wantN: 5},
		{name: "filters", req: &apiv1.ListJobsRequest{ServerId: env.srv.String(), Kind: KindInstall,
			States: []apiv1.JobState{apiv1.JobState_JOB_STATE_FAILED}, PageToken: recs[1].ID.String()}, wantN: 5,
			check: func(t *testing.T, f jobs.ListFilter) {
				if f.TargetKind != "server" || f.TargetID != env.srv.String() || f.Kind != KindInstall || len(f.States) != 1 ||
					f.States[0] != jobs.StateFailed || f.BeforeID != recs[1].ID {
					t.Fatalf("filter = %+v", f)
				}
			}},
		{name: "page too large", req: &apiv1.ListJobsRequest{PageSize: 1000}, wantCode: connect.CodeInvalidArgument},
		{name: "bad token", req: &apiv1.ListJobsRequest{PageToken: "x"}, wantCode: connect.CodeInvalidArgument},
		{name: "bad kind", req: &apiv1.ListJobsRequest{Kind: "DROP TABLE"}, wantCode: connect.CodeInvalidArgument},
		{name: "bad state", req: &apiv1.ListJobsRequest{States: []apiv1.JobState{99}}, wantCode: connect.CodeInvalidArgument},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, err := env.s.ListJobs(env.ctx(auth.RoleReadonly, time.Hour), connect.NewRequest(tt.req))
			if code(err) != tt.wantCode {
				t.Fatalf("err = %v", err)
			}
			if err != nil {
				return
			}
			if len(resp.Msg.GetJobs()) != tt.wantN || (resp.Msg.GetNextPageToken() != "") != tt.wantToken {
				t.Fatalf("got %d jobs, token %q", len(resp.Msg.GetJobs()), resp.Msg.GetNextPageToken())
			}
			if tt.wantToken && resp.Msg.GetNextPageToken() != resp.Msg.GetJobs()[tt.wantN-1].GetId() {
				t.Fatal("token is not the last id")
			}
			j := resp.Msg.GetJobs()[0]
			if j.GetState() != apiv1.JobState_JOB_STATE_SUCCEEDED || j.GetResultJson() != `{"a":1}` || j.GetPercent() != 100 {
				t.Fatalf("job = %v", j)
			}
			if tt.check != nil {
				tt.check(t, env.queue.lastList)
			}
		})
	}
}

func TestCancelJob(t *testing.T) {
	runnerID := uuid.New()
	neverPayload, _ := json.Marshal(InstallPayload{RebootPolicy: RebootNever})
	tests := []struct {
		name      string
		id        string
		kind      string // stored job kind ("" = not stored)
		payload   json.RawMessage
		role      auth.Role
		mfaAgo    time.Duration
		err       error
		wantCode  connect.Code
		wantAudit string
		wantMsg   string
	}{
		{name: "rollout runner refused for admin", id: runnerID.String(), kind: "rollout.run", role: auth.RoleAdmin, mfaAgo: time.Minute,
			wantCode: connect.CodeFailedPrecondition, wantAudit: audit.ResultError, wantMsg: "AbortRollout"},
		{name: "rollout runner denied for operator", id: runnerID.String(), kind: "rollout.run", role: auth.RoleOperator, mfaAgo: time.Minute,
			wantCode: connect.CodePermissionDenied, wantAudit: audit.ResultDenied},
		{name: "install never reboot ok for operator", id: uuid.NewString(), kind: KindInstall, payload: neverPayload,
			role: auth.RoleOperator, mfaAgo: time.Hour, wantAudit: audit.ResultOK},
		{name: "refresh ok for operator", id: uuid.NewString(), kind: KindRefresh,
			role: auth.RoleOperator, mfaAgo: time.Hour, wantAudit: audit.ResultOK},
		{name: "missing job on get returns not found", id: uuid.NewString(),
			role: auth.RoleOperator, mfaAgo: time.Hour, wantCode: connect.CodeNotFound, wantAudit: audit.ResultError},
		{name: "not found on cancel", id: uuid.NewString(), kind: KindRefresh, role: auth.RoleOperator, mfaAgo: time.Hour,
			err: jobs.ErrNotFound, wantCode: connect.CodeNotFound, wantAudit: audit.ResultError},
		{name: "finished", id: uuid.NewString(), kind: KindRefresh, role: auth.RoleOperator, mfaAgo: time.Hour,
			err: jobs.ErrNotCancelable, wantCode: connect.CodeFailedPrecondition, wantAudit: audit.ResultError},
		{name: "db error", id: uuid.NewString(), kind: KindRefresh, role: auth.RoleOperator, mfaAgo: time.Hour,
			err: errors.New("boom"), wantCode: connect.CodeInternal, wantAudit: audit.ResultError},
		{name: "bad id", id: "x", role: auth.RoleOperator, mfaAgo: time.Hour, wantCode: connect.CodeInvalidArgument},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newSvcEnv(t)
			env.s.opts.NonCancelableKinds = map[string]string{"rollout.run": "use AbortRollout to stop a rollout"}
			env.queue.cancelErr = tt.err
			if tt.kind != "" {
				id := uuid.MustParse(tt.id)
				env.queue.records[id] = jobs.Record{ID: id, Kind: tt.kind, Payload: tt.payload, State: "running"}
			}
			resp, err := env.s.CancelJob(env.ctx(tt.role, tt.mfaAgo), connect.NewRequest(&apiv1.CancelJobRequest{JobId: tt.id}))
			if code(err) != tt.wantCode {
				t.Fatalf("err = %v, want %v", err, tt.wantCode)
			}
			if tt.wantMsg != "" && !strings.Contains(err.Error(), tt.wantMsg) {
				t.Fatalf("err = %v, want hint %q", err, tt.wantMsg)
			}
			if err == nil && resp.Msg.GetJob().GetCanceledBy() != "alice" {
				t.Fatalf("job = %v", resp.Msg.GetJob())
			}
			if tt.wantAudit == "" {
				if len(env.audit.entries) != 0 {
					t.Fatal("unexpected audit")
				}
				return
			}
			a := env.audit.last()
			if a.Action != "job.cancel" || a.Result != tt.wantAudit || a.TargetKind != "job" || a.TargetID != tt.id {
				t.Fatalf("audit = %+v", a)
			}
		})
	}
}

func TestCancelJobAuthorizationAndAudit(t *testing.T) {
	rebootPayload, _ := json.Marshal(InstallPayload{RebootPolicy: RebootAlways})
	ifReqPayload, _ := json.Marshal(InstallPayload{RebootPolicy: RebootIfRequired})
	neverPayload, _ := json.Marshal(InstallPayload{RebootPolicy: RebootNever})
	privileged := []struct {
		name    string
		kind    string
		payload json.RawMessage
	}{
		{"updates.reboot", KindReboot, nil},
		{"updates.agent", KindAgentUpdate, nil},
		{"updates.install always reboot", KindInstall, rebootPayload},
		{"updates.install if_required reboot", KindInstall, ifReqPayload},
		{"updates.install corrupt payload", KindInstall, json.RawMessage(`{`)},
		{"k8s.provision", "k8s.provision", nil},
		{"backups.restore", "backups.restore", nil},
		{"containers.compose_deploy", "containers.compose_deploy", nil},
		{"gameservers.uninstall", "gameservers.uninstall", nil},
		{"firewall.apply", "firewall.apply", nil},
		{"playbook.server", "playbook.server", nil},
		{"accounts.ssh_keys.sync", "accounts.ssh_keys.sync", nil},
		{"unknown future kind", "future.destructive", nil},
	}
	for _, job := range privileged {
		t.Run(job.name, func(t *testing.T) {
			cases := []struct {
				name     string
				ctx      func(e *svcEnv) context.Context
				auditErr error
				wantCode connect.Code
			}{
				{"operator denied", func(e *svcEnv) context.Context { return e.ctx(auth.RoleOperator, time.Minute) }, nil, connect.CodePermissionDenied},
				{"admin stale mfa denied", func(e *svcEnv) context.Context { return e.ctx(auth.RoleAdmin, time.Hour) }, nil, connect.CodePermissionDenied},
				{"non-dangerous api token denied", func(e *svcEnv) context.Context {
					return auth.WithAPIToken(e.ctx(auth.RoleAdmin, time.Minute), auth.APITokenInfo{ID: uuid.New(), Dangerous: false})
				}, nil, connect.CodePermissionDenied},
				{"dangerous api token allowed", func(e *svcEnv) context.Context {
					return auth.WithAPIToken(e.ctx(auth.RoleAdmin, time.Minute), auth.APITokenInfo{ID: uuid.New(), Dangerous: true})
				}, nil, 0},
				{"admin fresh mfa allowed", func(e *svcEnv) context.Context { return e.ctx(auth.RoleAdmin, time.Minute) }, nil, 0},
				{"audit failure fails closed", func(e *svcEnv) context.Context { return e.ctx(auth.RoleAdmin, time.Minute) }, errors.New("audit down"), connect.CodeInternal},
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					env := newSvcEnv(t)
					id := uuid.New()
					env.queue.records[id] = jobs.Record{ID: id, Kind: job.kind, Payload: job.payload, State: "running"}
					env.audit.err = tc.auditErr
					_, err := env.s.CancelJob(tc.ctx(env), connect.NewRequest(&apiv1.CancelJobRequest{JobId: id.String()}))
					if code(err) != tc.wantCode {
						t.Fatalf("code = %v (%v), want %v", code(err), err, tc.wantCode)
					}
					if tc.wantCode == connect.CodePermissionDenied {
						if a := env.audit.last(); a.Result != audit.ResultDenied || a.Details["kind"] != job.kind {
							t.Fatalf("audit = %+v", a)
						}
					}
				})
			}
		})
	}
	t.Run("audit failure fails closed on operator cancel", func(t *testing.T) {
		env := newSvcEnv(t)
		id := uuid.New()
		env.queue.records[id] = jobs.Record{ID: id, Kind: KindInstall, Payload: neverPayload, State: "queued"}
		env.audit.err = errors.New("audit down")
		_, err := env.s.CancelJob(env.ctx(auth.RoleOperator, time.Hour), connect.NewRequest(&apiv1.CancelJobRequest{JobId: id.String()}))
		if code(err) != connect.CodeInternal || !strings.Contains(err.Error(), "audit failed") {
			t.Fatalf("err = %v, want Internal audit failed", err)
		}
	})
}

func TestGetAndWatchJob(t *testing.T) {
	env := newSvcEnv(t)
	jid := uuid.New()
	env.queue.records[jid] = jobs.Record{ID: jid, Kind: KindRefresh, State: "running", Percent: -1}
	if _, err := env.s.GetJob(context.Background(), connect.NewRequest(&apiv1.GetJobRequest{JobId: uuid.NewString()})); code(err) != connect.CodeNotFound {
		t.Fatalf("unknown job: %v", err)
	}
	resp, err := env.s.GetJob(context.Background(), connect.NewRequest(&apiv1.GetJobRequest{JobId: jid.String()}))
	if err != nil || resp.Msg.GetJob().GetState() != apiv1.JobState_JOB_STATE_RUNNING {
		t.Fatalf("get = %v, %v", resp, err)
	}
	env.queue.events = []jobs.Event{
		{JobID: jid, Seq: 1, Kind: jobs.EventState, State: jobs.StateQueued, Percent: -1},
		{JobID: jid, Seq: 5, Kind: jobs.EventProgress, Message: "x", Percent: 30},
		{JobID: jid, Seq: 9, Kind: jobs.EventState, State: jobs.StateSucceeded, Percent: 100, Result: []byte(`{"total":2}`)},
	}
	var got []*apiv1.JobEvent
	if err := env.s.watchJob(context.Background(), &apiv1.WatchJobRequest{JobId: jid.String(), AfterSeq: 1},
		func(ev *apiv1.JobEvent) error { got = append(got, ev); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].GetKind() != apiv1.JobEventKind_JOB_EVENT_KIND_PROGRESS || got[0].GetPercent() != 30 ||
		got[1].GetState() != apiv1.JobState_JOB_STATE_SUCCEEDED || got[1].GetResultJson() != `{"total":2}` || got[1].GetSeq() != 9 {
		t.Fatalf("events = %v", got)
	}
	env.queue.watchErr = jobs.ErrNotFound
	if err := env.s.watchJob(context.Background(), &apiv1.WatchJobRequest{JobId: jid.String()}, func(*apiv1.JobEvent) error { return nil }); code(err) != connect.CodeNotFound {
		t.Fatalf("watch unknown = %v", err)
	}
	if err := env.s.watchJob(context.Background(), &apiv1.WatchJobRequest{JobId: "x"}, func(*apiv1.JobEvent) error { return nil }); code(err) != connect.CodeInvalidArgument {
		t.Fatalf("watch bad id = %v", err)
	}
}

func TestConfigValidate(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"defaults", func(*Config) {}, ""},
		{"refresh interval", func(c *Config) { c.RefreshInterval.Duration = time.Second }, "refresh_interval"},
		{"stagger larger than interval", func(c *Config) { c.RefreshStagger.Duration = 7 * time.Hour }, "refresh_stagger"},
		{"reboot delay below agent minimum", func(c *Config) { c.RebootDelay.Duration = time.Second }, "reboot_delay"},
		{"max reboot delay above agent maximum", func(c *Config) { c.MaxRebootDelay.Duration = 2 * time.Hour }, "max_reboot_delay"},
		{"reboot message control chars", func(c *Config) { c.RebootMessage = "a\nb" }, "reboot_message"},
		{"reboot message too long", func(c *Config) { c.RebootMessage = strings.Repeat("x", 201) }, "reboot_message"},
		{"max names above agent maximum", func(c *Config) { c.MaxNames = 501 }, "max_names"},
		{"busy attempts", func(c *Config) { c.BusyMaxAttempts = 0 }, "busy_max_attempts"},
		{"reconnect timeout", func(c *Config) { c.ReconnectTimeout.Duration = time.Second }, "reconnect_timeout"},
		{"schedule skew", func(c *Config) { c.ScheduleSkew.Duration = 2 * time.Hour }, "schedule_skew"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := DefaultConfig()
			tt.mutate(&c)
			err := c.Validate()
			if tt.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestValidatePackageNames(t *testing.T) {
	tests := []struct {
		names []string
		ok    bool
	}{
		{[]string{"openssl"}, true},
		{[]string{"libc6:amd64", "g++", "python3.11", "NetworkManager", "lib32-glibc", "perl-Foo_Bar"}, true},
		{nil, false},
		{[]string{""}, false},
		{[]string{"-y"}, false},
		{[]string{"a b"}, false},
		{[]string{"a;b"}, false},
		{[]string{"a/b"}, false},
		{[]string{"a:AMD64"}, false},
		{[]string{strings.Repeat("a", 129)}, false},
		{[]string{"a", "a"}, false},
	}
	for _, tt := range tests {
		if err := ValidatePackageNames(tt.names, 500); (err == nil) != tt.ok {
			t.Errorf("ValidatePackageNames(%q) = %v, want ok=%v", tt.names, err, tt.ok)
		}
	}
}

func TestFromAgentUpgradesSanitizes(t *testing.T) {
	in := []*agentv1.PackageUpgrade{
		{Name: "a\x1b[31m", CandidateVersion: "1", Security: false},
		{Name: "", CandidateVersion: "x"},
		{Name: "b", CandidateVersion: strings.Repeat("9", 500), Security: true},
		{Name: "c"},
	}
	out, sec := fromAgentUpgrades(in, 2)
	if sec != 1 || len(out) != 2 || out[0].Name != "b" || len(out[0].New) != 128 || out[1].Name != "a[31m" {
		t.Fatalf("out = %+v sec = %d", out, sec)
	}
}
