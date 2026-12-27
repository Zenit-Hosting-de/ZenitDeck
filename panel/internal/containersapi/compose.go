package containersapi

import (
	"context"
	"errors"
	"slices"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/containers"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

func (s *Service) needLibrary() error {
	if s.o.Library == nil || s.o.Runner == nil {
		return unavailable("the stack library")
	}
	return nil
}

// auditHook writes e inside the library transaction (result ok).
func (s *Service) auditHook(ctx context.Context, e *audit.Entry) func(tx pgx.Tx, st containers.Stack) error {
	return func(tx pgx.Tx, st containers.Stack) error {
		e.TargetID = st.ID.String()
		e.Details["name"] = st.Name
		e.Details["version"] = st.Version
		e.Result = audit.ResultOK
		return s.o.Audit.WriteTx(ctx, tx, cleanAuditEntry(*e))
	}
}

// stackDetails adds the non-secret description of a stack change.
func stackDetails(e audit.Entry, yaml string, env map[string]string, removed []string, targets []string, allow bool) {
	e.Details["compose_sha256"] = sha256Hex(yaml)
	e.Details["compose_bytes"] = len(yaml)
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	e.Details["env_keys_set"] = keys // values are secret and never audited
	if len(removed) > 0 {
		e.Details["env_keys_removed"] = removed
	}
	e.Details["target_server_ids"] = targets
	e.Details["allow_privileged"] = allow
}

// ListStacks implements ComposeServiceHandler.
func (s *Service) ListStacks(ctx context.Context, _ *connect.Request[apiv1.ListComposeStacksRequest]) (*connect.Response[apiv1.ListComposeStacksResponse], error) {
	if err := s.needLibrary(); err != nil {
		return nil, err
	}
	sts, err := s.o.Library.List(ctx)
	if err != nil {
		return nil, s.toConnect(err)
	}
	out := &apiv1.ListComposeStacksResponse{}
	for _, st := range sts {
		out.Stacks = append(out.Stacks, stackToProto(st))
	}
	return connect.NewResponse(out), nil
}

// GetStack implements ComposeServiceHandler.
func (s *Service) GetStack(ctx context.Context, req *connect.Request[apiv1.GetComposeStackRequest]) (*connect.Response[apiv1.GetComposeStackResponse], error) {
	if err := s.needLibrary(); err != nil {
		return nil, err
	}
	id, err := parseID(req.Msg.GetId(), "stack id")
	if err != nil {
		return nil, err
	}
	st, err := s.o.Library.Get(ctx, id)
	if err != nil {
		return nil, s.toConnect(err)
	}
	deps, err := s.o.Library.Deployments(ctx, id, uuid.Nil)
	if err != nil {
		return nil, s.toConnect(err)
	}
	out := &apiv1.GetComposeStackResponse{Stack: stackToProto(st)}
	for _, d := range deps {
		out.Deployments = append(out.Deployments, deploymentRowToProto(d))
	}
	return connect.NewResponse(out), nil
}

// CreateStack implements ComposeServiceHandler.
func (s *Service) CreateStack(ctx context.Context, req *connect.Request[apiv1.CreateComposeStackRequest]) (*connect.Response[apiv1.CreateComposeStackResponse], error) {
	m := req.Msg
	e := actorEntry(ctx, "compose.stack.create", "compose_stack", "")
	e.Details["name"] = m.GetName()
	stackDetails(e, m.GetComposeYaml(), m.GetEnv(), nil, m.GetTargetServerIds(), m.GetAllowPrivileged())
	if err := s.needLibrary(); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	targets, err := parseIDs(m.GetTargetServerIds(), "server id")
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	st, err := s.o.Library.Create(ctx, containers.StackInput{
		Name: m.GetName(), Description: m.GetDescription(), ComposeYAML: m.GetComposeYaml(), Env: m.GetEnv(),
		Targets: targets, AllowPrivileged: m.GetAllowPrivileged(),
	}, actor(ctx), containers.Hooks{Authorize: s.privilegedGuard(ctx, e), Audit: s.auditHook(ctx, &e)})
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	return connect.NewResponse(&apiv1.CreateComposeStackResponse{Stack: stackToProto(st)}), nil
}

// UpdateStack implements ComposeServiceHandler.
func (s *Service) UpdateStack(ctx context.Context, req *connect.Request[apiv1.UpdateComposeStackRequest]) (*connect.Response[apiv1.UpdateComposeStackResponse], error) {
	m := req.Msg
	e := actorEntry(ctx, "compose.stack.update", "compose_stack", m.GetId())
	e.Details["expected_version"] = m.GetExpectedVersion()
	stackDetails(e, m.GetComposeYaml(), m.GetEnv(), m.GetRemoveEnvKeys(), m.GetTargetServerIds(), m.GetAllowPrivileged())
	if err := s.needLibrary(); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	id, err := parseID(m.GetId(), "stack id")
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	targets, err := parseIDs(m.GetTargetServerIds(), "server id")
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	st, err := s.o.Library.Update(ctx, id, containers.StackInput{
		Description: m.GetDescription(), ComposeYAML: m.GetComposeYaml(), Env: m.GetEnv(), RemoveEnvKeys: m.GetRemoveEnvKeys(),
		Targets: targets, AllowPrivileged: m.GetAllowPrivileged(), ExpectedVersion: m.GetExpectedVersion(),
	}, actor(ctx), containers.Hooks{Authorize: s.privilegedGuard(ctx, e), Audit: s.auditHook(ctx, &e)})
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	return connect.NewResponse(&apiv1.UpdateComposeStackResponse{Stack: stackToProto(st)}), nil
}

// DeleteStack implements ComposeServiceHandler.
func (s *Service) DeleteStack(ctx context.Context, req *connect.Request[apiv1.DeleteComposeStackRequest]) (*connect.Response[apiv1.DeleteComposeStackResponse], error) {
	m := req.Msg
	e := actorEntry(ctx, "compose.stack.delete", "compose_stack", m.GetId())
	e.Details["confirm_name"] = m.GetConfirmName()
	if err := s.needLibrary(); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	id, err := parseID(m.GetId(), "stack id")
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	if err := s.requireFreshMFA(ctx); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	if _, err := s.o.Library.Delete(ctx, id, m.GetConfirmName(), containers.Hooks{Audit: s.auditHook(ctx, &e)}); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	return connect.NewResponse(&apiv1.DeleteComposeStackResponse{}), nil
}

// DeployStack implements ComposeServiceHandler.
func (s *Service) DeployStack(ctx context.Context, req *connect.Request[apiv1.DeployComposeStackRequest]) (*connect.Response[apiv1.DeployComposeStackResponse], error) {
	m := req.Msg
	e := actorEntry(ctx, "compose.stack.deploy", "compose_stack", m.GetId())
	e.Details["server_ids"], e.Details["pull"], e.Details["allow_privileged"] = m.GetServerIds(), m.GetPull(), m.GetAllowPrivileged()
	if err := s.needLibrary(); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	id, err := parseID(m.GetId(), "stack id")
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	servers, err := parseIDs(m.GetServerIds(), "server id")
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	var deps []containers.Deployment
	st, out, err := s.o.Library.Deploy(ctx, containers.DeployInput{StackID: id, Servers: servers, Pull: m.GetPull(), AllowPrivileged: m.GetAllowPrivileged()},
		actor(ctx), containers.Hooks{
			Authorize:   s.privilegedGuard(ctx, e),
			Deployments: func(d []containers.Deployment) { deps = d },
			Audit: func(tx pgx.Tx, st containers.Stack) error {
				jobIDs, srvIDs := make([]string, 0, len(deps)), make([]string, 0, len(deps))
				for _, d := range deps {
					jobIDs, srvIDs = append(jobIDs, d.JobID.String()), append(srvIDs, d.ServerID.String())
				}
				e.Details["job_ids"], e.Details["deployed_server_ids"] = jobIDs, srvIDs
				return s.auditHook(ctx, &e)(tx, st)
			},
		})
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	resp := &apiv1.DeployComposeStackResponse{}
	for _, d := range out {
		resp.JobIds = append(resp.JobIds, d.JobID.String())
		resp.Deployments = append(resp.Deployments, deploymentToProto(d.ComposeDeployment, st.Name))
	}
	return connect.NewResponse(resp), nil
}

// StopStack implements ComposeServiceHandler.
func (s *Service) StopStack(ctx context.Context, req *connect.Request[apiv1.StopComposeStackRequest]) (*connect.Response[apiv1.StopComposeStackResponse], error) {
	m := req.Msg
	auditID := audit.NewActionID()
	e := actorEntry(ctx, "compose.stack.stop", "compose_stack", m.GetId())
	e.Details["server_id"], e.Details["remove_volumes"], e.Details[audit.DetailAuditID] = m.GetServerId(), m.GetRemoveVolumes(), auditID
	if err := s.needLibrary(); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	id, err := parseID(m.GetId(), "stack id")
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	c, err := s.serverCall(ctx, m.GetServerId(), auditID)
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	st, err := s.o.Library.Get(ctx, id)
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	e.Details["name"] = st.Name
	if m.GetRemoveVolumes() {
		// Deleting the volume data is a dangerous action (SECURITY.md 4.6).
		e.Details["confirm_name"] = m.GetConfirmName()
		if m.GetConfirmName() != st.Name {
			return nil, s.fail(ctx, e, invalid(errors.New("confirm_name must equal the stack name to remove its volumes")))
		}
		if err := s.requireFreshMFA(ctx); err != nil {
			return nil, s.fail(ctx, e, err)
		}
	}
	d, out, err := s.o.Runner.Stop(ctx, c, id, m.GetRemoveVolumes())
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	s.ok(ctx, e)
	resp := &apiv1.StopComposeStackResponse{Output: out}
	if d.ID != uuid.Nil {
		resp.Deployment = deploymentToProto(d, st.Name)
	}
	return connect.NewResponse(resp), nil
}

// ListDeployments implements ComposeServiceHandler.
func (s *Service) ListDeployments(ctx context.Context, req *connect.Request[apiv1.ListComposeDeploymentsRequest]) (*connect.Response[apiv1.ListComposeDeploymentsResponse], error) {
	if err := s.needLibrary(); err != nil {
		return nil, err
	}
	var stackID, serverID uuid.UUID
	var err error
	if req.Msg.GetStackId() != "" {
		if stackID, err = parseID(req.Msg.GetStackId(), "stack id"); err != nil {
			return nil, err
		}
	}
	if req.Msg.GetServerId() != "" {
		if serverID, err = parseID(req.Msg.GetServerId(), "server id"); err != nil {
			return nil, err
		}
	}
	rows, err := s.o.Library.Deployments(ctx, stackID, serverID)
	if err != nil {
		return nil, s.toConnect(err)
	}
	out := &apiv1.ListComposeDeploymentsResponse{}
	for _, r := range rows {
		out.Deployments = append(out.Deployments, deploymentRowToProto(r))
	}
	return connect.NewResponse(out), nil
}

// ComposePs implements ComposeServiceHandler.
func (s *Service) ComposePs(ctx context.Context, req *connect.Request[apiv1.ComposePsRequest]) (*connect.Response[apiv1.ComposePsResponse], error) {
	if err := s.needLibrary(); err != nil {
		return nil, err
	}
	id, err := parseID(req.Msg.GetId(), "stack id")
	if err != nil {
		return nil, err
	}
	c, err := s.serverCall(ctx, req.Msg.GetServerId(), "")
	if err != nil {
		return nil, err
	}
	st, err := s.o.Library.Get(ctx, id)
	if err != nil {
		return nil, s.toConnect(err)
	}
	cs, err := s.o.Service.ComposePs(ctx, c, st.Name)
	if err != nil {
		return nil, s.toConnect(err)
	}
	return connect.NewResponse(&apiv1.ComposePsResponse{Containers: containersToProto(cs)}), nil
}
