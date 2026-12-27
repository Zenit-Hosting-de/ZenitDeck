package server_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/pquerna/otp/totp"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/crypto"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/server"

	"github.com/zenit-hosting-de/zenitdeck/proto/security"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1/agentv1connect"
	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

const (
	testImage       = "timescale/timescaledb:2.17.2-pg16"
	adminPassword   = "admin-integration-passphrase"
	viewerPassword  = "viewer-integration-passphrase"
	agentServerName = "web01"
)

// startPostgres starts a TimescaleDB container or skips the test without Docker.
func startPostgres(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test skipped in -short mode")
	}
	testcontainers.SkipIfProviderIsNotHealthy(t)
	ctx := context.Background()
	// Container start-up occasionally fails for reasons unrelated to the code under
	// test (e.g. "wait for reaper ... unexpected container status removing" when
	// the Ryuk reaper of a finished test package is still being removed), so a
	// failed start is retried a few times before the test fails.
	const attempts = 3
	var (
		pg  *postgres.PostgresContainer
		err error
	)
	for i := 1; i <= attempts; i++ {
		pg, err = postgres.Run(ctx, testImage,
			postgres.WithDatabase("zenitdeck"),
			postgres.WithUsername("zenitdeck"),
			postgres.WithPassword("zenitdeck"),
			postgres.BasicWaitStrategies(),
		)
		if err == nil {
			testcontainers.CleanupContainer(t, pg)
			break
		}
		// A failed Run may still return a created container: remove it right away
		// instead of keeping it until the end of the test.
		if terr := testcontainers.TerminateContainer(pg); terr != nil {
			t.Logf("remove failed postgres container: %v", terr)
		}
		t.Logf("start postgres (attempt %d/%d): %v", i, attempts, err)
		if i < attempts {
			time.Sleep(time.Duration(i) * 2 * time.Second)
		}
	}
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	dsn, err := pg.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	return dsn
}

func testConfig(t *testing.T, dsn, releases string) config.Config {
	t.Helper()
	key, err := crypto.GenerateKEKString()
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"ZENITDECK_DATABASE_URL": dsn,
		"ZENITDECK_MASTER_KEY":   key,
		"ZENITDECK_PUBLIC_URL":   "https://127.0.0.1",
		"ZENITDECK_HTTP_LISTEN":  "127.0.0.1:0",
		"ZENITDECK_AGENT_LISTEN": "127.0.0.1:0",
		// The listen port is dynamic: the endpoint (and the firewall panel
		// port derived from it) needs a fixed one. Tests dial AgentAddr.
		"ZENITDECK_AGENT_ENDPOINT": "127.0.0.1:8443",
		// Never the default 127.0.0.1:9100: tests run in parallel packages.
		"ZENITDECK_TELEMETRY_LISTEN": "127.0.0.1:0",
		"ZENITDECK_RELEASES_DIR":     releases,
		"ZENITDECK_AGENT_VERSION":    "latest",
		"ZENITDECK_LOG_FORMAT":       "text",
		"ZENITDECK_LOG_LEVEL":        "debug",
	}
	cfg, err := config.Load("", func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	// Cheap password hashing keeps the test fast.
	cfg.Auth.Argon2 = config.Argon2Config{MemoryKiB: 1024, Time: 1, Threads: 1}
	return cfg
}

// apiClient is a browser-like API client with its own cookie jar.
type apiClient struct {
	http   *http.Client
	auth   apiv1connect.AuthServiceClient
	server apiv1connect.ServerServiceClient
}

func newAPIClient(t *testing.T, base string, roots *x509.CertPool) *apiClient {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	hc := &http.Client{
		Jar:       jar,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}, ForceAttemptHTTP2: true},
		Timeout:   30 * time.Second,
	}
	return &apiClient{http: hc, auth: apiv1connect.NewAuthServiceClient(hc, base), server: apiv1connect.NewServerServiceClient(hc, base)}
}

func (c *apiClient) login(t *testing.T, ctx context.Context, username, password, secret string) *apiv1.User {
	t.Helper()
	res, err := c.auth.Login(ctx, connect.NewRequest(&apiv1.LoginRequest{Username: username, Password: password}))
	if err != nil {
		t.Fatalf("login %s: %v", username, err)
	}
	if !res.Msg.GetMfaRequired() {
		t.Fatal("login must require the second factor")
	}
	// A pending session must not reach the API.
	if _, err := c.server.ListServers(ctx, connect.NewRequest(&apiv1.ListServersRequest{})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("pending session reached ListServers: %v", err)
	}
	code, err := totp.GenerateCode(secret, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	v, err := c.auth.VerifyTotp(ctx, connect.NewRequest(&apiv1.VerifyTotpRequest{Code: code}))
	if err != nil {
		t.Fatalf("verify totp %s: %v", username, err)
	}
	return v.Msg.GetUser()
}

func wantCode(t *testing.T, what string, err error, code connect.Code) {
	t.Helper()
	if connect.CodeOf(err) != code {
		t.Fatalf("%s: got %v (%v), want %v", what, connect.CodeOf(err), err, code)
	}
}

// fakeAgent is an in-process node agent speaking the real protocol.
type fakeAgent struct {
	id      string
	addr    string
	tlsConf *tls.Config
	keys    []*agentv1.SigningKey
	key     ed25519.PrivateKey
	// version is sent in Hello ("0.0.0-test" if empty).
	version string
	pings   atomic.Int32
	// renewals counts CertificateRenewal messages received.
	renewals atomic.Int32
	// keyUpdates holds the key ids of every accepted SigningKeysUpdate;
	// rejectedKeyUpdates counts updates that failed verification.
	keyMu              sync.Mutex
	keyUpdates         [][]string
	rejectedKeyUpdates atomic.Int32
}

func (f *fakeAgent) acceptedKeyUpdates() [][]string {
	f.keyMu.Lock()
	defer f.keyMu.Unlock()
	return append([][]string(nil), f.keyUpdates...)
}

// enrollFakeAgent registers with the panel using a one-time token.
func enrollFakeAgent(t *testing.T, ctx context.Context, base string, roots *x509.CertPool, token, caFingerprint, agentAddr string) (*fakeAgent, error) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	csrDER, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "ignored"}}, priv)
	if err != nil {
		t.Fatal(err)
	}
	csrPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csrDER})
	hc := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}}, Timeout: 30 * time.Second}
	client := agentv1connect.NewEnrollmentServiceClient(hc, base)
	res, err := client.Register(ctx, connect.NewRequest(&agentv1.RegisterRequest{
		Token: token, CsrPem: csrPEM, Kind: agentv1.AgentKind_AGENT_KIND_NODE,
		Inventory: &agentv1.Inventory{Hostname: "Web01.example.org", OsId: "debian", Arch: "amd64", CpuCount: 2},
	}))
	if err != nil {
		return nil, err
	}
	m := res.Msg
	caCerts, err := security.ParseCertificatesPEM(m.GetCaBundlePem())
	if err != nil {
		t.Fatal(err)
	}
	if !security.FingerprintMatches(caCerts[0].Raw, caFingerprint) {
		t.Fatal("CA bundle does not match the pinned fingerprint from the install command")
	}
	// The action signing keys are signed with the pinned CA key.
	caPub, ok := caCerts[0].PublicKey.(ed25519.PublicKey)
	if !ok {
		t.Fatal("CA key is not Ed25519")
	}
	caVerifier, err := security.NewVerifier([]*agentv1.SigningKey{{KeyId: caFingerprint, PublicKey: caPub}})
	if err != nil {
		t.Fatal(err)
	}
	keySet, err := caVerifier.VerifyKeySet(m.GetSignedSigningKeys(), m.GetAgentId())
	if err != nil {
		t.Fatalf("signing keys not signed by the pinned CA: %v", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tls.X509KeyPair(m.GetCertificatePem(), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}))
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(caCerts[0])
	return &fakeAgent{
		id:   m.GetAgentId(),
		addr: agentAddr,
		keys: keySet.GetKeys(),
		key:  priv,
		tlsConf: &tls.Config{
			Certificates: []tls.Certificate{cert}, RootCAs: pool, ServerName: "127.0.0.1",
			MinVersion: tls.VersionTLS13,
		},
	}, nil
}

// connect opens the control stream and sends Hello.
func (f *fakeAgent) connect(ctx context.Context) (agentv1.AgentGatewayService_ControlClient, func(), error) {
	cc, err := grpc.NewClient(f.addr, grpc.WithTransportCredentials(credentials.NewTLS(f.tlsConf)))
	if err != nil {
		return nil, nil, err
	}
	stream, err := agentv1.NewAgentGatewayServiceClient(cc).Control(ctx)
	if err != nil {
		cc.Close()
		return nil, nil, err
	}
	version := f.version
	if version == "" {
		version = "0.0.0-test"
	}
	err = stream.Send(&agentv1.AgentMessage{Msg: &agentv1.AgentMessage_Hello{Hello: &agentv1.Hello{
		AgentVersion: version,
		AgentTime:    timestamppb.Now(),
		Capabilities: &agentv1.Capabilities{Services: true, PackageManager: "apt"},
		Inventory:    &agentv1.Inventory{Hostname: "web01.example.org", OsId: "debian", Arch: "amd64", CpuCount: 2},
	}}})
	if err != nil && !errors.Is(err, io.EOF) {
		cc.Close()
		return nil, nil, err
	}
	return stream, func() { cc.Close() }, nil
}

// serve answers actions on an established stream until it ends. Every action is
// verified like a real agent does: signature, target, time window and nonce.
func (f *fakeAgent) serve(t *testing.T, stream agentv1.AgentGatewayService_ControlClient, welcomed chan<- struct{}) error {
	msg, err := stream.Recv()
	if err != nil {
		return err
	}
	w := msg.GetWelcome()
	if w == nil || w.GetAgentId() != f.id {
		return errors.New("expected welcome for this agent")
	}
	// The key set in the Welcome must be signed with a key from registration.
	verifier, err := security.NewVerifier(f.keys)
	if err != nil {
		return err
	}
	set, err := verifier.VerifyKeySet(w.GetSignedSigningKeys(), f.id)
	if err != nil {
		return fmt.Errorf("welcome signing keys: %w", err)
	}
	if len(set.GetKeys()) != len(f.keys) || !proto.Equal(set.GetKeys()[0], f.keys[0]) {
		return errors.New("welcome signing keys differ from registration")
	}
	close(welcomed)
	seen := map[string]bool{}
	for {
		msg, err := stream.Recv()
		if err != nil {
			return err
		}
		if msg.GetCertificateRenewal() != nil {
			f.renewals.Add(1)
		}
		// Key rotation like the real agent: accept a set only when it is
		// signed with a key that is already trusted.
		if u := msg.GetSigningKeysUpdate(); u != nil {
			set, err := verifier.VerifyKeySet(u.GetSignedSigningKeys(), f.id)
			if err != nil {
				t.Logf("fake agent rejects key set: %v", err)
				f.rejectedKeyUpdates.Add(1)
				continue
			}
			if err := verifier.SetKeys(set.GetKeys()); err != nil {
				return err
			}
			ids := []string{}
			for _, k := range set.GetKeys() {
				ids = append(ids, k.GetKeyId())
			}
			f.keyMu.Lock()
			f.keyUpdates = append(f.keyUpdates, ids)
			f.keyMu.Unlock()
		}
		sa := msg.GetAction()
		if sa == nil {
			continue
		}
		reject := func(id, reason string) error {
			t.Logf("fake agent rejects action: %s", reason)
			return stream.Send(&agentv1.AgentMessage{Msg: &agentv1.AgentMessage_ActionAck{ActionAck: &agentv1.ActionAck{
				ActionId: id, Status: agentv1.AckStatus_ACK_STATUS_REJECTED, Reason: reason,
			}}})
		}
		env, err := verifier.Verify(sa)
		if err != nil {
			if err := reject("", err.Error()); err != nil {
				return err
			}
			continue
		}
		now := time.Now()
		switch {
		case env.GetAgentId() != f.id:
			err = reject(env.GetActionId(), "wrong target")
		case now.Before(env.GetIssuedAt().AsTime().Add(-30*time.Second)) || now.After(env.GetExpiresAt().AsTime().Add(30*time.Second)):
			err = reject(env.GetActionId(), "outside time window")
		case len(env.GetNonce()) != 16 || seen[string(env.GetNonce())]:
			err = reject(env.GetActionId(), "replayed nonce")
		case env.GetPing() == nil:
			err = reject(env.GetActionId(), "unsupported action")
		default:
			seen[string(env.GetNonce())] = true
			f.pings.Add(1)
			if err = stream.Send(&agentv1.AgentMessage{Msg: &agentv1.AgentMessage_ActionAck{ActionAck: &agentv1.ActionAck{
				ActionId: env.GetActionId(), Status: agentv1.AckStatus_ACK_STATUS_ACCEPTED,
			}}}); err == nil {
				err = stream.Send(&agentv1.AgentMessage{Msg: &agentv1.AgentMessage_ActionResult{ActionResult: &agentv1.ActionResult{
					ActionId: env.GetActionId(), Status: agentv1.ResultStatus_RESULT_STATUS_OK,
					Result: &agentv1.ActionResult_Ping{Ping: &agentv1.PingResult{Payload: env.GetPing().GetPayload(), AgentTime: timestamppb.Now()}},
				}}})
			}
		}
		if err != nil {
			return err
		}
	}
}

func TestPanelIntegration(t *testing.T) {
	dsn := startPostgres(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	releases := t.TempDir()
	cfg := testConfig(t, dsn, releases)
	logs := &capturingHandler{Handler: slog.NewTextHandler(t.Output(), &slog.HandlerOptions{Level: slog.LevelDebug})}
	log := slog.New(logs)

	// --- migrations (applied by New, a second run must be a no-op) -------------
	app, err := server.New(ctx, cfg, log)
	if err != nil {
		t.Fatalf("new app: %v", err)
	}
	defer app.Close()
	if err := server.Migrate(ctx, app.Pool, log); err != nil {
		t.Fatalf("second migration run: %v", err)
	}

	// --- admin create ---------------------------------------------------------
	admin, err := app.CreateUser(ctx, "admin", "Admin", adminPassword, auth.RoleAdmin)
	if err != nil {
		t.Fatalf("create admin: %v", err)
	}
	if !strings.HasPrefix(admin.TOTPURL, "otpauth://totp/") || admin.TOTPSecret == "" {
		t.Fatalf("unexpected TOTP enrollment %q", admin.TOTPURL)
	}
	viewer, err := app.CreateUser(ctx, "viewer", "", viewerPassword, auth.RoleReadonly)
	if err != nil {
		t.Fatalf("create viewer: %v", err)
	}
	if _, err := app.CreateUser(ctx, "weak", "", "short", auth.RoleAdmin); err == nil {
		t.Fatal("weak password accepted")
	}

	// --- serve ----------------------------------------------------------------
	if err := app.Listen(); err != nil {
		t.Fatal(err)
	}
	serveCtx, stopServe := context.WithCancel(ctx)
	served := make(chan error, 1)
	go func() { served <- app.Serve(serveCtx) }()
	stopped := false
	defer func() {
		if stopped {
			return
		}
		stopServe()
		if err := <-served; err != nil {
			t.Errorf("serve: %v", err)
		}
	}()
	base := "https://" + app.HTTPAddr().String()
	roots := app.CA.Pool()

	// --- plain HTTP endpoints -------------------------------------------------
	plain := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}}, Timeout: 10 * time.Second}
	get := func(path string) (int, string, http.Header) {
		t.Helper()
		resp, err := plain.Get(base + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b), resp.Header
	}
	if code, body, h := get("/healthz"); code != http.StatusOK || body != "ok\n" || h.Get("Strict-Transport-Security") == "" {
		t.Fatalf("healthz: %d %q", code, body)
	}
	if code, _, _ := get("/install.sh"); code != http.StatusServiceUnavailable {
		t.Fatalf("install.sh without release key: %d, want 503", code)
	}
	writeReleaseFiles(t, releases)
	if code, body, _ := get("/install.sh"); code != http.StatusOK || !strings.Contains(body, "DEFAULT_VERSION='1.0.0'") {
		t.Fatalf("install.sh: %d", code)
	}
	if code, body, _ := get("/releases/agent/1.0.0/SHA256SUMS"); code != http.StatusOK || !strings.Contains(body, "zenitdeck-agent-linux-amd64") {
		t.Fatalf("release download: %d", code)
	}
	if code, _, _ := get("/releases/agent/"); code != http.StatusNotFound {
		t.Fatalf("directory listing: %d", code)
	}
	if code, body, _ := get("/servers/123"); code != http.StatusOK || body == "" {
		t.Fatalf("SPA fallback: %d", code)
	}

	// --- authentication -------------------------------------------------------
	anon := newAPIClient(t, base, roots)
	_, err = anon.server.ListServers(ctx, connect.NewRequest(&apiv1.ListServersRequest{}))
	wantCode(t, "list without session", err, connect.CodeUnauthenticated)
	_, err = anon.auth.Login(ctx, connect.NewRequest(&apiv1.LoginRequest{Username: "admin", Password: "wrong-password-123"}))
	wantCode(t, "wrong password", err, connect.CodeUnauthenticated)
	_, err = anon.auth.Login(ctx, connect.NewRequest(&apiv1.LoginRequest{Username: "nobody", Password: "wrong-password-123"}))
	wantCode(t, "unknown user", err, connect.CodeUnauthenticated)

	adminC := newAPIClient(t, base, roots)
	if u := adminC.login(t, ctx, "admin", adminPassword, admin.TOTPSecret); u.GetRole() != apiv1.Role_ROLE_ADMIN || u.GetUsername() != "admin" {
		t.Fatalf("unexpected admin user %v", u)
	}
	me, err := adminC.auth.Me(ctx, connect.NewRequest(&apiv1.MeRequest{}))
	if err != nil || me.Msg.GetUser().GetLastLoginAt() == nil {
		t.Fatalf("me: %v %v", me, err)
	}
	viewerC := newAPIClient(t, base, roots)
	viewerC.login(t, ctx, "viewer", viewerPassword, viewer.TOTPSecret)

	// --- enrollment tokens ----------------------------------------------------
	_, err = viewerC.server.CreateEnrollToken(ctx, connect.NewRequest(&apiv1.CreateEnrollTokenRequest{Name: agentServerName}))
	wantCode(t, "readonly creates token", err, connect.CodePermissionDenied)
	_, err = adminC.server.CreateEnrollToken(ctx, connect.NewRequest(&apiv1.CreateEnrollTokenRequest{Name: "Invalid Name"}))
	wantCode(t, "invalid token name", err, connect.CodeInvalidArgument)
	tokRes, err := adminC.server.CreateEnrollToken(ctx, connect.NewRequest(&apiv1.CreateEnrollTokenRequest{
		Name: agentServerName, Labels: map[string]string{"env": "test"}, TtlSeconds: 600,
	}))
	if err != nil {
		t.Fatalf("create enroll token: %v", err)
	}
	token := tokRes.Msg.GetToken()
	install := tokRes.Msg.GetInstallCommand()
	if strings.Contains(install, token) || !strings.Contains(install, "ZENITDECK_ENROLL_TOKEN") || !strings.Contains(install, "--ca "+app.CA.Fingerprint()) {
		t.Fatalf("unexpected install command %q", install)
	}

	// --- fake agent: register, connect, serve ---------------------------------
	agent, err := enrollFakeAgent(t, ctx, base, roots, token, app.CA.Fingerprint(), app.AgentAddr().String())
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	if _, err := enrollFakeAgent(t, ctx, base, roots, token, app.CA.Fingerprint(), app.AgentAddr().String()); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("token reuse: %v, want unauthenticated", err)
	}

	agentCtx, stopAgent := context.WithCancel(ctx)
	defer stopAgent()
	stream, closeConn, err := agent.connect(agentCtx)
	if err != nil {
		t.Fatalf("agent connect: %v", err)
	}
	defer closeConn()
	welcomed := make(chan struct{})
	agentDone := make(chan error, 1)
	go func() { agentDone <- agent.serve(t, stream, welcomed) }()
	select {
	case <-welcomed:
	case err := <-agentDone:
		t.Fatalf("agent ended before welcome: %v", err)
	case <-time.After(15 * time.Second):
		t.Fatal("no welcome")
	}

	// --- telemetry listener ------------------------------------------------------
	if body := scrape(t, app); !strings.Contains(body, "\nzenitdeck_agents_connected 1\n") ||
		!strings.Contains(body, `zenitdeck_agent_connections_total{result="accepted"} 1`) ||
		!strings.Contains(body, `zenitdeck_enroll_registrations_total{result="ok"} 1`) ||
		!strings.Contains(body, `zenitdeck_enroll_registrations_total{result="invalid_token"} 1`) ||
		!strings.Contains(body, "go_goroutines") || !strings.Contains(body, "zenitdeck_metrics_watch_subscribers 0") ||
		!strings.Contains(body, `zenitdeck_rpc_requests_total{code="ok",procedure="/zenitdeck.agent.v1.EnrollmentService/Register"} 1`) ||
		!strings.Contains(body, `zenitdeck_rpc_requests_total{code="unauthenticated",procedure="/zenitdeck.agent.v1.EnrollmentService/Register"} 1`) ||
		!strings.Contains(body, `zenitdeck_rpc_duration_seconds_count{procedure="/zenitdeck.api.v1.ServerService/CreateEnrollToken"}`) ||
		!strings.Contains(body, "zenitdeck_db_pool_max_connections ") || !strings.Contains(body, "zenitdeck_db_pool_acquire_waits_total ") ||
		!strings.Contains(body, `zenitdeck_build_info{commit=`) {
		t.Fatalf("unexpected telemetry:\n%s", body)
	}
	// Job engine, alerting, terminal and data stream metrics are wired.
	body := scrape(t, app)
	for _, want := range []string{
		`zenitdeck_jobs_queued{kind="drift.check"} `, `zenitdeck_jobs_running 0`,
		`zenitdeck_jobs_finished_total{kind="updates.refresh",result="succeeded"} `,
		`zenitdeck_jobs_lease_expired_total{action="requeued"} `,
		`zenitdeck_alert_notify_queue_length 0`, `zenitdeck_alert_notifications_total{channel_kind="smtp",result="sent"} 0`,
		`zenitdeck_terminal_sessions_active 0`, `zenitdeck_terminal_tickets_outstanding 0`,
		`zenitdeck_terminal_sessions_total{reason="recording_limit"} 0`,
		`zenitdeck_data_streams{state="active"} `, `zenitdeck_data_stream_open_failures_total{reason="limit"} 0`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("telemetry misses %q", want)
		}
	}
	// /metrics is never served on the public listener.
	if code, _, _ := get("/metrics"); code == http.StatusOK {
		if _, body, _ := get("/metrics"); strings.Contains(body, "zenitdeck_agents_connected") {
			t.Fatal("panel metrics exposed on the public listener")
		}
	}

	// --- certificate renewal: a fresh certificate is not renewed --------------
	certsBefore := countAgentCerts(t, ctx, app, agent.id)
	if err := stream.Send(&agentv1.AgentMessage{Msg: &agentv1.AgentMessage_CertificateRequest{CertificateRequest: &agentv1.CertificateRequest{
		CsrPem: agent.csr(t),
	}}}); err != nil {
		t.Fatalf("send certificate request: %v", err)
	}
	waitFor(t, "renewal rejected as not due", func() bool {
		return strings.Contains(scrape(t, app), `zenitdeck_agent_cert_renewals_total{result="not_due"} 1`)
	})
	if n := countAgentCerts(t, ctx, app, agent.id); n != certsBefore {
		t.Fatalf("agent_certs grew from %d to %d after a premature renewal request", certsBefore, n)
	}
	if n := agent.renewals.Load(); n != 0 {
		t.Fatalf("fake agent received %d renewals for a fresh certificate", n)
	}

	got, err := adminC.server.GetServer(ctx, connect.NewRequest(&apiv1.GetServerRequest{Id: agent.id}))
	if err != nil {
		t.Fatalf("get server: %v", err)
	}
	srv := got.Msg.GetServer()
	if srv.GetStatus() != apiv1.ServerStatus_SERVER_STATUS_ONLINE || srv.GetName() != agentServerName ||
		srv.GetLabels()["env"] != "test" || srv.GetInventory().GetHostname() != "web01.example.org" ||
		srv.GetCapabilities().GetPackageManager() != "apt" || srv.GetAgentVersion() != "0.0.0-test" {
		t.Fatalf("unexpected server %v", srv)
	}

	list, err := viewerC.server.ListServers(ctx, connect.NewRequest(&apiv1.ListServersRequest{Labels: map[string]string{"env": "test"}}))
	if err != nil || len(list.Msg.GetServers()) != 1 {
		t.Fatalf("list with matching selector: %v %v", list, err)
	}
	list, err = viewerC.server.ListServers(ctx, connect.NewRequest(&apiv1.ListServersRequest{Labels: map[string]string{"env": "prod"}}))
	if err != nil || len(list.Msg.GetServers()) != 0 {
		t.Fatalf("list with other selector: %v %v", list, err)
	}

	// --- labels ---------------------------------------------------------------
	_, err = viewerC.server.UpdateServerLabels(ctx, connect.NewRequest(&apiv1.UpdateServerLabelsRequest{Id: agent.id, Labels: map[string]string{"env": "prod"}}))
	wantCode(t, "readonly updates labels", err, connect.CodePermissionDenied)
	upd, err := adminC.server.UpdateServerLabels(ctx, connect.NewRequest(&apiv1.UpdateServerLabelsRequest{Id: agent.id, Labels: map[string]string{"env": "prod", "role": "game"}}))
	if err != nil || upd.Msg.GetServer().GetLabels()["role"] != "game" || len(upd.Msg.GetServer().GetLabels()) != 2 {
		t.Fatalf("update labels: %v %v", upd, err)
	}

	// --- ping -----------------------------------------------------------------
	_, err = viewerC.server.PingServer(ctx, connect.NewRequest(&apiv1.PingServerRequest{Id: agent.id}))
	wantCode(t, "readonly pings", err, connect.CodePermissionDenied)
	for i := 0; i < 2; i++ {
		if _, err := adminC.server.PingServer(ctx, connect.NewRequest(&apiv1.PingServerRequest{Id: agent.id})); err != nil {
			t.Fatalf("ping %d: %v", i, err)
		}
	}
	if n := agent.pings.Load(); n != 2 {
		t.Fatalf("agent answered %d pings, want 2", n)
	}

	// --- action signing key rotation (keys rotate --stage / --activate) ------
	oldKey, _ := app.Signer.KeyIDs()
	if _, err := app.ActivateSigningKey(ctx, oldKey, 0); err == nil {
		t.Fatal("activate without a staged key succeeded")
	}
	staged, err := app.StageSigningKey(ctx)
	if err != nil {
		t.Fatalf("stage: %v", err)
	}
	if _, err := app.StageSigningKey(ctx); err == nil {
		t.Fatal("second stage succeeded")
	}
	if err := app.ReloadSigningKeys(ctx); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "staged key set", func() bool { return len(agent.acceptedKeyUpdates()) == 1 })
	if ids := agent.acceptedKeyUpdates()[0]; len(ids) != 2 || ids[0] != oldKey || ids[1] != staged.NextKeyID {
		t.Fatalf("staged key set %v, want [%s %s]", ids, oldKey, staged.NextKeyID)
	}
	// Actions are still signed with the old key.
	if _, err := adminC.server.PingServer(ctx, connect.NewRequest(&apiv1.PingServerRequest{Id: agent.id})); err != nil {
		t.Fatalf("ping while staged: %v", err)
	}
	if _, err := app.ActivateSigningKey(ctx, "wrong", 0); err == nil {
		t.Fatal("activate with a wrong confirmation succeeded")
	}
	if _, err := app.ActivateSigningKey(ctx, staged.NextKeyID, 0); err != nil {
		t.Fatalf("activate: %v", err)
	}
	if err := app.ReloadSigningKeys(ctx); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "activated key set", func() bool { return len(agent.acceptedKeyUpdates()) == 2 })
	if ids := agent.acceptedKeyUpdates()[1]; len(ids) != 1 || ids[0] != staged.NextKeyID {
		t.Fatalf("activated key set %v, want [%s]", ids, staged.NextKeyID)
	}
	if n := agent.rejectedKeyUpdates.Load(); n != 0 {
		t.Fatalf("agent rejected %d key sets", n)
	}
	// Actions are now signed with the new key, which the agent accepts.
	if _, err := adminC.server.PingServer(ctx, connect.NewRequest(&apiv1.PingServerRequest{Id: agent.id})); err != nil {
		t.Fatalf("ping after rotation: %v", err)
	}
	if n := agent.pings.Load(); n != 4 {
		t.Fatalf("agent answered %d pings, want 4", n)
	}

	// --- delete ---------------------------------------------------------------
	_, err = viewerC.server.DeleteServer(ctx, connect.NewRequest(&apiv1.DeleteServerRequest{Id: agent.id, ConfirmName: agentServerName}))
	wantCode(t, "readonly deletes", err, connect.CodePermissionDenied)
	_, err = adminC.server.DeleteServer(ctx, connect.NewRequest(&apiv1.DeleteServerRequest{Id: agent.id, ConfirmName: "web02"}))
	wantCode(t, "delete with wrong confirm name", err, connect.CodeFailedPrecondition)
	if _, err := adminC.server.GetServer(ctx, connect.NewRequest(&apiv1.GetServerRequest{Id: agent.id})); err != nil {
		t.Fatalf("server vanished after rejected delete: %v", err)
	}
	if _, err := adminC.server.DeleteServer(ctx, connect.NewRequest(&apiv1.DeleteServerRequest{Id: agent.id, ConfirmName: agentServerName})); err != nil {
		t.Fatalf("delete: %v", err)
	}
	select {
	case err := <-agentDone:
		if err == nil {
			t.Fatal("agent stream ended without error after delete")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("agent was not disconnected after delete")
	}
	_, err = adminC.server.GetServer(ctx, connect.NewRequest(&apiv1.GetServerRequest{Id: agent.id}))
	wantCode(t, "get deleted server", err, connect.CodeNotFound)

	// The revoked certificate must not be accepted again.
	stream2, closeConn2, err := agent.connect(agentCtx)
	if err == nil {
		defer closeConn2()
		_, err = stream2.Recv()
	}
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("reconnect with revoked certificate: %v, want PermissionDenied", err)
	}

	// --- logout ---------------------------------------------------------------
	if _, err := viewerC.auth.Logout(ctx, connect.NewRequest(&apiv1.LogoutRequest{})); err != nil {
		t.Fatalf("logout: %v", err)
	}
	_, err = viewerC.auth.Me(ctx, connect.NewRequest(&apiv1.MeRequest{}))
	wantCode(t, "me after logout", err, connect.CodeUnauthenticated)

	// --- shutdown with an open WatchLatest stream ------------------------------
	metricsC := apiv1connect.NewMetricsServiceClient(adminC.http, base)
	watchCtx, stopWatch := context.WithCancel(ctx)
	defer stopWatch()
	watch, err := metricsC.WatchLatest(watchCtx, connect.NewRequest(&apiv1.WatchLatestRequest{}))
	if err != nil {
		t.Fatalf("watch latest: %v", err)
	}
	watchDone := make(chan error, 1)
	go func() {
		for watch.Receive() {
		}
		watchDone <- watch.Err()
	}()
	waitFor(t, "watch subscription", func() bool { return app.MetricsHub.Subscribers() == 1 })
	start := time.Now()
	stopServe()
	stopped = true
	select {
	case err := <-served:
		if err != nil {
			t.Fatalf("serve: %v", err)
		}
	case <-time.After(cfg.HTTP.ShutdownTimeout.Duration + 5*time.Second):
		t.Fatal("serve did not return")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("shutdown with an open stream took %s (shutdown_timeout %s)", d, cfg.HTTP.ShutdownTimeout.Duration)
	}
	if logs.count("http shutdown") != 0 {
		t.Fatal("http shutdown warning logged: the stream held the shutdown")
	}
	select {
	case err := <-watchDone:
		if err != nil && connect.CodeOf(err) != connect.CodeUnavailable {
			t.Fatalf("watch stream ended with %v, want a clean end or unavailable", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("watch stream did not end")
	}

	// --- audit ----------------------------------------------------------------
	broken, err := app.VerifyAudit(ctx)
	if err != nil || broken != 0 {
		t.Fatalf("audit chain: broken=%d err=%v", broken, err)
	}
	rows, err := app.Q.ListAuditChain(ctx)
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	for _, r := range rows {
		counts[r.Action+"/"+r.Result]++
	}
	for _, want := range []string{
		"user.create/ok", "auth.login/ok", "auth.login/denied", "auth.totp/ok", "enroll_token.create/ok",
		"agent.register/ok", "agent.register/denied", "server.update_labels/ok", "server.ping/ok",
		"signing_key.stage/ok", "signing_key.activate/ok", "signing_key.activate/error",
		"server.delete/denied", "server.delete/ok", "authz.denied/denied", "auth.logout/ok",
	} {
		if counts[want] == 0 {
			t.Errorf("no audit entry %s (have %v)", want, counts)
		}
	}
}

// writeReleaseFiles creates a minimal release directory (see docs/RELEASES.md).
func writeReleaseFiles(t *testing.T, dir string) {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{
		"release.pub":             pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}),
		"agent/latest":            []byte("1.0.0\n"),
		"agent/1.0.0/SHA256SUMS":  []byte("0000  zenitdeck-agent-linux-amd64\n"),
		"agent/1.0.0/placeholder": []byte("x"),
	}
	for name, data := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// capturingHandler forwards records and counts them by message.
type capturingHandler struct {
	slog.Handler
	mu   sync.Mutex
	msgs map[string]int
}

func (h *capturingHandler) Handle(ctx context.Context, r slog.Record) error {
	h.mu.Lock()
	if h.msgs == nil {
		h.msgs = map[string]int{}
	}
	h.msgs[r.Message]++
	h.mu.Unlock()
	return h.Handler.Handle(ctx, r)
}

func (h *capturingHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &capturingWrapper{Handler: h.Handler.WithAttrs(attrs), root: h}
}

func (h *capturingHandler) WithGroup(name string) slog.Handler {
	return &capturingWrapper{Handler: h.Handler.WithGroup(name), root: h}
}

func (h *capturingHandler) count(msg string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.msgs[msg]
}

// capturingWrapper is a derived handler that counts into its root.
type capturingWrapper struct {
	slog.Handler
	root *capturingHandler
}

func (w *capturingWrapper) Handle(ctx context.Context, r slog.Record) error {
	w.root.mu.Lock()
	if w.root.msgs == nil {
		w.root.msgs = map[string]int{}
	}
	w.root.msgs[r.Message]++
	w.root.mu.Unlock()
	return w.Handler.Handle(ctx, r)
}

func (w *capturingWrapper) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &capturingWrapper{Handler: w.Handler.WithAttrs(attrs), root: w.root}
}

func (w *capturingWrapper) WithGroup(name string) slog.Handler {
	return &capturingWrapper{Handler: w.Handler.WithGroup(name), root: w.root}
}

// scrape fetches the telemetry listener.
func scrape(t *testing.T, app *server.App) string {
	t.Helper()
	addr := app.TelemetryAddr()
	if addr == nil {
		t.Fatal("telemetry listener disabled")
	}
	resp, err := http.Get("http://" + addr.String() + "/metrics")
	if err != nil {
		t.Fatalf("scrape: %v", err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("scrape: %d %v", resp.StatusCode, err)
	}
	return string(b)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func countAgentCerts(t *testing.T, ctx context.Context, app *server.App, agentID string) int {
	t.Helper()
	var n int
	if err := app.Pool.QueryRow(ctx, "SELECT count(*) FROM agent_certs WHERE agent_id = $1", agentID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// csr creates a renewal CSR with the agent key.
func (f *fakeAgent) csr(t *testing.T) []byte {
	t.Helper()
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, f.key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})
}
