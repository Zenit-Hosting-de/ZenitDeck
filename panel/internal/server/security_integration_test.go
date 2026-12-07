package server_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/server"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1/agentv1connect"
	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

// securityEnv is a served panel with a logged in admin and viewer.
type securityEnv struct {
	app     *server.App
	base    string
	roots   *x509.CertPool
	admin   *apiClient
	viewer  *apiClient
	adminID string
}

func startSecurityEnv(t *testing.T, ctx context.Context) securityEnv {
	t.Helper()
	dsn := startPostgres(t)
	releases := t.TempDir()
	cfg := testConfig(t, dsn, releases)
	cfg.Enroll.RateLimit.Burst = 1000
	log := slog.New(slog.NewTextHandler(t.Output(), &slog.HandlerOptions{Level: slog.LevelInfo}))
	app, err := server.New(ctx, cfg, log)
	if err != nil {
		t.Fatalf("new app: %v", err)
	}
	t.Cleanup(app.Close)
	admin, err := app.CreateUser(ctx, "admin", "Admin", adminPassword, auth.RoleAdmin)
	if err != nil {
		t.Fatal(err)
	}
	viewer, err := app.CreateUser(ctx, "viewer", "", viewerPassword, auth.RoleReadonly)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Listen(); err != nil {
		t.Fatal(err)
	}
	serveCtx, stop := context.WithCancel(ctx)
	served := make(chan error, 1)
	go func() { served <- app.Serve(serveCtx) }()
	t.Cleanup(func() {
		stop()
		<-served
	})
	env := securityEnv{app: app, base: "https://" + app.HTTPAddr().String(), roots: app.CA.Pool(), adminID: admin.User.ID.String()}
	env.admin = newAPIClient(t, env.base, env.roots)
	env.admin.login(t, ctx, "admin", adminPassword, admin.TOTPSecret)
	env.viewer = newAPIClient(t, env.base, env.roots)
	env.viewer.login(t, ctx, "viewer", viewerPassword, viewer.TOTPSecret)
	return env
}

// enroll creates a token (optionally a re-enrollment token) and registers a fake agent.
func (e securityEnv) enroll(t *testing.T, ctx context.Context, req *apiv1.CreateEnrollTokenRequest) *fakeAgent {
	t.Helper()
	tok, err := e.admin.server.CreateEnrollToken(ctx, connect.NewRequest(req))
	if err != nil {
		t.Fatalf("create token: %v", err)
	}
	a, err := enrollFakeAgent(t, ctx, e.base, e.roots, tok.Msg.GetToken(), e.app.CA.Fingerprint(), e.app.AgentAddr().String())
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	return a
}

// run connects the agent and serves it until the stream ends (reported on the channel).
func (f *fakeAgent) run(t *testing.T, ctx context.Context) <-chan error {
	t.Helper()
	stream, closeConn, err := f.connect(ctx)
	if err != nil {
		t.Fatalf("agent connect: %v", err)
	}
	t.Cleanup(closeConn)
	welcomed := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- f.serve(t, stream, welcomed) }()
	select {
	case <-welcomed:
	case err := <-done:
		t.Fatalf("agent ended before welcome: %v", err)
	case <-time.After(15 * time.Second):
		t.Fatal("no welcome")
	}
	return done
}

// rejected connects the agent and returns the gRPC code the panel ends the stream with.
func (f *fakeAgent) rejected(ctx context.Context) codes.Code {
	stream, closeConn, err := f.connect(ctx)
	if err == nil {
		defer closeConn()
		_, err = stream.Recv()
	}
	return status.Code(err)
}

// staleMFA moves the last second factor verification of the user's
// sessions out of auth.fresh_mfa_window.
func (e securityEnv) staleMFA(t *testing.T, ctx context.Context, userID string) func() {
	t.Helper()
	if _, err := e.app.Pool.Exec(ctx, "UPDATE sessions SET mfa_at = now() - interval '1 day' WHERE user_id = $1", userID); err != nil {
		t.Fatal(err)
	}
	return func() {
		if _, err := e.app.Pool.Exec(ctx, "UPDATE sessions SET mfa_at = now() WHERE user_id = $1", userID); err != nil {
			t.Fatal(err)
		}
	}
}

// auditDetails returns the details of the newest audit entry of action/result.
func (e securityEnv) auditDetails(t *testing.T, ctx context.Context, action, result string) (map[string]any, bool) {
	t.Helper()
	var raw []byte
	err := e.app.Pool.QueryRow(ctx, "SELECT details FROM audit_log WHERE action = $1 AND result = $2 ORDER BY id DESC LIMIT 1", action, result).Scan(&raw)
	if err != nil {
		return nil, false
	}
	var d map[string]any
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatal(err)
	}
	return d, true
}

func (e securityEnv) verifyAudit(t *testing.T, ctx context.Context) {
	t.Helper()
	if broken, err := e.app.VerifyAudit(ctx); err != nil || broken != 0 {
		t.Fatalf("audit chain: broken=%d err=%v", broken, err)
	}
}

// TestUntrustedInputIsCleaned sends strings PostgreSQL cannot store as they
// are (invalid UTF-8, NUL, oversized values cut inside a character).
func TestUntrustedInputIsCleaned(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	e := startSecurityEnv(t, ctx)

	t.Run("login with an odd user agent", func(t *testing.T) {
		c := newAPIClient(t, e.base, e.roots)
		req := connect.NewRequest(&apiv1.LoginRequest{Username: "viewer", Password: viewerPassword})
		req.Header().Set("User-Agent", "\xff"+strings.Repeat("ä", 150))
		if _, err := c.auth.Login(ctx, req); err != nil {
			t.Fatalf("login: %v", err)
		}
		var ua string
		if err := e.app.Pool.QueryRow(ctx, "SELECT user_agent FROM sessions ORDER BY created_at DESC LIMIT 1").Scan(&ua); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(ua, "�ä") || len(ua) > 256 {
			t.Fatalf("stored user agent %q (%d bytes)", ua, len(ua))
		}
	})

	t.Run("username with NUL", func(t *testing.T) {
		c := newAPIClient(t, e.base, e.roots)
		_, err := c.auth.Login(ctx, connect.NewRequest(&apiv1.LoginRequest{Username: "a\x00b", Password: "irrelevant-password"}))
		wantCode(t, "login with NUL", err, connect.CodeUnauthenticated)
		d, ok := e.auditDetails(t, ctx, "auth.login", "denied")
		if !ok || d["username"] != "ab" {
			t.Fatalf("denied login audit details %v", d)
		}
	})

	t.Run("registration with a huge hostname", func(t *testing.T) {
		_, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, priv)
		if err != nil {
			t.Fatal(err)
		}
		hc := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: e.roots}}, Timeout: 30 * time.Second}
		client := agentv1connect.NewEnrollmentServiceClient(hc, e.base)
		hostname := strings.Repeat("h\x00ä", 100<<10/4)
		_, err = client.Register(ctx, connect.NewRequest(&agentv1.RegisterRequest{
			Token: "zdt_unknown", CsrPem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}),
			Kind: agentv1.AgentKind_AGENT_KIND_NODE, Inventory: &agentv1.Inventory{Hostname: hostname},
		}))
		wantCode(t, "register with unknown token", err, connect.CodeUnauthenticated)
		d, ok := e.auditDetails(t, ctx, "agent.register", "denied")
		h, _ := d["hostname"].(string)
		if !ok || h == "" || len(h) > 256 || strings.ContainsRune(h, 0) {
			t.Fatalf("audited hostname has %d bytes: %q", len(h), h)
		}
	})

	t.Run("agent version with multibyte characters", func(t *testing.T) {
		a := e.enroll(t, ctx, &apiv1.CreateEnrollTokenRequest{Name: "version"})
		a.version = strings.Repeat("ä", 70)
		a.run(t, ctx)
		got, err := e.viewer.server.GetServer(ctx, connect.NewRequest(&apiv1.GetServerRequest{Id: a.id}))
		if err != nil {
			t.Fatal(err)
		}
		if v := got.Msg.GetServer().GetAgentVersion(); !strings.HasPrefix(v, "ää") || len(v) > 64 {
			t.Fatalf("agent version %q", v)
		}
	})

	e.verifyAudit(t, ctx)
}

// TestRevokeAgentCertificates revokes the certificates of a connected agent:
// the agent is disconnected and cannot connect again, the server stays.
func TestRevokeAgentCertificates(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	e := startSecurityEnv(t, ctx)
	a := e.enroll(t, ctx, &apiv1.CreateEnrollTokenRequest{Name: "revoke-me"})
	done := a.run(t, ctx)

	tests := []struct {
		name     string
		client   *apiClient
		confirm  string
		stale    bool
		wantCode connect.Code
		// wantAudit is the result of the agent.cert_revoke entry written, if any.
		wantAudit string
	}{
		{"readonly", e.viewer, "revoke-me", false, connect.CodePermissionDenied, ""},
		{"wrong name", e.admin, "revoke-you", false, connect.CodeFailedPrecondition, "denied"},
		{"stale second factor", e.admin, "revoke-me", true, connect.CodePermissionDenied, "denied"},
		{"success", e.admin, "revoke-me", false, 0, "ok"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.stale {
				defer e.staleMFA(t, ctx, e.adminID)()
			}
			var before int
			_ = e.app.Pool.QueryRow(ctx, "SELECT count(*) FROM audit_log WHERE action = 'agent.cert_revoke'").Scan(&before)
			res, err := tt.client.server.RevokeAgentCertificates(ctx, connect.NewRequest(&apiv1.RevokeAgentCertificatesRequest{Id: a.id, ConfirmName: tt.confirm}))
			if tt.wantCode != 0 {
				wantCode(t, tt.name, err, tt.wantCode)
			} else if err != nil || res.Msg.GetRevoked() != 1 {
				t.Fatalf("revoke: %v %v", res, err)
			}
			var after int
			_ = e.app.Pool.QueryRow(ctx, "SELECT count(*) FROM audit_log WHERE action = 'agent.cert_revoke'").Scan(&after)
			if tt.wantAudit == "" {
				if after != before {
					t.Fatal("unexpected agent.cert_revoke audit entry")
				}
				return
			}
			d, ok := e.auditDetails(t, ctx, "agent.cert_revoke", tt.wantAudit)
			if !ok || after != before+1 {
				t.Fatalf("no agent.cert_revoke/%s audit entry", tt.wantAudit)
			}
			if tt.wantAudit == "ok" && d["revoked"] != float64(1) {
				t.Fatalf("audit details %v", d)
			}
		})
	}

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("agent stream ended without error")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("agent not disconnected after revocation")
	}
	if code := a.rejected(ctx); code != codes.PermissionDenied {
		t.Fatalf("reconnect after revocation: %v, want PermissionDenied", code)
	}
	got, err := e.viewer.server.GetServer(ctx, connect.NewRequest(&apiv1.GetServerRequest{Id: a.id}))
	if err != nil || got.Msg.GetServer().GetName() != "revoke-me" || got.Msg.GetServer().GetCertificate() != nil {
		t.Fatalf("server after revocation: %v %v", got, err)
	}
	e.verifyAudit(t, ctx)
}

// TestReenroll lets a new agent take over an existing server record.
func TestReenroll(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	e := startSecurityEnv(t, ctx)
	old := e.enroll(t, ctx, &apiv1.CreateEnrollTokenRequest{Name: "db01", Labels: map[string]string{"env": "prod"}})
	oldDone := old.run(t, ctx)
	if _, err := e.app.Pool.Exec(ctx, `INSERT INTO server_metrics (time, server_id, cpu, cpu_iowait, cpu_steal, load1, load5, load15,
		mem_total, mem_used, mem_available, swap_total, swap_used, net_rx, net_tx, disk_read, disk_write, disk_used_percent_max, uptime, processes)
		VALUES (now(), $1, 1, 0, 0, 0, 0, 0, 1, 1, 0, 0, 0, 0, 0, 0, 0, 0, 1, 1)`, old.id); err != nil {
		t.Fatal(err)
	}

	t.Run("token rules", func(t *testing.T) {
		tests := []struct {
			name   string
			client *apiClient
			req    *apiv1.CreateEnrollTokenRequest
			stale  bool
			want   connect.Code
		}{
			{"readonly", e.viewer, &apiv1.CreateEnrollTokenRequest{ServerId: old.id}, false, connect.CodePermissionDenied},
			{"stale second factor", e.admin, &apiv1.CreateEnrollTokenRequest{ServerId: old.id}, true, connect.CodePermissionDenied},
			{"name with server", e.admin, &apiv1.CreateEnrollTokenRequest{ServerId: old.id, Name: "other"}, false, connect.CodeInvalidArgument},
			{"unknown server", e.admin, &apiv1.CreateEnrollTokenRequest{ServerId: "0190a000-0000-7000-8000-000000000000"}, false, connect.CodeNotFound},
			{"invalid id", e.admin, &apiv1.CreateEnrollTokenRequest{ServerId: "x"}, false, connect.CodeInvalidArgument},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				if tt.stale {
					defer e.staleMFA(t, ctx, e.adminID)()
				}
				_, err := tt.client.server.CreateEnrollToken(ctx, connect.NewRequest(tt.req))
				wantCode(t, tt.name, err, tt.want)
			})
		}
	})

	tok, err := e.admin.server.CreateEnrollToken(ctx, connect.NewRequest(&apiv1.CreateEnrollTokenRequest{ServerId: old.id}))
	if err != nil {
		t.Fatal(err)
	}
	list, err := e.admin.server.ListEnrollTokens(ctx, connect.NewRequest(&apiv1.ListEnrollTokensRequest{}))
	if err != nil || len(list.Msg.GetTokens()) != 1 || list.Msg.GetTokens()[0].GetServerId() != old.id || list.Msg.GetTokens()[0].GetServerName() != "db01" {
		t.Fatalf("open tokens: %v %v", list, err)
	}
	if d, ok := e.auditDetails(t, ctx, "enroll_token.create_reenroll", "ok"); !ok || d["server_id"] != old.id {
		t.Fatalf("re-enrollment token audit %v", d)
	}
	repl, err := enrollFakeAgent(t, ctx, e.base, e.roots, tok.Msg.GetToken(), e.app.CA.Fingerprint(), e.app.AgentAddr().String())
	if err != nil {
		t.Fatalf("re-enroll: %v", err)
	}
	if repl.id != old.id {
		t.Fatalf("re-enrolled agent got id %s, want %s", repl.id, old.id)
	}
	// The old agent is disconnected and its certificate refused.
	select {
	case <-oldDone:
	case <-time.After(10 * time.Second):
		t.Fatal("old agent not disconnected")
	}
	if code := old.rejected(ctx); code != codes.PermissionDenied {
		t.Fatalf("old certificate: %v, want PermissionDenied", code)
	}
	repl.run(t, ctx)
	got, err := e.viewer.server.GetServer(ctx, connect.NewRequest(&apiv1.GetServerRequest{Id: old.id}))
	if err != nil {
		t.Fatal(err)
	}
	s := got.Msg.GetServer()
	if s.GetName() != "db01" || s.GetLabels()["env"] != "prod" || s.GetStatus() != apiv1.ServerStatus_SERVER_STATUS_ONLINE ||
		s.GetCertificate().GetSerial() == "" || s.ClockOffsetMs == nil || !s.GetActionsClockOk() {
		t.Fatalf("server after re-enrollment %v", s)
	}
	var samples int
	if err := e.app.Pool.QueryRow(ctx, "SELECT count(*) FROM server_metrics WHERE server_id = $1", old.id).Scan(&samples); err != nil || samples != 1 {
		t.Fatalf("metrics after re-enrollment: %d %v", samples, err)
	}
	if d, ok := e.auditDetails(t, ctx, "agent.reenroll", "ok"); !ok || d["revoked_certs"] != float64(1) || d["name"] != "db01" {
		t.Fatalf("agent.reenroll audit %v", d)
	}

	t.Run("token of a deleted server", func(t *testing.T) {
		victim := e.enroll(t, ctx, &apiv1.CreateEnrollTokenRequest{Name: "gone"})
		tok, err := e.admin.server.CreateEnrollToken(ctx, connect.NewRequest(&apiv1.CreateEnrollTokenRequest{ServerId: victim.id}))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.admin.server.DeleteServer(ctx, connect.NewRequest(&apiv1.DeleteServerRequest{Id: victim.id, ConfirmName: "gone"})); err != nil {
			t.Fatal(err)
		}
		_, err = enrollFakeAgent(t, ctx, e.base, e.roots, tok.Msg.GetToken(), e.app.CA.Fingerprint(), e.app.AgentAddr().String())
		wantCode(t, "re-enroll into a deleted server", err, connect.CodeFailedPrecondition)
		var used bool
		if err := e.app.Pool.QueryRow(ctx, "SELECT used_at IS NOT NULL FROM enroll_tokens WHERE id = $1", tok.Msg.GetId()).Scan(&used); err != nil || used {
			t.Fatalf("token consumed: %v %v", used, err)
		}
	})
	e.verifyAudit(t, ctx)
}

// TestTelemetrySeries checks the series that must exist from the start.
func TestTelemetrySeries(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	e := startSecurityEnv(t, ctx)
	body := scrape(t, e.app)
	for _, want := range []string{
		"\nzenitdeck_audit_write_failures_total 0\n",
		"\nzenitdeck_tls_reload_errors_total 0\n",
		`zenitdeck_certificate_not_after_timestamp_seconds{cert="public_tls"} `,
		`zenitdeck_certificate_not_after_timestamp_seconds{cert="internal_ca"} `,
		`zenitdeck_certificate_not_after_timestamp_seconds{cert="agent_gateway"} `,
		`zenitdeck_agent_messages_dropped_total{kind="inventory"} 0`,
		`zenitdeck_agent_messages_dropped_total{kind="certificate_request"} 0`,
		`zenitdeck_agent_db_errors_total{op="offline"} 0`,
		"\nzenitdeck_agent_tcp_connections 0\n",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("telemetry lacks %q", want)
		}
	}
	if t.Failed() {
		t.Logf("telemetry:\n%s", body)
	}
}
