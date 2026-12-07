package enroll

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/migrations"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/keystore"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/pki"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/telemetry"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/web"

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

func testCSR(t *testing.T) []byte {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})
}

// auditCount counts agent.register entries of an IP by result and error.
func auditCount(t *testing.T, pool *pgxpool.Pool, ip, result, errText string) int {
	t.Helper()
	var n int
	err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM audit_log WHERE action = 'agent.register' AND ip = $1 AND result = $2 AND ($3 = '' OR error = $3)`,
		ip, result, errText).Scan(&n)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// manyInterfaces returns n virtual interfaces.
func manyInterfaces(n int) []*agentv1.NetworkInterface {
	out := make([]*agentv1.NetworkInterface, n)
	for i := range n {
		out[i] = &agentv1.NetworkInterface{
			Name: fmt.Sprintf("veth%06d", i), Mac: "02:42:ac:11:00:02",
			Addresses: []string{fmt.Sprintf("fe80::42:acff:fe11:%x/64", i), fmt.Sprintf("10.%d.%d.1/24", i/256, i%256)},
		}
	}
	return out
}

// checkStoredInventory checks that the stored inventory (as PostgreSQL
// renders it) fits MaxInventoryBytes and accounts for all interfaces.
func checkStoredInventory(t *testing.T, q *sqlc.Queries, id string, interfaces int) {
	t.Helper()
	srv, err := q.GetServer(context.Background(), uuid.MustParse(id))
	if err != nil {
		t.Fatal(err)
	}
	if len(srv.Inventory) > MaxInventoryBytes {
		t.Fatalf("stored inventory has %d bytes", len(srv.Inventory))
	}
	var inv agentv1.Inventory
	if err := protojson.Unmarshal(srv.Inventory, &inv); err != nil {
		t.Fatal(err)
	}
	if got := len(inv.GetInterfaces()) + int(inv.GetInterfacesOmitted()); got != interfaces {
		t.Fatalf("%d interfaces stored + omitted, want %d", got, interfaces)
	}
	if interfaces > 0 && inv.GetInterfacesOmitted() == 0 {
		t.Fatal("no interfaces omitted")
	}
}

// TestRegisterIntegration covers every outcome of Register against a real
// database.
func TestRegisterIntegration(t *testing.T) {
	pool := startDB(t)
	ctx := context.Background()
	q := sqlc.New(pool)
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	caData, err := pki.Generate()
	if err != nil {
		t.Fatal(err)
	}
	ca, err := pki.Load(caData)
	if err != nil {
		t.Fatal(err)
	}
	_, signKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	const burst = 4
	tm := telemetry.New()
	svc := NewService(pool, ca, keystore.NewSigner(signKey), audit.New(pool, quiet), quiet, Options{
		PublicURL: "https://deck.example.org", GatewayEndpoint: "deck.example.org:8443",
		CertValidity: 90 * 24 * time.Hour, DefaultTTL: time.Hour, MaxTTL: 24 * time.Hour,
		RateEvery: time.Hour, RateBurst: burst, RateLimitAuditEvery: time.Hour, Telemetry: tm,
	})
	newToken := func(t *testing.T, name string) string {
		t.Helper()
		tok, err := svc.CreateToken(ctx, q, TokenRequest{Name: name, Labels: map[string]string{"env": "test"}})
		if err != nil {
			t.Fatal(err)
		}
		return tok.Value
	}
	expiredToken := func(t *testing.T) string {
		t.Helper()
		value := TokenPrefix + strings.Repeat("e", 43)
		if _, err := q.CreateEnrollToken(ctx, sqlc.CreateEnrollTokenParams{
			ID: uuid.New(), TokenHash: hashToken(value), Kind: pki.KindNode, Name: "", Labels: []byte("{}"),
			ExpiresAt: time.Now().Add(-time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
		return value
	}
	register := func(ip string, req *agentv1.RegisterRequest) (*connect.Response[agentv1.RegisterResponse], error) {
		return svc.Register(web.WithClientIP(ctx, ip), connect.NewRequest(req))
	}
	request := func(token string) *agentv1.RegisterRequest {
		return &agentv1.RegisterRequest{Token: token, CsrPem: testCSR(t), Kind: agentv1.AgentKind_AGENT_KIND_NODE,
			Inventory: &agentv1.Inventory{Hostname: "Web01.example.org"}}
	}

	tests := []struct {
		name string
		// run performs the registration(s) from ip and returns the last error.
		run        func(t *testing.T, ip string) error
		wantCode   connect.Code // 0 = success
		wantResult string       // telemetry result of the last attempt
		check      func(t *testing.T, ip string)
	}{
		{"valid token", func(t *testing.T, ip string) error {
			res, err := register(ip, request(newToken(t, "")))
			if err == nil {
				id := uuid.MustParse(res.Msg.GetAgentId())
				srv, err := q.GetServer(ctx, id)
				if err != nil || srv.Name != "web01.example.org" {
					t.Fatalf("server row: %+v %v", srv, err)
				}
				cert, _ := pem.Decode(res.Msg.GetCertificatePem())
				parsed, err := x509.ParseCertificate(cert.Bytes)
				if err != nil {
					t.Fatal(err)
				}
				if rec, err := q.GetAgentCert(ctx, pki.SerialString(parsed.SerialNumber)); err != nil || rec.AgentID != id {
					t.Fatalf("cert row: %+v %v", rec, err)
				}
				var n int
				if err := pool.QueryRow(ctx, "SELECT count(*) FROM audit_log WHERE action = 'agent.register' AND result = 'ok' AND target_id = $1",
					id.String()).Scan(&n); err != nil || n != 1 {
					t.Fatalf("audit entries %d %v", n, err)
				}
			}
			return err
		}, 0, telemetry.EnrollOK, nil},
		{"expired token", func(t *testing.T, ip string) error {
			_, err := register(ip, request(expiredToken(t)))
			return err
		}, connect.CodeUnauthenticated, telemetry.EnrollInvalidToken, func(t *testing.T, ip string) {
			if n := auditCount(t, pool, ip, audit.ResultDenied, "invalid or expired token"); n != 1 {
				t.Fatalf("%d denied audit entries, want 1", n)
			}
		}},
		{"reused token", func(t *testing.T, ip string) error {
			tok := newToken(t, "")
			if _, err := register(ip, request(tok)); err != nil {
				t.Fatalf("first use: %v", err)
			}
			_, err := register(ip, request(tok))
			return err
		}, connect.CodeUnauthenticated, telemetry.EnrollInvalidToken, nil},
		{"wrong prefix", func(t *testing.T, ip string) error {
			_, err := register(ip, request("xyz_"+strings.Repeat("a", 43)))
			return err
		}, connect.CodeUnauthenticated, telemetry.EnrollInvalidToken, nil},
		{"token too long", func(t *testing.T, ip string) error {
			_, err := register(ip, request(TokenPrefix+strings.Repeat("a", 125)))
			return err
		}, connect.CodeUnauthenticated, telemetry.EnrollInvalidToken, nil},
		{"malformed CSR keeps the token usable", func(t *testing.T, ip string) error {
			tok := newToken(t, "")
			bad := request(tok)
			bad.CsrPem = []byte("-----BEGIN CERTIFICATE REQUEST-----\nAAAA\n-----END CERTIFICATE REQUEST-----\n")
			_, err := register(ip, bad)
			if connect.CodeOf(err) != connect.CodeInvalidArgument {
				t.Fatalf("malformed CSR: %v, want invalid_argument", err)
			}
			if got := testutil.ToFloat64(tm.EnrollRegistrations.WithLabelValues(telemetry.EnrollInvalidCSR)); got != 1 {
				t.Fatalf("invalid_csr counter %v", got)
			}
			_, err = register(ip, request(tok))
			return err
		}, 0, telemetry.EnrollOK, nil},
		{"cluster kind", func(t *testing.T, ip string) error {
			req := request(newToken(t, ""))
			req.Kind = agentv1.AgentKind_AGENT_KIND_CLUSTER
			_, err := register(ip, req)
			return err
		}, connect.CodeUnimplemented, telemetry.EnrollError, nil},
		{"oversized field is shortened", func(t *testing.T, ip string) error {
			req := request(newToken(t, ""))
			req.Inventory.Kernel = strings.Repeat("k", MaxInventoryBytes)
			res, err := register(ip, req)
			if err == nil {
				checkStoredInventory(t, q, res.Msg.GetAgentId(), 0)
			}
			return err
		}, 0, telemetry.EnrollOK, nil},
		{"2000 interfaces are shortened", func(t *testing.T, ip string) error {
			req := request(newToken(t, ""))
			req.Inventory.Interfaces = manyInterfaces(2000)
			res, err := register(ip, req)
			if err == nil {
				checkStoredInventory(t, q, res.Msg.GetAgentId(), 2000)
			}
			return err
		}, 0, telemetry.EnrollOK, nil},
		{"63 character hostname that exists gets a valid name", func(t *testing.T, ip string) error {
			host := strings.Repeat("h", 63)
			var names []string
			for range 2 {
				req := request(newToken(t, ""))
				req.Inventory.Hostname = host
				res, err := register(ip, req)
				if err != nil {
					return err
				}
				srv, err := q.GetServer(ctx, uuid.MustParse(res.Msg.GetAgentId()))
				if err != nil {
					t.Fatal(err)
				}
				names = append(names, srv.Name)
			}
			if names[0] != host || names[1] != strings.Repeat("h", 61)+"-2" {
				t.Fatalf("names %v", names)
			}
			for _, n := range names {
				if err := ValidateName(n); err != nil {
					t.Fatalf("stored name %q is invalid: %v", n, err)
				}
			}
			return nil
		}, 0, telemetry.EnrollOK, nil},
		{"parallel registrations with the same hostname", func(t *testing.T, ip string) error {
			const n = 4
			toks := make([]string, n)
			for i := range toks {
				toks[i] = newToken(t, "")
			}
			errs := make(chan error, n)
			ids := make(chan string, n)
			start := make(chan struct{})
			for i := range n {
				go func() {
					<-start
					req := request(toks[i])
					req.Inventory.Hostname = "same-host"
					res, err := svc.Register(web.WithClientIP(ctx, fmt.Sprintf("%s%d", ip, i)), connect.NewRequest(req))
					if err == nil {
						ids <- res.Msg.GetAgentId()
					}
					errs <- err
				}()
			}
			close(start)
			for range n {
				if err := <-errs; err != nil {
					return err
				}
			}
			close(ids)
			names := map[string]bool{}
			for id := range ids {
				srv, err := q.GetServer(ctx, uuid.MustParse(id))
				if err != nil {
					t.Fatal(err)
				}
				names[srv.Name] = true
			}
			if len(names) != n || !names["same-host"] || !names["same-host-2"] {
				t.Fatalf("names %v, want %d distinct", names, n)
			}
			return nil
		}, 0, telemetry.EnrollOK, nil},
		{"revoked token", func(t *testing.T, ip string) error {
			tok, err := svc.CreateToken(ctx, q, TokenRequest{})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := svc.RevokeToken(ctx, q, tok.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := svc.RevokeToken(ctx, q, tok.ID); !errors.Is(err, ErrTokenNotFound) {
				t.Fatalf("second revoke: %v", err)
			}
			_, err = register(ip, request(tok.Value))
			if err == nil || err.Error() != "unauthenticated: invalid or expired token" {
				t.Fatalf("revoked token: %v, want the unknown-token error", err)
			}
			return err
		}, connect.CodeUnauthenticated, telemetry.EnrollInvalidToken, func(t *testing.T, ip string) {
			if n := auditCount(t, pool, ip, audit.ResultDenied, "invalid or expired token"); n != 1 {
				t.Fatalf("%d denied audit entries, want 1", n)
			}
		}},
		{"rate limited", func(t *testing.T, ip string) error {
			var err error
			for range burst + 3 {
				_, err = register(ip, request("xyz_wrong"))
			}
			return err
		}, connect.CodeResourceExhausted, telemetry.EnrollRateLimited, func(t *testing.T, ip string) {
			// Three limited attempts, but only one audit entry per window.
			if n := auditCount(t, pool, ip, audit.ResultDenied, "rate limited"); n != 1 {
				t.Fatalf("%d rate limit audit entries, want 1", n)
			}
		}},
		{"name collision gets a suffix", func(t *testing.T, ip string) error {
			names := []string{}
			for range 2 {
				res, err := register(ip, request(newToken(t, "game")))
				if err != nil {
					return err
				}
				srv, err := q.GetServer(ctx, uuid.MustParse(res.Msg.GetAgentId()))
				if err != nil {
					t.Fatal(err)
				}
				names = append(names, srv.Name)
			}
			if names[0] != "game" || names[1] != "game-2" {
				t.Fatalf("names %v, want [game game-2]", names)
			}
			return nil
		}, 0, telemetry.EnrollOK, nil},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ip := fmt.Sprintf("192.0.2.%d", i+1)
			before := testutil.ToFloat64(tm.EnrollRegistrations.WithLabelValues(tt.wantResult))
			err := tt.run(t, ip)
			if tt.wantCode == 0 {
				if err != nil {
					t.Fatalf("register: %v", err)
				}
			} else if connect.CodeOf(err) != tt.wantCode {
				t.Fatalf("register: %v, want %v", err, tt.wantCode)
			}
			if after := testutil.ToFloat64(tm.EnrollRegistrations.WithLabelValues(tt.wantResult)); after <= before {
				t.Errorf("enroll_registrations_total{result=%s} not incremented", tt.wantResult)
			}
			if tt.check != nil {
				tt.check(t, ip)
			}
		})
	}
	if id, err := audit.New(pool, quiet).Verify(ctx); err != nil || id != 0 {
		t.Fatalf("audit chain: %d %v", id, err)
	}
}

// TestEnrollTokensIntegration covers listing, revoking and the cleanup of
// enrollment tokens against a real database.
func TestEnrollTokensIntegration(t *testing.T) {
	pool := startDB(t)
	ctx := context.Background()
	q := sqlc.New(pool)
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	caData, err := pki.Generate()
	if err != nil {
		t.Fatal(err)
	}
	ca, err := pki.Load(caData)
	if err != nil {
		t.Fatal(err)
	}
	_, signKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	svc := NewService(pool, ca, keystore.NewSigner(signKey), audit.New(pool, quiet), quiet, Options{
		PublicURL: "https://deck.example.org", GatewayEndpoint: "deck.example.org:8443", ReleasesDir: t.TempDir(),
		CertValidity: 90 * 24 * time.Hour, DefaultTTL: time.Hour, MaxTTL: 24 * time.Hour,
	})
	userID := uuid.New()
	if _, err := pool.Exec(ctx, "INSERT INTO users (id, username, password_hash, role) VALUES ($1, 'alice', 'x', 'admin')", userID); err != nil {
		t.Fatal(err)
	}
	insert := func(t *testing.T, name string, expires time.Time, used *time.Time) uuid.UUID {
		t.Helper()
		id := uuid.New()
		if _, err := q.CreateEnrollToken(ctx, sqlc.CreateEnrollTokenParams{
			ID: id, TokenHash: []byte(id.String()), Kind: pki.KindNode, Name: name, Labels: []byte(`{"env":"test"}`),
			ExpiresAt: expires, CreatedBy: uuid.NullUUID{UUID: userID, Valid: true},
		}); err != nil {
			t.Fatal(err)
		}
		if used != nil {
			if _, err := pool.Exec(ctx, "UPDATE enroll_tokens SET used_at = $2 WHERE id = $1", id, *used); err != nil {
				t.Fatal(err)
			}
		}
		return id
	}
	now := time.Now()
	ago := func(d time.Duration) *time.Time { v := now.Add(-d); return &v }
	open := insert(t, "open", now.Add(time.Hour), nil)
	insert(t, "expired-recently", now.Add(-time.Hour), nil)
	insert(t, "expired-long-ago", now.Add(-30*24*time.Hour), nil)
	insert(t, "used-recently", now.Add(time.Hour), ago(time.Minute))
	insert(t, "used-long-ago", now.Add(-29*24*time.Hour), ago(30*24*time.Hour))
	created, err := svc.CreateToken(ctx, q, TokenRequest{Name: "web01", Labels: map[string]string{"env": "prod"}})
	if err != nil {
		t.Fatal(err)
	}
	if created.ReleaseKeyFingerprint != "" || created.VerifiedInstallCommand != "" {
		t.Fatalf("verified install offered without release key: %+v", created)
	}

	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{"list shows only open tokens", func(t *testing.T) {
			toks, err := svc.ListOpenTokens(ctx, q)
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]OpenToken{}
			for _, tok := range toks {
				got[tok.Name] = tok
			}
			if len(toks) != 2 || got["open"].ID != open || got["web01"].ID != created.ID {
				t.Fatalf("open tokens %+v", toks)
			}
			if got["open"].CreatedBy != "alice" || got["web01"].CreatedBy != "" || got["open"].Labels["env"] != "test" {
				t.Fatalf("token details %+v", got)
			}
		}},
		{"revoke removes an open token", func(t *testing.T) {
			row, err := svc.RevokeToken(ctx, q, open)
			if err != nil || row.Name != "open" {
				t.Fatalf("revoke: %+v %v", row, err)
			}
			toks, err := svc.ListOpenTokens(ctx, q)
			if err != nil || len(toks) != 1 || toks[0].ID != created.ID {
				t.Fatalf("after revoke: %+v %v", toks, err)
			}
		}},
		{"revoke of an unknown token", func(t *testing.T) {
			if _, err := svc.RevokeToken(ctx, q, uuid.New()); !errors.Is(err, ErrTokenNotFound) {
				t.Fatalf("err = %v", err)
			}
		}},
		{"cleanup deletes tokens past the retention", func(t *testing.T) {
			n, err := svc.CleanupTokens(ctx, 7*24*time.Hour)
			if err != nil || n != 2 {
				t.Fatalf("cleanup removed %d (%v), want 2", n, err)
			}
			var left []string
			rows, err := pool.Query(ctx, "SELECT name FROM enroll_tokens ORDER BY name")
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
				var name string
				if err := rows.Scan(&name); err != nil {
					t.Fatal(err)
				}
				left = append(left, name)
			}
			rows.Close()
			if strings.Join(left, ",") != "expired-recently,used-recently,web01" {
				t.Fatalf("tokens left: %v", left)
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}
