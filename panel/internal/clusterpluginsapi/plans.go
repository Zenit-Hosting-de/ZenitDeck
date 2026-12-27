package clusterpluginsapi

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/clustertools"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/plugins"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

// Membership plans (PlanMembers, ExecutePlan).
//
// ExecutePlan re-plans on the panel (the plan the caller saw may be stale),
// checks the access needed by the result, and queues JobPlan. The job plans
// once more with the then current state (a plan that became destructive in
// between is refused) and runs it with clustertools.Executor: the agent steps
// in their batches, then the membership rows (InternalOps). A secret for the
// plan (pve_root_password) lives only in panel memory, keyed by the job id,
// until the job took it or PlanSecretTTL passed; after a panel restart the
// job fails and the plan has to be executed again.

// JobPlan is the job kind of ExecutePlan.
const JobPlan = "clusterplugins.plan"

// ActionPlanExecute is the audit action of ExecutePlan.
const ActionPlanExecute = "cluster.plugin.plan_execute"

// ErrServerNotFound is returned by MemberStore for unknown servers.
var ErrServerNotFound = errors.New("server not found")

// MemberPlanner builds membership plans (*plugins.Providers).
type MemberPlanner interface {
	BuildMembers(ctx context.Context, c clustertypes.Cluster, op plugins.MemberOp, members []clustertypes.Member) (clustertools.Plan, error)
}

var _ MemberPlanner = (*plugins.Providers)(nil)

// MemberStore reads servers and changes membership rows.
type MemberStore interface {
	// ServerMember returns a server as (future) member with its facts.
	ServerMember(ctx context.Context, serverID uuid.UUID, roles []string) (clustertypes.Member, error)
	UpsertMember(ctx context.Context, clusterID, serverID uuid.UUID, roles []string) error
	DeleteMember(ctx context.Context, clusterID, serverID uuid.UUID) error
}

// JobQueue enqueues and registers jobs (*jobs.Engine).
type JobQueue interface {
	Enqueue(ctx context.Context, db sqlc.DBTX, kind string, payload any, o jobs.EnqueueOptions) (jobs.Record, error)
	Register(kind string, h jobs.HandlerFunc, o jobs.KindOptions) error
}

var _ JobQueue = (*jobs.Engine)(nil)

// PlanDeps enables PlanMembers and ExecutePlan (Deps.Plans).
type PlanDeps struct {
	Planner MemberPlanner
	Members MemberStore
	Jobs    JobQueue
	// JobsDB is the handle jobs are enqueued with (the pool).
	JobsDB sqlc.DBTX
	// Agent runs the agent steps of a plan.
	Agent clustertools.Agent
	// SecretTTL is cluster_plugins.plan_secret_ttl.
	SecretTTL time.Duration
	// Sleep replaces the executor's wait steps in tests (nil: real time).
	Sleep func(ctx context.Context, d time.Duration) error
}

func (d *PlanDeps) validate() error {
	if d.Planner == nil || d.Members == nil || d.Jobs == nil || d.JobsDB == nil || d.Agent == nil {
		return errors.New("clusterpluginsapi: plan dependencies are incomplete")
	}
	if d.SecretTTL <= 0 {
		return errors.New("clusterpluginsapi: plan SecretTTL must be positive")
	}
	return nil
}

// planPayload is the payload of JobPlan (never holds secrets).
type planPayload struct {
	ClusterID   string           `json:"cluster_id"`
	Operation   plugins.MemberOp `json:"operation"`
	Members     []payloadMember  `json:"members"`
	Destructive bool             `json:"destructive,omitempty"`
	RequestedBy string           `json:"requested_by"`
	AuditID     string           `json:"audit_id"`
}

type payloadMember struct {
	ServerID string   `json:"server_id"`
	Roles    []string `json:"roles,omitempty"`
}

// secretStore keeps plan secrets in memory until a job took them.
type secretStore struct {
	mu  sync.Mutex
	ttl time.Duration
	m   map[uuid.UUID]storedSecret
}

type storedSecret struct {
	values  map[string]string
	expires time.Time
}

func (st *secretStore) put(id uuid.UUID, values map[string]string, now time.Time) {
	st.mu.Lock()
	defer st.mu.Unlock()
	for k, v := range st.m {
		if now.After(v.expires) {
			delete(st.m, k)
		}
	}
	st.m[id] = storedSecret{values: values, expires: now.Add(st.ttl)}
}

// take returns and forgets the secrets of a job.
func (st *secretStore) take(id uuid.UUID, now time.Time) (map[string]string, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	v, ok := st.m[id]
	delete(st.m, id)
	if !ok || now.After(v.expires) {
		return nil, false
	}
	return v.values, true
}

func (st *secretStore) drop(id uuid.UUID) {
	st.mu.Lock()
	defer st.mu.Unlock()
	delete(st.m, id)
}

// runtimeSecrets fills Step.Runtime secrets (clustertools.RuntimeFiller).
type runtimeSecrets map[string]string

func (r runtimeSecrets) Fill(_ context.Context, s clustertools.Step, env *agentv1.ActionEnvelope) error {
	for _, name := range s.Runtime {
		v := r[name]
		if v == "" {
			return fmt.Errorf("step %q needs %s, which was not supplied with the plan (execute the plan again)", s.Name, name)
		}
		switch name {
		case clustertools.RuntimePveRootPassword:
			j := env.GetClustertools().GetPveJoin()
			if j == nil {
				return fmt.Errorf("step %q: %s only applies to a Proxmox VE join", s.Name, name)
			}
			j.Password = v
		default:
			return fmt.Errorf("step %q: unknown runtime secret %s", s.Name, name)
		}
	}
	return nil
}

// memberOps applies the panel steps of a plan to the membership rows.
type memberOps struct {
	store   MemberStore
	cluster uuid.UUID
}

func (m memberOps) Internal(ctx context.Context, s clustertools.Step) error {
	switch s.Kind {
	case clustertools.StepFinalize:
		return nil
	case clustertools.StepMembershipAdd, clustertools.StepMembershipRemove:
	default:
		return fmt.Errorf("unknown panel step %q", s.Kind)
	}
	id, err := uuid.Parse(s.ServerID)
	if err != nil {
		return fmt.Errorf("step %q: invalid server id", s.Name)
	}
	if s.Kind == clustertools.StepMembershipRemove {
		return m.store.DeleteMember(ctx, m.cluster, id)
	}
	var roles []string
	if s.Role != "" {
		roles = []string{s.Role}
	}
	return m.store.UpsertMember(ctx, m.cluster, id, roles)
}

func memberOp(op apiv1.PluginMemberOperation) (plugins.MemberOp, error) {
	switch op {
	case apiv1.PluginMemberOperation_PLUGIN_MEMBER_OPERATION_JOIN:
		return plugins.MemberJoin, nil
	case apiv1.PluginMemberOperation_PLUGIN_MEMBER_OPERATION_REMOVE:
		return plugins.MemberRemove, nil
	}
	return "", invalid("operation must be JOIN or REMOVE")
}

// maxPlanMembers bounds membership plan requests before DB lookups or planning
// (individual providers may enforce a lower cluster_plugins.max_members limit).
const maxPlanMembers = 256

func parsePlanMembers(in []*apiv1.PluginPlanMember) ([]payloadMember, error) {
	if len(in) == 0 {
		return nil, invalid("members must not be empty")
	}
	if len(in) > maxPlanMembers {
		return nil, invalid(fmt.Sprintf("at most %d members", maxPlanMembers))
	}
	seen := make(map[uuid.UUID]struct{}, len(in))
	out := make([]payloadMember, 0, len(in))
	for _, m := range in {
		rawID := m.GetServerId()
		if hasNUL(rawID) || len(rawID) != 36 {
			return nil, invalid("invalid server id")
		}
		id, err := uuid.Parse(rawID)
		if err != nil || id == uuid.Nil {
			return nil, invalid("invalid server id")
		}
		if _, dup := seen[id]; dup {
			return nil, invalid("server " + id.String() + " is listed twice")
		}
		seen[id] = struct{}{}
		roles, err := clustertypes.NormalizeRoles(m.GetRoles())
		if err != nil {
			return nil, invalid(err.Error())
		}
		out = append(out, payloadMember{ServerID: id.String(), Roles: roles})
	}
	return out, nil
}

// members resolves the request members: joining servers are read from the
// server table, removed ones must be members of the cluster.
func (s *Service) members(ctx context.Context, c clustertypes.Cluster, op plugins.MemberOp, in []payloadMember) ([]clustertypes.Member, error) {
	if len(in) == 0 {
		return nil, invalid("members must not be empty")
	}
	if len(in) > maxPlanMembers {
		return nil, invalid(fmt.Sprintf("at most %d members", maxPlanMembers))
	}
	seen := make(map[uuid.UUID]bool, len(in))
	current := make(map[string]clustertypes.Member, len(c.Members))
	for _, m := range c.Members {
		current[m.ServerID] = m
	}
	out := make([]clustertypes.Member, 0, len(in))
	for _, m := range in {
		if hasNUL(m.ServerID) || len(m.ServerID) != 36 {
			return nil, invalid("invalid server id")
		}
		id, err := uuid.Parse(m.ServerID)
		if err != nil || id == uuid.Nil {
			return nil, invalid("invalid server id")
		}
		if seen[id] {
			return nil, invalid("server " + id.String() + " is listed twice")
		}
		seen[id] = true
		roles, err := clustertypes.NormalizeRoles(m.Roles)
		if err != nil {
			return nil, invalid(err.Error())
		}
		cur, isMember := current[id.String()]
		switch op {
		case plugins.MemberRemove:
			if !isMember {
				return nil, precondition("server " + id.String() + " is not a member of the cluster")
			}
			out = append(out, cur)
		case plugins.MemberJoin:
			if isMember {
				return nil, precondition("server " + id.String() + " is already a member of the cluster")
			}
			nm, err := s.d.Plans.Members.ServerMember(ctx, id, roles)
			if errors.Is(err, ErrServerNotFound) {
				return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("server %s not found", id))
			}
			if err != nil {
				return nil, err
			}
			out = append(out, nm)
		}
	}
	return out, nil
}

// plan loads the cluster and builds the membership plan.
func (s *Service) plan(ctx context.Context, clusterID string, op plugins.MemberOp, in []payloadMember) (clustertypes.Cluster, clustertools.Plan, error) {
	c, err := s.load(ctx, clusterID, "")
	if err != nil {
		return c, clustertools.Plan{}, err
	}
	ms, err := s.members(ctx, c, op, in)
	if err != nil {
		return c, clustertools.Plan{}, err
	}
	pl, err := s.d.Plans.Planner.BuildMembers(ctx, c, op, ms)
	if err != nil {
		if errors.Is(err, plugins.ErrNotPlugin) || errors.Is(err, clustertools.ErrInvalid) ||
			errors.Is(err, clustertools.ErrNotFound) || errors.Is(err, clustertools.ErrNotConnected) {
			return c, pl, s.toConnect(err)
		}
		// Provider refusals (quorum, preflight, membership) are preconditions.
		return c, pl, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("plan: %w", err))
	}
	return c, pl, nil
}

func planToProto(p clustertools.Plan) *apiv1.PluginPlan {
	out := &apiv1.PluginPlan{ClusterType: p.Type, Operation: p.Operation, Summary: p.Summary, Warnings: p.Warnings, Destructive: p.Destructive}
	for _, st := range p.Steps {
		out.Steps = append(out.Steps, &apiv1.PluginPlanStep{Name: st.Name, Batch: uint32(max(st.Batch, 0)), Kind: string(st.Kind), //nolint:gosec // non-negative
			ServerId: st.ServerID, Role: st.Role, ActionJson: clustertools.ActionJSON(st.Action), NeedsSecret: len(st.Runtime) > 0})
	}
	return out
}

func (s *Service) plansEnabled() error {
	if s.d.Plans == nil {
		return connect.NewError(connect.CodeUnimplemented, errors.New("membership plans are not enabled"))
	}
	return nil
}

// PlanMembers implements ClusterPluginServiceHandler (nothing is executed).
func (s *Service) PlanMembers(ctx context.Context, req *connect.Request[apiv1.PlanPluginMembersRequest]) (*connect.Response[apiv1.PlanPluginMembersResponse], error) {
	if err := s.plansEnabled(); err != nil {
		return nil, err
	}
	if principal(ctx).Role < auth.RoleOperator {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("operator role required"))
	}
	op, err := memberOp(req.Msg.GetOperation())
	if err != nil {
		return nil, err
	}
	if hasNUL(req.Msg.GetClusterId()) {
		return nil, invalid("input must not contain NUL bytes")
	}
	in, err := parsePlanMembers(req.Msg.GetMembers())
	if err != nil {
		return nil, err
	}
	_, pl, err := s.plan(ctx, req.Msg.GetClusterId(), op, in)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.PlanPluginMembersResponse{Plan: planToProto(pl)}), nil
}

// ExecutePlan implements ClusterPluginServiceHandler.
func (s *Service) ExecutePlan(ctx context.Context, req *connect.Request[apiv1.ExecutePluginPlanRequest]) (*connect.Response[apiv1.ExecutePluginPlanResponse], error) {
	if err := s.plansEnabled(); err != nil {
		return nil, err
	}
	m := req.Msg
	e := entryFor(ctx, ActionPlanExecute, m.GetClusterId(), "")
	if principal(ctx).Role < auth.RoleOperator {
		return nil, s.fail(ctx, e, connect.NewError(connect.CodePermissionDenied, errors.New("operator role required")))
	}
	op, err := memberOp(m.GetOperation())
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	e.Details["operation"] = string(op)
	if hasNUL(m.GetClusterId()) || hasNUL(m.GetConfirmName()) || hasNUL(m.GetPveRootPassword()) {
		return nil, s.fail(ctx, e, invalid("input must not contain NUL bytes"))
	}
	in, err := parsePlanMembers(m.GetMembers())
	if err != nil {
		e.Details["member_count"] = len(m.GetMembers())
		return nil, s.fail(ctx, e, err)
	}
	ids := make([]string, 0, len(in))
	for _, x := range in {
		ids = append(ids, x.ServerID)
	}
	e.Details["server_ids"] = ids
	c, pl, err := s.plan(ctx, m.GetClusterId(), op, in)
	if c.Name != "" {
		e.Details["cluster_name"] = clustertools.Sanitize(c.Name, 128)
		e.Details["cluster_type"] = clustertools.Sanitize(c.Type, 64)
	}
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	e.Details["destructive"] = pl.Destructive
	e.Details["steps"] = len(pl.Steps)
	if pl.Destructive {
		p := principal(ctx)
		switch {
		case p.Role < auth.RoleAdmin:
			return nil, s.fail(ctx, e, connect.NewError(connect.CodePermissionDenied, errors.New("a destructive plan requires the role admin")))
		case m.GetConfirmName() != c.Name:
			return nil, s.fail(ctx, e, precondition("destructive plan: confirm_name must be the cluster name"))
		case !s.freshMFA(ctx, p):
			return nil, s.fail(ctx, e, auth.FreshMFAError())
		}
	}
	secrets := map[string]string{}
	if pw := m.GetPveRootPassword(); pw != "" {
		secrets[clustertools.RuntimePveRootPassword] = pw
	}
	for _, st := range pl.Steps {
		for _, name := range st.Runtime {
			if secrets[name] == "" {
				return nil, s.fail(ctx, e, invalid("the plan needs "+name))
			}
		}
	}
	jobID, err := uuid.NewV7()
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	e.Details["job_id"] = jobID.String()
	auditID := e.Details[audit.DetailAuditID].(string)
	p := principal(ctx)
	payload := planPayload{ClusterID: c.ID, Operation: op, Members: in, Destructive: pl.Destructive, RequestedBy: p.Username, AuditID: auditID}
	if len(secrets) > 0 {
		s.secrets.put(jobID, secrets, s.d.Now())
	}
	if _, err := s.d.Plans.Jobs.Enqueue(ctx, s.d.Plans.JobsDB, JobPlan, payload, jobs.EnqueueOptions{
		ID: jobID, TargetKind: TargetKind, TargetID: c.ID, CreatedBy: p.Username, CreatedByID: p.UserID,
		DedupeKey: "clusterplugins:" + c.ID,
	}); err != nil {
		s.secrets.drop(jobID)
		var dup *jobs.DuplicateError
		if errors.As(err, &dup) {
			return nil, s.fail(ctx, e, precondition("a plan is already queued or running for this cluster"))
		}
		return nil, s.fail(ctx, e, err)
	}
	if err := s.ok(ctx, e); err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.ExecutePluginPlanResponse{JobId: jobID.String(), Plan: planToProto(pl), AuditId: auditID}), nil
}

// RegisterJobs registers JobPlan (requires Deps.Plans). A job interrupted by
// a panel restart fails: its secret is gone and the cluster state has to be
// checked before planning again.
func (s *Service) RegisterJobs(q JobQueue) error {
	if err := s.plansEnabled(); err != nil {
		return err
	}
	return q.Register(JobPlan, func(ctx context.Context, j *jobs.Job) (any, error) {
		var p planPayload
		if err := j.Decode(&p); err != nil {
			return nil, err
		}
		return nil, s.runPlan(ctx, j.ID, p, j.Log)
	}, jobs.KindOptions{MaxAttempts: 1, OnLeaseExpiry: jobs.LeaseFail})
}

// runPlan plans again and executes the plan of a JobPlan job.
func (s *Service) runPlan(ctx context.Context, jobID uuid.UUID, p planPayload, log func(string)) error {
	secrets, _ := s.secrets.take(jobID, s.d.Now())
	id, err := uuid.Parse(p.ClusterID)
	if err != nil || id == uuid.Nil || len(p.ClusterID) != 36 || hasNUL(p.ClusterID) {
		return fmt.Errorf("invalid cluster id %q", p.ClusterID)
	}
	c, err := s.d.Clusters.LoadCluster(ctx, id)
	if err != nil {
		return err
	}
	ms, err := s.members(ctx, c, p.Operation, p.Members)
	if err != nil {
		return err
	}
	pl, err := s.d.Plans.Planner.BuildMembers(ctx, c, p.Operation, ms)
	if err != nil {
		return fmt.Errorf("plan: %w", err)
	}
	if pl.Destructive && !p.Destructive {
		return errors.New("the plan became destructive since it was confirmed; plan and execute it again")
	}
	log(pl.Summary)
	for _, w := range pl.Warnings {
		log("warning: " + w)
	}
	ex := &clustertools.Executor{
		Agent: s.d.Plans.Agent, Internal: memberOps{store: s.d.Plans.Members, cluster: id}, Runtime: runtimeSecrets(secrets),
		Meta: clustertools.RunMeta{RequestedBy: p.RequestedBy, AuditID: p.AuditID}, Sleep: s.d.Plans.Sleep,
		Progress: func(ev clustertools.StepEvent) {
			msg := fmt.Sprintf("[%d/%d] %s: %s", ev.Index+1, len(pl.Steps), ev.Step.Name, ev.Status)
			if ev.Err != nil {
				msg += ": " + clustertools.Sanitize(ev.Err.Error(), 500)
			}
			log(msg)
		},
	}
	return ex.Execute(ctx, pl)
}

// DBMembers implements MemberStore with the panel database.
type DBMembers struct {
	Q interface {
		GetServer(ctx context.Context, id uuid.UUID) (sqlc.Server, error)
		UpsertClusterMember(ctx context.Context, arg sqlc.UpsertClusterMemberParams) error
		DeleteClusterMember(ctx context.Context, arg sqlc.DeleteClusterMemberParams) (int64, error)
	}
	Agents Connections
	// Now is replaceable in tests (default time.Now).
	Now func() time.Time
}

// ServerMember implements MemberStore.
func (d DBMembers) ServerMember(ctx context.Context, serverID uuid.UUID, roles []string) (clustertypes.Member, error) {
	srv, err := d.Q.GetServer(ctx, serverID)
	if errors.Is(err, pgx.ErrNoRows) {
		return clustertypes.Member{}, ErrServerNotFound
	}
	if err != nil {
		return clustertypes.Member{}, err
	}
	now := time.Now
	if d.Now != nil {
		now = d.Now
	}
	return clustertypes.Member{ServerID: serverID.String(), Roles: roles, Facts: clustertypes.ServerFacts{Name: srv.Name,
		Online: d.Agents.IsConnected(serverID), InMaintenance: srv.MaintenanceUntil != nil && srv.MaintenanceUntil.After(now())}}, nil
}

// UpsertMember implements MemberStore.
func (d DBMembers) UpsertMember(ctx context.Context, clusterID, serverID uuid.UUID, roles []string) error {
	if roles == nil {
		roles = []string{}
	}
	return d.Q.UpsertClusterMember(ctx, sqlc.UpsertClusterMemberParams{ClusterID: clusterID, ServerID: serverID, Roles: roles})
}

// DeleteMember implements MemberStore.
func (d DBMembers) DeleteMember(ctx context.Context, clusterID, serverID uuid.UUID) error {
	_, err := d.Q.DeleteClusterMember(ctx, sqlc.DeleteClusterMemberParams{ClusterID: clusterID, ServerID: serverID})
	return err
}
