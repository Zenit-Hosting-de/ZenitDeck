package provisioningapi

import (
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/provisioning"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

func ts(t *time.Time) *timestamppb.Timestamp {
	if t == nil || t.IsZero() {
		return nil
	}
	return timestamppb.New(*t)
}

func tsv(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t)
}

func reportToProto(r clustertypes.PreflightReport) *apiv1.ProvPreflightReport {
	out := &apiv1.ProvPreflightReport{Ok: r.OK()}
	for _, c := range r.Checks {
		out.Checks = append(out.Checks, &apiv1.ProvPreflightCheck{Name: c.Name, ServerId: c.ServerID, Ok: c.OK,
			Blocking: c.Blocking, Message: c.Message})
	}
	return out
}

var runStatus = map[string]apiv1.ProvRunStatus{
	provisioning.RunPlanned:   apiv1.ProvRunStatus_PROV_RUN_STATUS_PLANNED,
	provisioning.RunQueued:    apiv1.ProvRunStatus_PROV_RUN_STATUS_QUEUED,
	provisioning.RunRunning:   apiv1.ProvRunStatus_PROV_RUN_STATUS_RUNNING,
	provisioning.RunSucceeded: apiv1.ProvRunStatus_PROV_RUN_STATUS_SUCCEEDED,
	provisioning.RunFailed:    apiv1.ProvRunStatus_PROV_RUN_STATUS_FAILED,
	provisioning.RunCanceled:  apiv1.ProvRunStatus_PROV_RUN_STATUS_CANCELED,
	provisioning.RunExpired:   apiv1.ProvRunStatus_PROV_RUN_STATUS_EXPIRED,
}

// planToProto converts the plan of a run. Steps carry their state when the
// run was loaded with GetRun; plans never contain secrets (NodeOp runtime
// fields are not serialized and not converted).
func planToProto(r provisioning.Run) *apiv1.ProvPlan {
	p := r.Plan
	out := &apiv1.ProvPlan{RunId: r.ID.String(), ClusterId: r.ClusterID.String(), ClusterName: r.ClusterName,
		Distribution: r.Distribution, Operation: string(r.Operation), Summary: p.Summary, Warnings: p.Warnings,
		Destructive: p.Destructive || r.Destructive, MaxFailures: int32(p.MaxFailures), TargetVersion: p.TargetVersion,
		Batches: int32(p.Batches()), ExpiresAt: tsv(r.ExpiresAt)}
	states := map[int]provisioning.StepState{}
	for _, s := range r.Steps {
		states[s.Index] = s
	}
	for i, s := range p.Steps {
		ps := &apiv1.ProvStep{Index: int32(i), Batch: int32(s.Batch), Kind: string(s.Kind), Name: s.Name, ServerId: s.ServerID,
			NodeName: s.NodeName, Tolerable: s.Tolerable, TimeoutSeconds: int32(s.TimeoutSeconds),
			PauseAfterSeconds: int32(s.PauseAfterSeconds), Status: provisioning.StepPending}
		if s.Op != nil {
			ps.Op = string(s.Op.Kind)
		}
		if st, ok := states[i]; ok {
			ps.Status, ps.Message, ps.Error, ps.StartedAt, ps.FinishedAt = st.Status, st.Message, st.Error, ts(st.StartedAt), ts(st.FinishedAt)
		}
		out.Steps = append(out.Steps, ps)
	}
	return out
}

func runToProto(r provisioning.Run) *apiv1.ProvRun {
	out := &apiv1.ProvRun{Plan: planToProto(r), Status: runStatus[r.Status], CurrentBatch: int32(r.CurrentBatch),
		Failures: int32(r.Failures), Error: r.Error, CreatedBy: r.CreatedBy, ConfirmedBy: r.ConfirmedBy,
		CreatedAt: tsv(r.CreatedAt), StartedAt: ts(r.StartedAt), FinishedAt: ts(r.FinishedAt)}
	if r.JobID.Valid {
		out.JobId = r.JobID.UUID.String()
	}
	return out
}

func snapshotToProto(s provisioning.Snapshot) *apiv1.ProvSnapshot {
	out := &apiv1.ProvSnapshot{Id: s.ID.String(), ClusterId: s.ClusterID.String(), Name: s.Name, Location: s.Location,
		Storage: s.Storage, SizeBytes: s.Size, Kind: s.Kind, CreatedBy: s.CreatedBy, CreatedAt: tsv(s.CreatedAt)}
	if s.ServerID.Valid {
		out.ServerId = s.ServerID.UUID.String()
	}
	return out
}
