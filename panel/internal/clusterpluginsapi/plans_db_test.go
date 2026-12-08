package clusterpluginsapi

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	ct "github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/clustertools/clustertoolstest"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

// fakeMemberQueries is the server table and the membership rows of DBMembers.
type fakeMemberQueries struct {
	servers map[uuid.UUID]sqlc.Server
	err     error
	upserts []sqlc.UpsertClusterMemberParams
	deletes []sqlc.DeleteClusterMemberParams
}

func (f *fakeMemberQueries) GetServer(_ context.Context, id uuid.UUID) (sqlc.Server, error) {
	if f.err != nil {
		return sqlc.Server{}, f.err
	}
	s, ok := f.servers[id]
	if !ok {
		return s, pgx.ErrNoRows
	}
	return s, nil
}

func (f *fakeMemberQueries) UpsertClusterMember(_ context.Context, arg sqlc.UpsertClusterMemberParams) error {
	f.upserts = append(f.upserts, arg)
	return f.err
}

func (f *fakeMemberQueries) DeleteClusterMember(_ context.Context, arg sqlc.DeleteClusterMemberParams) (int64, error) {
	f.deletes = append(f.deletes, arg)
	return 1, f.err
}

func TestDBMembers(t *testing.T) {
	ctx := context.Background()
	until := now.Add(time.Hour)
	past := now.Add(-time.Hour)
	q := &fakeMemberQueries{servers: map[uuid.UUID]sqlc.Server{
		ct.ID(1): {ID: ct.ID(1), Name: "pve1", MaintenanceUntil: &until},
		ct.ID(2): {ID: ct.ID(2), Name: "pve2", MaintenanceUntil: &past},
	}}
	d := DBMembers{Q: q, Agents: conns{ct.ID(2): true}, Now: func() time.Time { return now }}

	m, err := d.ServerMember(ctx, ct.ID(1), []string{"mon"})
	if err != nil || m.ServerID != ct.ID(1).String() || m.Facts.Name != "pve1" || m.Facts.Online || !m.Facts.InMaintenance ||
		!slices.Equal(m.Roles, []string{"mon"}) {
		t.Fatalf("member 1: %+v %v", m, err)
	}
	m, err = d.ServerMember(ctx, ct.ID(2), nil)
	if err != nil || !m.Facts.Online || m.Facts.InMaintenance {
		t.Fatalf("member 2 (maintenance over): %+v %v", m, err)
	}
	if _, err := d.ServerMember(ctx, ct.ID(9), nil); !errors.Is(err, ErrServerNotFound) {
		t.Fatalf("unknown server: %v", err)
	}

	cluster := ct.ID(7)
	if err := d.UpsertMember(ctx, cluster, ct.ID(1), nil); err != nil {
		t.Fatal(err)
	}
	if len(q.upserts) != 1 || q.upserts[0].Roles == nil || len(q.upserts[0].Roles) != 0 || q.upserts[0].ClusterID != cluster {
		t.Fatalf("upsert without roles must store an empty array: %+v", q.upserts)
	}
	if err := d.DeleteMember(ctx, cluster, ct.ID(2)); err != nil || len(q.deletes) != 1 || q.deletes[0].ServerID != ct.ID(2) {
		t.Fatalf("delete: %v %+v", err, q.deletes)
	}

	q.err = errors.New("db down")
	if _, err := d.ServerMember(ctx, ct.ID(1), nil); err == nil || errors.Is(err, ErrServerNotFound) {
		t.Fatalf("db error must pass through: %v", err)
	}
}

func TestPlanMembersRefusals(t *testing.T) {
	op := as(auth.RoleOperator, time.Hour)
	tests := []struct {
		name string
		req  *apiv1.PlanPluginMembersRequest
		want connect.Code
	}{
		{"no operation", &apiv1.PlanPluginMembersRequest{ClusterId: pve3ID.String(),
			Members: []*apiv1.PluginPlanMember{{ServerId: ct.ID(4).String()}}}, connect.CodeInvalidArgument},
		{"invalid server id", &apiv1.PlanPluginMembersRequest{ClusterId: pve3ID.String(), Operation: apiv1.PluginMemberOperation_PLUGIN_MEMBER_OPERATION_JOIN,
			Members: []*apiv1.PluginPlanMember{{ServerId: "pve4"}}}, connect.CodeInvalidArgument},
		{"invalid cluster id", &apiv1.PlanPluginMembersRequest{ClusterId: "x", Operation: apiv1.PluginMemberOperation_PLUGIN_MEMBER_OPERATION_JOIN,
			Members: []*apiv1.PluginPlanMember{{ServerId: ct.ID(4).String()}}}, connect.CodeInvalidArgument},
		{"not a plugin cluster", &apiv1.PlanPluginMembersRequest{ClusterId: genericID.String(), Operation: apiv1.PluginMemberOperation_PLUGIN_MEMBER_OPERATION_JOIN,
			Members: []*apiv1.PluginPlanMember{{ServerId: ct.ID(4).String()}}}, connect.CodeFailedPrecondition},
		{"unknown cluster", &apiv1.PlanPluginMembersRequest{ClusterId: uuid.NewString(), Operation: apiv1.PluginMemberOperation_PLUGIN_MEMBER_OPERATION_JOIN,
			Members: []*apiv1.PluginPlanMember{{ServerId: ct.ID(4).String()}}}, connect.CodeNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newPlanEnv(t, `{}`)
			if _, err := env.svc.PlanMembers(op, connect.NewRequest(tt.req)); code(err) != tt.want {
				t.Fatalf("err = %v, want %s", err, tt.want)
			}
			if len(env.queue.jobs) != 0 || len(env.members.changes) != 0 {
				t.Fatal("PlanMembers changed something")
			}
		})
	}
}
