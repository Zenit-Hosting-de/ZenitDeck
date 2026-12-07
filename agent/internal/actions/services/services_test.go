package services

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/actions"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/journal"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/systemd"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// fakeUnits wraps a real systemd.Manager for CheckOperation and fakes the bus calls.
type fakeUnits struct {
	*systemd.Manager
	calls []string
	err   error
}

func (f *fakeUnits) ListUnits(_ context.Context, patterns, states []string) ([]*agentv1.Unit, error) {
	f.calls = append(f.calls, "list "+strings.Join(patterns, ",")+" "+strings.Join(states, ","))
	return []*agentv1.Unit{{Name: "nginx.service"}}, f.err
}

func (f *fakeUnits) UnitStatus(_ context.Context, unit string) (*agentv1.Unit, error) {
	f.calls = append(f.calls, "status "+unit)
	return &agentv1.Unit{Name: unit, ActiveState: "active"}, f.err
}

func (f *fakeUnits) ControlUnit(_ context.Context, unit string, op agentv1.UnitOperation) (*agentv1.Unit, error) {
	f.calls = append(f.calls, "control "+unit+" "+op.String())
	return &agentv1.Unit{Name: unit, ActiveState: "active"}, f.err
}

type fakeJournal struct {
	*journal.Journal
	queried int
}

func (f *fakeJournal) Query(context.Context, *agentv1.JournalQuery) (*agentv1.JournalEntries, error) {
	f.queried++
	return &agentv1.JournalEntries{Entries: []*agentv1.JournalEntry{{Message: "m"}}, NextCursor: "c"}, nil
}

func newDeps(t *testing.T) (*fakeUnits, *fakeJournal) {
	t.Helper()
	m, err := systemd.New(systemd.Config{}, func(context.Context) (systemd.Bus, error) {
		return nil, errors.New("no bus in tests")
	})
	if err != nil {
		t.Fatal(err)
	}
	j, err := journal.New(journal.Config{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return &fakeUnits{Manager: m}, &fakeJournal{Journal: j}
}

func svc(op isOp) *agentv1.ActionEnvelope {
	sa := &agentv1.ServiceAction{}
	switch o := op.(type) {
	case *agentv1.ListUnits:
		sa.Op = &agentv1.ServiceAction_List{List: o}
	case *agentv1.UnitStatus:
		sa.Op = &agentv1.ServiceAction_Status{Status: o}
	case *agentv1.ControlUnit:
		sa.Op = &agentv1.ServiceAction_Control{Control: o}
	}
	return &agentv1.ActionEnvelope{ActionId: "a", Action: &agentv1.ActionEnvelope_Service{Service: sa}}
}

type isOp any

func TestRegisterAndCapability(t *testing.T) {
	u, j := newDeps(t)
	d := actions.NewDispatcher()
	Register(d, u, j)
	if got := strings.Join(d.Kinds(), ","); got != "journal,journal_follow,service" {
		t.Fatalf("kinds %s", got)
	}
	for _, k := range d.Kinds() {
		h, _ := d.Lookup(k)
		if h.Capability() != CapabilityServices {
			t.Fatalf("%s capability %q", k, h.Capability())
		}
	}
}

func TestValidate(t *testing.T) {
	u, j := newDeps(t)
	prio := uint32(9)
	tests := []struct {
		name    string
		h       actions.Handler
		env     *agentv1.ActionEnvelope
		wantErr string
	}{
		{"list ok", ServiceHandler{u}, svc(&agentv1.ListUnits{Patterns: []string{"nginx*"}, States: []string{"failed"}}), ""},
		{"list bad pattern", ServiceHandler{u}, svc(&agentv1.ListUnits{Patterns: []string{"-x"}}), "invalid pattern"},
		{"list bad state", ServiceHandler{u}, svc(&agentv1.ListUnits{States: []string{"A B"}}), "invalid state"},
		{"status ok", ServiceHandler{u}, svc(&agentv1.UnitStatus{Unit: "getty@tty1.service"}), ""},
		{"status bad unit", ServiceHandler{u}, svc(&agentv1.UnitStatus{Unit: "x;reboot"}), "invalid unit name"},
		{"control ok", ServiceHandler{u}, svc(&agentv1.ControlUnit{Unit: "nginx.service", Op: agentv1.UnitOperation_UNIT_OPERATION_RESTART}), ""},
		{"control agent stop", ServiceHandler{u}, svc(&agentv1.ControlUnit{Unit: systemd.AgentUnit, Op: agentv1.UnitOperation_UNIT_OPERATION_STOP}), "protected"},
		{"control agent disable", ServiceHandler{u}, svc(&agentv1.ControlUnit{Unit: systemd.AgentUnit, Op: agentv1.UnitOperation_UNIT_OPERATION_DISABLE}), "protected"},
		{"control no op", ServiceHandler{u}, svc(&agentv1.ControlUnit{Unit: "nginx.service"}), "unsupported operation"},
		{"empty service", ServiceHandler{u}, &agentv1.ActionEnvelope{Action: &agentv1.ActionEnvelope_Service{Service: &agentv1.ServiceAction{}}}, "without operation"},
		{"journal ok", JournalHandler{j}, &agentv1.ActionEnvelope{Action: &agentv1.ActionEnvelope_Journal{Journal: &agentv1.JournalQuery{Unit: "nginx.service", Limit: 100}}}, ""},
		{"journal bad prio", JournalHandler{j}, &agentv1.ActionEnvelope{Action: &agentv1.ActionEnvelope_Journal{Journal: &agentv1.JournalQuery{MaxPriority: &prio}}}, "max_priority"},
		{"follow ok", JournalFollowHandler{j}, &agentv1.ActionEnvelope{Action: &agentv1.ActionEnvelope_JournalFollow{JournalFollow: &agentv1.JournalFollow{Backlog: 10}}}, ""},
		{"follow backlog", JournalFollowHandler{j}, &agentv1.ActionEnvelope{Action: &agentv1.ActionEnvelope_JournalFollow{JournalFollow: &agentv1.JournalFollow{Backlog: 5000}}}, "backlog"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.h.Validate(tt.env)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestExecute(t *testing.T) {
	tests := []struct {
		name       string
		handler    func(u *fakeUnits, j *fakeJournal) actions.Handler
		env        *agentv1.ActionEnvelope
		unitErr    error
		wantStatus agentv1.ResultStatus
		check      func(t *testing.T, r *agentv1.ActionResult, u *fakeUnits, j *fakeJournal)
	}{
		{
			name:       "list",
			handler:    func(u *fakeUnits, _ *fakeJournal) actions.Handler { return ServiceHandler{u} },
			env:        svc(&agentv1.ListUnits{Patterns: []string{"n*"}}),
			wantStatus: agentv1.ResultStatus_RESULT_STATUS_OK,
			check: func(t *testing.T, r *agentv1.ActionResult, u *fakeUnits, _ *fakeJournal) {
				if len(r.GetUnits().GetUnits()) != 1 || u.calls[0] != "list n* " {
					t.Fatalf("%v %v", r, u.calls)
				}
			},
		},
		{
			name:       "status",
			handler:    func(u *fakeUnits, _ *fakeJournal) actions.Handler { return ServiceHandler{u} },
			env:        svc(&agentv1.UnitStatus{Unit: "nginx.service"}),
			wantStatus: agentv1.ResultStatus_RESULT_STATUS_OK,
			check: func(t *testing.T, r *agentv1.ActionResult, _ *fakeUnits, _ *fakeJournal) {
				if r.GetUnit().GetName() != "nginx.service" {
					t.Fatalf("%v", r)
				}
			},
		},
		{
			name:       "control",
			handler:    func(u *fakeUnits, _ *fakeJournal) actions.Handler { return ServiceHandler{u} },
			env:        svc(&agentv1.ControlUnit{Unit: "nginx.service", Op: agentv1.UnitOperation_UNIT_OPERATION_START}),
			wantStatus: agentv1.ResultStatus_RESULT_STATUS_OK,
			check: func(t *testing.T, r *agentv1.ActionResult, u *fakeUnits, _ *fakeJournal) {
				if r.GetUnit().GetActiveState() != "active" || u.calls[0] != "control nginx.service UNIT_OPERATION_START" {
					t.Fatalf("%v %v", r, u.calls)
				}
			},
		},
		{
			name:       "control error",
			handler:    func(u *fakeUnits, _ *fakeJournal) actions.Handler { return ServiceHandler{u} },
			env:        svc(&agentv1.ControlUnit{Unit: "nginx.service", Op: agentv1.UnitOperation_UNIT_OPERATION_START}),
			unitErr:    systemd.ErrJobFailed,
			wantStatus: agentv1.ResultStatus_RESULT_STATUS_ERROR,
		},
		{
			name:       "journal",
			handler:    func(_ *fakeUnits, j *fakeJournal) actions.Handler { return JournalHandler{j} },
			env:        &agentv1.ActionEnvelope{ActionId: "a", Action: &agentv1.ActionEnvelope_Journal{Journal: &agentv1.JournalQuery{}}},
			wantStatus: agentv1.ResultStatus_RESULT_STATUS_OK,
			check: func(t *testing.T, r *agentv1.ActionResult, _ *fakeUnits, j *fakeJournal) {
				if r.GetJournal().GetNextCursor() != "c" || j.queried != 1 {
					t.Fatalf("%v", r)
				}
			},
		},
		{
			name:       "journal_follow as plain action",
			handler:    func(_ *fakeUnits, j *fakeJournal) actions.Handler { return JournalFollowHandler{j} },
			env:        &agentv1.ActionEnvelope{ActionId: "a", Action: &agentv1.ActionEnvelope_JournalFollow{JournalFollow: &agentv1.JournalFollow{}}},
			wantStatus: agentv1.ResultStatus_RESULT_STATUS_ERROR,
			check: func(t *testing.T, r *agentv1.ActionResult, _ *fakeUnits, _ *fakeJournal) {
				if r.GetError() != ErrStreamOnly.Error() {
					t.Fatalf("%v", r)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			u, j := newDeps(t)
			u.err = tt.unitErr
			h := tt.handler(u, j)
			r := actions.Execute(context.Background(), &actions.Accepted{Envelope: tt.env, Kind: actions.Kind(tt.env), Handler: h}, nil)
			if r.GetStatus() != tt.wantStatus {
				t.Fatalf("status %v (%s)", r.GetStatus(), r.GetError())
			}
			if tt.check != nil {
				tt.check(t, r, u, j)
			}
		})
	}
}
