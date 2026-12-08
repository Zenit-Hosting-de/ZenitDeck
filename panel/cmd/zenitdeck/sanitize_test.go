package main

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
	"github.com/zenit-hosting-de/zenitdeck/proto/security"
)

func TestSafe(t *testing.T) {
	for in, want := range map[string]string{
		"read-only\nfs":                   "read-only fs",
		"  a\t b \r\n":                    "a b",
		"\x1b[31mred\x1b[0m \x1b]0;x\x07": "[31mred[0m ]0;x",
		"c1\u009bjunk":                    "c1junk",
		"raw\x9bbyte":                     "raw\ufffdbyte",
		"ünïcode ok 日本 🙂":                 "ünïcode ok 日本 🙂",
		"bidi\u202eevil\u2066x\u200f":     "bidievilx",
		"del\x7f nul\x00":                 "del nul",
		"plain":                           "plain",
		"":                                "",
		"\x1b":                            "",
		"nbsp\u00a0and\u2028line":         "nbsp and line",
	} {
		if got := safe(in); got != want {
			t.Errorf("safe(%q) = %q, want %q", in, got, want)
		}
	}
	if dash("\x1b\x07") != "-" {
		t.Error("dash of only control characters is not -")
	}
}

func TestSafeBlock(t *testing.T) {
	for in, want := range map[string]string{
		"a  b\nc\td\n":             "a  b\nc\td\n",
		"x\x1b[2Jy\r\n":            "x[2Jy\n",
		"\u009b1m\u202eok\x9b\n":   "1mok\ufffd\n",
		"Name:  Server härten 🙂\n": "Name:  Server härten 🙂\n",
	} {
		if got := safeBlock(in); got != want {
			t.Errorf("safeBlock(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestEscapeJSONText(t *testing.T) {
	in := "{\n  \"a\": \"x\u009by\u202ez\x9b\",\n\t\"b\": \"ä\"\n}"
	want := "{\n  \"a\": \"x\\u009by\\u202ez\\ufffd\",\n\t\"b\": \"ä\"\n}"
	if got := escapeJSONText(in); got != want {
		t.Errorf("escapeJSONText = %q, want %q", got, want)
	}
}

// evil is a server-provided string that tries to clear the screen, set the
// window title, write the clipboard (OSC 52), use the 8-bit CSI, reverse the
// text direction and start a new table row.
const evil = "x\x1b]52;c;cHduZWQ=\x07\x1b[2J\u009b31m\u202edrow\u2066\r\nnext\x00"

// evilClean is evil after safe.
const evilClean = "x]52;c;cHduZWQ=[2J31mdrow next"

// The hostile* fakes serve every read the CLI prints with evil in all
// free-text fields.
type (
	hostileAuth struct {
		apiv1connect.UnimplementedAuthServiceHandler
	}
	hostileServers struct {
		apiv1connect.UnimplementedServerServiceHandler
	}
	hostileUnits struct {
		apiv1connect.UnimplementedServiceUnitServiceHandler
	}
	hostileUpdates struct {
		apiv1connect.UnimplementedUpdateServiceHandler
	}
	hostileClusters struct {
		apiv1connect.UnimplementedLogicalClusterServiceHandler
	}
	hostileRollouts struct {
		apiv1connect.UnimplementedRolloutServiceHandler
	}
	hostileAlerts struct {
		apiv1connect.UnimplementedAlertServiceHandler
	}
	hostileK8s struct {
		apiv1connect.UnimplementedKubernetesServiceHandler
	}
	hostileTokens struct {
		apiv1connect.UnimplementedAPITokenServiceHandler
	}
	hostilePlaybooks struct {
		apiv1connect.UnimplementedPlaybookServiceHandler
	}
)

func (hostileAuth) Me(context.Context, *connect.Request[apiv1.MeRequest]) (*connect.Response[apiv1.MeResponse], error) {
	return connect.NewResponse(&apiv1.MeResponse{User: &apiv1.User{Username: evil}}), nil
}

func evilServer() *apiv1.Server {
	return &apiv1.Server{Id: serverID, Name: "web1", AgentVersion: evil, Labels: map[string]string{"env": evil},
		Inventory: &agentv1.Inventory{OsName: evil, OsVersion: evil, Hostname: evil, Kernel: evil, Arch: evil}}
}

func (hostileServers) ListServers(context.Context, *connect.Request[apiv1.ListServersRequest]) (*connect.Response[apiv1.ListServersResponse], error) {
	return connect.NewResponse(&apiv1.ListServersResponse{Servers: []*apiv1.Server{evilServer(), {Id: evil, Name: evil}}}), nil
}

func (hostileServers) GetServer(context.Context, *connect.Request[apiv1.GetServerRequest]) (*connect.Response[apiv1.GetServerResponse], error) {
	return connect.NewResponse(&apiv1.GetServerResponse{Server: evilServer()}), nil
}

func (hostileUnits) ListUnits(context.Context, *connect.Request[apiv1.ListUnitsRequest]) (*connect.Response[apiv1.ListUnitsResponse], error) {
	return connect.NewResponse(&apiv1.ListUnitsResponse{Units: []*agentv1.Unit{{Name: evil, LoadState: evil, ActiveState: evil,
		SubState: evil, UnitFileState: evil, Description: evil}}}), nil
}

func (hostileUnits) ControlUnit(context.Context, *connect.Request[apiv1.ControlUnitRequest]) (*connect.Response[apiv1.ControlUnitResponse], error) {
	return connect.NewResponse(&apiv1.ControlUnitResponse{Unit: &agentv1.Unit{ActiveState: evil, SubState: evil}}), nil
}

func (hostileUpdates) ListUpdates(context.Context, *connect.Request[apiv1.ListUpdatesRequest]) (*connect.Response[apiv1.ListUpdatesResponse], error) {
	return connect.NewResponse(&apiv1.ListUpdatesResponse{Servers: []*apiv1.ServerUpdates{{ServerName: evil, RefreshError: evil,
		Updates: []*apiv1.PackageUpdate{{Name: evil, CurrentVersion: evil, NewVersion: evil, Origin: evil}}}}}), nil
}

func (hostileUpdates) WatchJob(_ context.Context, r *connect.Request[apiv1.WatchJobRequest], s *connect.ServerStream[apiv1.JobEvent]) error {
	_ = s.Send(&apiv1.JobEvent{JobId: r.Msg.JobId, Seq: 1, Time: timestamppb.New(t0), Kind: apiv1.JobEventKind_JOB_EVENT_KIND_LOG, Message: evil})
	return s.Send(&apiv1.JobEvent{JobId: r.Msg.JobId, Seq: 2, Time: timestamppb.New(t0), Kind: apiv1.JobEventKind_JOB_EVENT_KIND_STATE,
		State: apiv1.JobState_JOB_STATE_FAILED, Message: evil})
}

func (hostileClusters) ListClusters(context.Context, *connect.Request[apiv1.ListClustersRequest]) (*connect.Response[apiv1.ListClustersResponse], error) {
	return connect.NewResponse(&apiv1.ListClustersResponse{Clusters: []*apiv1.LogicalCluster{{Id: evil, Name: evil, Type: evil, Description: evil}}}), nil
}

func (hostileRollouts) ListRollouts(context.Context, *connect.Request[apiv1.ListRolloutsRequest]) (*connect.Response[apiv1.ListRolloutsResponse], error) {
	return connect.NewResponse(&apiv1.ListRolloutsResponse{Rollouts: []*apiv1.Rollout{{Id: evil, Name: evil}}}), nil
}

func (hostileRollouts) GetRollout(context.Context, *connect.Request[apiv1.GetRolloutRequest]) (*connect.Response[apiv1.GetRolloutResponse], error) {
	return connect.NewResponse(&apiv1.GetRolloutResponse{Rollout: &apiv1.Rollout{Id: evil, Name: evil, Error: evil,
		Batches: []*apiv1.RolloutBatch{{Steps: []*apiv1.RolloutStep{{ServerName: evil, Error: evil}, {ServerName: evil, Message: evil}}}}}}), nil
}

func (hostileAlerts) ListAlerts(context.Context, *connect.Request[apiv1.ListAlertsRequest]) (*connect.Response[apiv1.ListAlertsResponse], error) {
	return connect.NewResponse(&apiv1.ListAlertsResponse{Alerts: []*apiv1.Alert{{Id: evil, RuleName: evil, ServerName: evil, AcknowledgedBy: evil}}}), nil
}

func (hostileAlerts) AcknowledgeAlert(context.Context, *connect.Request[apiv1.AcknowledgeAlertRequest]) (*connect.Response[apiv1.AcknowledgeAlertResponse], error) {
	return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New(evil))
}

func (hostileTokens) ListTokens(context.Context, *connect.Request[apiv1.ListAPITokensRequest]) (*connect.Response[apiv1.ListAPITokensResponse], error) {
	return connect.NewResponse(&apiv1.ListAPITokensResponse{Tokens: []*apiv1.APIToken{{Id: evil, Name: evil, Username: evil, Prefix: evil}}}), nil
}

// evilDefJSON carries escaped controls and a raw C1/bidi character.
const evilDefJSON = `{"name":"harden","title":"t\u001b[2J","parameters":[{"name":"p","type":"string","description":"d\u0007` + "\u009b\u202e" + `"}],` +
	`"steps":[{"id":"s\u001b","name":"n\u001b]0;x\u0007","kind":"packages","when":{"facts":{"os\u001b":["a\u001b"]}}}]}`

func evilPlaybook() *apiv1.Playbook {
	return &apiv1.Playbook{Id: playbookID, Name: "harden", Title: evil, Description: evil, ActionKinds: []string{evil}, UpdatedBy: evil, DefinitionJson: evilDefJSON}
}

func (hostilePlaybooks) ListPlaybooks(context.Context, *connect.Request[apiv1.ListPlaybooksRequest]) (*connect.Response[apiv1.ListPlaybooksResponse], error) {
	return connect.NewResponse(&apiv1.ListPlaybooksResponse{Playbooks: []*apiv1.Playbook{evilPlaybook()}}), nil
}

func (hostilePlaybooks) GetPlaybook(context.Context, *connect.Request[apiv1.GetPlaybookRequest]) (*connect.Response[apiv1.GetPlaybookResponse], error) {
	return connect.NewResponse(&apiv1.GetPlaybookResponse{Playbook: evilPlaybook()}), nil
}

func evilRun() *apiv1.PlaybookRun {
	return &apiv1.PlaybookRun{Id: runProgressID, PlaybookName: evil, RolloutId: evil, ParamsJson: evil, CreatedBy: evil,
		Status: apiv1.PlaybookRunStatus_PLAYBOOK_RUN_STATUS_FAILED,
		Steps: []*apiv1.PlaybookRunStep{{ServerId: serverID, ServerName: evil, Name: evil, Kind: evil, Error: evil,
			Status: apiv1.PlaybookStepStatus_PLAYBOOK_STEP_STATUS_FAILED, StartedAt: timestamppb.New(t0)}},
		Plan: &apiv1.PlaybookPlan{Id: evil, PlaybookName: evil, Warnings: []string{evil}}}
}

func (hostilePlaybooks) GetRun(_ context.Context, r *connect.Request[apiv1.GetPlaybookRunRequest]) (*connect.Response[apiv1.GetPlaybookRunResponse], error) {
	run := evilRun()
	if r.Msg.Id == planID {
		run.Id, run.Steps, run.Status = planID, nil, apiv1.PlaybookRunStatus_PLAYBOOK_RUN_STATUS_PLANNED
		run.Plan.Servers = []*apiv1.PlannedServer{{ServerName: evil, Warnings: []string{evil}, Steps: []*apiv1.PlannedStep{{Name: evil, Kind: evil, Summary: evil}}},
			{ServerName: evil, Skipped: true, SkipReason: evil}}
	}
	return connect.NewResponse(&apiv1.GetPlaybookRunResponse{Run: run}), nil
}

func (hostilePlaybooks) ListRuns(context.Context, *connect.Request[apiv1.ListPlaybookRunsRequest]) (*connect.Response[apiv1.ListPlaybookRunsResponse], error) {
	return connect.NewResponse(&apiv1.ListPlaybookRunsResponse{Runs: []*apiv1.PlaybookRun{evilRun()}}), nil
}

func (hostilePlaybooks) PlanPlaybook(context.Context, *connect.Request[apiv1.PlanPlaybookRequest]) (*connect.Response[apiv1.PlanPlaybookResponse], error) {
	return connect.NewResponse(&apiv1.PlanPlaybookResponse{Plan: &apiv1.PlaybookPlan{Id: evil, PlaybookName: evil, Destructive: true, Warnings: []string{evil},
		Servers: []*apiv1.PlannedServer{{ServerName: evil, Steps: []*apiv1.PlannedStep{{Name: evil, Kind: evil, Summary: evil, SkipReason: evil, Skipped: true}}}}}}), nil
}

func (hostileK8s) ListClusters(context.Context, *connect.Request[apiv1.ListK8SClustersRequest]) (*connect.Response[apiv1.ListK8SClustersResponse], error) {
	return connect.NewResponse(&apiv1.ListK8SClustersResponse{Clusters: []*apiv1.K8SCluster{{Id: evil, Name: evil, Distribution: evil, Version: evil}}}), nil
}

func newHostilePanel(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(apiv1connect.NewAuthServiceHandler(hostileAuth{}))
	mux.Handle(apiv1connect.NewServerServiceHandler(hostileServers{}))
	mux.Handle(apiv1connect.NewServiceUnitServiceHandler(hostileUnits{}))
	mux.Handle(apiv1connect.NewUpdateServiceHandler(hostileUpdates{}))
	mux.Handle(apiv1connect.NewLogicalClusterServiceHandler(hostileClusters{}))
	mux.Handle(apiv1connect.NewRolloutServiceHandler(hostileRollouts{}))
	mux.Handle(apiv1connect.NewAlertServiceHandler(hostileAlerts{}))
	mux.Handle(apiv1connect.NewKubernetesServiceHandler(hostileK8s{}))
	mux.Handle(apiv1connect.NewAPITokenServiceHandler(hostileTokens{}))
	mux.Handle(apiv1connect.NewPlaybookServiceHandler(hostilePlaybooks{}))
	srv := httptest.NewUnstartedServer(mux)
	srv.EnableHTTP2 = true
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

// TestHostileServerStrings runs every command that prints server-provided
// text against a panel that returns terminal escape sequences, C1 and bidi
// controls and line breaks in every free-text field.
func TestHostileServerStrings(t *testing.T) {
	srv := newHostilePanel(t)
	fp := security.Fingerprint(srv.Certificate().Raw)
	cmds := [][]string{
		{"whoami"},
		{"servers", "list"},
		{"servers", "get", serverID},
		{"services", "list", serverID},
		{"services", "restart", serverID, "nginx.service"},
		{"updates", "plan"},
		{"updates", "plan", "--packages"},
		{"jobs", "watch", jobIDValid},
		{"clusters", "list"},
		{"rollouts", "status"},
		{"rollouts", "status", rolloutID},
		{"alerts", "list"},
		{"alerts", "ack", alertValid},
		{"k8s", "clusters", "list"},
		{"tokens", "list"},
		{"playbooks", "list"},
		{"playbooks", "show", "harden"},
		{"playbooks", "show", playbookID},
		{"playbooks", "show", "harden", "--definition"},
		{"playbooks", "plan", "harden", "--server", serverID},
		{"playbooks", "runs", "list"},
		{"playbooks", "runs", "get", runProgressID},
		{"playbooks", "runs", "get", planID},
		{"playbooks", "runs", "status", runProgressID},
		{"playbooks", "runs", "log", runProgressID},
		{"playbooks", "runs", "log", runProgressID, "--follow", "--poll-interval", "1ms"},
		{"playbooks", "run", planID, "--dry-run", "--confirm-name", evil},
	}
	for _, args := range cmds {
		// JSON output must be terminal-safe too: protojson leaves DEL, C1
		// and bidi controls raw, writeJSON escapes them.
		cmds = append(cmds, append(append([]string{}, args...), "-o", "json"))
	}
	for _, args := range cmds {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			te := newTestEnv(t)
			te.writeConfig(t, Config{PanelURL: srv.URL, CAFingerprint: fp, Token: testToken})
			code := te.run(args...)
			out, errOut := te.stdout.String(), te.stderr.String()
			if out == "" && errOut == "" {
				t.Fatalf("no output (exit %d)", code)
			}
			for _, s := range []string{out, errOut} {
				if i := strings.IndexFunc(s, func(r rune) bool { return r != '\n' && r != '\t' && unsafeRune(r) }); i >= 0 {
					t.Errorf("exit %d: output contains %q at %d:\n%q", code, s[i:min(i+4, len(s))], i, s)
				}
			}
		})
	}
	// Free text stays on its line, and JSON keeps the data (escaped).
	te := newTestEnv(t)
	te.writeConfig(t, Config{PanelURL: srv.URL, CAFingerprint: fp, Token: testToken})
	if code := te.run("alerts", "list"); code != exitOK || !strings.Contains(te.stdout.String(), evilClean) {
		t.Errorf("exit %d, table:\n%q", code, te.stdout)
	}
	if code := te.run("alerts", "list", "-o", "json"); code != exitOK || !strings.Contains(te.stdout.String(), `\u001b]52;c;`) ||
		!strings.Contains(te.stdout.String(), `\u009b31m\u202edrow\u2066`) {
		t.Errorf("exit %d, json:\n%q", code, te.stdout)
	}
	if code := te.run("alerts", "ack", alertValid); code != exitError || !strings.Contains(te.stderr.String(), evilClean) {
		t.Errorf("exit %d, stderr:\n%q", code, te.stderr)
	}
	if code := te.run("playbooks", "show", "harden", "--definition"); code != exitOK || !strings.Contains(te.stdout.String(), `"d\u0007\u009b\u202e"`) {
		t.Errorf("exit %d, definition:\n%s", code, te.stdout)
	}
}
