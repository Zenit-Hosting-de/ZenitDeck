package firewall

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/updates"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

func webRuleset(t *testing.T) Ruleset {
	return mustNormalize(t, Ruleset{InputPolicy: PolicyDrop, Rules: []Rule{
		{Direction: DirectionIn, Action: VerdictAccept, Protocol: ProtocolTCP, Ports: []PortRange{{From: 22}}, Comment: "ssh"},
		{Direction: DirectionIn, Action: VerdictAccept, Protocol: ProtocolTCP, Ports: []PortRange{{From: 80}, {From: 443}}},
	}})
}

func oldRuleset(t *testing.T) Ruleset {
	return mustNormalize(t, Ruleset{InputPolicy: PolicyAccept, Rules: []Rule{
		{Direction: DirectionIn, Action: VerdictDrop, Protocol: ProtocolTCP, Ports: []PortRange{{From: 3306}}},
	}})
}

func plannedApply(server uuid.UUID, rs Ruleset, secs int32) sqlc.FirewallApply {
	id, _ := uuid.NewV7()
	return sqlc.FirewallApply{ID: id, ServerID: server, Ruleset: rs.JSON(), RulesetHash: rs.Hash(), State: string(StatePlanned),
		Warnings: []byte("[]"), RollbackAfterSeconds: secs, CreatedBy: "alice", CreatedAt: time.Now(), UpdatedAt: time.Now()}
}

// TestApplyJobFlow runs the apply job against a simulated agent: success with
// reconnect and confirmation (with and without connection events), reconnect
// timeout (automatic rollback detected), agent rejection, confirmation
// rejected because the agent already rolled back, and an agent that never
// comes back (unverified).
func TestApplyJobFlow(t *testing.T) {
	tests := []struct {
		name       string
		events     bool
		setup      func(a *fakeAgent)
		wantState  ApplyState
		wantErr    bool
		wantEvent  bool
		wantErrMsg string
		wantActive string // "new", "old"
	}{
		{name: "confirmed with connection events", events: true, wantState: StateConfirmed, wantActive: "new"},
		{name: "confirmed by polling", events: false, wantState: StateConfirmed, wantActive: "new"},
		{name: "reconnect timeout rolls back", events: true,
			setup:     func(a *fakeAgent) { a.reconnectDelay = 450 * time.Millisecond },
			wantState: StateRolledBack, wantErr: true, wantEvent: true, wantActive: "old"},
		{name: "reconnect timeout by polling", events: false,
			setup:     func(a *fakeAgent) { a.reconnectDelay = 450 * time.Millisecond },
			wantState: StateRolledBack, wantErr: true, wantEvent: true, wantActive: "old"},
		{name: "agent rejects the ruleset", events: true,
			setup:     func(a *fakeAgent) { a.applyErr = fmt.Errorf("%w: nft: syntax error", ErrRejected) },
			wantState: StateFailed, wantErr: true, wantErrMsg: "nft: syntax error", wantActive: "old"},
		{name: "confirmation rejected", events: true,
			setup:     func(a *fakeAgent) { a.confirmErr = fmt.Errorf("%w: unknown apply", ErrRejected) },
			wantState: StateRolledBack, wantErr: true, wantEvent: true, wantActive: "old"},
		{name: "confirmation result lost", events: true,
			setup:     func(a *fakeAgent) { a.lostConfirms = 1 },
			wantState: StateConfirmed, wantActive: "new"},
		{name: "confirmation result lost, polling", events: false,
			setup:     func(a *fakeAgent) { a.lostConfirms = 1 },
			wantState: StateConfirmed, wantActive: "new"},
		{name: "agent never returns", events: true,
			setup:     func(a *fakeAgent) { a.reconnectDelay = -1 },
			wantState: StateFailed, wantErr: true, wantErrMsg: "unverified", wantActive: "old"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server := uuid.New()
			st := newFakeStore()
			var conns *updates.Connections
			if tc.events {
				conns = updates.NewConnections()
			}
			ag := newFakeAgent(server, conns)
			old := oldRuleset(t)
			ag.managed = &old
			if tc.setup != nil {
				tc.setup(ag)
			}
			ev := &fakeEvents{}
			var ce ConnectionEvents
			if conns != nil {
				ce = conns
			}
			m := testManager(t, st, ag, ce, ev)
			if tc.name == "agent never returns" {
				m.cfg.RollbackDetectTimeout.Duration = 200 * time.Millisecond
			}
			rs := webRuleset(t)
			rec := plannedApply(server, rs, 30) // 300ms on the panel side
			st.add(rec)

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			rep := &reporter{}
			res, err := m.runApply(ctx, applyPayload{ApplyID: rec.ID}, rep)
			if (err != nil) != tc.wantErr {
				t.Fatalf("runApply err = %v, wantErr %v (log %q)", err, tc.wantErr, rep.lines)
			}
			got := st.get(rec.ID)
			if ApplyState(got.State) != tc.wantState {
				t.Fatalf("state = %s (%s), want %s; log %q", got.State, got.Error, tc.wantState, rep.lines)
			}
			if out, ok := res.(ApplyOutcome); ok && out.State != tc.wantState {
				t.Fatalf("outcome state %s", out.State)
			}
			if tc.wantErrMsg != "" && !strings.Contains(got.Error, tc.wantErrMsg) {
				t.Fatalf("error %q does not contain %q", got.Error, tc.wantErrMsg)
			}
			if gotEvent := len(ev.kinds()) == 1 && ev.kinds()[0] == EventRolledBack; gotEvent != tc.wantEvent {
				t.Fatalf("events %v, want rollback event %v", ev.kinds(), tc.wantEvent)
			}
			if tc.wantState != StateFailed || tc.wantErrMsg == "unverified" {
				if got.PreviousRuleset == nil {
					t.Fatal("previous ruleset not recorded")
				}
				prev, err := ParseRuleset(got.PreviousRuleset)
				if err != nil || !prev.Equal(old) {
					t.Fatalf("previous ruleset %s", got.PreviousRuleset)
				}
			}
			if tc.wantState == StateConfirmed || tc.wantState == StateRolledBack {
				if ag.disconnects != 1 {
					t.Fatalf("disconnects = %d, want 1", ag.disconnects)
				}
			}
			ag.mu.Lock()
			active := ag.managed
			ag.mu.Unlock()
			switch tc.wantActive {
			case "new":
				if active == nil || !active.Equal(rs) {
					t.Fatal("new ruleset not active")
				}
			case "old":
				// the fake agent rolls back when its timer fires
				deadline := time.Now().Add(time.Second)
				for {
					ag.mu.Lock()
					active = ag.managed
					ag.mu.Unlock()
					if active != nil && active.Equal(old) {
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("old ruleset not restored")
					}
					time.Sleep(10 * time.Millisecond)
				}
			}
		})
	}
}

func TestApplyJobSkipsFinishedApply(t *testing.T) {
	server := uuid.New()
	st := newFakeStore()
	ag := newFakeAgent(server, nil)
	m := testManager(t, st, ag, nil, nil)
	rec := plannedApply(server, webRuleset(t), 30)
	rec.State = string(StateFailed)
	st.add(rec)
	if _, err := m.runApply(context.Background(), applyPayload{ApplyID: rec.ID}, &reporter{}); err != nil {
		t.Fatal(err)
	}
	if ag.disconnects != 0 {
		t.Fatal("agent touched for a finished apply")
	}
}

func TestApplyJobAgentOffline(t *testing.T) {
	server := uuid.New()
	st := newFakeStore()
	ag := newFakeAgent(server, nil)
	ag.connected = false
	m := testManager(t, st, ag, nil, nil)
	rec := plannedApply(server, webRuleset(t), 30)
	st.add(rec)
	if _, err := m.runApply(context.Background(), applyPayload{ApplyID: rec.ID}, &reporter{}); err == nil {
		t.Fatal("expected error")
	}
	if got := st.get(rec.ID); got.State != string(StateFailed) || !strings.Contains(got.Error, "not connected") {
		t.Fatalf("state %s %q", got.State, got.Error)
	}
}

func TestApplyJobOtherPendingApply(t *testing.T) {
	server := uuid.New()
	st := newFakeStore()
	ag := newFakeAgent(server, nil)
	ag.pending = "someone-else-1234"
	m := testManager(t, st, ag, nil, nil)
	rec := plannedApply(server, webRuleset(t), 30)
	st.add(rec)
	if _, err := m.runApply(context.Background(), applyPayload{ApplyID: rec.ID}, &reporter{}); err == nil {
		t.Fatal("expected error")
	}
	if got := st.get(rec.ID); got.State != string(StateFailed) {
		t.Fatalf("state %s", got.State)
	}
}

func TestRollbackPending(t *testing.T) {
	server := uuid.New()
	st := newFakeStore()
	ag := newFakeAgent(server, nil)
	old := oldRuleset(t)
	ag.managed = &old
	ev := &fakeEvents{}
	m := testManager(t, st, ag, nil, ev)
	rs := webRuleset(t)
	rec := plannedApply(server, rs, 600)
	st.add(rec)
	// Simulate the job state after a successful apply.
	if _, err := ag.Apply(context.Background(), server, ApplyRequest{ApplyID: rec.ID.String(), Ruleset: rs, RollbackAfter: time.Hour}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Hour)
	if _, err := st.MarkFirewallApplyApplied(context.Background(), sqlc.MarkFirewallApplyAppliedParams{ID: rec.ID, RollbackDeadline: &deadline}); err != nil {
		t.Fatal(err)
	}
	got, err := m.RollbackPending(context.Background(), st.get(rec.ID), "bob")
	if err != nil {
		t.Fatal(err)
	}
	if got.State != string(StateRolledBack) || !strings.Contains(got.Error, "bob") {
		t.Fatalf("state %s %q", got.State, got.Error)
	}
	if ag.managed == nil || !ag.managed.Equal(old) {
		t.Fatal("agent did not restore the old ruleset")
	}
	if len(ev.kinds()) != 0 {
		t.Fatal("requested rollback must not raise the alert event")
	}
	if _, err := m.RollbackPending(context.Background(), got, "bob"); !errors.Is(err, ErrNotRollbackable) {
		t.Fatalf("second rollback: %v", err)
	}

	// planned: the job is canceled and the apply fails.
	jobID := uuid.New()
	p := plannedApply(server, rs, 60)
	p.JobID = uuid.NullUUID{UUID: jobID, Valid: true}
	st.add(p)
	got, err = m.RollbackPending(context.Background(), p, "bob")
	if err != nil || got.State != string(StateFailed) {
		t.Fatalf("planned rollback: %v %s", err, got.State)
	}
	if fj := m.d.Jobs.(*fakeJobs); len(fj.canceled) != 1 || fj.canceled[0] != jobID {
		t.Fatalf("job not canceled: %v", fj.canceled)
	}
}

func TestHandleAgentEventAndObserve(t *testing.T) {
	server := uuid.New()
	st := newFakeStore()
	ag := newFakeAgent(server, nil)
	old := oldRuleset(t)
	ag.managed = &old
	ev := &fakeEvents{}
	m := testManager(t, st, ag, nil, ev)
	rs := webRuleset(t)

	// An applied apply rolled back by the agent: the agent event finishes it.
	a := plannedApply(server, rs, 60)
	a.State = string(StateApplied)
	st.add(a)
	other := uuid.New()
	m.HandleAgentEvent(context.Background(), other, &agentv1.Event{Kind: "firewall_rollback", Attributes: map[string]string{"apply_id": a.ID.String()}})
	if st.get(a.ID).State != string(StateApplied) {
		t.Fatal("event of another server accepted")
	}
	m.HandleAgentEvent(context.Background(), server, &agentv1.Event{Kind: "firewall_rollback", Message: "deadline passed",
		Attributes: map[string]string{"apply_id": a.ID.String()}})
	if got := st.get(a.ID); got.State != string(StateRolledBack) || !strings.Contains(got.Error, "deadline passed") {
		t.Fatalf("state %s %q", got.State, got.Error)
	}
	// Duplicate events do not raise a second alert.
	m.HandleAgentEvent(context.Background(), server, &agentv1.Event{Kind: "firewall_rollback", Attributes: map[string]string{"apply_id": a.ID.String()}})
	if k := ev.kinds(); len(k) != 1 || k[0] != EventRolledBack {
		t.Fatalf("events %v", k)
	}

	// An unverified apply is resolved by Observe once the agent is back.
	b := plannedApply(server, rs, 60)
	b.State, b.Error, b.PreviousRuleset = string(StateFailed), unverifiedPrefix+"not confirmed in time; x", old.JSON()
	st.add(b)
	o, err := m.Observe(context.Background(), server)
	if err != nil {
		t.Fatal(err)
	}
	if o.Latest == nil || o.Latest.ID != b.ID || o.Latest.State != string(StateRolledBack) {
		t.Fatalf("latest %+v", o.Latest)
	}
	if o.State.Managed == nil || !o.State.Managed.Equal(old) || o.State.Backend != "nftables" {
		t.Fatalf("observed %+v", o.State)
	}
	if len(ev.kinds()) != 2 {
		t.Fatalf("events %v", ev.kinds())
	}
	// Warnings of the current ruleset: old ruleset accepts everything but 3306.
	if len(o.Warnings) != 0 {
		t.Fatalf("warnings %+v", o.Warnings)
	}
}

func TestPlanMergesAgentAndKubernetes(t *testing.T) {
	server := uuid.New()
	st := newFakeStore()
	st.labels[server] = []sqlc.ServerLabel{{ServerID: server, Key: "zenitdeck.io/kubernetes-node", Value: "k3s"}}
	ag := newFakeAgent(server, nil)
	old := oldRuleset(t)
	ag.managed = &old
	m := testManager(t, st, ag, nil, nil)
	p := m.Plan(context.Background(), server, webRuleset(t))
	if !p.Kubernetes || !p.CurrentKnown || p.Current == nil || p.Backend != "nftables" || p.Rendered == "" {
		t.Fatalf("plan %+v", p)
	}
	if p.Diff.Unchanged || len(p.Diff.Added) != 2 || len(p.Diff.Removed) != 1 || !p.Diff.InputPolicyChanged {
		t.Fatalf("diff %+v", p.Diff)
	}
	k8s := 0
	for _, w := range p.Warnings {
		if w.Kind == KindKubernetes {
			k8s++
		}
	}
	if k8s == 0 {
		t.Fatal("kubernetes warnings missing on a node")
	}
	ag.connected = false
	p = m.Plan(context.Background(), server, webRuleset(t))
	if p.CurrentKnown || p.ObserveError == "" || p.Diff.Unchanged {
		t.Fatalf("offline plan %+v", p)
	}
}
