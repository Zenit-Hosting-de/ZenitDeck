package updates

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/Masterminds/semver/v3"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gateway"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/releases"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

// KindAgentUpdate is the job kind of an agent self-update.
const KindAgentUpdate = "updates.agent"

// Agent self-update timing. The agent bounds its download with
// self_update.download_timeout_seconds (default 10 min) and rolls back after
// its confirm timeout (60 s .. 1 h, default 5 min).
const (
	agentUpdateActionTimeout = 20 * time.Minute
	agentMaxConfirmTimeout   = time.Hour
	agentDefaultConfirm      = 5 * time.Minute
)

// AgentUpdatePayload is the payload of updates.agent.
type AgentUpdatePayload struct {
	ServerID       uuid.UUID `json:"server_id"`
	Version        string    `json:"version"`
	AllowDowngrade bool      `json:"allow_downgrade"`
	RequestedBy    string    `json:"requested_by"`
}

// AgentUpdateResult is the result of updates.agent.
type AgentUpdateResult struct {
	PreviousVersion string `json:"previous_version"`
	Version         string `json:"version"`
	// Updated is false when the agent already ran the version.
	Updated bool   `json:"updated"`
	SHA256  string `json:"sha256,omitempty"`
}

// agentVersionRe matches release directory names (releases.ValidVersion,
// agent_update.proto).
var agentVersionRe = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z._+-]{0,63}$`)

func validAgentVersion(v string) bool { return agentVersionRe.MatchString(v) && v != "latest" }

// isAgentDowngrade reports whether target is older than current, as the
// agent decides it (selfupdate.IsDowngrade): nothing is a downgrade from a
// development build (no semantic version), but from a release a target
// without a semantic version cannot be shown to be newer and counts as one.
func isAgentDowngrade(current, target string) bool {
	c, err := semver.StrictNewVersion(strings.TrimPrefix(current, "v"))
	if err != nil {
		return false
	}
	t, err := semver.StrictNewVersion(strings.TrimPrefix(target, "v"))
	if err != nil {
		return true
	}
	return t.LessThan(c)
}

// agentCapabilities is implemented by *gateway.Gateway: the capabilities the
// agent announced in its last Hello.
type agentCapabilities interface {
	Capabilities(agentID uuid.UUID) (*agentv1.Capabilities, bool)
}

func agentUpdateDedupeKey(serverID uuid.UUID) string { return "agent-update:" + serverID.String() }

// AgentUpdateJobTimeout is the timeout of an updates.agent job: the action
// (download, verification) and the wait for the restarted agent.
func (c Config) AgentUpdateJobTimeout() time.Duration {
	return agentUpdateActionTimeout + agentMaxConfirmTimeout + c.ReconnectTimeout.Duration
}

// UpdateAgents implements UpdateServiceHandler: one updates.agent job per
// server (operator; allow_downgrade additionally a fresh second factor).
func (s *Service) UpdateAgents(ctx context.Context, req *connect.Request[apiv1.UpdateAgentsRequest]) (*connect.Response[apiv1.UpdateAgentsResponse], error) {
	m := req.Msg
	if len(m.GetServerIds()) == 0 {
		return nil, invalid(errors.New("server_ids must not be empty"))
	}
	if len(m.GetServerIds()) > s.cfg.MaxServersPerRequest {
		return nil, invalid(fmt.Errorf("at most %d server ids allowed", s.cfg.MaxServersPerRequest))
	}
	var ids []uuid.UUID
	seen := map[uuid.UUID]bool{}
	for _, raw := range m.GetServerIds() {
		id, err := parseServerID(raw)
		if err != nil {
			return nil, err
		}
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	if v := m.GetVersion(); v != "" && v != "latest" && !validAgentVersion(v) {
		return nil, invalid(errors.New("invalid version"))
	}
	p := principal(ctx)
	entry := actorEntry(ctx, p, "agent.update", uuid.Nil)
	entry.Details = map[string]any{"version": m.GetVersion(), "allow_downgrade": m.GetAllowDowngrade(), "server_count": len(ids)}
	if m.GetAllowDowngrade() && !freshMFA(p, s.now(), s.opts.FreshMFAWindow) {
		return nil, s.deny(ctx, entry, connect.CodePermissionDenied, auth.ErrFreshMFARequired)
	}
	version, err := releases.ResolveAgentVersion(s.opts.ReleasesDir, m.GetVersion())
	if err != nil {
		msg := err.Error()
		if !errors.Is(err, releases.ErrUnknownVersion) {
			s.log.Error("resolve agent version", "err", err)
			msg = "agent releases are not available on the panel (releases import)"
		}
		return nil, s.fail(ctx, entry, connect.NewError(connect.CodeFailedPrecondition, errors.New(msg)), msg)
	}

	// Look up every server first so that an unknown id fails the request
	// before any job was enqueued.
	type target struct {
		id            uuid.UUID
		name, version string
	}
	targets := make([]target, 0, len(ids))
	for _, id := range ids {
		srv, err := s.store.GetServer(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			e := actorEntry(ctx, p, "agent.update", id)
			e.Details = map[string]any{"version": version, "allow_downgrade": m.GetAllowDowngrade()}
			return nil, s.fail(ctx, e, errServerNotFound, "not found")
		}
		if err != nil {
			return nil, s.internal("get server", err)
		}
		targets = append(targets, target{id: id, name: srv.Name, version: srv.AgentVersion})
	}

	resp := &apiv1.UpdateAgentsResponse{Version: version}
	for _, tg := range targets {
		t, err := s.enqueueAgentUpdate(ctx, p, tg.id, tg.name, tg.version, version, m.GetAllowDowngrade())
		if err != nil {
			return nil, err
		}
		resp.Targets = append(resp.Targets, t)
	}
	return connect.NewResponse(resp), nil
}

// enqueueAgentUpdate enqueues the job of one server (audited in the same
// transaction) or reports why it was skipped (audited as well).
func (s *Service) enqueueAgentUpdate(ctx context.Context, p auth.Principal, id uuid.UUID, name, current, version string,
	allowDowngrade bool,
) (*apiv1.AgentUpdateTarget, error) {
	entry := actorEntry(ctx, p, "agent.update", id)
	entry.Details = map[string]any{"version": version, "allow_downgrade": allowDowngrade}
	t := &apiv1.AgentUpdateTarget{ServerId: id.String(), ServerName: name, CurrentVersion: current}
	entry.Details["name"], entry.Details["current_version"] = name, current
	skip := func(reason string) (*apiv1.AgentUpdateTarget, error) {
		t.SkippedReason = reason
		entry.Details["skipped"] = reason
		if err := s.audit.Write(ctx, entry); err != nil {
			s.log.Error("audit skipped agent update", "err", err)
		}
		return t, nil
	}
	switch {
	case current == version:
		return skip("already at version " + version)
	case isAgentDowngrade(current, version) && !allowDowngrade:
		return skip(fmt.Sprintf("downgrade from %s to %s requires allow_downgrade", current, version))
	case !s.agents.IsConnected(id):
		return skip("not connected")
	}
	// Agents that predate self-update or have policy.self_update off would
	// only reject the action.
	if cc, ok := s.agents.(agentCapabilities); ok {
		if caps, ok := cc.Capabilities(id); ok && !caps.GetSelfUpdate() {
			return skip("self-update disabled on the agent (policy.self_update) or not supported by its version")
		}
	}
	// allow_downgrade is passed on as requested (fresh second factor
	// checked above): the agent decides on its own version order.
	payload := AgentUpdatePayload{ServerID: id, Version: version, AllowDowngrade: allowDowngrade, RequestedBy: p.Username}
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		rec, err := s.jobs.Enqueue(ctx, tx, KindAgentUpdate, payload, s.enqueueOpts(p, id, agentUpdateDedupeKey(id), time.Time{}))
		var dup *jobs.DuplicateError
		switch {
		case errors.As(err, &dup):
			t.JobId = dup.ExistingID.String()
			entry.Details["reused_job"] = true
		case err != nil:
			return err
		default:
			t.JobId = rec.ID.String()
		}
		entry.Details["job_id"] = t.JobId
		return s.audit.WriteTx(ctx, tx, entry)
	})
	if err != nil {
		return nil, s.writeFailed(ctx, entry, err)
	}
	return t, nil
}

// ---------------------------------------------------------------------------
// updates.agent

func (r *Runner) agentUpdate(ctx context.Context, t *task) (any, error) {
	var p AgentUpdatePayload
	if err := t.decode(&p); err != nil {
		return nil, err
	}
	if p.ServerID == uuid.Nil || !validAgentVersion(p.Version) {
		return nil, errors.New("invalid agent update payload")
	}
	res := AgentUpdateResult{Version: p.Version}
	if srv, err := r.Store.GetServer(ctx, p.ServerID); err == nil {
		res.PreviousVersion = srv.AgentVersion
	}
	details := func() map[string]any {
		return map[string]any{"job_id": t.id.String(), "version": p.Version, "previous_version": res.PreviousVersion,
			"updated": res.Updated, "allow_downgrade": p.AllowDowngrade, "requested_by": p.RequestedBy}
	}
	finish := func(err error) (any, error) {
		r.auditJob(ctx, t, "agent.update.finished", p.ServerID, details(), err)
		return res, err
	}
	if !r.Agents.IsConnected(p.ServerID) {
		return finish(errors.New("server is not connected"))
	}

	t.out.Progress(fmt.Sprintf("updating the agent from %s to %s", res.PreviousVersion, p.Version), 5)
	started := r.now()
	confirm := agentDefaultConfirm
	ar, err := r.agentAction(ctx, p, t)
	switch {
	case err != nil && errors.Is(err, gateway.ErrDisconnected) && ctx.Err() == nil:
		// The agent restarts right after it sent the result; a result that
		// raced the restart is lost. The version it reconnects with decides.
		t.out.Log("agent disconnected before its result arrived; waiting for it to reconnect")
	case err != nil:
		return finish(err)
	default:
		au := ar.GetAgentUpdate()
		if au == nil {
			return finish(errors.New("agent returned no update result"))
		}
		res.SHA256 = clean(au.GetSha256(), 64)
		if pv := clean(au.GetPreviousVersion(), 64); pv != "" {
			res.PreviousVersion = pv
		}
		if !au.GetRestartScheduled() {
			t.out.Progress("the agent already runs "+p.Version, 100)
			return finish(nil)
		}
		if s := au.GetConfirmTimeoutSeconds(); s > 0 {
			confirm = min(time.Duration(s)*time.Second, agentMaxConfirmTimeout)
		}
		t.out.Log(fmt.Sprintf("binary verified and installed (sha256 %s); the agent restarts and must reconnect within %s", res.SHA256, confirm))
	}

	t.out.Progress("waiting for the agent to reconnect with "+p.Version, 60)
	if err := r.waitAgentVersion(ctx, p.ServerID, p.Version, res.PreviousVersion, started.Add(confirm)); err != nil {
		return finish(err)
	}
	res.Updated = true
	t.out.Progress("agent runs "+p.Version, 100)
	return finish(nil)
}

func (r *Runner) agentAction(ctx context.Context, p AgentUpdatePayload, t *task) (*agentv1.ActionResult, error) {
	ctx, cancel := context.WithTimeout(ctx, agentUpdateActionTimeout)
	defer cancel()
	var (
		unsub func()
		wg    sync.WaitGroup
		done  = make(chan struct{})
	)
	res, err := r.Agents.Execute(ctx, gateway.Request{
		AgentID: p.ServerID, RequestedBy: p.RequestedBy, AuditID: t.auditID(),
		Set: func(e *agentv1.ActionEnvelope) {
			e.Action = &agentv1.ActionEnvelope_AgentUpdate{AgentUpdate: &agentv1.AgentUpdateAction{
				Version: p.Version, AllowDowngrade: p.AllowDowngrade,
			}}
			if r.Progress == nil || unsub != nil {
				return
			}
			var ch <-chan *agentv1.ActionProgress
			ch, unsub = r.Progress.subscribe(e.GetActionId(), p.ServerID, 32)
			wg.Go(func() {
				for {
					select {
					case pr := <-ch:
						t.out.Progress(pr.GetMessage(), 5+int(min(pr.GetPercent(), 100))/2)
					case <-done:
						return
					}
				}
			})
		},
	})
	if unsub != nil {
		unsub()
	}
	close(done)
	wg.Wait()
	if err != nil {
		if errors.Is(err, gateway.ErrNotConnected) {
			return nil, errors.New("server is not connected")
		}
		return nil, err
	}
	switch res.GetStatus() {
	case agentv1.ResultStatus_RESULT_STATUS_OK:
		return res, nil
	case agentv1.ResultStatus_RESULT_STATUS_CANCELED:
		return nil, &agentError{msg: "canceled", canceled: true}
	}
	msg := clean(res.GetError(), 1000)
	if msg == "" {
		msg = "action failed"
	}
	return nil, &agentError{msg: msg}
}

// waitAgentVersion waits until the agent is connected with version want
// (servers.agent_version is written from every Hello). After rollbackAt (the
// agent's confirm timeout) a connection with the previous version means the
// update was rolled back. The wait ends at rollbackAt + reconnect_timeout.
func (r *Runner) waitAgentVersion(ctx context.Context, serverID uuid.UUID, want, previous string, rollbackAt time.Time) error {
	deadline := rollbackAt.Add(r.cfg.ReconnectTimeout.Duration)
	poll := time.NewTicker(r.cfg.ReconnectPollInterval.Duration)
	defer poll.Stop()
	for {
		if r.Agents.IsConnected(serverID) {
			srv, err := r.Store.GetServer(ctx, serverID)
			switch {
			case err != nil && ctx.Err() == nil:
				r.Log.Warn("read agent version", "server_id", serverID, "err", err)
			case srv.AgentVersion == want:
				return nil
			case previous != "" && srv.AgentVersion == previous && r.now().After(rollbackAt):
				return fmt.Errorf("the agent was rolled back to %s (or never installed %s): version %s did not reconnect in time",
					previous, want, want)
			}
		}
		if r.now().After(deadline) {
			return fmt.Errorf("the agent did not reconnect with version %s in time", want)
		}
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-poll.C:
		}
	}
}
