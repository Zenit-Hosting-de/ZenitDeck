package updates

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gateway"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// ---------------------------------------------------------------------------
// fakeStore

type fakeStore struct {
	mu       sync.Mutex
	servers  map[uuid.UUID]sqlc.Server
	labels   []sqlc.ServerLabel
	updates  map[uuid.UUID]sqlc.ServerUpdate
	rows     []sqlc.ListServerUpdatesRow
	cands    []sqlc.ListRefreshCandidatesRow
	failList error
}

func newFakeStore() *fakeStore {
	return &fakeStore{servers: map[uuid.UUID]sqlc.Server{}, updates: map[uuid.UUID]sqlc.ServerUpdate{}}
}

func (f *fakeStore) addServer(name string, boot time.Time) uuid.UUID {
	id := uuid.New()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.servers[id] = sqlc.Server{ID: id, Name: name, Inventory: inventoryJSON(boot)}
	return id
}

func (f *fakeStore) setAgentVersion(id uuid.UUID, v string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.servers[id]
	s.AgentVersion = v
	f.servers[id] = s
}

func (f *fakeStore) setBoot(id uuid.UUID, boot time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.servers[id]
	s.Inventory = inventoryJSON(boot)
	f.servers[id] = s
}

func inventoryJSON(boot time.Time) []byte {
	if boot.IsZero() {
		return []byte(`{}`)
	}
	b, _ := protojson.Marshal(&agentv1.Inventory{Hostname: "h", BootTime: timestamppb.New(boot)})
	return b
}

func (f *fakeStore) GetServer(_ context.Context, id uuid.UUID) (sqlc.Server, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.servers[id]
	if !ok {
		return sqlc.Server{}, pgx.ErrNoRows
	}
	return s, nil
}

func (f *fakeStore) ListServerLabels(context.Context) ([]sqlc.ServerLabel, error) {
	return f.labels, nil
}

func (f *fakeStore) ListServerUpdates(context.Context) ([]sqlc.ListServerUpdatesRow, error) {
	return f.rows, f.failList
}

func (f *fakeStore) ListRefreshCandidates(context.Context) ([]sqlc.ListRefreshCandidatesRow, error) {
	return f.cands, f.failList
}

func (f *fakeStore) UpsertServerUpdates(_ context.Context, a sqlc.UpsertServerUpdatesParams) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	u := f.updates[a.ServerID]
	u.ServerID, u.Manager, u.Updates, u.SecurityCount, u.TotalCount = a.ServerID, a.Manager, a.Updates, a.SecurityCount, a.TotalCount
	u.SecurityInfoAvailable, u.RebootRequired, u.RebootReasons, u.RefreshedAt, u.RefreshError =
		a.SecurityInfoAvailable, a.RebootRequired, a.RebootReasons, a.RefreshedAt, ""
	f.updates[a.ServerID] = u
	return nil
}

func (f *fakeStore) SetServerRebootStatus(_ context.Context, a sqlc.SetServerRebootStatusParams) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	u := f.updates[a.ServerID]
	u.RebootRequired, u.RebootReasons = a.RebootRequired, a.RebootReasons
	f.updates[a.ServerID] = u
	return nil
}

func (f *fakeStore) SetServerRefreshError(_ context.Context, a sqlc.SetServerRefreshErrorParams) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	u := f.updates[a.ServerID]
	u.RefreshError = a.RefreshError
	f.updates[a.ServerID] = u
	return nil
}

func (f *fakeStore) SetServerLastUpgrade(_ context.Context, a sqlc.SetServerLastUpgradeParams) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	u := f.updates[a.ServerID]
	u.LastUpgrade = a.LastUpgrade
	f.updates[a.ServerID] = u
	return nil
}

func (f *fakeStore) get(id uuid.UUID) sqlc.ServerUpdate {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.updates[id]
}

// ---------------------------------------------------------------------------
// fakeAgent

// fakeAgent answers package actions with the configured function. A reboot
// action triggers the configured reboot simulation.
type fakeAgent struct {
	mu        sync.Mutex
	connected map[uuid.UUID]bool
	actions   []string
	respond   func(serverID uuid.UUID, pa *agentv1.PackageAction) (*agentv1.ActionResult, error)
	// respondCtx, when set, replaces respond and sees the action context.
	respondCtx func(ctx context.Context, serverID uuid.UUID, pa *agentv1.PackageAction) (*agentv1.ActionResult, error)
	router     *ProgressRouter
	progress   []*agentv1.ActionProgress // sent during Upgrade
	onReboot   func(serverID uuid.UUID)
	// respondUpdate answers agent_update actions.
	respondUpdate func(serverID uuid.UUID, a *agentv1.AgentUpdateAction) (*agentv1.ActionResult, error)
	// caps are the announced capabilities (absent: unknown).
	caps map[uuid.UUID]*agentv1.Capabilities
}

func (a *fakeAgent) Capabilities(id uuid.UUID) (*agentv1.Capabilities, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	c, ok := a.caps[id]
	return c, ok
}

func (a *fakeAgent) setCaps(id uuid.UUID, c *agentv1.Capabilities) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.caps == nil {
		a.caps = map[uuid.UUID]*agentv1.Capabilities{}
	}
	a.caps[id] = c
}

func newFakeAgent() *fakeAgent { return &fakeAgent{connected: map[uuid.UUID]bool{}} }

func (a *fakeAgent) setConnected(id uuid.UUID, v bool) {
	a.mu.Lock()
	a.connected[id] = v
	a.mu.Unlock()
}

func (a *fakeAgent) IsConnected(id uuid.UUID) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.connected[id]
}

func (a *fakeAgent) ops() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.actions...)
}

func opName(pa *agentv1.PackageAction) string {
	switch pa.GetOp().(type) {
	case *agentv1.PackageAction_Refresh_:
		return "refresh"
	case *agentv1.PackageAction_ListUpgrades_:
		return "list"
	case *agentv1.PackageAction_Upgrade_:
		return "upgrade"
	case *agentv1.PackageAction_RebootStatus_:
		return "reboot_status"
	case *agentv1.PackageAction_Reboot_:
		return "reboot"
	}
	return "?"
}

func (a *fakeAgent) Execute(ctx context.Context, r gateway.Request) (*agentv1.ActionResult, error) {
	if !a.IsConnected(r.AgentID) {
		return nil, gateway.ErrNotConnected
	}
	env := &agentv1.ActionEnvelope{ActionId: uuid.NewString(), AgentId: r.AgentID.String()}
	r.Set(env)
	if au := env.GetAgentUpdate(); au != nil {
		a.mu.Lock()
		a.actions = append(a.actions, "agent_update:"+au.GetVersion())
		a.mu.Unlock()
		res, err := a.respondUpdate(r.AgentID, au)
		if err == nil && res != nil {
			res.ActionId = env.ActionId
		}
		return res, err
	}
	pa := env.GetPackages()
	if pa == nil {
		return nil, errors.New("no package action")
	}
	name := opName(pa)
	a.mu.Lock()
	a.actions = append(a.actions, name)
	a.mu.Unlock()
	if name == "upgrade" && a.router != nil {
		for _, p := range a.progress {
			p.ActionId = env.ActionId
			a.router.HandleActionProgress(r.AgentID, p)
		}
		// A message from another agent for the same action must be ignored.
		a.router.HandleActionProgress(uuid.New(), &agentv1.ActionProgress{ActionId: env.ActionId, Message: "spoofed"})
	}
	var (
		res *agentv1.ActionResult
		err error
	)
	if a.respondCtx != nil {
		res, err = a.respondCtx(ctx, r.AgentID, pa)
	} else {
		res, err = a.respond(r.AgentID, pa)
	}
	if err == nil && name == "reboot" && res.GetStatus() == agentv1.ResultStatus_RESULT_STATUS_OK && a.onReboot != nil {
		go a.onReboot(r.AgentID)
	}
	if err == nil && res != nil {
		res.ActionId = env.ActionId
	}
	return res, err
}

func ok(set func(*agentv1.ActionResult)) *agentv1.ActionResult {
	r := &agentv1.ActionResult{Status: agentv1.ResultStatus_RESULT_STATUS_OK}
	set(r)
	return r
}

func failed(msg string) *agentv1.ActionResult {
	return &agentv1.ActionResult{Status: agentv1.ResultStatus_RESULT_STATUS_ERROR, Error: msg}
}

// standardResponder answers every action successfully.
func standardResponder(rebootRequired bool, report *agentv1.UpgradeReport) func(uuid.UUID, *agentv1.PackageAction) (*agentv1.ActionResult, error) {
	list := &agentv1.UpgradeList{Manager: "apt", SecurityInfoAvailable: true, Upgrades: []*agentv1.PackageUpgrade{
		{Name: "curl", CurrentVersion: "1", CandidateVersion: "2", Repository: "main"},
		{Name: "openssl", CurrentVersion: "3.0.1", CandidateVersion: "3.0.2", Repository: "bookworm-security", Security: true},
	}}
	return func(_ uuid.UUID, pa *agentv1.PackageAction) (*agentv1.ActionResult, error) {
		switch opName(pa) {
		case "refresh", "list":
			return ok(func(r *agentv1.ActionResult) { r.Result = &agentv1.ActionResult_Upgrades{Upgrades: list} }), nil
		case "reboot_status":
			return ok(func(r *agentv1.ActionResult) {
				r.Result = &agentv1.ActionResult_RebootInfo{RebootInfo: &agentv1.RebootInfo{Required: rebootRequired, Reasons: []string{"linux-image"}}}
			}), nil
		case "upgrade":
			return ok(func(r *agentv1.ActionResult) { r.Result = &agentv1.ActionResult_UpgradeReport{UpgradeReport: report} }), nil
		case "reboot":
			return ok(func(r *agentv1.ActionResult) {
				r.Result = &agentv1.ActionResult_RebootInfo{RebootInfo: &agentv1.RebootInfo{RebootScheduledAt: timestamppb.New(time.Now())}}
			}), nil
		}
		return nil, fmt.Errorf("unexpected op")
	}
}

// ---------------------------------------------------------------------------
// fakeQueue

type fakeQueue struct {
	mu        sync.Mutex
	enqueued  []enqueued
	running   []jobs.Record
	records   map[uuid.UUID]jobs.Record
	list      []jobs.Record
	lastList  jobs.ListFilter
	dupOf     uuid.UUID // Enqueue returns a DuplicateError with this id when set
	cancelErr error
	events    []jobs.Event
	watchErr  error
}

type enqueued struct {
	kind    string
	payload any
	opts    jobs.EnqueueOptions
}

func newFakeQueue() *fakeQueue { return &fakeQueue{records: map[uuid.UUID]jobs.Record{}} }

func (q *fakeQueue) Enqueue(_ context.Context, _ sqlc.DBTX, kind string, payload any, o jobs.EnqueueOptions) (jobs.Record, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.dupOf != uuid.Nil {
		return jobs.Record{ID: q.dupOf}, &jobs.DuplicateError{ExistingID: q.dupOf}
	}
	q.enqueued = append(q.enqueued, enqueued{kind, payload, o})
	rec := jobs.Record{ID: uuid.New(), Kind: kind, State: "queued", TargetKind: o.TargetKind, TargetID: o.TargetID}
	q.records[rec.ID] = rec
	return rec, nil
}

func (q *fakeQueue) Get(_ context.Context, id uuid.UUID) (jobs.Record, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	r, ok := q.records[id]
	if !ok {
		return jobs.Record{}, jobs.ErrNotFound
	}
	return r, nil
}

func (q *fakeQueue) List(_ context.Context, f jobs.ListFilter) ([]jobs.Record, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.lastList = f
	if len(f.States) == 1 && f.States[0] == jobs.StateRunning {
		return q.running, nil
	}
	if len(q.list) > f.Limit {
		return q.list[:f.Limit], nil
	}
	return q.list, nil
}

func (q *fakeQueue) Cancel(_ context.Context, id uuid.UUID, by string) (jobs.Record, error) {
	if q.cancelErr != nil {
		return jobs.Record{}, q.cancelErr
	}
	return jobs.Record{ID: id, Kind: KindInstall, State: "canceled", CanceledBy: by}, nil
}

func (q *fakeQueue) Watch(_ context.Context, _ uuid.UUID, after int64, send func(jobs.Event) error) error {
	if q.watchErr != nil {
		return q.watchErr
	}
	for _, ev := range q.events {
		if ev.Seq > after {
			if err := send(ev); err != nil {
				return err
			}
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// fakeAudit

type fakeAudit struct {
	mu      sync.Mutex
	entries []audit.Entry
	err     error
}

func (a *fakeAudit) Write(_ context.Context, e audit.Entry) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.err != nil {
		return a.err
	}
	a.entries = append(a.entries, e)
	return nil
}

func (a *fakeAudit) WriteTx(ctx context.Context, _ pgx.Tx, e audit.Entry) error {
	return a.Write(ctx, e)
}

func (a *fakeAudit) last() audit.Entry {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.entries) == 0 {
		return audit.Entry{}
	}
	return a.entries[len(a.entries)-1]
}

// ---------------------------------------------------------------------------
// fakeOut

type fakeOut struct {
	mu    sync.Mutex
	lines []string
	pcts  []int
}

func (o *fakeOut) Progress(msg string, pct int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.lines = append(o.lines, "P:"+msg)
	o.pcts = append(o.pcts, pct)
}

func (o *fakeOut) Log(msg string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.lines = append(o.lines, "L:"+msg)
}

func (o *fakeOut) has(s string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, l := range o.lines {
		if l == s {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// hooks

type recHook struct {
	name      string
	failPre   bool
	failAfter bool
	calls     *[]string
	mu        *sync.Mutex
}

func (h recHook) Name() string { return h.name }

func (h recHook) BeforeReboot(context.Context, uuid.UUID) error {
	h.mu.Lock()
	*h.calls = append(*h.calls, "before:"+h.name)
	h.mu.Unlock()
	if h.failPre {
		return errors.New("drain failed")
	}
	return nil
}

func (h recHook) AfterReboot(context.Context, uuid.UUID) error {
	h.mu.Lock()
	*h.calls = append(*h.calls, "after:"+h.name)
	h.mu.Unlock()
	if h.failAfter {
		return errors.New("uncordon failed")
	}
	return nil
}
