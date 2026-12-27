package rollout

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/drift"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/enroll"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/updates"
)

// Workflow kinds.
const (
	KindRollout   = "rollout"
	KindReconcile = "cluster.reconcile"
)

// Status is the state of a workflow.
type Status string

// Workflow states (workflows.status).
const (
	StatusPending         Status = "pending"
	StatusRunning         Status = "running"
	StatusPaused          Status = "paused"
	StatusPausedOnFailure Status = "paused_on_failure"
	StatusSucceeded       Status = "succeeded"
	StatusFailed          Status = "failed"
	StatusAborted         Status = "aborted"
)

// Final reports whether s is final.
func (s Status) Final() bool {
	return s == StatusSucceeded || s == StatusFailed || s == StatusAborted
}

// StepStatus is the state of a step.
type StepStatus string

// Step states (workflow_steps.status).
const (
	StepPending   StepStatus = "pending"
	StepRunning   StepStatus = "running"
	StepSucceeded StepStatus = "succeeded"
	StepFailed    StepStatus = "failed"
	StepSkipped   StepStatus = "skipped"
	StepAborted   StepStatus = "aborted"
)

// Open reports whether the step still has to run.
func (s StepStatus) Open() bool { return s == StepPending || s == StepRunning }

// ActionType names the per server action of a rollout.
type ActionType string

// Action types.
const (
	ActionInstallUpdates ActionType = "install_updates"
	ActionRestartUnit    ActionType = "restart_unit"
	ActionReconcile      ActionType = "reconcile"
	ActionReboot         ActionType = "reboot"
	// ActionPlaybook runs the steps of a playbook run (panel/internal/playbooks)
	// as the child job "playbook.server" per server.
	ActionPlaybook ActionType = "playbook"
)

// KindPlaybookServer is the job kind of one server of a playbook run
// (registered by panel/internal/playbooks; rollout does not import it).
const KindPlaybookServer = "playbook.server"

// Action is the typed action executed per server (stored as JSON in
// workflows.action and, with the per server item snapshot for reconcile, in
// workflow_steps.action).
type Action struct {
	Type           ActionType      `json:"type"`
	InstallUpdates *InstallUpdates `json:"install_updates,omitempty"`
	RestartUnit    *RestartUnit    `json:"restart_unit,omitempty"`
	Reconcile      *Reconcile      `json:"reconcile,omitempty"`
	Reboot         *Reboot         `json:"reboot,omitempty"`
	Playbook       *PlaybookRef    `json:"playbook,omitempty"`
}

// PlaybookRef references the playbook run executed by a playbook rollout.
type PlaybookRef struct {
	RunID uuid.UUID `json:"run_id"`
}

// PlaybookServerPayload is the payload of the KindPlaybookServer child job
// (same JSON as playbooks.ServerPayload).
type PlaybookServerPayload struct {
	RunID       uuid.UUID `json:"run_id"`
	ServerID    uuid.UUID `json:"server_id"`
	RequestedBy string    `json:"requested_by"`
}

// InstallUpdates delegates to the updates.install job of panel/internal/updates.
type InstallUpdates struct {
	Mode         string   `json:"mode"` // updates.ModeAll | ModeSecurity | ModeNames
	Names        []string `json:"names,omitempty"`
	Autoremove   bool     `json:"autoremove"`
	RebootPolicy string   `json:"reboot_policy"` // updates.RebootNever | RebootIfRequired | RebootAlways
}

// RestartUnit restarts a systemd unit (ServiceAction control RESTART).
type RestartUnit struct {
	Unit string `json:"unit"`
}

// Reconcile applies configuration items of a logical cluster.
type Reconcile struct {
	ClusterID uuid.UUID   `json:"cluster_id"`
	ItemIDs   []uuid.UUID `json:"item_ids,omitempty"`
	// Items is the snapshot applied by a step (only in workflow_steps.action).
	Items []drift.Item `json:"items,omitempty"`
}

// Reboot delegates to the updates.reboot job (hooks, wait for reconnect).
type Reboot struct {
	DelaySeconds uint32 `json:"delay_seconds"`
}

// RebootsServers reports whether the action may reboot servers (requires the
// admin role, see Config.RebootRequiresAdmin).
func (a Action) RebootsServers() bool {
	switch a.Type {
	case ActionReboot:
		return true
	case ActionInstallUpdates:
		return a.InstallUpdates != nil && a.InstallUpdates.RebootPolicy != updates.RebootNever
	}
	return false
}

// idempotent actions are executed again when a step was interrupted by a
// panel crash; the others are marked failed ("outcome unknown").
func (a Action) idempotent() bool {
	return a.Type == ActionRestartUnit || a.Type == ActionReconcile
}

// delegated actions run as child jobs of the job engine; the runner waits for
// them, also after a restart.
func (a Action) delegated() bool {
	return a.Type == ActionInstallUpdates || a.Type == ActionReboot || a.Type == ActionPlaybook
}

// Same rule as the agent (services.proto).
var unitRe = regexp.MustCompile(`^[A-Za-z0-9:_.\-@\\]{1,240}\.(service|socket|timer|target|mount|path)$`)

// ValidateUnit checks a systemd unit name.
func ValidateUnit(u string) error {
	if len(u) > 256 || !unitRe.MatchString(u) {
		return fmt.Errorf("invalid unit name %q", truncate(u, 64))
	}
	return nil
}

// Validate checks the action strictly (SECURITY.md 4.3); the agent validates
// again.
func (a Action) Validate(cfg Config) error {
	set := 0
	for _, p := range []bool{a.InstallUpdates != nil, a.RestartUnit != nil, a.Reconcile != nil, a.Reboot != nil, a.Playbook != nil} {
		if p {
			set++
		}
	}
	if set != 1 {
		return errors.New("exactly one action is required")
	}
	switch a.Type {
	case ActionInstallUpdates:
		iu := a.InstallUpdates
		if iu == nil {
			return errors.New("install_updates parameters missing")
		}
		switch iu.Mode {
		case updates.ModeAll, updates.ModeSecurity:
			if len(iu.Names) > 0 {
				return errors.New("names are only allowed with mode NAMES")
			}
		case updates.ModeNames:
			if err := updates.ValidatePackageNames(iu.Names, cfg.MaxPackageNames); err != nil {
				return err
			}
		default:
			return errors.New("install mode is required")
		}
		switch iu.RebootPolicy {
		case updates.RebootNever, updates.RebootIfRequired, updates.RebootAlways:
		default:
			return errors.New("reboot policy is required")
		}
	case ActionRestartUnit:
		if a.RestartUnit == nil {
			return errors.New("restart_unit parameters missing")
		}
		return ValidateUnit(a.RestartUnit.Unit)
	case ActionReconcile:
		if a.Reconcile == nil || a.Reconcile.ClusterID == uuid.Nil {
			return errors.New("reconcile requires a cluster")
		}
		if len(a.Reconcile.ItemIDs) > cfg.MaxItems {
			return fmt.Errorf("at most %d items", cfg.MaxItems)
		}
	case ActionReboot:
		if a.Reboot == nil {
			return errors.New("reboot parameters missing")
		}
		d := time.Duration(a.Reboot.DelaySeconds) * time.Second
		if a.Reboot.DelaySeconds != 0 && (d < 5*time.Second || d > cfg.MaxRebootDelay.Duration) {
			return fmt.Errorf("delay_seconds must be 0 or between 5 and %d", int(cfg.MaxRebootDelay.Duration/time.Second))
		}
	case ActionPlaybook:
		if a.Playbook == nil || a.Playbook.RunID == uuid.Nil {
			return errors.New("playbook requires a run")
		}
	default:
		return errors.New("unknown action type")
	}
	return nil
}

// HealthCheck is run on the servers of a batch after it finished.
type HealthCheck struct {
	RequireOnline bool     `json:"require_online"`
	UnitsActive   []string `json:"units_active,omitempty"`
	// MaxCPUPercent: the latest CPU usage must not exceed it (nil = no check).
	MaxCPUPercent *float64 `json:"max_cpu_percent,omitempty"`
	// WaitSeconds: how long the batch may take to become healthy.
	WaitSeconds int `json:"wait_seconds"`
}

// Empty reports whether the check checks nothing.
func (h HealthCheck) Empty() bool {
	return !h.RequireOnline && len(h.UnitsActive) == 0 && h.MaxCPUPercent == nil
}

// Strategy controls the staged execution.
type Strategy struct {
	BatchSize           int         `json:"batch_size"`
	MaxFailures         int         `json:"max_failures"`
	PauseBetweenSeconds int         `json:"pause_between_seconds"`
	HealthCheck         HealthCheck `json:"health_check"`
}

// Normalize applies defaults (batch size) and validates the strategy.
func (s Strategy) Normalize(cfg Config) (Strategy, error) {
	if s.BatchSize == 0 {
		s.BatchSize = cfg.DefaultBatchSize
	}
	if s.BatchSize < 1 || s.BatchSize > cfg.MaxBatchSize {
		return s, fmt.Errorf("batch_size must be between 1 and %d", cfg.MaxBatchSize)
	}
	if s.MaxFailures < 0 || s.MaxFailures > cfg.MaxServers {
		return s, errors.New("max_failures out of range")
	}
	if s.PauseBetweenSeconds < 0 || time.Duration(s.PauseBetweenSeconds)*time.Second > cfg.MaxPauseBetween.Duration {
		return s, fmt.Errorf("pause_between_seconds must be between 0 and %d", int(cfg.MaxPauseBetween.Duration/time.Second))
	}
	hc := s.HealthCheck
	if hc.WaitSeconds < 0 || time.Duration(hc.WaitSeconds)*time.Second > cfg.MaxHealthWait.Duration {
		return s, fmt.Errorf("health_check.wait_seconds must be between 0 and %d", int(cfg.MaxHealthWait.Duration/time.Second))
	}
	if len(hc.UnitsActive) > cfg.MaxHealthUnits {
		return s, fmt.Errorf("at most %d units in health_check.units_active", cfg.MaxHealthUnits)
	}
	seen := map[string]bool{}
	for _, u := range hc.UnitsActive {
		if err := ValidateUnit(u); err != nil {
			return s, err
		}
		if seen[u] {
			return s, fmt.Errorf("duplicate unit %q", u)
		}
		seen[u] = true
	}
	if p := hc.MaxCPUPercent; p != nil && (math.IsNaN(*p) || *p <= 0 || *p > 100) {
		return s, errors.New("health_check.max_cpu_percent must be in (0, 100]")
	}
	return s, nil
}

// Target selects the servers of a rollout. Exactly one selector is set.
type Target struct {
	ClusterID *uuid.UUID        `json:"cluster_id,omitempty"`
	Roles     []string          `json:"roles,omitempty"`
	ServerIDs []uuid.UUID       `json:"server_ids,omitempty"`
	Labels    map[string]string `json:"labels,omitempty"`
}

// Validate checks the target.
func (t Target) Validate(cfg Config) error {
	n := 0
	if t.ClusterID != nil {
		n++
		if *t.ClusterID == uuid.Nil {
			return errors.New("invalid cluster id")
		}
		if _, err := clustertypes.NormalizeRoles(t.Roles); err != nil {
			return err
		}
	} else if len(t.Roles) > 0 {
		return errors.New("roles are only allowed with a cluster target")
	}
	if len(t.ServerIDs) > 0 {
		n++
		if len(t.ServerIDs) > cfg.MaxServers {
			return fmt.Errorf("at most %d servers", cfg.MaxServers)
		}
		seen := map[uuid.UUID]bool{}
		for _, id := range t.ServerIDs {
			if id == uuid.Nil || seen[id] {
				return errors.New("invalid or duplicate server id")
			}
			seen[id] = true
		}
	}
	if len(t.Labels) > 0 {
		n++
		if err := enroll.ValidateLabels(t.Labels); err != nil {
			return err
		}
	}
	if n != 1 {
		return errors.New("exactly one target (cluster, servers or labels) is required")
	}
	return nil
}

// PlanInfo is stored in workflows.plan.
type PlanInfo struct {
	Summary  string   `json:"summary"`
	Warnings []string `json:"warnings,omitempty"`
}

// HealthResult is stored in workflow_steps.health.
type HealthResult struct {
	Healthy   bool      `json:"healthy"`
	Reasons   []string  `json:"reasons,omitempty"`
	CheckedAt time.Time `json:"checked_at"`
}

// Rollout is the decoded view of a workflow.
type Rollout struct {
	ID                 uuid.UUID
	Kind               string
	Name               string
	Status             Status
	Target             Target
	Action             Action
	Strategy           Strategy
	Plan               PlanInfo
	ClusterID          uuid.NullUUID
	IncludeMaintenance bool
	CurrentBatch       int
	TotalBatches       int
	Failures           int
	JobID              uuid.NullUUID
	Error              string
	CreatedBy          string
	CreatedAt          time.Time
	StartedAt          *time.Time
	FinishedAt         *time.Time
	Rev                int64
	// Steps is nil for list views.
	Steps []Step
}

// Step is the decoded view of a workflow step.
type Step struct {
	ID         uuid.UUID
	Index      int
	Batch      int
	ServerID   uuid.NullUUID
	ServerName string
	Action     Action
	Status     StepStatus
	Message    string
	Error      string
	ChildJobID uuid.NullUUID
	Result     json.RawMessage
	Health     *HealthResult
	StartedAt  *time.Time
	FinishedAt *time.Time
}

// Counts returns the number of steps per status.
func (r Rollout) Counts() map[StepStatus]int {
	out := map[StepStatus]int{}
	for _, s := range r.Steps {
		out[s.Status]++
	}
	return out
}

// Batches groups the steps by batch (ascending).
func (r Rollout) Batches() [][]Step {
	var out [][]Step
	idx := map[int]int{}
	var order []int
	for _, s := range r.Steps {
		if _, ok := idx[s.Batch]; !ok {
			idx[s.Batch] = -1
			order = append(order, s.Batch)
		}
	}
	slices.Sort(order)
	for i, b := range order {
		idx[b] = i
		out = append(out, nil)
	}
	for _, s := range r.Steps {
		out[idx[s.Batch]] = append(out[idx[s.Batch]], s)
	}
	return out
}

func truncate(s string, n int) string {
	return textutil.Clean(s, n)
}
