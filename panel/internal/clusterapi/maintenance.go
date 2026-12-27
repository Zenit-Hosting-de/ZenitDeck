package clusterapi

import (
	"context"
	"errors"

	"connectrpc.com/connect"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/maintenance"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

func windowToProto(w maintenance.Window) *apiv1.MaintenanceWindow {
	return &apiv1.MaintenanceWindow{ServerId: w.ServerID.String(), ServerName: w.ServerName, Until: ts(w.Until),
		Reason: w.Reason, SetBy: w.SetBy}
}

// maintenanceErr maps errors of maintenance.Service (audited there).
func (s *Service) maintenanceErr(what string, err error) error {
	switch {
	case errors.Is(err, maintenance.ErrInvalid):
		return connect.NewError(connect.CodeInvalidArgument, err)
	case errors.Is(err, maintenance.ErrNotFound):
		return notFound("server")
	case errors.Is(err, maintenance.ErrHook):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	}
	return s.internal(what, err)
}

// SetMaintenance implements MaintenanceServiceHandler.
func (s *Service) SetMaintenance(ctx context.Context, req *connect.Request[apiv1.SetMaintenanceRequest]) (*connect.Response[apiv1.SetMaintenanceResponse], error) {
	m := req.Msg
	e := actorEntry(ctx, "server.maintenance.set", "server", "")
	if err := requireRole(ctx, auth.RoleOperator, "operator role required"); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	id, err := parseID(m.GetServerId(), "server id")
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	if m.GetUntil() == nil || m.GetUntil().CheckValid() != nil {
		e.TargetID = id.String()
		return nil, s.fail(ctx, e, invalidf("until is required"))
	}
	w, err := s.d.Maintenance.Set(ctx, maintenanceActor(ctx), id, m.GetUntil().AsTime(), m.GetReason())
	if err != nil {
		return nil, s.maintenanceErr("set maintenance", err)
	}
	return connect.NewResponse(&apiv1.SetMaintenanceResponse{Window: windowToProto(w)}), nil
}

// ClearMaintenance implements MaintenanceServiceHandler.
func (s *Service) ClearMaintenance(ctx context.Context, req *connect.Request[apiv1.ClearMaintenanceRequest]) (*connect.Response[apiv1.ClearMaintenanceResponse], error) {
	e := actorEntry(ctx, "server.maintenance.clear", "server", "")
	if err := requireRole(ctx, auth.RoleOperator, "operator role required"); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	id, err := parseID(req.Msg.GetServerId(), "server id")
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	if err := s.d.Maintenance.Clear(ctx, maintenanceActor(ctx), id); err != nil {
		return nil, s.maintenanceErr("clear maintenance", err)
	}
	return connect.NewResponse(&apiv1.ClearMaintenanceResponse{}), nil
}

// ListMaintenance implements MaintenanceServiceHandler (active windows).
func (s *Service) ListMaintenance(ctx context.Context, _ *connect.Request[apiv1.ListMaintenanceRequest]) (*connect.Response[apiv1.ListMaintenanceResponse], error) {
	ws, err := s.d.Maintenance.List(ctx)
	if err != nil {
		return nil, s.internal("list maintenance", err)
	}
	out := &apiv1.ListMaintenanceResponse{}
	for _, w := range ws {
		out.Windows = append(out.Windows, windowToProto(w))
	}
	return connect.NewResponse(out), nil
}
