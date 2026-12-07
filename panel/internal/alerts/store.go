package alerts

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
)

// EvalStore is the data the evaluator reads and writes (implemented by
// *sqlc.Queries).
type EvalStore interface {
	ListAlertRules(ctx context.Context) ([]sqlc.AlertRule, error)
	ListAlertRuleChannels(ctx context.Context) ([]sqlc.AlertRuleChannel, error)
	ListAlertServers(ctx context.Context) ([]sqlc.ListAlertServersRow, error)
	ListServerLabels(ctx context.Context) ([]sqlc.ServerLabel, error)
	ListAlertClusterMembers(ctx context.Context) ([]sqlc.ListAlertClusterMembersRow, error)
	AlertLatestMetrics(ctx context.Context, since time.Time) ([]sqlc.AlertLatestMetricsRow, error)
	AlertLatestDiskUsage(ctx context.Context, since time.Time) ([]sqlc.AlertLatestDiskUsageRow, error)
	ListActiveAlertSilences(ctx context.Context, now time.Time) ([]sqlc.AlertSilence, error)
	ListOpenAlerts(ctx context.Context) ([]sqlc.Alert, error)
	InsertAlert(ctx context.Context, arg sqlc.InsertAlertParams) (sqlc.Alert, error)
	UpdateAlert(ctx context.Context, arg sqlc.UpdateAlertParams) (sqlc.Alert, error)
	DeletePendingAlert(ctx context.Context, id uuid.UUID) (int64, error)
	DeleteResolvedAlertsBefore(ctx context.Context, before *time.Time) (int64, error)
	DeleteAlertSilencesEndedBefore(ctx context.Context, before time.Time) (int64, error)
}

var _ EvalStore = (*sqlc.Queries)(nil)

// MaintenanceSource reports servers in a maintenance window: server id ->
// end of the window. Only entries in the future matter.
type MaintenanceSource interface {
	MaintenanceUntil(ctx context.Context) (map[uuid.UUID]time.Time, error)
}

// PlannedRebootSource reports servers with a planned reboot in progress:
// server id -> end of the server_offline suppression (implemented by
// *updates.PlannedReboots).
type PlannedRebootSource interface {
	PlannedReboots() map[uuid.UUID]time.Time
}

// NoMaintenance is a MaintenanceSource without maintenance windows.
type NoMaintenance struct{}

// MaintenanceUntil implements MaintenanceSource.
func (NoMaintenance) MaintenanceUntil(context.Context) (map[uuid.UUID]time.Time, error) {
	return nil, nil
}

// PGMaintenance reads servers.maintenance_until if that column exists (it is
// added by the maintenance milestone). Until then it reports nothing; the
// column check is repeated at most every recheck interval.
type PGMaintenance struct {
	pool    *pgxpool.Pool
	recheck time.Duration

	mu        sync.Mutex
	exists    bool
	checkedAt time.Time
}

// NewPGMaintenance returns the source.
func NewPGMaintenance(pool *pgxpool.Pool) *PGMaintenance {
	return &PGMaintenance{pool: pool, recheck: 5 * time.Minute}
}

// MaintenanceUntil implements MaintenanceSource.
func (m *PGMaintenance) MaintenanceUntil(ctx context.Context) (map[uuid.UUID]time.Time, error) {
	m.mu.Lock()
	exists, due := m.exists, !m.exists && time.Since(m.checkedAt) >= m.recheck
	m.mu.Unlock()
	if due {
		var ok bool
		err := m.pool.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1 FROM information_schema.columns
			WHERE table_schema = current_schema() AND table_name = 'servers' AND column_name = 'maintenance_until')`).Scan(&ok)
		if err != nil {
			return nil, fmt.Errorf("check maintenance column: %w", err)
		}
		m.mu.Lock()
		m.exists, m.checkedAt = ok, time.Now()
		m.mu.Unlock()
		exists = ok
	}
	if !exists {
		return nil, nil
	}
	rows, err := m.pool.Query(ctx, `SELECT id, maintenance_until FROM servers WHERE maintenance_until > now()`)
	if err != nil {
		return nil, fmt.Errorf("read maintenance windows: %w", err)
	}
	defer rows.Close()
	out := map[uuid.UUID]time.Time{}
	for rows.Next() {
		var id uuid.UUID
		var until time.Time
		if err := rows.Scan(&id, &until); err != nil {
			return nil, err
		}
		out[id] = until
	}
	return out, rows.Err()
}

// Sealer encrypts channel secrets (implemented by *crypto.Sealer).
type Sealer interface {
	Seal(plaintext, aad []byte) ([]byte, error)
	Open(sealed, aad []byte) ([]byte, error)
}

// secretAAD binds a sealed channel secret to its row.
func secretAAD(id uuid.UUID) []byte { return []byte("alert_channels:secret_enc:" + id.String()) }

// DBChannels loads channels with decrypted secrets for delivery.
type DBChannels struct {
	q      *sqlc.Queries
	sealer Sealer
}

// NewDBChannels returns the ChannelLoader backed by the database.
func NewDBChannels(q *sqlc.Queries, sealer Sealer) *DBChannels {
	return &DBChannels{q: q, sealer: sealer}
}

// LoadChannel implements ChannelLoader.
func (d *DBChannels) LoadChannel(ctx context.Context, id uuid.UUID) (Channel, error) {
	row, err := d.q.GetAlertChannel(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Channel{}, ErrChannelNotFound
	}
	if err != nil {
		return Channel{}, err
	}
	ch, err := channelFromRow(row)
	if err != nil {
		return Channel{}, err
	}
	if len(row.SecretEnc) > 0 {
		pt, err := d.sealer.Open(row.SecretEnc, secretAAD(id))
		if err != nil {
			return Channel{}, fmt.Errorf("decrypt channel secret: %w", err)
		}
		ch.Secret = string(pt)
	}
	return ch, nil
}

// Auditor writes audit entries (implemented by *audit.Logger).
type Auditor interface {
	Write(ctx context.Context, e audit.Entry) error
	WriteTx(ctx context.Context, tx pgx.Tx, e audit.Entry) error
}

var _ Auditor = (*audit.Logger)(nil)
