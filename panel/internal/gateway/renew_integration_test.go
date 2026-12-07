package gateway

import (
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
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
			// A second request right away is dropped by the per-connection
			// limit (agent.cert_request_min_interval) ...
			again := &agentv1.AgentMessage{Msg: &agentv1.AgentMessage_CertificateRequest{
				CertificateRequest: &agentv1.CertificateRequest{CsrPem: csrPEM(t, key)},
			}}
			g.handle(ctx, quiet, c, again)
			if got := testutil.ToFloat64(g.tm.AgentMessagesDropped.WithLabelValues(telemetry.DropCertificateRequest)); got != 1 {
				t.Fatalf("second request not dropped (%v)", got)
			}
			// ... and, past that limit (e.g. on a new connection), rejected as
			// too frequent by the renewal policy.
			c.certRequestGate = minInterval{}
			g.handle(ctx, quiet, c, again)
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

// TestRetirePredecessorsDB checks that connecting with a certificate revokes
// the agent's older certificates (with an agent.cert_retire audit entry), and
// that connecting with an older certificate revokes nothing.
func TestRetirePredecessorsDB(t *testing.T) {
	pool := startDB(t)
	ctx := context.Background()
	q := sqlc.New(pool)
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	g := New(pool, nil, nil, quiet, Options{Audit: audit.New(pool, quiet), Telemetry: telemetry.New()})
	now := time.Now()

	tests := []struct {
		name string
		// ages of the agent's certificates (index = cert number); revoked
		// marks certificates that are already revoked.
		ages    []time.Duration
		revoked []bool
		// connecting is the index of the certificate the agent connects with.
		connecting  int
		wantRevoked []bool
	}{
		{"single certificate", []time.Duration{time.Hour}, []bool{false}, 0, []bool{false}},
		{"renewed certificate retires the old one", []time.Duration{60 * 24 * time.Hour, time.Hour}, []bool{false, false}, 1, []bool{true, false}},
		{"older certificate retires nothing", []time.Duration{60 * 24 * time.Hour, time.Hour}, []bool{false, false}, 0, []bool{false, false}},
		{"all predecessors", []time.Duration{120 * 24 * time.Hour, 60 * 24 * time.Hour, time.Hour}, []bool{false, false, false}, 2, []bool{true, true, false}},
		{"middle certificate keeps the newer one", []time.Duration{120 * 24 * time.Hour, 60 * 24 * time.Hour, time.Hour}, []bool{false, false, false}, 1, []bool{true, false, false}},
		{"already revoked stays revoked", []time.Duration{60 * 24 * time.Hour, time.Hour}, []bool{true, false}, 1, []bool{true, false}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			agentID := uuid.New()
			if _, err := q.CreateServer(ctx, sqlc.CreateServerParams{ID: agentID, Name: "srv-" + agentID.String()[:8], Inventory: []byte("{}")}); err != nil {
				t.Fatal(err)
			}
			// Another agent's certificates are never touched.
			otherID := uuid.New()
			if err := q.InsertAgentCert(ctx, sqlc.InsertAgentCertParams{Serial: "other-" + otherID.String(), AgentID: otherID, AgentKind: pki.KindNode, NotAfter: now.Add(time.Hour)}); err != nil {
				t.Fatal(err)
			}
			serials := make([]string, len(tt.ages))
			for i, age := range tt.ages {
				serials[i] = fmt.Sprintf("c%d-%s", i, agentID)
				if err := q.InsertAgentCert(ctx, sqlc.InsertAgentCertParams{Serial: serials[i], AgentID: agentID, AgentKind: pki.KindNode, NotAfter: now.Add(90*24*time.Hour - age)}); err != nil {
					t.Fatal(err)
				}
				if _, err := pool.Exec(ctx, "UPDATE agent_certs SET created_at = $2, revoked_at = CASE WHEN $3 THEN now() END WHERE serial = $1",
					serials[i], now.Add(-age), tt.revoked[i]); err != nil {
					t.Fatal(err)
				}
			}
			g.retirePredecessors(ctx, quiet, agentID, serials[tt.connecting])

			newlyRevoked := 0
			for i, serial := range serials {
				rec, err := q.GetAgentCert(ctx, serial)
				if err != nil {
					t.Fatal(err)
				}
				if (rec.RevokedAt != nil) != tt.wantRevoked[i] {
					t.Errorf("certificate %d revoked = %v, want %v", i, rec.RevokedAt != nil, tt.wantRevoked[i])
				}
				if tt.wantRevoked[i] && !tt.revoked[i] {
					newlyRevoked++
				}
			}
			if rec, err := q.GetAgentCert(ctx, "other-"+otherID.String()); err != nil || rec.RevokedAt != nil {
				t.Fatalf("other agent's certificate: %+v %v", rec, err)
			}
			var audits int
			var details []byte
			err := pool.QueryRow(ctx, "SELECT count(*), COALESCE(max(details::text), '') FROM audit_log WHERE action = 'agent.cert_retire' AND target_id = $1",
				agentID.String()).Scan(&audits, &details)
			if err != nil {
				t.Fatal(err)
			}
			if want := map[bool]int{true: 1, false: 0}[newlyRevoked > 0]; audits != want {
				t.Fatalf("%d audit entries, want %d", audits, want)
			}
			if newlyRevoked > 0 {
				var d struct {
					CertSerial     string   `json:"cert_serial"`
					RetiredSerials []string `json:"retired_serials"`
				}
				if err := json.Unmarshal(details, &d); err != nil {
					t.Fatal(err)
				}
				if d.CertSerial != serials[tt.connecting] || len(d.RetiredSerials) != newlyRevoked {
					t.Fatalf("audit details %s", details)
				}
			}
		})
	}
}
