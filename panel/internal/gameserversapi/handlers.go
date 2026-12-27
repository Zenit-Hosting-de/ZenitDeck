package gameserversapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"unicode/utf8"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gameservers"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

// ListTemplates implements GameserverServiceHandler.
func (s *Service) ListTemplates(ctx context.Context, _ *connect.Request[apiv1.ListGameserverTemplatesRequest]) (*connect.Response[apiv1.ListGameserverTemplatesResponse], error) {
	if err := s.enabled(); err != nil {
		return nil, err
	}
	out := &apiv1.ListGameserverTemplatesResponse{}
	for _, t := range s.o.Service.Catalog().List() {
		out.Templates = append(out.Templates, templateToProto(t))
	}
	return connect.NewResponse(out), nil
}

// ListInstances implements GameserverServiceHandler.
func (s *Service) ListInstances(ctx context.Context, req *connect.Request[apiv1.ListGameserverInstancesRequest]) (*connect.Response[apiv1.ListGameserverInstancesResponse], error) {
	if err := s.enabled(); err != nil {
		return nil, err
	}
	var sid uuid.UUID
	if req.Msg.GetServerId() != "" {
		var err error
		if sid, err = parseID(req.Msg.GetServerId(), "server id"); err != nil {
			return nil, err
		}
	}
	list, err := s.o.Service.List(ctx, sid, req.Msg.GetRefresh())
	if err != nil {
		return nil, s.toConnect(err)
	}
	names := &serverNames{s: s}
	out := &apiv1.ListGameserverInstancesResponse{}
	for _, i := range list {
		out.Instances = append(out.Instances, s.instanceToProto(ctx, names, i))
	}
	return connect.NewResponse(out), nil
}

// GetInstance implements GameserverServiceHandler.
func (s *Service) GetInstance(ctx context.Context, req *connect.Request[apiv1.GetGameserverInstanceRequest]) (*connect.Response[apiv1.GetGameserverInstanceResponse], error) {
	if err := s.enabled(); err != nil {
		return nil, err
	}
	id, err := parseID(req.Msg.GetId(), "instance id")
	if err != nil {
		return nil, err
	}
	inst, err := s.o.Service.Get(ctx, id)
	if err != nil {
		return nil, s.toConnect(err)
	}
	if fresh, err := s.o.Service.Refresh(ctx, inst, req.Msg.GetPlayers()); err == nil {
		inst = fresh
	} else {
		s.o.Log.Debug("gameserver status refresh failed", "instance", id, "err", err)
	}
	return connect.NewResponse(&apiv1.GetGameserverInstanceResponse{Instance: s.instanceToProto(ctx, &serverNames{s: s}, inst)}), nil
}

// CreateInstance implements GameserverServiceHandler.
func (s *Service) CreateInstance(ctx context.Context, req *connect.Request[apiv1.CreateGameserverInstanceRequest]) (*connect.Response[apiv1.CreateGameserverInstanceResponse], error) {
	m := req.Msg
	e := actorEntry(ctx, "gameserver.create", "server", m.GetServerId())
	e.Details["name"], e.Details["template"], e.Details["game_version"] = m.GetName(), m.GetTemplateId(), m.GetGameVersion()
	e.Details["setting_keys"], e.Details["start"] = keysOf(m.GetSettings()), m.GetStart()
	if err := s.enabled(); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	sid, err := parseID(m.GetServerId(), "server id")
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	if _, err := s.server(ctx, sid); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	inst, job, err := s.o.Service.Create(ctx, gameservers.CreateInput{
		ServerID: sid, Name: m.GetName(), TemplateID: m.GetTemplateId(), GameVersion: m.GetGameVersion(),
		Settings: m.GetSettings(), Start: m.GetStart(),
	}, actor(ctx), func(tx pgx.Tx, inst gameservers.Instance, job jobs.Record) error {
		ae := e
		ae.Details = copyDetails(e.Details)
		ae.Details["instance_id"], ae.Details["job_id"] = inst.ID.String(), job.ID.String()
		return s.o.Audit.WriteTx(ctx, tx, cleanAuditEntry(ae))
	})
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	return connect.NewResponse(&apiv1.CreateGameserverInstanceResponse{
		Instance: s.instanceToProto(ctx, &serverNames{s: s}, inst), JobId: job.ID.String(),
	}), nil
}

func copyDetails(m map[string]any) map[string]any {
	out := make(map[string]any, len(m)+2)
	for k, v := range m {
		out[k] = v
	}
	return out
}

// UpdateInstance implements GameserverServiceHandler.
func (s *Service) UpdateInstance(ctx context.Context, req *connect.Request[apiv1.UpdateGameserverInstanceRequest]) (*connect.Response[apiv1.UpdateGameserverInstanceResponse], error) {
	m := req.Msg
	e := actorEntry(ctx, "gameserver.update_settings", "gameserver", m.GetId())
	e.Details["setting_keys"], e.Details["reset_keys"], e.Details["restart"] = keysOf(m.GetSettings()), m.GetResetKeys(), m.GetRestart()
	if err := s.enabled(); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	id, err := parseID(m.GetId(), "instance id")
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	auditID := audit.NewActionID()
	e.Details[audit.DetailAuditID] = auditID
	inst, err := s.o.Service.UpdateSettings(ctx, gameservers.UpdateInput{
		ID: id, ExpectedVersion: m.GetExpectedVersion(), Settings: m.GetSettings(), ResetKeys: m.GetResetKeys(), Restart: m.GetRestart(),
	}, call(ctx, auditID), func(tx pgx.Tx, inst gameservers.Instance) error {
		ae := e
		ae.Details = copyDetails(e.Details)
		ae.Details["name"], ae.Details["version"] = inst.Name, inst.Version
		return s.o.Audit.WriteTx(ctx, tx, cleanAuditEntry(ae))
	})
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	return connect.NewResponse(&apiv1.UpdateGameserverInstanceResponse{Instance: s.instanceToProto(ctx, &serverNames{s: s}, inst)}), nil
}

// DeleteInstance implements GameserverServiceHandler. It needs confirm_name
// and a fresh second factor (dangerous action, SECURITY.md 4.6).
func (s *Service) DeleteInstance(ctx context.Context, req *connect.Request[apiv1.DeleteGameserverInstanceRequest]) (*connect.Response[apiv1.DeleteGameserverInstanceResponse], error) {
	m := req.Msg
	e := actorEntry(ctx, "gameserver.delete", "gameserver", m.GetId())
	e.Details["remove_data"] = m.GetRemoveData()
	if err := s.enabled(); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	id, err := parseID(m.GetId(), "instance id")
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	if err := s.requireFreshMFA(ctx); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	_, job, err := s.o.Service.QueueDelete(ctx, id, m.GetConfirmName(), m.GetRemoveData(), actor(ctx), func(tx pgx.Tx, inst gameservers.Instance, job jobs.Record) error {
		ae := e
		ae.Details = copyDetails(e.Details)
		ae.Details["name"], ae.Details["server_id"], ae.Details["job_id"] = inst.Name, inst.ServerID.String(), job.ID.String()
		return s.o.Audit.WriteTx(ctx, tx, cleanAuditEntry(ae))
	})
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	return connect.NewResponse(&apiv1.DeleteGameserverInstanceResponse{JobId: job.ID.String()}), nil
}

func (s *Service) control(ctx context.Context, rawID, verb string) (*connect.Response[apiv1.GameserverInstanceActionResponse], error) {
	e := actorEntry(ctx, "gameserver."+verb, "gameserver", rawID)
	if err := s.enabled(); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	id, err := parseID(rawID, "instance id")
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	auditID := audit.NewActionID()
	e.Details[audit.DetailAuditID] = auditID
	inst, err := s.o.Service.Control(ctx, id, verb, call(ctx, auditID))
	if inst.Name != "" {
		e.Details["name"], e.Details["server_id"] = inst.Name, inst.ServerID.String()
	}
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	e.Details["status"] = inst.Status
	s.ok(ctx, e)
	return connect.NewResponse(&apiv1.GameserverInstanceActionResponse{Instance: s.instanceToProto(ctx, &serverNames{s: s}, inst)}), nil
}

// StartInstance implements GameserverServiceHandler.
func (s *Service) StartInstance(ctx context.Context, req *connect.Request[apiv1.GameserverInstanceActionRequest]) (*connect.Response[apiv1.GameserverInstanceActionResponse], error) {
	return s.control(ctx, req.Msg.GetId(), "start")
}

// StopInstance implements GameserverServiceHandler.
func (s *Service) StopInstance(ctx context.Context, req *connect.Request[apiv1.GameserverInstanceActionRequest]) (*connect.Response[apiv1.GameserverInstanceActionResponse], error) {
	return s.control(ctx, req.Msg.GetId(), "stop")
}

// RestartInstance implements GameserverServiceHandler.
func (s *Service) RestartInstance(ctx context.Context, req *connect.Request[apiv1.GameserverInstanceActionRequest]) (*connect.Response[apiv1.GameserverInstanceActionResponse], error) {
	return s.control(ctx, req.Msg.GetId(), "restart")
}

// UpdateGame implements GameserverServiceHandler.
func (s *Service) UpdateGame(ctx context.Context, req *connect.Request[apiv1.UpdateGameRequest]) (*connect.Response[apiv1.UpdateGameResponse], error) {
	m := req.Msg
	e := actorEntry(ctx, "gameserver.update_game", "gameserver", m.GetId())
	e.Details["game_version"], e.Details["validate"] = m.GetGameVersion(), m.GetValidate()
	if err := s.enabled(); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	id, err := parseID(m.GetId(), "instance id")
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	_, job, err := s.o.Service.QueueUpdate(ctx, id, m.GetGameVersion(), m.GetValidate(), actor(ctx), func(tx pgx.Tx, inst gameservers.Instance, job jobs.Record) error {
		ae := e
		ae.Details = copyDetails(e.Details)
		ae.Details["name"], ae.Details["server_id"], ae.Details["job_id"] = inst.Name, inst.ServerID.String(), job.ID.String()
		return s.o.Audit.WriteTx(ctx, tx, cleanAuditEntry(ae))
	})
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	return connect.NewResponse(&apiv1.UpdateGameResponse{JobId: job.ID.String()}), nil
}

// CheckGameUpdates implements GameserverServiceHandler.
func (s *Service) CheckGameUpdates(ctx context.Context, req *connect.Request[apiv1.CheckGameUpdatesRequest]) (*connect.Response[apiv1.CheckGameUpdatesResponse], error) {
	m := req.Msg
	e := actorEntry(ctx, "gameserver.check_updates", "server", m.GetServerId())
	if err := s.enabled(); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	var sid uuid.UUID
	if m.GetServerId() != "" {
		var err error
		if sid, err = parseID(m.GetServerId(), "server id"); err != nil {
			return nil, s.fail(ctx, e, err)
		}
		if _, err := s.server(ctx, sid); err != nil {
			return nil, s.fail(ctx, e, err)
		}
	}
	job, err := s.o.Service.QueueUpdateCheck(ctx, sid, actor(ctx), func(tx pgx.Tx, job jobs.Record, existing bool) error {
		ae := e
		ae.Details = copyDetails(e.Details)
		ae.Details["job_id"] = job.ID.String()
		if existing {
			// A check with the same scope was already queued or running;
			// the request is answered with that job.
			ae.Details["deduplicated"] = true
		}
		return s.o.Audit.WriteTx(ctx, tx, cleanAuditEntry(ae))
	})
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	return connect.NewResponse(&apiv1.CheckGameUpdatesResponse{JobId: job.ID.String()}), nil
}

// SendConsoleCommand implements GameserverServiceHandler.
func (s *Service) SendConsoleCommand(ctx context.Context, req *connect.Request[apiv1.SendGameserverConsoleCommandRequest]) (*connect.Response[apiv1.SendGameserverConsoleCommandResponse], error) {
	m := req.Msg
	e := actorEntry(ctx, "gameserver.console_command", "gameserver", m.GetId())
	e.Details["command"] = auditCommand(m.GetCommand())
	if err := s.enabled(); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	if err := s.consoleRole(ctx); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	id, err := parseID(m.GetId(), "instance id")
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	auditID := audit.NewActionID()
	e.Details[audit.DetailAuditID] = auditID
	inst, out, err := s.o.Service.ConsoleCommand(ctx, id, m.GetCommand(), call(ctx, auditID))
	if inst.Name != "" {
		e.Details["name"], e.Details["server_id"] = inst.Name, inst.ServerID.String()
	}
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	s.ok(ctx, e)
	return connect.NewResponse(&apiv1.SendGameserverConsoleCommandResponse{Output: out}), nil
}

// auditCommand keeps the first 200 bytes of a console command plus its
// SHA-256 (the command is operator input; game passwords are not part of
// console commands of the built-in templates).
func auditCommand(cmd string) map[string]any {
	h := sha256.Sum256([]byte(cmd))
	c := cmd
	if len(c) > 200 {
		c = c[:200]
		for len(c) > 0 && !utf8.ValidString(c) {
			c = c[:len(c)-1]
		}
	}
	return map[string]any{"text": c, "bytes": len(cmd), "sha256": hex.EncodeToString(h[:])}
}
