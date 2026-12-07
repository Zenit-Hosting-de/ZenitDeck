package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/server"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

// freePort returns a currently unused TCP port on 127.0.0.1. The panel needs
// the ports before it starts because public_url and the agent endpoint handed
// out at enrollment contain them.
func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// buildAgent compiles the real node agent binary from ../agent.
func buildAgent(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "zenitdeck-agent")
	agentDir, err := filepath.Abs(filepath.Join("..", "..", "..", "agent"))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "build", "-o", bin, "./cmd/zenitdeck-agent")
	cmd.Dir = agentDir
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build agent: %v\n%s", err, out)
	}
	return bin
}

// syncBuffer collects process output for assertions and test logs.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// agentProc is a running "zenitdeck-agent run" subprocess.
type agentProc struct {
	cmd    *exec.Cmd
	output *syncBuffer
	done   chan struct{}
}

func startAgent(t *testing.T, bin, cfgPath, stateDir string) *agentProc {
	t.Helper()
	p := &agentProc{output: &syncBuffer{}, done: make(chan struct{})}
	p.cmd = exec.Command(bin, "run", "--config", cfgPath, "--state-dir", stateDir)
	p.cmd.Stdout = p.output
	p.cmd.Stderr = p.output
	if err := p.cmd.Start(); err != nil {
		t.Fatalf("start agent: %v", err)
	}
	go func() { _ = p.cmd.Wait(); close(p.done) }()
	t.Cleanup(func() {
		p.kill()
		if t.Failed() {
			t.Logf("agent output:\n%s", p.output.String())
		}
	})
	return p
}

// kill terminates the agent hard (no graceful stream shutdown).
func (p *agentProc) kill() {
	select {
	case <-p.done:
		return
	default:
	}
	_ = p.cmd.Process.Kill()
	<-p.done
}

// eventually polls cond until it returns nil or the timeout expires.
func eventually(t *testing.T, what string, timeout time.Duration, cond func() error) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var err error
	for {
		if err = cond(); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %s: %v", what, err)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// TestEndToEndRealAgent runs the panel in-process against TimescaleDB and the
// real agent binary as a subprocess: enrollment over the internal-CA public
// TLS listener with CA pinning, the mTLS control stream, metrics, signed
// actions, offline detection, reconnect and revocation.
func TestEndToEndRealAgent(t *testing.T) {
	dsn := startPostgres(t)
	bin := buildAgent(t)
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()

	httpPort, agentPort := freePort(t), freePort(t)
	cfg := testConfig(t, dsn, t.TempDir())
	cfg.PublicURL = fmt.Sprintf("https://127.0.0.1:%d", httpPort)
	cfg.HTTP.Listen = fmt.Sprintf("127.0.0.1:%d", httpPort)
	cfg.Agent.Listen = fmt.Sprintf("127.0.0.1:%d", agentPort)
	cfg.Agent.Endpoint = fmt.Sprintf("127.0.0.1:%d", agentPort)
	cfg.Firewall.PanelPort = agentPort
	cfg.Kubernetes.ClusterAgentImage = e2eClusterAgentImage
	cfg.Agent.Hostnames = []string{"127.0.0.1"}
	// Short intervals so offline detection and metrics happen within seconds.
	cfg.Agent.HeartbeatIntervalSeconds = 1
	cfg.Agent.OfflineAfterMissedHeartbeats = 2
	cfg.Agent.MetricsIntervalSeconds = 1
	// Alerts: fast evaluation, notifications to a fake Telegram Bot API.
	tg := newFakeTelegram(t)
	cfg.Alerts.Enabled = true
	cfg.Alerts.EvaluationInterval.Duration = time.Second
	cfg.Alerts.StartupGrace.Duration = 0
	cfg.Alerts.Telegram.APIBaseURL = tg.srv.URL
	cfg.Alerts.Notify.CAFile = tg.caFile
	log := slog.New(slog.NewTextHandler(t.Output(), &slog.HandlerOptions{Level: slog.LevelInfo}))

	app, err := server.New(ctx, cfg, log)
	if err != nil {
		t.Fatalf("new app: %v", err)
	}
	defer app.Close()
	admin, err := app.CreateUser(ctx, "admin", "Admin", adminPassword, auth.RoleAdmin)
	if err != nil {
		t.Fatalf("create admin: %v", err)
	}
	viewer, err := app.CreateUser(ctx, "viewer", "", viewerPassword, auth.RoleReadonly)
	if err != nil {
		t.Fatalf("create viewer: %v", err)
	}
	if err := app.Listen(); err != nil {
		t.Fatal(err)
	}
	serveCtx, stopServe := context.WithCancel(ctx)
	served := make(chan error, 1)
	go func() { served <- app.Serve(serveCtx) }()
	defer func() {
		stopServe()
		if err := <-served; err != nil {
			t.Errorf("serve: %v", err)
		}
	}()

	base := cfg.PublicURL
	roots := app.CA.Pool()
	adminC := newAPIClient(t, base, roots)
	adminC.login(t, ctx, "admin", adminPassword, admin.TOTPSecret)
	viewerC := newAPIClient(t, base, roots)
	viewerC.login(t, ctx, "viewer", viewerPassword, viewer.TOTPSecret)
	metricsC := apiv1connect.NewMetricsServiceClient(viewerC.http, base)

	// --- enroll the real agent (unprivileged, temp paths) ---------------------
	tokRes, err := adminC.server.CreateEnrollToken(ctx, connect.NewRequest(&apiv1.CreateEnrollTokenRequest{
		Name: agentServerName, Labels: map[string]string{"env": "e2e"},
	}))
	if err != nil {
		t.Fatalf("create enroll token: %v", err)
	}
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "etc", "agent.json")
	stateDir := filepath.Join(dir, "state")
	// A pre-seeded agent.json keeps its local settings; enroll only fills "panel".
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	engine := newFakeEngine(t)
	// No package manager and no firewall (policy), a fake journalctl and the
	// terminal for the current user only.
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	seed, err := json.Marshal(map[string]any{
		"metrics": map[string]any{"interval_seconds": 1, "buffer_max_minutes": 5},
		"policy":  map[string]any{"terminal": true, "terminal_users": []string{me.Username}, "services": true, "system": true, "firewall": false, "users": false, "containers": true},
		// Containers against a fake engine; gameservers and backups are
		// missing from the policy and therefore off (fail-closed).
		"containers": map[string]any{"socket_path": engine.socket, "runtime": "auto", "compose_command": []string{writeFakeCompose(t, dir)},
			"events": map[string]any{"retry_seconds": 1}},
		"packages": map[string]any{"manager": "none"},
		"services": map[string]any{"journal": map[string]any{"journalctl_path": writeFakeJournalctl(t, dir)}},
		"log":      map[string]any{"level": "debug"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, seed, 0o644); err != nil {
		t.Fatal(err)
	}
	enroll := exec.CommandContext(ctx, bin, "enroll", "--panel", base, "--ca", app.CA.Fingerprint(),
		"--config", cfgPath, "--state-dir", stateDir)
	// The token travels in the environment, not in the process list.
	enroll.Env = append(os.Environ(), "ZENITDECK_ENROLL_TOKEN="+tokRes.Msg.GetToken())
	if out, err := enroll.CombinedOutput(); err != nil {
		t.Fatalf("agent enroll: %v\n%s", err, out)
	}
	// A wrong CA pin must be refused before the token is used.
	wrongPin := exec.CommandContext(ctx, bin, "enroll", "--panel", base, "--token", "zdt_unused",
		"--ca", "sha256:"+strings.Repeat("00", 32), "--config", filepath.Join(dir, "other.json"), "--state-dir", filepath.Join(dir, "other"))
	if out, err := wrongPin.CombinedOutput(); err == nil {
		t.Fatalf("enroll with wrong CA pin succeeded:\n%s", out)
	}

	agent := startAgent(t, bin, cfgPath, stateDir)

	// --- ONLINE with inventory --------------------------------------------------
	var serverID string
	eventually(t, "server online", 30*time.Second, func() error {
		list, err := viewerC.server.ListServers(ctx, connect.NewRequest(&apiv1.ListServersRequest{Labels: map[string]string{"env": "e2e"}}))
		if err != nil {
			return err
		}
		if len(list.Msg.GetServers()) != 1 {
			return fmt.Errorf("%d servers", len(list.Msg.GetServers()))
		}
		s := list.Msg.GetServers()[0]
		serverID = s.GetId()
		if s.GetStatus() != apiv1.ServerStatus_SERVER_STATUS_ONLINE {
			return fmt.Errorf("status %v", s.GetStatus())
		}
		inv := s.GetInventory()
		if inv.GetHostname() == "" || inv.GetKernel() == "" || inv.GetCpuCount() == 0 || inv.GetMemoryTotalBytes() == 0 {
			return fmt.Errorf("incomplete inventory %v", inv)
		}
		if c := s.GetCapabilities(); !c.GetTerminal() || !c.GetServices() || !c.GetSystem() || c.GetFirewall() || c.GetPackageManager() != "" {
			return fmt.Errorf("capabilities do not reflect the local policy: %v", s.GetCapabilities())
		}
		return phase3Capabilities(s.GetCapabilities())
	})

	// --- metrics: latest, live stream and history --------------------------------
	eventually(t, "latest metrics", 30*time.Second, func() error {
		res, err := metricsC.GetLatest(ctx, connect.NewRequest(&apiv1.GetLatestRequest{ServerIds: []string{serverID}}))
		if err != nil {
			return err
		}
		s := res.Msg.GetLatest()[serverID]
		if s == nil {
			return fmt.Errorf("no sample yet")
		}
		if s.GetMemTotalBytes() == 0 || s.GetUptimeSeconds() == 0 || s.GetProcessCount() == 0 {
			return fmt.Errorf("implausible sample %v", s)
		}
		return nil
	})
	watchCtx, stopWatch := context.WithTimeout(ctx, 15*time.Second)
	watch, err := metricsC.WatchLatest(watchCtx, connect.NewRequest(&apiv1.WatchLatestRequest{ServerIds: []string{serverID}}))
	if err != nil {
		t.Fatalf("watch latest: %v", err)
	}
	var watched []time.Time
	for len(watched) < 2 && watch.Receive() {
		if watch.Msg().GetServerId() != serverID {
			t.Fatalf("watch delivered server %q", watch.Msg().GetServerId())
		}
		watched = append(watched, watch.Msg().GetSample().GetTime().AsTime())
	}
	stopWatch()
	_ = watch.Close()
	if len(watched) < 2 || !watched[1].After(watched[0]) {
		t.Fatalf("watch latest delivered %v (err %v)", watched, watch.Err())
	}
	eventually(t, "range query", 30*time.Second, func() error {
		now := time.Now()
		res, err := metricsC.QueryRange(ctx, connect.NewRequest(&apiv1.QueryRangeRequest{
			ServerId: serverID, From: timestamppb.New(now.Add(-5 * time.Minute)), To: timestamppb.New(now),
			Fields:       []apiv1.MetricField{apiv1.MetricField_METRIC_FIELD_CPU, apiv1.MetricField_METRIC_FIELD_MEM_USED},
			IncludeDisks: true,
		}))
		if err != nil {
			return err
		}
		points := map[string]int{}
		for _, s := range res.Msg.GetSeries() {
			points[s.GetName()] = len(s.GetPoints())
		}
		if points["cpu"] < 2 || points["mem_used"] < 2 {
			return fmt.Errorf("points per series %v", points)
		}
		return nil
	})

	// --- signed action round trip -------------------------------------------------
	ping, err := adminC.server.PingServer(ctx, connect.NewRequest(&apiv1.PingServerRequest{Id: serverID}))
	if err != nil {
		t.Fatalf("ping: %v", err)
	}
	t.Logf("ping round trip %d ms", ping.Msg.GetRoundTripMs())

	serverStatus := func() (apiv1.ServerStatus, error) {
		res, err := viewerC.server.GetServer(ctx, connect.NewRequest(&apiv1.GetServerRequest{Id: serverID}))
		if err != nil {
			return 0, err
		}
		return res.Msg.GetServer().GetStatus(), nil
	}
	waitStatus := func(want apiv1.ServerStatus) {
		t.Helper()
		eventually(t, "status "+want.String(), 30*time.Second, func() error {
			got, err := serverStatus()
			if err != nil {
				return err
			}
			if got != want {
				return fmt.Errorf("status %v", got)
			}
			return nil
		})
	}

	// --- Phase 1 features (1.3 - 1.7) ----------------------------------------------
	checkServicesAndLogs(t, ctx, viewerC.http, adminC.http, base, serverID)
	checkUpdates(t, ctx, viewerC.http, adminC.http, base, serverID)
	checkClusters(t, ctx, viewerC.http, adminC.http, base, serverID)
	checkTerminal(t, ctx, adminC, base, serverID, me.Username)
	// --- Phase 1 steps 8-9 and Phase 2 -------------------------------------------
	checkAccounts(t, ctx, viewerC.http, adminC.http, base, serverID)
	checkFirewall(t, ctx, viewerC.http, adminC.http, base, serverID)
	checkKubernetes(t, ctx, viewerC.http, adminC.http, base, app.CA.Fingerprint())
	// --- Phase 3 ------------------------------------------------------------------
	checkContainers(t, ctx, viewerC.http, adminC.http, base, serverID, engine)
	checkAPITokens(t, ctx, adminC, base, serverID)
	checkPhase3Services(t, ctx, viewerC.http, adminC.http, base, serverID)
	ruleID := setupOfflineAlert(t, ctx, adminC.http, base, serverID, tg)

	// --- kill -> OFFLINE (alert fires), restart -> ONLINE (alert resolves) -------
	agent.kill()
	waitStatus(apiv1.ServerStatus_SERVER_STATUS_OFFLINE)
	waitAlertState(t, ctx, viewerC.http, base, ruleID, serverID, apiv1.AlertState_ALERT_STATE_FIRING)
	eventually(t, "offline notification", 30*time.Second, func() error {
		if !tg.received(agentServerName) {
			return errors.New("no notification naming the server yet")
		}
		return nil
	})
	agent = startAgent(t, bin, cfgPath, stateDir)
	waitStatus(apiv1.ServerStatus_SERVER_STATUS_ONLINE)
	waitAlertState(t, ctx, viewerC.http, base, ruleID, serverID, apiv1.AlertState_ALERT_STATE_RESOLVED)
	if _, err := adminC.server.PingServer(ctx, connect.NewRequest(&apiv1.PingServerRequest{Id: serverID})); err != nil {
		t.Fatalf("ping after restart: %v", err)
	}

	// --- delete -> reconnect rejected ---------------------------------------------
	if _, err := adminC.server.DeleteServer(ctx, connect.NewRequest(&apiv1.DeleteServerRequest{Id: serverID, ConfirmName: agentServerName})); err != nil {
		t.Fatalf("delete: %v", err)
	}
	_, err = viewerC.server.GetServer(ctx, connect.NewRequest(&apiv1.GetServerRequest{Id: serverID}))
	wantCode(t, "get deleted server", err, connect.CodeNotFound)
	eventually(t, "reconnect rejected", 30*time.Second, func() error {
		if out := agent.output.String(); !strings.Contains(out, "certificate not accepted") {
			return fmt.Errorf("agent not yet rejected")
		}
		return nil
	})
	list, err := viewerC.server.ListServers(ctx, connect.NewRequest(&apiv1.ListServersRequest{}))
	if err != nil || len(list.Msg.GetServers()) != 0 {
		t.Fatalf("servers after delete: %v %v", list, err)
	}
	latest, err := metricsC.GetLatest(ctx, connect.NewRequest(&apiv1.GetLatestRequest{ServerIds: []string{serverID}}))
	if err != nil {
		t.Fatalf("latest after delete: %v", err)
	}
	if s := latest.Msg.GetLatest()[serverID]; s != nil {
		t.Fatalf("latest sample of a deleted server served: %v", s)
	}
	agent.kill()

	// --- audit chain ----------------------------------------------------------------
	broken, err := app.VerifyAudit(ctx)
	if err != nil || broken != 0 {
		t.Fatalf("audit chain: broken=%d err=%v", broken, err)
	}
	rows, err := app.Q.ListAuditChain(ctx)
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	viaToken := 0
	for _, r := range rows {
		counts[r.Action+"/"+r.Result]++
		if strings.Contains(string(r.Details), `"via_api_token"`) {
			viaToken++
		}
	}
	// The authenticated API token requests of checkAPITokens that write an
	// audit entry (denied write, refused dangerous token) carry the token id.
	// Ticket procedures are refused before the token is authenticated.
	if viaToken < 2 {
		t.Errorf("%d audit entries with via_api_token, want at least 2", viaToken)
	}
	for _, want := range []string{"enroll_token.create/ok", "agent.register/ok", "server.ping/ok", "server.delete/ok", "api_token.create/ok", "api_token.revoke/ok"} {
		if counts[want] == 0 {
			t.Errorf("no audit entry %s (have %v)", want, counts)
		}
	}
}
