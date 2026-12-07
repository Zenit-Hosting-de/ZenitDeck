package gateway

import (
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/migrations"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/pki"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/telemetry"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

func startDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test (docker) skipped in -short mode")
	}
	testcontainers.SkipIfProviderIsNotHealthy(t)
	ctx := context.Background()
	ctr, err := postgres.Run(ctx, "postgres:16-alpine",
		postgres.WithDatabase("zenitdeck"), postgres.WithUsername("zenitdeck"), postgres.WithPassword("zenitdeck"),
		postgres.BasicWaitStrategies())
	testcontainers.CleanupContainer(t, ctr)
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	dsn, err := ctr.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	p, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Up(ctx); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	return pool
}

// TestRenewCertificateDB runs renewal requests against a real database:
// rejected requests store nothing and send nothing, an accepted one stores
// the certificate together with an agent.cert_renew audit entry.
func TestRenewCertificateDB(t *testing.T) {
	pool := startDB(t)
	ctx := context.Background()
	q := sqlc.New(pool)
	caData, err := pki.Generate()
	if err != nil {
		t.Fatal(err)
	}
	ca, err := pki.Load(caData)
	if err != nil {
		t.Fatal(err)
	}
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	const validity = 90 * 24 * time.Hour

	tests := []struct {
		name string
		// age of the connected certificate
		certAge time.Duration
		// age of the newest agent_certs row of the agent
		lastIssuedAge time.Duration
		otherKey      bool
		wantResult    string
	}{
		{"not due", 24 * time.Hour, 24 * time.Hour, false, telemetry.RenewalNotDue},
		{"different key", 70 * 24 * time.Hour, 70 * 24 * time.Hour, true, telemetry.RenewalKeyMismatch},
		{"too frequent", 70 * 24 * time.Hour, 10 * time.Minute, false, telemetry.RenewalTooFrequent},
		{"valid", 70 * 24 * time.Hour, 70 * 24 * time.Hour, false, telemetry.RenewalIssued},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := New(pool, ca, nil, quiet, Options{
				CertValidity: validity, Audit: audit.New(pool, quiet), Telemetry: telemetry.New(),
				RenewalFraction: 2.0 / 3.0, RenewalSlack: time.Hour, RenewalMinInterval: time.Hour,
			})
			agentID := uuid.New()
			if _, err := q.CreateServer(ctx, sqlc.CreateServerParams{ID: agentID, Name: "srv-" + agentID.String()[:8], Inventory: []byte("{}")}); err != nil {
				t.Fatal(err)
			}
			key := newKey(t)
			now := time.Now()
			cert := &x509.Certificate{NotBefore: now.Add(-tt.certAge), NotAfter: now.Add(-tt.certAge).Add(validity), PublicKey: key.Public()}
			serial := "old-" + agentID.String()
			if err := q.InsertAgentCert(ctx, sqlc.InsertAgentCertParams{Serial: serial, AgentID: agentID, AgentKind: pki.KindNode, NotAfter: cert.NotAfter}); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, "UPDATE agent_certs SET created_at = $2 WHERE serial = $1", serial, now.Add(-tt.lastIssuedAge)); err != nil {
				t.Fatal(err)
			}
			c, cancel := g.testConn(agentID, cert)
			defer cancel(nil)
			c.serial = serial

			csrKey := key
			if tt.otherKey {
				csrKey = newKey(t)
			}
			g.handle(ctx, quiet, c, &agentv1.AgentMessage{Msg: &agentv1.AgentMessage_CertificateRequest{
				CertificateRequest: &agentv1.CertificateRequest{CsrPem: csrPEM(t, csrKey)},
			}})

			if got := testutil.ToFloat64(g.tm.AgentCertRenewals.WithLabelValues(tt.wantResult)); got != 1 {
				t.Fatalf("renewals{result=%s} = %v, want 1", tt.wantResult, got)
			}
			var certs int
			if err := pool.QueryRow(ctx, "SELECT count(*) FROM agent_certs WHERE agent_id = $1", agentID).Scan(&certs); err != nil {
				t.Fatal(err)
			}
			rows, err := pool.Query(ctx, "SELECT details FROM audit_log WHERE action = 'agent.cert_renew' AND target_id = $1", agentID.String())
			if err != nil {
				t.Fatal(err)
			}
			var audits []map[string]string
			for rows.Next() {
				var raw []byte
				if err := rows.Scan(&raw); err != nil {
					t.Fatal(err)
				}
				var d map[string]string
				if err := json.Unmarshal(raw, &d); err != nil {
					t.Fatal(err)
				}
				audits = append(audits, d)
			}
			rows.Close()

			if tt.wantResult != telemetry.RenewalIssued {
				if certs != 1 || len(audits) != 0 || len(c.send) != 0 {
					t.Fatalf("rejected renewal left traces: certs=%d audits=%d queued=%d", certs, len(audits), len(c.send))
				}
				return
			}
			if certs != 2 || len(audits) != 1 || len(c.send) != 1 {
				t.Fatalf("certs=%d audits=%d queued=%d, want 2/1/1", certs, len(audits), len(c.send))
			}
			renewal := (<-c.send).GetCertificateRenewal()
			certs2, err := x509.ParseCertificate(mustPEM(t, renewal.GetCertificatePem()))
			if err != nil {
				t.Fatal(err)
			}
			if !certs2.PublicKey.(ed25519.PublicKey).Equal(key.Public()) || certs2.Subject.CommonName != agentID.String() {
				t.Fatal("renewed certificate does not keep the key or the agent id")
			}
			a := audits[0]
			if a["old_serial"] != serial || a["new_serial"] != pki.SerialString(certs2.SerialNumber) || a["old_not_after"] == "" || a["new_not_after"] == "" {
				t.Fatalf("audit details %v", a)
			}
			// A second request right away is too frequent.
			g.handle(ctx, quiet, c, &agentv1.AgentMessage{Msg: &agentv1.AgentMessage_CertificateRequest{
				CertificateRequest: &agentv1.CertificateRequest{CsrPem: csrPEM(t, key)},
			}})
			if got := testutil.ToFloat64(g.tm.AgentCertRenewals.WithLabelValues(telemetry.RenewalTooFrequent)); got != 1 {
				t.Fatalf("second renewal not rejected as too frequent (%v)", got)
			}
		})
	}
}

func mustPEM(t *testing.T, b []byte) []byte {
	t.Helper()
	block, _ := pem.Decode(b)
	if block == nil {
		t.Fatal("no PEM block")
	}
	return block.Bytes
}
