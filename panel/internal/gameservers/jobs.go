package gameservers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Registrar registers job kinds (*jobs.Engine).
type Registrar interface {
	Register(kind string, h jobs.HandlerFunc, o jobs.KindOptions) error
}

var _ Registrar = (*jobs.Engine)(nil)

// RegisterJobs registers the gameserver job kinds. Install, update and
// uninstall are not repeated after a crash (lease policy fail: the outcome
// on the agent is unknown); the update check is idempotent.
func (s *Service) RegisterJobs(reg Registrar) error {
	t := s.cfg.InstallTimeout.Duration + s.cfg.ActionTimeout.Duration
	for _, k := range []struct {
		kind string
		h    jobs.HandlerFunc
	}{{JobInstall, s.runInstall}, {JobUpdate, s.runUpdate}, {JobUninstall, s.runUninstall}} {
		if err := reg.Register(k.kind, k.h, jobs.KindOptions{MaxAttempts: 1, Timeout: t, OnLeaseExpiry: jobs.LeaseFail}); err != nil {
			return err
		}
	}
	return reg.Register(JobUpdateCheck, s.runUpdateCheck, jobs.KindOptions{
		MaxAttempts: 1, Timeout: s.cfg.UpdateCheck.Timeout.Duration, OnLeaseExpiry: jobs.LeaseRequeue,
	})
}

// OperationResult is the stored result of install / update / uninstall.
type OperationResult struct {
	Instance string `json:"instance"`
	Server   string `json:"server"`
	Build    string `json:"build,omitempty"`
	Output   string `json:"output,omitempty"`
}

func (s *Service) setFailed(ctx context.Context, id uuid.UUID, state string, err error) {
	if _, serr := s.q.SetGameserverInstanceState(context.WithoutCancel(ctx), sqlc.SetGameserverInstanceStateParams{
		ID: id, State: state, Error: truncate(err.Error(), 3900),
	}); serr != nil {
		s.o.Log.Error("gameserver: store failed state", "instance", id, "err", serr)
	}
}

func jobCall(j *jobs.Job, serverID uuid.UUID) Call {
	return Call{ServerID: serverID, RequestedBy: j.CreatedBy, AuditID: "job:" + j.ID.String()}
}

func (s *Service) storeInstalled(ctx context.Context, inst Instance, version string, a *agentv1.GameserverOperationResult) (Instance, error) {
	t, err := s.Template(inst.TemplateID)
	if err != nil {
		return Instance{}, err
	}
	ai := a.GetInstance()
	pub, keys := publicFromAgent(t, ai)
	row, err := s.q.SetGameserverInstanceInstalled(ctx, sqlc.SetGameserverInstanceInstalledParams{
		ID: inst.ID, GameVersion: version, InstalledBuild: truncate(ai.GetInstalledBuild(), 64),
		Settings: settingsJSON(pub), SecretKeys: keys, Ports: portsJSON(portsFromAgent(ai.GetPorts())), Status: StatusOf(ai.GetState()),
	})
	if err != nil {
		return Instance{}, err
	}
	return decodeInstance(row)
}

func (s *Service) runInstall(ctx context.Context, j *jobs.Job) (any, error) {
	var p InstallPayload
	if err := j.Decode(&p); err != nil {
		return nil, err
	}
	inst, err := s.Get(ctx, p.InstanceID)
	if err != nil {
		return nil, err
	}
	fail := func(err error) (any, error) {
		s.setFailed(ctx, inst.ID, StateInstallFailed, err)
		return nil, err
	}
	if inst.State != StateInstalling {
		return nil, fmt.Errorf("%w: instance is %s", ErrState, inst.State)
	}
	settings := map[string]string{}
	for k, v := range p.Settings {
		settings[k] = v
	}
	if len(p.SecretsEnc) > 0 {
		b, err := s.o.Sealer.Open(p.SecretsEnc, installAAD(j.ID))
		if err != nil {
			return fail(fmt.Errorf("open sealed settings: %w", err))
		}
		var sec map[string]string
		if err := json.Unmarshal(b, &sec); err != nil {
			return fail(err)
		}
		for k, v := range sec {
			settings[k] = v
		}
	}
	if !s.o.Agent.IsConnected(inst.ServerID) {
		return fail(fmt.Errorf("%w: server is not connected", ErrNotConnected))
	}
	j.Progress(fmt.Sprintf("installing %s (%s %s)", inst.Name, inst.TemplateID, inst.GameVersion), 5)
	actx, cancel := context.WithTimeout(ctx, s.cfg.InstallTimeout.Duration)
	defer cancel()
	res, err := s.o.Agent.Do(actx, jobCall(j, inst.ServerID), &agentv1.GameserverAction{Op: &agentv1.GameserverAction_Install{Install: &agentv1.GameserverInstall{
		InstanceId: inst.Name, TemplateId: inst.TemplateID, Version: inst.GameVersion, Settings: settings, Start: p.Start,
	}}})
	if err != nil {
		return fail(err)
	}
	op := res.GetGameserverOperation()
	if op.GetOutput() != "" {
		j.Log(truncate(lastLines(op.GetOutput(), 40), 4000))
	}
	out, err := s.storeInstalled(ctx, inst, inst.GameVersion, op)
	if err != nil {
		return fail(err)
	}
	j.Progress("installed", 100)
	return OperationResult{Instance: inst.Name, Server: inst.ServerID.String(), Build: out.InstalledBuild, Output: truncate(op.GetOutput(), 8000)}, nil
}

func (s *Service) runUpdate(ctx context.Context, j *jobs.Job) (any, error) {
	var p UpdatePayload
	if err := j.Decode(&p); err != nil {
		return nil, err
	}
	inst, err := s.Get(ctx, p.InstanceID)
	if err != nil {
		return nil, err
	}
	fail := func(err error) (any, error) {
		s.setFailed(ctx, inst.ID, StateUpdateFailed, err)
		return nil, err
	}
	if inst.State != StateUpdating {
		return nil, fmt.Errorf("%w: instance is %s", ErrState, inst.State)
	}
	if !s.o.Agent.IsConnected(inst.ServerID) {
		return fail(fmt.Errorf("%w: server is not connected", ErrNotConnected))
	}
	version := inst.GameVersion
	if p.GameVersion != "" {
		version = p.GameVersion
	}
	j.Progress(fmt.Sprintf("updating %s (%s)", inst.Name, version), 5)
	actx, cancel := context.WithTimeout(ctx, s.cfg.InstallTimeout.Duration)
	defer cancel()
	res, err := s.o.Agent.Do(actx, jobCall(j, inst.ServerID), &agentv1.GameserverAction{Op: &agentv1.GameserverAction_Update{Update: &agentv1.GameserverUpdate{
		InstanceId: inst.Name, Version: p.GameVersion, Validate: p.Validate,
	}}})
	if err != nil {
		return fail(err)
	}
	op := res.GetGameserverOperation()
	if op.GetOutput() != "" {
		j.Log(truncate(lastLines(op.GetOutput(), 40), 4000))
	}
	out, err := s.storeInstalled(ctx, inst, version, op)
	if err != nil {
		return fail(err)
	}
	j.Progress("updated", 100)
	return OperationResult{Instance: inst.Name, Server: inst.ServerID.String(), Build: out.InstalledBuild, Output: truncate(op.GetOutput(), 8000)}, nil
}

func (s *Service) runUninstall(ctx context.Context, j *jobs.Job) (any, error) {
	var p UninstallPayload
	if err := j.Decode(&p); err != nil {
		return nil, err
	}
	inst, err := s.Get(ctx, p.InstanceID)
	if err != nil {
		return nil, err
	}
	fail := func(err error) (any, error) {
		s.setFailed(ctx, inst.ID, StateUninstallFailed, err)
		return nil, err
	}
	if inst.State != StateUninstalling {
		return nil, fmt.Errorf("%w: instance is %s", ErrState, inst.State)
	}
	if !s.o.Agent.IsConnected(inst.ServerID) {
		return fail(fmt.Errorf("%w: server is not connected", ErrNotConnected))
	}
	j.Progress("uninstalling "+inst.Name, 5)
	actx, cancel := context.WithTimeout(ctx, s.cfg.InstallTimeout.Duration)
	defer cancel()
	res, err := s.o.Agent.Do(actx, jobCall(j, inst.ServerID), &agentv1.GameserverAction{Op: &agentv1.GameserverAction_Uninstall{Uninstall: &agentv1.GameserverUninstall{
		InstanceId: inst.Name, RemoveData: p.RemoveData,
	}}})
	if err != nil {
		return fail(err)
	}
	if _, err := s.q.DeleteGameserverInstance(ctx, inst.ID); err != nil {
		return fail(err)
	}
	out := res.GetGameserverOperation().GetOutput()
	j.Progress("uninstalled", 100)
	return OperationResult{Instance: inst.Name, Server: inst.ServerID.String(), Output: truncate(out, 8000)}, nil
}

// UpdateCheckEntry is one checked instance.
type UpdateCheckEntry struct {
	InstanceID      uuid.UUID `json:"instance_id"`
	Name            string    `json:"name"`
	ServerID        uuid.UUID `json:"server_id"`
	InstalledBuild  string    `json:"installed_build,omitempty"`
	LatestBuild     string    `json:"latest_build,omitempty"`
	UpdateAvailable bool      `json:"update_available"`
	Source          string    `json:"source,omitempty"`
	Error           string    `json:"error,omitempty"`
}

// UpdateCheckResult is the stored result of JobUpdateCheck.
type UpdateCheckResult struct {
	Instances []UpdateCheckEntry `json:"instances"`
	// Skipped instances (not connected, not installed).
	Skipped map[string]string `json:"skipped,omitempty"`
}

// runUpdateCheck compares the installed build of every installed instance
// with the latest build: SteamCMD build id of the branch (app_info_print) or
// the latest Minecraft release (version manifest), as reported by the agent.
func (s *Service) runUpdateCheck(ctx context.Context, j *jobs.Job) (any, error) {
	var p UpdateCheckPayload
	if err := j.Decode(&p); err != nil {
		return nil, err
	}
	sid := uuid.NullUUID{}
	if p.ServerID != nil {
		sid = uuid.NullUUID{UUID: *p.ServerID, Valid: true}
	}
	rows, err := s.q.ListGameserverInstances(ctx, sid)
	if err != nil {
		return nil, err
	}
	res := UpdateCheckResult{Instances: []UpdateCheckEntry{}, Skipped: map[string]string{}}
	n := 0
	for i, r := range rows {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		key := r.Name + "@" + r.ServerID.String()
		if r.State != StateInstalled && r.State != StateUpdateFailed {
			res.Skipped[key] = "state " + r.State
			continue
		}
		if !s.o.Agent.IsConnected(r.ServerID) {
			res.Skipped[key] = "agent not connected"
			continue
		}
		j.Progress(fmt.Sprintf("instance %d/%d: %s", i+1, len(rows), r.Name), i*100/len(rows))
		e := UpdateCheckEntry{InstanceID: r.ID, Name: r.Name, ServerID: r.ServerID}
		actx, cancel := context.WithTimeout(ctx, s.cfg.ActionTimeout.Duration*5)
		out, err := s.o.Agent.Do(actx, Call{ServerID: r.ServerID, RequestedBy: "system", AuditID: "job:" + j.ID.String()},
			&agentv1.GameserverAction{Op: &agentv1.GameserverAction_BuildInfo{BuildInfo: &agentv1.GameserverBuildQuery{InstanceId: r.Name}}})
		cancel()
		if err != nil {
			e.Error = truncate(err.Error(), 300)
			res.Instances = append(res.Instances, e)
			continue
		}
		bi := out.GetGameserverBuildInfo()
		e.InstalledBuild, e.LatestBuild, e.UpdateAvailable, e.Source = truncate(bi.GetInstalledBuild(), 64), truncate(bi.GetLatestBuild(), 64), bi.GetUpdateAvailable(), bi.GetSource()
		if _, err := s.q.SetGameserverBuildCheck(ctx, sqlc.SetGameserverBuildCheckParams{
			ID: r.ID, InstalledBuild: e.InstalledBuild, LatestBuild: e.LatestBuild, UpdateAvailable: e.UpdateAvailable,
		}); err != nil && !errors.Is(err, context.Canceled) {
			e.Error = "store: " + truncate(err.Error(), 200)
		}
		if e.UpdateAvailable {
			n++
		}
		res.Instances = append(res.Instances, e)
	}
	j.Progress(fmt.Sprintf("%d instances checked, %d updates available", len(res.Instances), n), 100)
	return res, nil
}

// RunScheduler queues JobUpdateCheck every update_check.interval until ctx
// ends (no-op when update_check.disabled). Start it once per panel
// instance; the dedupe key keeps parallel panels from queueing twice.
func (s *Service) RunScheduler(ctx context.Context) {
	if s.cfg.UpdateCheck.Disabled {
		return
	}
	t := time.NewTicker(s.cfg.UpdateCheck.Interval.Duration)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if _, err := s.o.Jobs.Enqueue(ctx, s.o.DB, JobUpdateCheck, UpdateCheckPayload{}, jobs.EnqueueOptions{
				TargetKind: "gameservers", CreatedBy: "system", DedupeKey: "gameservers.update_check",
			}); err != nil {
				var dup *jobs.DuplicateError
				if !errors.As(err, &dup) {
					s.o.Log.Warn("gameserver update check: enqueue failed", "err", err)
				}
			}
		}
	}
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
