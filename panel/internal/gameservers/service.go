package gameservers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/crypto"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
	"github.com/zenit-hosting-de/zenitdeck/proto/gamecatalog"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// DB is the database handle (*pgxpool.Pool).
type DB interface {
	sqlc.DBTX
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Enqueuer enqueues jobs (*jobs.Engine).
type Enqueuer interface {
	Enqueue(ctx context.Context, db sqlc.DBTX, kind string, payload any, o jobs.EnqueueOptions) (jobs.Record, error)
}

// JobGetter reads jobs (*jobs.Engine).
type JobGetter interface {
	Get(ctx context.Context, id uuid.UUID) (jobs.Record, error)
}

var (
	_ Enqueuer  = (*jobs.Engine)(nil)
	_ JobGetter = (*jobs.Engine)(nil)
)

// Actor is the user behind a change.
type Actor struct {
	Name   string
	UserID uuid.UUID
}

func (a Actor) nullID() uuid.NullUUID {
	return uuid.NullUUID{UUID: a.UserID, Valid: a.UserID != uuid.Nil}
}

// Options configures the Service.
type Options struct {
	DB     DB
	Agent  Agent
	Jobs   Enqueuer
	JobGet JobGetter
	// Sealer encrypts secret settings in install job payloads.
	Sealer *crypto.Sealer
	Config Config
	Log    *slog.Logger
}

type instanceLock struct {
	ch   chan struct{}
	refs int
}

// Service is the gameserver registry and the agent operations.
type Service struct {
	o         Options
	cfg       Config
	q         *sqlc.Queries
	catalog   *gamecatalog.Catalog
	lockMu    sync.Mutex
	instLocks map[uuid.UUID]*instanceLock
}

// New returns the Service. The template catalog is loaded from the
// embedded templates and Config.TemplateDir.
func New(o Options) (*Service, error) {
	if o.DB == nil || o.Agent == nil || o.Jobs == nil || o.JobGet == nil || o.Sealer == nil {
		return nil, errors.New("gameservers: db, agent, jobs and sealer are required")
	}
	cfg := o.Config
	cfg.ApplyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	cat, err := gamecatalog.Load(cfg.TemplateDir)
	if err != nil {
		return nil, err
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	return &Service{o: o, cfg: cfg, q: sqlc.New(o.DB), catalog: cat}, nil
}

// Config returns the effective configuration.
func (s *Service) Config() Config { return s.cfg }

// Catalog returns the template catalog.
func (s *Service) Catalog() *gamecatalog.Catalog { return s.catalog }

// IsConnected reports whether the server's agent is connected.
func (s *Service) IsConnected(id uuid.UUID) bool { return s.o.Agent.IsConnected(id) }

// Template returns a template.
func (s *Service) Template(id string) (*gamecatalog.Template, error) {
	t, ok := s.catalog.Get(id)
	if !ok {
		return nil, fmt.Errorf("%w: template %q", ErrNotFound, id)
	}
	return t, nil
}

// Constraint names of gameserver_instances (migration 00019, PostgreSQL
// default naming) that mapDBErr translates.
const (
	constraintServerName = "gameserver_instances_server_id_name_key"
	constraintServerFK   = "gameserver_instances_server_id_fkey"
	constraintUserFK     = "gameserver_instances_created_by_user_id_fkey"
)

// mapDBErr maps database errors to package errors. Constraint violations are
// told apart by constraint name; unknown ones are returned unchanged
// (internal error) instead of being reported as a misleading cause.
func mapDBErr(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: gameserver instance", ErrNotFound)
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		switch {
		case pe.Code == "23505" && pe.ConstraintName == constraintServerName:
			return fmt.Errorf("%w: an instance with this name exists on the server", ErrConflict)
		case pe.Code == "23503" && pe.ConstraintName == constraintServerFK:
			return fmt.Errorf("%w: server", ErrNotFound)
		case pe.Code == "23503" && pe.ConstraintName == constraintUserFK:
			return fmt.Errorf("%w: acting user", ErrNotFound)
		}
	}
	return err
}

func invalidErr(err error) error {
	if errors.Is(err, gamecatalog.ErrInvalid) {
		return fmt.Errorf("%w: %s", ErrInvalid, err.Error())
	}
	return err
}

// recoverStale moves instances out of installing/updating/uninstalling when
// their job ended without the handler finishing them (install, update and
// uninstall jobs are not repeated: lease policy fail after a panel restart,
// or a canceled queued job). Otherwise such an instance would stay
// transitional forever and refuse every operation except deletion. Called
// before instances are read or changed; errors are logged only.
func (s *Service) recoverStale(ctx context.Context) {
	rows, err := s.q.FailStaleGameserverInstances(ctx)
	if err != nil {
		s.o.Log.Warn("gameserver: recover stale instances", "err", err)
		return
	}
	for _, r := range rows {
		s.o.Log.Warn("gameserver: job ended without finishing the operation", "instance", r.ID, "state", r.State)
	}
}

// Get returns an instance.
func (s *Service) Get(ctx context.Context, id uuid.UUID) (Instance, error) {
	s.recoverStale(ctx)
	r, err := s.q.GetGameserverInstance(ctx, id)
	if err != nil {
		return Instance{}, mapDBErr(err)
	}
	return decodeInstance(r)
}

// List returns the instances (of one server if serverID is set). With
// refresh the run status is queried from the connected agents first.
func (s *Service) List(ctx context.Context, serverID uuid.UUID, refresh bool) ([]Instance, error) {
	s.recoverStale(ctx)
	sid := uuid.NullUUID{UUID: serverID, Valid: serverID != uuid.Nil}
	rows, err := s.q.ListGameserverInstances(ctx, sid)
	if err != nil {
		return nil, err
	}
	if refresh && len(rows) > 0 {
		s.refreshServers(ctx, rows)
		if rows, err = s.q.ListGameserverInstances(ctx, sid); err != nil {
			return nil, err
		}
	}
	return decodeInstances(rows)
}

// refreshServers queries every connected server with operable instances
// once (GameserverListInstances) and stores the statuses. Errors are logged.
func (s *Service) refreshServers(ctx context.Context, rows []sqlc.GameserverInstance) {
	byServer := map[uuid.UUID]map[string]uuid.UUID{}
	for _, r := range rows {
		if r.State != StateInstalled && r.State != StateUpdateFailed {
			continue
		}
		if byServer[r.ServerID] == nil {
			byServer[r.ServerID] = map[string]uuid.UUID{}
		}
		byServer[r.ServerID][r.Name] = r.ID
	}
	sem := make(chan struct{}, s.cfg.RefreshConcurrency)
	var wg sync.WaitGroup
	for sid, names := range byServer {
		if !s.o.Agent.IsConnected(sid) {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(sid uuid.UUID, names map[string]uuid.UUID) {
			defer wg.Done()
			defer func() { <-sem }()
			actx, cancel := context.WithTimeout(ctx, s.cfg.ActionTimeout.Duration)
			defer cancel()
			res, err := s.o.Agent.Do(actx, Call{ServerID: sid, RequestedBy: "system"}, &agentv1.GameserverAction{
				Op: &agentv1.GameserverAction_List{List: &agentv1.GameserverListInstances{}}})
			if err != nil {
				s.o.Log.Warn("gameserver status refresh failed", "server", sid, "err", err)
				return
			}
			for _, a := range res.GetGameserverInstances().GetInstances() {
				id, ok := names[a.GetInstanceId()]
				if !ok {
					continue
				}
				if _, err := s.storeStatus(ctx, id, a); err != nil {
					s.o.Log.Warn("gameserver status store failed", "instance", id, "err", err)
				}
			}
		}(sid, names)
	}
	wg.Wait()
}

func (s *Service) storeStatus(ctx context.Context, id uuid.UUID, a *agentv1.GameserverInstance) (sqlc.GameserverInstance, error) {
	on, mx := playersOf(a)
	return s.q.SetGameserverInstanceStatus(ctx, sqlc.SetGameserverInstanceStatusParams{
		ID: id, Status: StatusOf(a.GetState()), PlayersOnline: on, PlayersMax: mx, InstalledBuild: truncate(a.GetInstalledBuild(), 64),
	})
}

// Refresh queries the status of one instance (if its server is connected
// and it is operable) and returns the stored instance.
func (s *Service) Refresh(ctx context.Context, inst Instance, players bool) (Instance, error) {
	if !inst.Operable() || !s.o.Agent.IsConnected(inst.ServerID) {
		return inst, nil
	}
	actx, cancel := context.WithTimeout(ctx, s.cfg.ActionTimeout.Duration)
	defer cancel()
	res, err := s.o.Agent.Do(actx, Call{ServerID: inst.ServerID, RequestedBy: "system"}, &agentv1.GameserverAction{
		Op: &agentv1.GameserverAction_Status{Status: &agentv1.GameserverStatusQuery{InstanceId: inst.Name, Players: players}}})
	if err != nil {
		return inst, err
	}
	r, err := s.storeStatus(ctx, inst.ID, res.GetGameserverInstance())
	if err != nil {
		return inst, err
	}
	return decodeInstance(r)
}

// ---------------------------------------------------------------------------
// Create
// ---------------------------------------------------------------------------

// CreateInput describes a new instance.
type CreateInput struct {
	ServerID    uuid.UUID
	Name        string
	TemplateID  string
	GameVersion string
	Settings    map[string]string
	Start       bool
}

// InstallPayload is the payload of JobInstall. Secret settings are sealed
// (AAD "gameservers.install:<job id>").
type InstallPayload struct {
	InstanceID uuid.UUID         `json:"instance_id"`
	Start      bool              `json:"start,omitempty"`
	Settings   map[string]string `json:"settings,omitempty"`
	SecretsEnc []byte            `json:"secrets_enc,omitempty"`
}

func installAAD(jobID uuid.UUID) []byte { return []byte("gameservers.install:" + jobID.String()) }

// Validate checks CreateInput against the catalog and returns the resolved
// ports (secrets are resolved with placeholders, never generated here).
func (s *Service) validateCreate(in CreateInput) (*gamecatalog.Template, []Port, map[string]string, []string, error) {
	if err := gamecatalog.ValidateInstanceID(in.Name); err != nil {
		return nil, nil, nil, nil, invalidErr(err)
	}
	t, err := s.Template(in.TemplateID)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	if err := gamecatalog.ValidateVersion(in.GameVersion); err != nil {
		return nil, nil, nil, nil, invalidErr(err)
	}
	if err := t.ValidateValues(in.Settings); err != nil {
		return nil, nil, nil, nil, invalidErr(err)
	}
	resolved, err := t.Resolve(nil, in.Settings, nil)
	if err != nil {
		return nil, nil, nil, nil, invalidErr(err)
	}
	ports, err := t.ResolvePorts(resolved)
	if err != nil {
		return nil, nil, nil, nil, invalidErr(err)
	}
	pub, secretKeys := t.PublicSettings(resolved)
	if secretKeys == nil {
		secretKeys = []string{}
	}
	return t, portsFromCatalog(ports), pub, secretKeys, nil
}

// lockServer serializes the port and instance-count checks of one server
// until the transaction ends (Create and UpdateSettings).
func lockServer(ctx context.Context, tx pgx.Tx, serverID uuid.UUID) error {
	_, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('gameservers:' || $1::text, 0))", serverID)
	return err
}

// checkPorts rejects ports already used by another instance on the server.
func checkPorts(ctx context.Context, q *sqlc.Queries, serverID, self uuid.UUID, ports []Port) error {
	rows, err := q.ListGameserverPortsOnServer(ctx, serverID)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if r.ID == self {
			continue
		}
		var other []Port
		if err := json.Unmarshal(r.Ports, &other); err != nil {
			continue
		}
		for _, p := range ports {
			for _, o := range other {
				if p.Port == o.Port && p.Protocol == o.Protocol {
					return fmt.Errorf("%w: port %s/%d is used by instance %s", ErrConflict, p.Protocol, p.Port, r.Name)
				}
			}
		}
	}
	return nil
}

// Create validates the input, stores the instance (state installing) and
// queues JobInstall, atomically with audit (called inside the transaction).
func (s *Service) Create(ctx context.Context, in CreateInput, by Actor, audit func(tx pgx.Tx, inst Instance, job jobs.Record) error) (Instance, jobs.Record, error) {
	t, ports, pub, secretKeys, err := s.validateCreate(in)
	if err != nil {
		return Instance{}, jobs.Record{}, err
	}
	version := in.GameVersion
	if version == "" {
		version = t.DefaultVersion
	}
	// Split user values: non-secret in clear, secrets sealed.
	plain, secrets := map[string]string{}, map[string]string{}
	for k, v := range in.Settings {
		if st, _ := t.Setting(k); st.Type == gamecatalog.TypeSecret {
			if v != "" {
				secrets[k] = v
			}
			continue
		}
		plain[k] = v
	}
	id, err := uuid.NewV7()
	if err != nil {
		return Instance{}, jobs.Record{}, err
	}
	jobID, err := uuid.NewV7()
	if err != nil {
		return Instance{}, jobs.Record{}, err
	}
	payload := InstallPayload{InstanceID: id, Start: in.Start, Settings: plain}
	if len(secrets) > 0 {
		if payload.SecretsEnc, err = s.o.Sealer.Seal(mustJSON(secrets), installAAD(jobID)); err != nil {
			return Instance{}, jobs.Record{}, err
		}
	}
	var inst Instance
	var job jobs.Record
	err = pgx.BeginFunc(ctx, s.o.DB, func(tx pgx.Tx) error {
		q := s.q.WithTx(tx)
		// Serialize creates per server (port and count checks).
		if err := lockServer(ctx, tx, in.ServerID); err != nil {
			return err
		}
		n, err := q.CountGameserverInstancesOnServer(ctx, in.ServerID)
		if err != nil {
			return err
		}
		if n >= int64(s.cfg.MaxInstancesPerServer) {
			return fmt.Errorf("%w: at most %d instances per server", ErrLimit, s.cfg.MaxInstancesPerServer)
		}
		if err := checkPorts(ctx, q, in.ServerID, uuid.Nil, ports); err != nil {
			return err
		}
		row, err := q.InsertGameserverInstance(ctx, sqlc.InsertGameserverInstanceParams{
			ID: id, ServerID: in.ServerID, Name: in.Name, TemplateID: t.ID, GameVersion: version,
			Settings: settingsJSON(pub), SecretKeys: secretKeys, Ports: portsJSON(ports),
			JobID: uuid.NullUUID{UUID: jobID, Valid: true}, CreatedBy: stripNUL(by.Name), CreatedByUserID: by.nullID(),
		})
		if err != nil {
			return mapDBErr(err)
		}
		if inst, err = decodeInstance(row); err != nil {
			return err
		}
		job, err = s.o.Jobs.Enqueue(ctx, tx, JobInstall, payload, jobs.EnqueueOptions{
			ID: jobID, TargetKind: "gameserver", TargetID: id.String(), CreatedBy: stripNUL(by.Name), CreatedByID: by.UserID,
			DedupeKey: "gameservers:" + id.String(),
		})
		if err != nil {
			return err
		}
		if audit != nil {
			return audit(tx, inst, job)
		}
		return nil
	})
	if err != nil {
		return Instance{}, jobs.Record{}, err
	}
	return inst, job, nil
}

// ---------------------------------------------------------------------------
// Settings, lifecycle, console
// ---------------------------------------------------------------------------

// UpdateInput changes settings.
type UpdateInput struct {
	ID              uuid.UUID
	ExpectedVersion int32
	Settings        map[string]string
	ResetKeys       []string
	Restart         bool
}

func (s *Service) lockInstance(ctx context.Context, id uuid.UUID) (func(), error) {
	s.lockMu.Lock()
	if s.instLocks == nil {
		s.instLocks = map[uuid.UUID]*instanceLock{}
	}
	l, ok := s.instLocks[id]
	if !ok {
		l = &instanceLock{ch: make(chan struct{}, 1)}
		s.instLocks[id] = l
	}
	l.refs++
	s.lockMu.Unlock()

	select {
	case l.ch <- struct{}{}:
		return func() {
			<-l.ch
			s.lockMu.Lock()
			l.refs--
			if l.refs == 0 {
				delete(s.instLocks, id)
			}
			s.lockMu.Unlock()
		}, nil
	case <-ctx.Done():
		s.lockMu.Lock()
		l.refs--
		if l.refs == 0 {
			delete(s.instLocks, id)
		}
		s.lockMu.Unlock()
		return nil, ctx.Err()
	}
}

// UpdateSettings applies settings on the agent and stores the result. It
// validates in a short transaction, calls the agent with no database
// transaction or advisory lock held (serialized per instance in memory), and
// commits the result with optimistic locking in a second short transaction.
func (s *Service) UpdateSettings(ctx context.Context, in UpdateInput, c Call, audit func(tx pgx.Tx, inst Instance) error) (Instance, error) {
	if len(in.Settings)+len(in.ResetKeys) == 0 {
		return Instance{}, fmt.Errorf("%w: nothing to change", ErrInvalid)
	}
	s.recoverStale(ctx)

	unlock, err := s.lockInstance(ctx, in.ID)
	if err != nil {
		return Instance{}, err
	}
	defer unlock()

	// Phase 1: validate and check ports under the per-server lock, then
	// release the DB transaction before calling the agent.
	var (
		cur      Instance
		t        *gamecatalog.Template
		newPorts []Port
	)
	err = pgx.BeginFunc(ctx, s.o.DB, func(tx pgx.Tx) error {
		q := s.q.WithTx(tx)
		// Read without a row lock first so lockServer is always acquired
		// before the row lock (matching Create and avoiding deadlocks).
		initRow, err := q.GetGameserverInstance(ctx, in.ID)
		if err != nil {
			return mapDBErr(err)
		}
		if err := lockServer(ctx, tx, initRow.ServerID); err != nil {
			return err
		}
		row, err := q.GetGameserverInstanceForUpdate(ctx, in.ID)
		if err != nil {
			return mapDBErr(err)
		}
		cur, err = decodeInstance(row)
		if err != nil {
			return err
		}
		if in.ExpectedVersion != 0 && cur.Version != in.ExpectedVersion {
			return fmt.Errorf("%w: the instance was changed meanwhile (version %d, expected %d)", ErrStale, cur.Version, in.ExpectedVersion)
		}
		if !cur.Operable() {
			return fmt.Errorf("%w: instance is %s", ErrState, cur.State)
		}
		t, err = s.Template(cur.TemplateID)
		if err != nil {
			return err
		}
		if err := t.ValidateValues(in.Settings); err != nil {
			return invalidErr(err)
		}
		// Panel-side preview with the stored public values (secrets are
		// placeholders): immutable settings and port clashes.
		preview := map[string]string{}
		for k, v := range cur.SettingsMap {
			preview[k] = v
		}
		for _, k := range t.SecretKeys() {
			preview[k] = "placeholder-secret-value"
		}
		resolved, err := t.Resolve(preview, in.Settings, in.ResetKeys)
		if err != nil {
			return invalidErr(err)
		}
		ports, err := t.ResolvePorts(resolved)
		if err != nil {
			return invalidErr(err)
		}
		newPorts = portsFromCatalog(ports)
		if err := checkPorts(ctx, q, cur.ServerID, cur.ID, newPorts); err != nil {
			return err
		}
		if !s.o.Agent.IsConnected(cur.ServerID) {
			return fmt.Errorf("%w: server is not connected", ErrNotConnected)
		}
		return nil
	})
	if err != nil {
		return Instance{}, err
	}

	// Phase 2: invoke the agent without holding any DB transaction or lock.
	actx, cancel := context.WithTimeout(ctx, s.cfg.ActionTimeout.Duration)
	defer cancel()
	c.ServerID = cur.ServerID
	res, err := s.o.Agent.Do(actx, c, &agentv1.GameserverAction{Op: &agentv1.GameserverAction_Configure{Configure: &agentv1.GameserverConfigure{
		InstanceId: cur.Name, Set: in.Settings, Unset: in.ResetKeys, Restart: in.Restart}}})
	if err != nil {
		return Instance{}, err
	}
	a := res.GetGameserverInstance()
	pub, keys := publicFromAgent(t, a)
	on, mx := playersOf(a)

	// Phase 3: re-verify version, state and ports, then commit atomically
	// with the audit record.
	var out Instance
	err = pgx.BeginFunc(ctx, s.o.DB, func(tx pgx.Tx) error {
		q := s.q.WithTx(tx)
		if err := lockServer(ctx, tx, cur.ServerID); err != nil {
			return err
		}
		latestRow, err := q.GetGameserverInstanceForUpdate(ctx, cur.ID)
		if err != nil {
			return mapDBErr(err)
		}
		latest, err := decodeInstance(latestRow)
		if err != nil {
			return err
		}
		if latest.Version != cur.Version {
			return fmt.Errorf("%w: the instance was changed meanwhile (version %d, expected %d)", ErrStale, latest.Version, cur.Version)
		}
		if !latest.Operable() {
			return fmt.Errorf("%w: instance is %s", ErrState, latest.State)
		}
		if err := checkPorts(ctx, q, cur.ServerID, cur.ID, newPorts); err != nil {
			return err
		}
		if _, err := q.UpdateGameserverInstanceSettings(ctx, sqlc.UpdateGameserverInstanceSettingsParams{
			ID: cur.ID, ExpectedVersion: cur.Version, Settings: settingsJSON(pub), SecretKeys: keys, Ports: portsJSON(portsFromAgent(a.GetPorts())),
		}); err != nil {
			return mapDBErr(err)
		}
		row, err := q.SetGameserverInstanceStatus(ctx, sqlc.SetGameserverInstanceStatusParams{
			ID: cur.ID, Status: StatusOf(a.GetState()), PlayersOnline: on, PlayersMax: mx, InstalledBuild: truncate(a.GetInstalledBuild(), 64),
		})
		if err != nil {
			return err
		}
		if out, err = decodeInstance(row); err != nil {
			return err
		}
		if audit != nil {
			return audit(tx, out)
		}
		return nil
	})
	return out, err
}

// Control starts, stops or restarts an instance.
func (s *Service) Control(ctx context.Context, id uuid.UUID, verb string, c Call) (Instance, error) {
	inst, err := s.Get(ctx, id)
	if err != nil {
		return Instance{}, err
	}
	if !inst.Operable() {
		return inst, fmt.Errorf("%w: instance is %s", ErrState, inst.State)
	}
	var a *agentv1.GameserverAction
	switch verb {
	case "start":
		a = &agentv1.GameserverAction{Op: &agentv1.GameserverAction_Start{Start: &agentv1.GameserverStart{InstanceId: inst.Name}}}
	case "stop":
		a = &agentv1.GameserverAction{Op: &agentv1.GameserverAction_Stop{Stop: &agentv1.GameserverStop{InstanceId: inst.Name}}}
	case "restart":
		a = &agentv1.GameserverAction{Op: &agentv1.GameserverAction_Restart{Restart: &agentv1.GameserverRestart{InstanceId: inst.Name}}}
	default:
		return inst, fmt.Errorf("%w: verb", ErrInvalid)
	}
	actx, cancel := context.WithTimeout(ctx, s.cfg.ActionTimeout.Duration)
	defer cancel()
	c.ServerID = inst.ServerID
	res, err := s.o.Agent.Do(actx, c, a)
	if err != nil {
		return inst, err
	}
	row, err := s.storeStatus(ctx, inst.ID, res.GetGameserverInstance())
	if err != nil {
		return inst, err
	}
	return decodeInstance(row)
}

// ConsoleCommand sends one console command and returns the response.
func (s *Service) ConsoleCommand(ctx context.Context, id uuid.UUID, command string, c Call) (Instance, string, error) {
	if err := gamecatalog.ValidateConsoleCommand(command, s.cfg.Console.MaxCommandBytes); err != nil {
		return Instance{}, "", invalidErr(err)
	}
	inst, err := s.Get(ctx, id)
	if err != nil {
		return Instance{}, "", err
	}
	if !inst.Operable() {
		return inst, "", fmt.Errorf("%w: instance is %s", ErrState, inst.State)
	}
	t, err := s.Template(inst.TemplateID)
	if err != nil {
		return inst, "", err
	}
	if t.Console.Type == gamecatalog.ConsoleNone {
		return inst, "", fmt.Errorf("%w: %s has no remote console", ErrState, t.Name)
	}
	actx, cancel := context.WithTimeout(ctx, s.cfg.ActionTimeout.Duration)
	defer cancel()
	c.ServerID = inst.ServerID
	res, err := s.o.Agent.Do(actx, c, &agentv1.GameserverAction{Op: &agentv1.GameserverAction_ConsoleCommand{
		ConsoleCommand: &agentv1.GameserverConsoleCommand{InstanceId: inst.Name, Command: command}}})
	if err != nil {
		return inst, "", err
	}
	return inst, truncate(res.GetGameserverConsole().GetOutput(), 64<<10), nil
}

// ---------------------------------------------------------------------------
// Update / delete / update check (queued)
// ---------------------------------------------------------------------------

// UpdatePayload is the payload of JobUpdate.
type UpdatePayload struct {
	InstanceID  uuid.UUID `json:"instance_id"`
	GameVersion string    `json:"game_version,omitempty"`
	Validate    bool      `json:"validate,omitempty"`
}

// UninstallPayload is the payload of JobUninstall.
type UninstallPayload struct {
	InstanceID uuid.UUID `json:"instance_id"`
	RemoveData bool      `json:"remove_data,omitempty"`
}

// UpdateCheckPayload is the payload of JobUpdateCheck.
type UpdateCheckPayload struct {
	ServerID *uuid.UUID `json:"server_id,omitempty"`
}

// jobFinished reports whether the instance's last job reached a final
// state (or is unknown), i.e. a crashed job does not block the instance.
func (s *Service) jobFinished(ctx context.Context, inst Instance) bool {
	if !inst.JobID.Valid {
		return true
	}
	j, err := s.o.JobGet.Get(ctx, inst.JobID.UUID)
	if err != nil {
		return errors.Is(err, jobs.ErrNotFound)
	}
	return jobs.State(j.State).Final()
}

// QueueUpdate queues JobUpdate (state updating).
func (s *Service) QueueUpdate(ctx context.Context, id uuid.UUID, version string, validate bool, by Actor, audit func(tx pgx.Tx, inst Instance, job jobs.Record) error) (Instance, jobs.Record, error) {
	if err := gamecatalog.ValidateVersion(version); err != nil {
		return Instance{}, jobs.Record{}, invalidErr(err)
	}
	return s.queue(ctx, id, by, StateUpdating, JobUpdate, func(inst Instance) (any, error) {
		if !inst.Operable() {
			return nil, fmt.Errorf("%w: instance is %s", ErrState, inst.State)
		}
		return UpdatePayload{InstanceID: inst.ID, GameVersion: version, Validate: validate}, nil
	}, audit)
}

// QueueDelete queues JobUninstall (state uninstalling). confirmName must
// equal the instance name. Instances with a running install/update are
// refused until the job ended.
func (s *Service) QueueDelete(ctx context.Context, id uuid.UUID, confirmName string, removeData bool, by Actor, audit func(tx pgx.Tx, inst Instance, job jobs.Record) error) (Instance, jobs.Record, error) {
	return s.queue(ctx, id, by, StateUninstalling, JobUninstall, func(inst Instance) (any, error) {
		if confirmName != inst.Name {
			return nil, fmt.Errorf("%w: confirm_name does not match the instance name", ErrInvalid)
		}
		switch inst.State {
		case StateInstalling, StateUpdating, StateUninstalling:
			if !s.jobFinished(ctx, inst) {
				return nil, fmt.Errorf("%w: a job is running for this instance (%s)", ErrState, inst.State)
			}
		}
		return UninstallPayload{InstanceID: inst.ID, RemoveData: removeData}, nil
	}, audit)
}

func (s *Service) queue(ctx context.Context, id uuid.UUID, by Actor, state, kind string, payload func(Instance) (any, error), audit func(tx pgx.Tx, inst Instance, job jobs.Record) error) (Instance, jobs.Record, error) {
	s.recoverStale(ctx)
	var inst Instance
	var job jobs.Record
	err := pgx.BeginFunc(ctx, s.o.DB, func(tx pgx.Tx) error {
		q := s.q.WithTx(tx)
		row, err := q.GetGameserverInstanceForUpdate(ctx, id)
		if err != nil {
			return mapDBErr(err)
		}
		cur, err := decodeInstance(row)
		if err != nil {
			return err
		}
		p, err := payload(cur)
		if err != nil {
			inst = cur
			return err
		}
		jobID, err := uuid.NewV7()
		if err != nil {
			return err
		}
		job, err = s.o.Jobs.Enqueue(ctx, tx, kind, p, jobs.EnqueueOptions{
			ID: jobID, TargetKind: "gameserver", TargetID: id.String(), CreatedBy: stripNUL(by.Name), CreatedByID: by.UserID,
			DedupeKey: "gameservers:" + id.String(),
		})
		var dup *jobs.DuplicateError
		if errors.As(err, &dup) {
			return fmt.Errorf("%w: a job is already queued for this instance", ErrState)
		}
		if err != nil {
			return err
		}
		row, err = q.SetGameserverInstanceState(ctx, sqlc.SetGameserverInstanceStateParams{
			ID: id, State: state, Error: "", JobID: uuid.NullUUID{UUID: job.ID, Valid: true},
		})
		if err != nil {
			return err
		}
		if inst, err = decodeInstance(row); err != nil {
			return err
		}
		if audit != nil {
			return audit(tx, inst, job)
		}
		return nil
	})
	return inst, job, err
}

// QueueUpdateCheck queues JobUpdateCheck for one server (or all). When a
// check with the same scope is already queued or running, that job is
// returned instead of a new one; audit is called in both cases (existing
// reports which) so every request leaves an audit entry.
func (s *Service) QueueUpdateCheck(ctx context.Context, serverID uuid.UUID, by Actor, audit func(tx pgx.Tx, job jobs.Record, existing bool) error) (jobs.Record, error) {
	p := UpdateCheckPayload{}
	dedupe := "gameservers.update_check"
	if serverID != uuid.Nil {
		p.ServerID = &serverID
		dedupe += ":" + serverID.String()
	}
	var job jobs.Record
	err := pgx.BeginFunc(ctx, s.o.DB, func(tx pgx.Tx) error {
		var err error
		job, err = s.o.Jobs.Enqueue(ctx, tx, JobUpdateCheck, p, jobs.EnqueueOptions{
			TargetKind: "gameservers", TargetID: serverID.String(), CreatedBy: stripNUL(by.Name), CreatedByID: by.UserID, DedupeKey: dedupe,
		})
		existing := false
		var dup *jobs.DuplicateError
		if errors.As(err, &dup) {
			existing = true
			if job.ID != dup.ExistingID {
				if job, err = s.o.JobGet.Get(ctx, dup.ExistingID); err != nil {
					return err
				}
			}
			err = nil
		}
		if err != nil {
			return err
		}
		if audit != nil {
			return audit(tx, job, existing)
		}
		return nil
	})
	return job, err
}
