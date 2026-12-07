package server_test

// Feature checks of the end-to-end test (TestEndToEndRealAgent) for Phase 1
// steps 3-7, run against the real agent binary. The test environment has no
// systemd/D-Bus and no package manager the test may use, so those paths
// assert the error mapping; the journal comes from a fake journalctl, the
// terminal runs a real login shell of the current user in a PTY and alert
// notifications go to a fake Telegram Bot API.

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/coder/websocket"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

// fakeJournalLines are printed by the fake journalctl (journalctl -o json).
var fakeJournalLines = []string{
	`{"__CURSOR":"s=e2e;i=1","__REALTIME_TIMESTAMP":"1700000000000000","PRIORITY":"6","_SYSTEMD_UNIT":"e2e.service","SYSLOG_IDENTIFIER":"e2e","_PID":"42","MESSAGE":"e2e journal line one"}`,
	`{"__CURSOR":"s=e2e;i=2","__REALTIME_TIMESTAMP":"1700000001000000","PRIORITY":"3","_SYSTEMD_UNIT":"e2e.service","SYSLOG_IDENTIFIER":"e2e","_PID":"42","MESSAGE":"e2e journal line two"}`,
}

// writeFakeJournalctl writes a journalctl replacement that prints
// fakeJournalLines and, with --follow, one more line and then keeps running
// like journalctl -f until it is killed.
func writeFakeJournalctl(t *testing.T, dir string) string {
	t.Helper()
	var b strings.Builder
	b.WriteString("#!/bin/sh\n# Fake journalctl of the end-to-end test.\nfollow=\n")
	b.WriteString("for a in \"$@\"; do [ \"$a\" = \"--follow\" ] && follow=1; done\n")
	for _, l := range fakeJournalLines {
		fmt.Fprintf(&b, "printf '%%s\\n' '%s'\n", l)
	}
	b.WriteString("if [ -n \"$follow\" ]; then\n")
	b.WriteString(`  printf '%s\n' '{"__CURSOR":"s=e2e;i=3","__REALTIME_TIMESTAMP":"1700000002000000","PRIORITY":"6","_SYSTEMD_UNIT":"e2e.service","MESSAGE":"e2e journal follow line"}'` + "\n")
	b.WriteString("  exec sleep 600\nfi\n")
	p := filepath.Join(dir, "journalctl")
	if err := os.WriteFile(p, []byte(b.String()), 0o755); err != nil { // #nosec G306 -- test executable
		t.Fatal(err)
	}
	return p
}

// checkServicesAndLogs covers ServiceUnitService: unit listing needs systemd
// over D-Bus (absent here, so the agent's error is mapped to
// FailedPrecondition), the journal query and the live log stream run through
// the signed action and data stream paths.
func checkServicesAndLogs(t *testing.T, ctx context.Context, viewer, admin *http.Client, base, serverID string) {
	t.Helper()
	units := apiv1connect.NewServiceUnitServiceClient(viewer, base)
	_, err := units.ListUnits(ctx, connect.NewRequest(&apiv1.ListUnitsRequest{ServerId: serverID}))
	if _, statErr := os.Stat("/run/systemd/system"); statErr == nil {
		// The host runs systemd (CI runners do), so the agent may list real units.
		if err != nil && connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Fatalf("list units on a systemd host: %v", err)
		}
	} else {
		wantCode(t, "list units without systemd", err, connect.CodeFailedPrecondition)
	}
	_, err = units.ControlUnit(ctx, connect.NewRequest(&apiv1.ControlUnitRequest{
		ServerId: serverID, Unit: "nginx.service", Op: agentv1.UnitOperation_UNIT_OPERATION_RESTART,
	}))
	wantCode(t, "control unit as readonly", err, connect.CodePermissionDenied)
	_, err = apiv1connect.NewServiceUnitServiceClient(admin, base).ControlUnit(ctx, connect.NewRequest(&apiv1.ControlUnitRequest{
		ServerId: serverID, Unit: "zenitdeck-agent.service", Op: agentv1.UnitOperation_UNIT_OPERATION_STOP,
	}))
	// The agent refuses in its Validate step and only reports "invalid parameters".
	wantCode(t, "stop the protected agent unit", err, connect.CodeInvalidArgument)

	q, err := units.QueryJournal(ctx, connect.NewRequest(&apiv1.QueryJournalRequest{ServerId: serverID, Unit: "e2e.service", Limit: 10}))
	if err != nil {
		t.Fatalf("query journal: %v", err)
	}
	if got := q.Msg.GetEntries(); len(got) != 2 || got[0].GetMessage() != "e2e journal line one" ||
		got[1].GetPriority() != 3 || got[1].GetUnit() != "e2e.service" || got[1].GetPid() != 42 {
		t.Fatalf("journal entries %v", got)
	}

	fctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	follow, err := units.FollowJournal(fctx, connect.NewRequest(&apiv1.FollowJournalRequest{ServerId: serverID, Backlog: 10}))
	if err != nil {
		t.Fatalf("follow journal: %v", err)
	}
	var msgs []string
	for len(msgs) < 3 && follow.Receive() {
		for _, e := range follow.Msg().GetEntries() {
			msgs = append(msgs, e.GetMessage())
		}
	}
	cancel()
	_ = follow.Close()
	if len(msgs) < 3 || msgs[2] != "e2e journal follow line" {
		t.Fatalf("followed %v (err %v)", msgs, follow.Err())
	}
}

// checkUpdates covers the job engine and UpdateService: the agent has no
// package manager (packages.manager "none"), so the refresh job runs, is
// rejected by the agent (its Validate step; the agent only reports "invalid
// parameters") and ends failed without retrying.
func checkUpdates(t *testing.T, ctx context.Context, viewer, admin *http.Client, base, serverID string) {
	t.Helper()
	_, err := apiv1connect.NewUpdateServiceClient(viewer, base).RefreshUpdates(ctx, connect.NewRequest(&apiv1.RefreshUpdatesRequest{ServerId: serverID}))
	wantCode(t, "refresh as readonly", err, connect.CodePermissionDenied)
	upd := apiv1connect.NewUpdateServiceClient(admin, base)
	res, err := upd.RefreshUpdates(ctx, connect.NewRequest(&apiv1.RefreshUpdatesRequest{ServerId: serverID}))
	if err != nil {
		t.Fatalf("refresh updates: %v", err)
	}
	job := waitJob(t, ctx, admin, base, res.Msg.GetJobId())
	if job.GetState() != apiv1.JobState_JOB_STATE_FAILED || !strings.Contains(job.GetError(), "rejected by agent") {
		t.Fatalf("refresh job %v", job)
	}
	if job.GetKind() != "updates.refresh" || job.GetTargetId() != serverID || job.GetAttempts() != 1 {
		t.Fatalf("refresh job target %v", job)
	}
	// WatchJob replays the job's events up to the final state.
	wctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	watch, err := upd.WatchJob(wctx, connect.NewRequest(&apiv1.WatchJobRequest{JobId: job.GetId()}))
	if err != nil {
		t.Fatalf("watch job: %v", err)
	}
	final := false
	for watch.Receive() {
		if ev := watch.Msg(); ev.GetKind() == apiv1.JobEventKind_JOB_EVENT_KIND_STATE && ev.GetState() == apiv1.JobState_JOB_STATE_FAILED {
			final = true
			break
		}
	}
	_ = watch.Close()
	if !final {
		t.Fatalf("watch job ended without final event: %v", watch.Err())
	}
}

// waitJob polls a job until it reached a final state.
func waitJob(t *testing.T, ctx context.Context, hc *http.Client, base, jobID string) *apiv1.Job {
	t.Helper()
	upd := apiv1connect.NewUpdateServiceClient(hc, base)
	var job *apiv1.Job
	eventually(t, "job "+jobID+" finished", 60*time.Second, func() error {
		res, err := upd.GetJob(ctx, connect.NewRequest(&apiv1.GetJobRequest{JobId: jobID}))
		if err != nil {
			return err
		}
		job = res.Msg.GetJob()
		switch job.GetState() {
		case apiv1.JobState_JOB_STATE_SUCCEEDED, apiv1.JobState_JOB_STATE_FAILED, apiv1.JobState_JOB_STATE_CANCELED:
			return nil
		}
		return fmt.Errorf("state %v", job.GetState())
	})
	return job
}

// checkClusters covers logical clusters: membership (and the ListServers
// cluster filter), a sysctl drift check through the job engine and the agent
// (read only, the test never changes kernel parameters) and maintenance
// windows.
func checkClusters(t *testing.T, ctx context.Context, viewer, admin *http.Client, base, serverID string) {
	t.Helper()
	lc := apiv1connect.NewLogicalClusterServiceClient(admin, base)
	cl, err := lc.CreateCluster(ctx, connect.NewRequest(&apiv1.CreateClusterRequest{
		Name: "e2e-cluster", Type: "generic", Members: []*apiv1.MemberSpec{{ServerId: serverID}},
	}))
	if err != nil {
		t.Fatalf("create cluster: %v", err)
	}
	clusterID := cl.Msg.GetCluster().GetId()
	srv := apiv1connect.NewServerServiceClient(viewer, base)
	list, err := srv.ListServers(ctx, connect.NewRequest(&apiv1.ListServersRequest{ClusterId: clusterID}))
	if err != nil || len(list.Msg.GetServers()) != 1 || list.Msg.GetServers()[0].GetId() != serverID {
		t.Fatalf("servers of the cluster: %v %v", list, err)
	}
	_, err = srv.ListServers(ctx, connect.NewRequest(&apiv1.ListServersRequest{ClusterId: "nope"}))
	wantCode(t, "list servers with invalid cluster id", err, connect.CodeInvalidArgument)

	// One item matches the running kernel, the other one cannot.
	put := func(name string, values map[string]string) string {
		spec, _ := json.Marshal(map[string]any{"values": values})
		res, err := lc.PutConfigItem(ctx, connect.NewRequest(&apiv1.PutConfigItemRequest{
			ClusterId: clusterID, Name: name, Kind: "sysctl", SpecJson: string(spec),
		}))
		if err != nil {
			t.Fatalf("put config item %s: %v", name, err)
		}
		return res.Msg.GetItem().GetId()
	}
	inSync := put("ostype", map[string]string{"kernel.ostype": "Linux"})
	drifted := put("hostname", map[string]string{"kernel.hostname": "zenitdeck-e2e-never-this-host"})

	check, err := lc.CheckDrift(ctx, connect.NewRequest(&apiv1.CheckDriftRequest{ClusterId: clusterID}))
	if err != nil {
		t.Fatalf("check drift: %v", err)
	}
	if job := waitJob(t, ctx, admin, base, check.Msg.GetJobId()); job.GetState() != apiv1.JobState_JOB_STATE_SUCCEEDED {
		t.Fatalf("drift job %v", job)
	}
	report, err := apiv1connect.NewLogicalClusterServiceClient(viewer, base).GetDriftReport(ctx,
		connect.NewRequest(&apiv1.GetDriftReportRequest{ClusterId: clusterID}))
	if err != nil {
		t.Fatalf("drift report: %v", err)
	}
	byItem := map[string]*apiv1.DriftEntry{}
	for _, e := range report.Msg.GetEntries() {
		byItem[e.GetItemId()] = e
	}
	if e := byItem[inSync]; e == nil || !e.GetInSync() || e.GetError() != "" {
		t.Fatalf("in-sync item: %v (report %v)", e, report.Msg)
	}
	if e := byItem[drifted]; e == nil || e.GetInSync() || len(e.GetDiffs()) != 1 || e.GetDiffs()[0].GetExpected() != "zenitdeck-e2e-never-this-host" {
		t.Fatalf("drifted item: %v (report %v)", e, report.Msg)
	}

	mt := apiv1connect.NewMaintenanceServiceClient(admin, base)
	if _, err := mt.SetMaintenance(ctx, connect.NewRequest(&apiv1.SetMaintenanceRequest{
		ServerId: serverID, Until: timestampIn(time.Hour), Reason: "e2e maintenance",
	})); err != nil {
		t.Fatalf("set maintenance: %v", err)
	}
	windows, err := apiv1connect.NewMaintenanceServiceClient(viewer, base).ListMaintenance(ctx, connect.NewRequest(&apiv1.ListMaintenanceRequest{}))
	if err != nil || len(windows.Msg.GetWindows()) != 1 || windows.Msg.GetWindows()[0].GetReason() != "e2e maintenance" {
		t.Fatalf("maintenance windows: %v %v", windows, err)
	}
	if _, err := mt.ClearMaintenance(ctx, connect.NewRequest(&apiv1.ClearMaintenanceRequest{ServerId: serverID})); err != nil {
		t.Fatalf("clear maintenance: %v", err)
	}
}

// checkTerminal opens a web terminal through ticket and WebSocket, runs a
// command in the real login shell of loginUser and reads the recording.
func checkTerminal(t *testing.T, ctx context.Context, admin *apiClient, base string, serverID, loginUser string) {
	t.Helper()
	term := apiv1connect.NewTerminalServiceClient(admin.http, base)
	ticket, err := term.CreateTerminalTicket(ctx, connect.NewRequest(&apiv1.CreateTerminalTicketRequest{
		ServerId: serverID, Cols: 100, Rows: 30, LoginUser: loginUser,
	}))
	if err != nil {
		t.Fatalf("create terminal ticket: %v", err)
	}
	// Same cookies and roots as the API client, HTTP/1.1 for the upgrade.
	tr := admin.http.Transport.(*http.Transport).Clone()
	tr.ForceAttemptHTTP2 = false
	tr.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	hc := &http.Client{Jar: admin.http.Jar, Transport: tr}
	wsURL := "wss" + strings.TrimPrefix(base, "https") + ticket.Msg.GetWebsocketPath() + "?ticket=" + ticket.Msg.GetTicket()
	wctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(wctx, wsURL, &websocket.DialOptions{HTTPClient: hc, HTTPHeader: http.Header{"Origin": {base}}})
	if err != nil {
		t.Fatalf("terminal websocket: %v", err)
	}
	defer conn.CloseNow()

	type control struct {
		Type      string `json:"type"`
		Code      *int32 `json:"code"`
		Message   string `json:"message"`
		SessionID string `json:"session_id"`
	}
	var (
		output    strings.Builder
		sessionID string
		exitCode  *int32
		sent      bool
	)
	for exitCode == nil {
		typ, data, err := conn.Read(wctx)
		if err != nil {
			t.Fatalf("terminal read: %v (output %q)", err, output.String())
		}
		if typ == websocket.MessageBinary {
			output.Write(data)
			continue
		}
		var m control
		if err := json.Unmarshal(data, &m); err != nil {
			t.Fatalf("terminal control message %q: %v", data, err)
		}
		switch m.Type {
		case "ready":
			sessionID = m.SessionID
		case "exit":
			exitCode = m.Code
			if exitCode == nil {
				t.Fatalf("exit without code: %s", data)
			}
		case "error":
			t.Fatalf("terminal error: %s (output %q)", m.Message, output.String())
		}
		if sessionID != "" && !sent {
			// The arithmetic keeps the echoed input from matching the marker.
			if err := conn.Write(wctx, websocket.MessageBinary, []byte("echo zd-e2e-$((6*7)); exit 3\n")); err != nil {
				t.Fatalf("terminal write: %v", err)
			}
			sent = true
		}
	}
	if *exitCode != 3 || !strings.Contains(output.String(), "zd-e2e-42") {
		t.Fatalf("terminal exit %d, output %q", *exitCode, output.String())
	}
	_ = conn.Close(websocket.StatusNormalClosure, "")

	var sess *apiv1.TerminalSession
	eventually(t, "terminal session recorded", 30*time.Second, func() error {
		res, err := term.ListSessions(ctx, connect.NewRequest(&apiv1.ListTerminalSessionsRequest{ServerId: serverID}))
		if err != nil {
			return err
		}
		for _, s := range res.Msg.GetSessions() {
			if s.GetId() == sessionID && s.GetEndedAt() != nil {
				sess = s
				return nil
			}
		}
		return fmt.Errorf("session %s not ended yet", sessionID)
	})
	if sess.GetExitCode() != 3 || sess.GetLoginUser() != loginUser || sess.GetEndReason() != "exit" {
		t.Fatalf("terminal session %v", sess)
	}
	rec, err := term.GetRecording(ctx, connect.NewRequest(&apiv1.GetTerminalRecordingRequest{SessionId: sessionID}))
	if err != nil {
		t.Fatalf("get recording: %v", err)
	}
	var cast strings.Builder
	for rec.Receive() {
		cast.Write(rec.Msg().GetData())
	}
	if err := rec.Err(); err != nil {
		t.Fatalf("read recording: %v", err)
	}
	if !strings.HasPrefix(cast.String(), `{"version":2`) || !strings.Contains(cast.String(), "zd-e2e-42") {
		t.Fatalf("recording %q", cast.String())
	}
}

// fakeTelegram is a Telegram Bot API stand-in that records sendMessage calls.
type fakeTelegram struct {
	srv    *httptest.Server
	caFile string
	mu     sync.Mutex
	texts  []string
}

const fakeBotToken = "123456:e2e-bot-token-abcdefghijklmnop"

func newFakeTelegram(t *testing.T) *fakeTelegram {
	t.Helper()
	f := &fakeTelegram{}
	f.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/bot"+fakeBotToken+"/sendMessage" {
			http.Error(w, `{"ok":false,"description":"not found"}`, http.StatusNotFound)
			return
		}
		var body struct {
			ChatID string `json:"chat_id"`
			Text   string `json:"text"`
		}
		data, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(data, &body); err != nil || body.ChatID != "-100123" {
			http.Error(w, `{"ok":false,"description":"bad request"}`, http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.texts = append(f.texts, body.Text)
		f.mu.Unlock()
		_, _ = w.Write([]byte(`{"ok":true,"result":{}}`))
	}))
	t.Cleanup(f.srv.Close)
	f.caFile = filepath.Join(t.TempDir(), "telegram-ca.pem")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.srv.Certificate().Raw})
	if err := os.WriteFile(f.caFile, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

// received reports whether a message containing s arrived.
func (f *fakeTelegram) received(s string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, txt := range f.texts {
		if strings.Contains(txt, s) {
			return true
		}
	}
	return false
}

// setupOfflineAlert creates a Telegram channel (checked with TestChannel) and
// a server_offline rule for the server; it returns the rule id.
func setupOfflineAlert(t *testing.T, ctx context.Context, admin *http.Client, base, serverID string, tg *fakeTelegram) string {
	t.Helper()
	al := apiv1connect.NewAlertServiceClient(admin, base)
	ch, err := al.CreateChannel(ctx, connect.NewRequest(&apiv1.CreateAlertChannelRequest{Channel: &apiv1.AlertChannel{
		Name: "e2e telegram", Kind: apiv1.AlertChannelKind_ALERT_CHANNEL_KIND_TELEGRAM, Enabled: true,
		Config: &apiv1.AlertChannel_Telegram{Telegram: &apiv1.AlertTelegramConfig{BotToken: fakeBotToken, ChatId: "-100123"}},
	}}))
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	test, err := al.TestChannel(ctx, connect.NewRequest(&apiv1.TestAlertChannelRequest{ChannelId: ch.Msg.GetChannel().GetId()}))
	if err != nil || !test.Msg.GetOk() {
		t.Fatalf("test channel: %v %v", test, err)
	}
	if !tg.received("") {
		t.Fatal("test message did not reach the fake Telegram API")
	}
	rule, err := al.CreateRule(ctx, connect.NewRequest(&apiv1.CreateAlertRuleRequest{Rule: &apiv1.AlertRule{
		Name:                  "e2e server offline",
		Scope:                 &apiv1.AlertScope{Selector: &apiv1.AlertScope_ServerIds{ServerIds: &apiv1.AlertServerIDs{Ids: []string{serverID}}}},
		Condition:             &apiv1.AlertCondition{Kind: &apiv1.AlertCondition_ServerOffline{ServerOffline: &apiv1.AlertServerOffline{}}},
		Severity:              apiv1.AlertSeverity_ALERT_SEVERITY_CRITICAL,
		ChannelIds:            []string{ch.Msg.GetChannel().GetId()},
		Enabled:               true,
		SendResolved:          true,
		Description:           "end-to-end test",
		RepeatIntervalSeconds: 0,
	}}))
	if err != nil {
		t.Fatalf("create rule: %v", err)
	}
	return rule.Msg.GetRule().GetId()
}

// waitAlertState waits until the rule's alert for the server is in state.
func waitAlertState(t *testing.T, ctx context.Context, viewer *http.Client, base, ruleID, serverID string, state apiv1.AlertState) {
	t.Helper()
	al := apiv1connect.NewAlertServiceClient(viewer, base)
	eventually(t, "alert "+state.String(), 30*time.Second, func() error {
		res, err := al.ListAlerts(ctx, connect.NewRequest(&apiv1.ListAlertsRequest{RuleId: ruleID, States: []apiv1.AlertState{state}}))
		if err != nil {
			return err
		}
		for _, a := range res.Msg.GetAlerts() {
			if a.GetServerId() == serverID {
				return nil
			}
		}
		return fmt.Errorf("%d alerts in state %v", len(res.Msg.GetAlerts()), state)
	})
}

// timestampIn returns now+d as a protobuf timestamp.
func timestampIn(d time.Duration) *timestamppb.Timestamp {
	return timestamppb.New(time.Now().Add(d))
}
