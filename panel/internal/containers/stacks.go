package containers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/crypto"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
)

// Library errors.
var (
	ErrNotFound = errors.New("not found")
	// ErrConflict: name taken, version mismatch or deploy already running.
	ErrConflict = errors.New("conflict")
	// ErrPrivileged: the stack uses privileged features and the request did
	// not set allow_privileged.
	ErrPrivileged = errors.New("stack uses privileged features")
)

// Job kinds registered by RegisterJobs.
const (
	JobComposeDeploy    = "containers.compose_deploy"
	JobImageUpdateCheck = "containers.image_update_check"
)

// DB is the database handle of the library (*pgxpool.Pool).
type DB interface {
	sqlc.DBTX
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Enqueuer enqueues jobs (*jobs.Engine).
type Enqueuer interface {
	Enqueue(ctx context.Context, db sqlc.DBTX, kind string, payload any, o jobs.EnqueueOptions) (jobs.Record, error)
}

var _ Enqueuer = (*jobs.Engine)(nil)

// Actor is the user behind a change.
type Actor struct {
	Name   string
	UserID uuid.UUID
}

func (a Actor) nullID() uuid.NullUUID {
	return uuid.NullUUID{UUID: a.UserID, Valid: a.UserID != uuid.Nil}
}

// Stack is a stored stack plus the analysis of its compose file.
type Stack struct {
	sqlc.ComposeStack
	Reasons []string
}

// Hooks let the caller (the API) authorize and audit within the library's
// transaction.
type Hooks struct {
	// Authorize is called after validation and analysis, before anything is
	// written (e.g. to require a fresh second factor for privileged stacks).
	Authorize func(a Analysis) error
	// Audit is called inside the transaction after the write.
	Audit func(tx pgx.Tx, st Stack) error
	// Deployments (Deploy only) receives the queued deployments right
	// before Audit is called.
	Deployments func(d []Deployment)
}

// StackInput creates or updates a stack.
type StackInput struct {
	Name            string // create only
	Description     string
	ComposeYAML     string
	Env             map[string]string // set (create: complete environment)
	RemoveEnvKeys   []string          // update only
	Targets         []uuid.UUID
	AllowPrivileged bool
	// ExpectedVersion guards updates (0 = no check).
	ExpectedVersion int32
}

// Library stores compose stacks and deploys them through the job engine.
type Library struct {
	db     DB
	q      *sqlc.Queries
	sealer *crypto.Sealer
	cfg    Config
	jobs   Enqueuer
	now    func() time.Time
}

// NewLibrary returns a library.
func NewLibrary(db DB, sealer *crypto.Sealer, je Enqueuer, cfg Config) (*Library, error) {
	if db == nil || sealer == nil || je == nil {
		return nil, errors.New("containers: db, sealer and job engine are required")
	}
	return &Library{db: db, q: sqlc.New(db), sealer: sealer, cfg: cfg, jobs: je, now: time.Now}, nil
}

// EnvAAD is the associated data of a stack's sealed environment.
func EnvAAD(id uuid.UUID) []byte { return []byte("compose_stacks:env_enc:" + id.String()) }

// SealEnv encrypts the environment of stack id (nil for an empty one).
func SealEnv(s *crypto.Sealer, id uuid.UUID, env map[string]string) ([]byte, error) {
	if len(env) == 0 {
		return nil, nil
	}
	b, err := json.Marshal(env)
	if err != nil {
		return nil, err
	}
	return s.Seal(b, EnvAAD(id))
}

// OpenEnv decrypts a sealed environment.
func OpenEnv(s *crypto.Sealer, id uuid.UUID, sealed []byte) (map[string]string, error) {
	if len(sealed) == 0 {
		return map[string]string{}, nil
	}
	b, err := s.Open(sealed, EnvAAD(id))
	if err != nil {
		return nil, fmt.Errorf("open stack environment: %w", err)
	}
	env := map[string]string{}
	if err := json.Unmarshal(b, &env); err != nil {
		return nil, fmt.Errorf("decode stack environment: %w", err)
	}
	return env, nil
}

func envKeys(env map[string]string) []string {
	keys := slices.Sorted(maps.Keys(env))
	if keys == nil {
		keys = []string{} // NOT NULL column
	}
	return keys
}

func (l *Library) stack(row sqlc.ComposeStack) Stack {
	st := Stack{ComposeStack: row}
	if a, err := AnalyzeCompose(row.ComposeYaml, l.cfg); err == nil {
		st.Reasons = a.Reasons
	}
	return st
}

func (l *Library) prepare(in *StackInput, env map[string]string, h Hooks) (Analysis, error) {
	if err := ValidateDescription(in.Description); err != nil {
		return Analysis{}, err
	}
	a, err := AnalyzeCompose(in.ComposeYAML, l.cfg)
	if err != nil {
		return Analysis{}, err
	}
	if err := ValidateEnv(env, l.cfg.MaxEnvVars, l.cfg.MaxEnvValueBytes); err != nil {
		return Analysis{}, err
	}
	in.Targets = dedupe(in.Targets)
	if len(in.Targets) > l.cfg.MaxTargetServers {
		return Analysis{}, invalidf("at most %d target servers are allowed", l.cfg.MaxTargetServers)
	}
	if a.Privileged && !in.AllowPrivileged {
		return a, fmt.Errorf("%w: %v (set allow_privileged to override)", ErrPrivileged, a.Reasons)
	}
	if h.Authorize != nil {
		if err := h.Authorize(a); err != nil {
			return a, err
		}
	}
	return a, nil
}

func dedupe(ids []uuid.UUID) []uuid.UUID {
	out := make([]uuid.UUID, 0, len(ids))
	for _, id := range ids {
		if id != uuid.Nil && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out
}

// checkServers verifies that all servers exist.
func checkServers(ctx context.Context, db sqlc.DBTX, ids []uuid.UUID) error {
	if len(ids) == 0 {
		return nil
	}
	var n int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM servers WHERE id = ANY($1)`, ids).Scan(&n); err != nil {
		return err
	}
	if n != len(ids) {
		return fmt.Errorf("%w: server", ErrNotFound)
	}
	return nil
}

func mapDBErr(err error) error {
	var pe *pgconn.PgError
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return fmt.Errorf("%w: stack", ErrNotFound)
	case errors.As(err, &pe) && pe.Code == "23505":
		return fmt.Errorf("%w: a stack with this name exists", ErrConflict)
	}
	return err
}

// Create stores a new stack.
func (l *Library) Create(ctx context.Context, in StackInput, by Actor, h Hooks) (Stack, error) {
	if err := ValidateProjectName(in.Name); err != nil {
		return Stack{}, err
	}
	env := in.Env
	if env == nil {
		env = map[string]string{}
	}
	a, err := l.prepare(&in, env, h)
	if err != nil {
		return Stack{}, err
	}
	id, err := uuid.NewV7()
	if err != nil {
		return Stack{}, err
	}
	sealed, err := SealEnv(l.sealer, id, env)
	if err != nil {
		return Stack{}, err
	}
	var out Stack
	err = pgx.BeginFunc(ctx, l.db, func(tx pgx.Tx) error {
		if err := checkServers(ctx, tx, in.Targets); err != nil {
			return err
		}
		row, err := l.q.WithTx(tx).InsertComposeStack(ctx, sqlc.InsertComposeStackParams{
			ID: id, Name: in.Name, Description: in.Description, ComposeYaml: in.ComposeYAML, EnvEnc: sealed,
			EnvKeys: envKeys(env), TargetServerIds: in.Targets, Privileged: a.Privileged, CreatedBy: stripNUL(by.Name),
		})
		if err != nil {
			return mapDBErr(err)
		}
		out = Stack{ComposeStack: row, Reasons: a.Reasons}
		if h.Audit != nil {
			return h.Audit(tx, out)
		}
		return nil
	})
	return out, err
}

// Update replaces a stack definition (env keys merged, see StackInput).
func (l *Library) Update(ctx context.Context, id uuid.UUID, in StackInput, by Actor, h Hooks) (Stack, error) {
	for _, k := range in.RemoveEnvKeys {
		if err := ValidateEnvKey(k); err != nil {
			return Stack{}, err
		}
	}
	var out Stack
	err := pgx.BeginFunc(ctx, l.db, func(tx pgx.Tx) error {
		q := l.q.WithTx(tx)
		cur, err := q.GetComposeStackForUpdate(ctx, id)
		if err != nil {
			return mapDBErr(err)
		}
		if in.ExpectedVersion != 0 && cur.Version != in.ExpectedVersion {
			return fmt.Errorf("%w: the stack was changed (version %d, expected %d)", ErrConflict, cur.Version, in.ExpectedVersion)
		}
		env, err := OpenEnv(l.sealer, id, cur.EnvEnc)
		if err != nil {
			return err
		}
		for _, k := range in.RemoveEnvKeys {
			delete(env, k)
		}
		maps.Copy(env, in.Env)
		a, err := l.prepare(&in, env, h)
		if err != nil {
			return err
		}
		if err := checkServers(ctx, tx, in.Targets); err != nil {
			return err
		}
		sealed, err := SealEnv(l.sealer, id, env)
		if err != nil {
			return err
		}
		row, err := q.UpdateComposeStack(ctx, sqlc.UpdateComposeStackParams{
			Description: in.Description, ComposeYaml: in.ComposeYAML, EnvEnc: sealed, EnvKeys: envKeys(env),
			TargetServerIds: in.Targets, Privileged: a.Privileged, UpdatedBy: stripNUL(by.Name), ID: id, ExpectedVersion: cur.Version,
		})
		if err != nil {
			return mapDBErr(err)
		}
		out = Stack{ComposeStack: row, Reasons: a.Reasons}
		if h.Audit != nil {
			return h.Audit(tx, out)
		}
		return nil
	})
	return out, err
}

// Get returns a stack.
func (l *Library) Get(ctx context.Context, id uuid.UUID) (Stack, error) {
	row, err := l.q.GetComposeStack(ctx, id)
	if err != nil {
		return Stack{}, mapDBErr(err)
	}
	return l.stack(row), nil
}

// List returns all stacks ordered by name.
func (l *Library) List(ctx context.Context) ([]Stack, error) {
	rows, err := l.q.ListComposeStacks(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Stack, len(rows))
	for i, r := range rows {
		out[i] = l.stack(r)
	}
	return out, nil
}

// Delete removes a stack; confirmName must equal its name.
func (l *Library) Delete(ctx context.Context, id uuid.UUID, confirmName string, h Hooks) (Stack, error) {
	var out Stack
	err := pgx.BeginFunc(ctx, l.db, func(tx pgx.Tx) error {
		q := l.q.WithTx(tx)
		cur, err := q.GetComposeStackForUpdate(ctx, id)
		if err != nil {
			return mapDBErr(err)
		}
		if confirmName != cur.Name {
			return invalidf("confirm_name must equal the stack name")
		}
		row, err := q.DeleteComposeStack(ctx, id)
		if err != nil {
			return mapDBErr(err)
		}
		out = l.stack(row)
		if h.Audit != nil {
			return h.Audit(tx, out)
		}
		return nil
	})
	return out, err
}

// Deployments lists deployments (filters optional).
func (l *Library) Deployments(ctx context.Context, stackID, serverID uuid.UUID) ([]sqlc.ListComposeDeploymentsRow, error) {
	return l.q.ListComposeDeployments(ctx, sqlc.ListComposeDeploymentsParams{
		StackID:  uuid.NullUUID{UUID: stackID, Valid: stackID != uuid.Nil},
		ServerID: uuid.NullUUID{UUID: serverID, Valid: serverID != uuid.Nil},
	})
}

// DeployInput requests a deploy.
type DeployInput struct {
	StackID         uuid.UUID
	Servers         []uuid.UUID // empty = the stack's targets
	Pull            bool
	AllowPrivileged bool
}

// DeployPayload is the payload of JobComposeDeploy.
type DeployPayload struct {
	StackID  uuid.UUID `json:"stack_id"`
	ServerID uuid.UUID `json:"server_id"`
	Version  int32     `json:"version"`
	Pull     bool      `json:"pull"`
}

// Deployment is a deploy request result.
type Deployment struct {
	sqlc.ComposeDeployment
	JobID uuid.UUID
}

// Deploy queues one JobComposeDeploy per server (atomically with the
// deployment rows and the audit entry).
func (l *Library) Deploy(ctx context.Context, in DeployInput, by Actor, h Hooks) (Stack, []Deployment, error) {
	var st Stack
	var out []Deployment
	err := pgx.BeginFunc(ctx, l.db, func(tx pgx.Tx) error {
		q := l.q.WithTx(tx)
		row, err := q.GetComposeStackForUpdate(ctx, in.StackID)
		if err != nil {
			return mapDBErr(err)
		}
		st = l.stack(row)
		if row.Privileged && !in.AllowPrivileged {
			return fmt.Errorf("%w: %v (set allow_privileged to override)", ErrPrivileged, st.Reasons)
		}
		if h.Authorize != nil {
			if err := h.Authorize(Analysis{Privileged: row.Privileged, Reasons: st.Reasons}); err != nil {
				return err
			}
		}
		servers := dedupe(in.Servers)
		if len(servers) == 0 {
			servers = row.TargetServerIds
		}
		if len(servers) == 0 {
			return invalidf("the stack has no target servers")
		}
		if len(servers) > l.cfg.MaxTargetServers {
			return invalidf("at most %d servers per deploy", l.cfg.MaxTargetServers)
		}
		if err := checkServers(ctx, tx, servers); err != nil {
			return err
		}
		for _, sid := range servers {
			jobID, err := uuid.NewV7()
			if err != nil {
				return err
			}
			_, err = l.jobs.Enqueue(ctx, tx, JobComposeDeploy, DeployPayload{StackID: row.ID, ServerID: sid, Version: row.Version, Pull: in.Pull},
				jobs.EnqueueOptions{ID: jobID, DedupeKey: "compose:" + row.ID.String() + ":" + sid.String(),
					CreatedBy: by.Name, CreatedByID: by.UserID, TargetKind: "server", TargetID: sid.String()})
			var dup *jobs.DuplicateError
			if errors.As(err, &dup) {
				return fmt.Errorf("%w: a deploy of this stack to server %s is already running", ErrConflict, sid)
			}
			if err != nil {
				return err
			}
			depID, err := uuid.NewV7()
			if err != nil {
				return err
			}
			d, err := q.UpsertComposeDeploymentPending(ctx, sqlc.UpsertComposeDeploymentPendingParams{
				ID: depID, StackID: row.ID, ServerID: sid, StackVersion: row.Version,
				JobID: uuid.NullUUID{UUID: jobID, Valid: true}, DeployedBy: stripNUL(by.Name), DeployedByUserID: by.nullID(),
			})
			if err != nil {
				return err
			}
			out = append(out, Deployment{ComposeDeployment: d, JobID: jobID})
		}
		if h.Deployments != nil {
			h.Deployments(out)
		}
		if h.Audit != nil {
			return h.Audit(tx, st)
		}
		return nil
	})
	return st, out, err
}

// SetState records a deployment state (ignored when the row is gone).
func (l *Library) SetState(ctx context.Context, stackID, serverID uuid.UUID, state, errMsg string) (sqlc.ComposeDeployment, error) {
	d, err := l.q.SetComposeDeploymentState(ctx, sqlc.SetComposeDeploymentStateParams{
		State: state, Error: truncate(errMsg, 2000), StackID: stackID, ServerID: serverID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return sqlc.ComposeDeployment{}, nil
	}
	return d, err
}

// Environment returns the decrypted environment of a stack (for deploys
// only; never return it to users).
func (l *Library) Environment(st Stack) (map[string]string, error) {
	return OpenEnv(l.sealer, st.ID, st.EnvEnc)
}
