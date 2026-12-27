package rollout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/drift"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
)

// PlanBatches splits n targets (in order) into batches of batchSize and
// returns the batch number of every target.
func PlanBatches(n, batchSize int) []int {
	if batchSize < 1 {
		batchSize = 1
	}
	out := make([]int, n)
	for i := range out {
		out[i] = i / batchSize
	}
	return out
}

// Candidate is a resolved target server.
type Candidate struct {
	ServerID         uuid.UUID
	Name             string
	Roles            []string
	MaintenanceUntil *time.Time
}

// InMaintenance reports whether the server is in maintenance at t.
func (c Candidate) InMaintenance(t time.Time) bool {
	return c.MaintenanceUntil != nil && c.MaintenanceUntil.After(t)
}

// PlannedStep is a step of a plan before it is stored.
type PlannedStep struct {
	Index      int
	Batch      int
	ServerID   uuid.UUID
	ServerName string
	Action     Action
	// Skip is set for steps that will not run (maintenance); the reason is
	// the message.
	Skip    bool
	Message string
}

// Plan is the result of planning a rollout.
type Plan struct {
	Steps        []PlannedStep
	TotalBatches int
	Info         PlanInfo
}

// BuildPlan assigns batches: servers in maintenance (unless included) are
// skipped and do not take a batch slot; they are listed in batch 0.
// stepAction returns the per server action (nil = server not affected).
func BuildPlan(cands []Candidate, s Strategy, includeMaintenance bool, now time.Time, stepAction func(Candidate) *Action) Plan {
	var (
		p        Plan
		run      []Candidate
		runActs  []Action
		skipped  []Candidate
		skipActs []Action
	)
	for _, c := range cands {
		a := stepAction(c)
		if a == nil {
			continue
		}
		if c.InMaintenance(now) && !includeMaintenance {
			skipped = append(skipped, c)
			skipActs = append(skipActs, *a)
			continue
		}
		run = append(run, c)
		runActs = append(runActs, *a)
	}
	batches := PlanBatches(len(run), s.BatchSize)
	idx := 0
	for i, c := range run {
		p.Steps = append(p.Steps, PlannedStep{Index: idx, Batch: batches[i], ServerID: c.ServerID, ServerName: textutil.Clean(c.Name, 256), Action: runActs[i]})
		idx++
	}
	for i, c := range skipped {
		p.Steps = append(p.Steps, PlannedStep{Index: idx, Batch: 0, ServerID: c.ServerID, ServerName: textutil.Clean(c.Name, 256), Action: skipActs[i],
			Skip: true, Message: "in maintenance until " + c.MaintenanceUntil.UTC().Format(time.RFC3339)})
		idx++
	}
	if len(run) > 0 {
		p.TotalBatches = batches[len(batches)-1] + 1
	}
	p.Info.Summary = fmt.Sprintf("%d servers in %d batches of up to %d", len(run), p.TotalBatches, s.BatchSize)
	if len(skipped) > 0 {
		p.Info.Warnings = append(p.Info.Warnings, fmt.Sprintf("%d servers in maintenance are skipped", len(skipped)))
	}
	if includeMaintenance {
		for _, c := range run {
			if c.InMaintenance(now) {
				p.Info.Warnings = append(p.Info.Warnings, fmt.Sprintf("%s is in maintenance and included", textutil.Clean(c.Name, 256)))
			}
		}
	}
	return p
}

// PlanStore is the database access for planning (*sqlc.Queries).
type PlanStore interface {
	GetLogicalCluster(ctx context.Context, id uuid.UUID) (sqlc.LogicalCluster, error)
	ListClusterMembers(ctx context.Context, clusterID uuid.UUID) ([]sqlc.ListClusterMembersRow, error)
	GetServersByIDs(ctx context.Context, ids []uuid.UUID) ([]sqlc.GetServersByIDsRow, error)
	ListServersWithLabels(ctx context.Context) ([]sqlc.ListServersWithLabelsRow, error)
	ListConfigItems(ctx context.Context, clusterID uuid.UUID) ([]sqlc.ClusterConfigItem, error)
	ListDriftReports(ctx context.Context, clusterID uuid.UUID) ([]sqlc.ListDriftReportsRow, error)
}

var _ PlanStore = (*sqlc.Queries)(nil)

// Errors of planning, mapped to API codes by the caller.
var (
	ErrNotFound = errors.New("not found")
	ErrInvalid  = errors.New("invalid request")
)

func invalidf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

// resolveTarget returns the target servers in a stable order (by name).
func resolveTarget(ctx context.Context, st PlanStore, t Target) ([]Candidate, error) {
	var out []Candidate
	switch {
	case t.ClusterID != nil:
		if _, err := st.GetLogicalCluster(ctx, *t.ClusterID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, fmt.Errorf("%w: cluster", ErrNotFound)
			}
			return nil, err
		}
		rows, err := st.ListClusterMembers(ctx, *t.ClusterID)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			if !drift.Applies(t.Roles, r.Roles) {
				continue
			}
			out = append(out, Candidate{ServerID: r.ServerID, Name: textutil.Clean(r.ServerName, 256), Roles: r.Roles, MaintenanceUntil: r.MaintenanceUntil})
		}
	case len(t.ServerIDs) > 0:
		rows, err := st.GetServersByIDs(ctx, t.ServerIDs)
		if err != nil {
			return nil, err
		}
		if len(rows) != len(t.ServerIDs) {
			return nil, fmt.Errorf("%w: server", ErrNotFound)
		}
		for _, r := range rows {
			out = append(out, Candidate{ServerID: r.ID, Name: textutil.Clean(r.Name, 256), MaintenanceUntil: r.MaintenanceUntil})
		}
	default:
		rows, err := st.ListServersWithLabels(ctx)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			var labels map[string]string
			if err := json.Unmarshal(r.Labels, &labels); err != nil {
				continue
			}
			if matchLabels(labels, t.Labels) {
				out = append(out, Candidate{ServerID: r.ID, Name: textutil.Clean(r.Name, 256), MaintenanceUntil: r.MaintenanceUntil})
			}
		}
	}
	return out, nil
}

func matchLabels(have, selector map[string]string) bool {
	for k, v := range selector {
		if got, ok := have[k]; !ok || got != v {
			return false
		}
	}
	return true
}

// reconcileItems loads the items of a reconcile action (all if ids is empty).
func reconcileItems(ctx context.Context, st PlanStore, clusterID uuid.UUID, ids []uuid.UUID) ([]drift.Item, error) {
	rows, err := st.ListConfigItems(ctx, clusterID)
	if err != nil {
		return nil, err
	}
	var items []drift.Item
	for _, r := range rows {
		if len(ids) == 0 || slices.Contains(ids, r.ID) {
			items = append(items, drift.ItemFromRow(r))
		}
	}
	if len(ids) > 0 && len(items) != len(ids) {
		return nil, fmt.Errorf("%w: config item", ErrNotFound)
	}
	if len(items) == 0 {
		return nil, invalidf("the cluster has no configuration items")
	}
	return items, nil
}

// driftedServers returns the servers whose last report for one of the items
// is not in sync, failed, is stale, or missing.
func driftedServers(ctx context.Context, st PlanStore, clusterID uuid.UUID, items []drift.Item, members []Candidate) (map[uuid.UUID]bool, error) {
	reports, err := st.ListDriftReports(ctx, clusterID)
	if err != nil {
		return nil, err
	}
	type key struct{ item, server uuid.UUID }
	ok := map[key]bool{}
	for _, r := range reports {
		ok[key{r.ItemID, r.ServerID}] = r.InSync && r.Error == "" && r.ItemVersion == r.CurrentVersion
	}
	out := map[uuid.UUID]bool{}
	for _, m := range members {
		for _, it := range items {
			if drift.Applies(it.Roles, m.Roles) && !ok[key{it.ID, m.ServerID}] {
				out[m.ServerID] = true
			}
		}
	}
	return out, nil
}
