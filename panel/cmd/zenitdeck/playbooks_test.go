package main

import (
	"encoding/json"
	"testing"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

func TestPlaybookCommands(t *testing.T) {
	srv, rec := newFakePanel(t)
	params := func(t *testing.T, r *recorder) map[string]any {
		t.Helper()
		m := map[string]any{}
		if pj := r.reqs["PlanPlaybook"].(*apiv1.PlanPlaybookRequest).ParamsJson; pj != "" {
			if err := json.Unmarshal([]byte(pj), &m); err != nil {
				t.Fatal(err)
			}
		}
		return m
	}
	tests := []cmdCase{
		{name: "list", args: []string{"playbooks", "list"}, wantOut: []string{"harden", "Server härten", "packages,sysctl", "wipe-users"}},
		{name: "list json", args: []string{"playbooks", "list", "-o", "json"}, wantOut: []string{`"name": "harden"`, `"destructive": true`}, notOut: []string{"schema_json"}},

		{name: "plan by name on servers", args: []string{"playbooks", "plan", "harden", "--server", "web1", "--param", "ntp_server=ntp.example.org"},
			wantOut: []string{"Install chrony", "install chrony", "skipped: os_family is not rhel", "skipped: offline", "web2 is offline", "zenitdeck playbooks run " + planID},
			notOut:  []string{"--confirm-name"},
			check: func(t *testing.T, r *recorder) {
				m := r.reqs["PlanPlaybook"].(*apiv1.PlanPlaybookRequest)
				if m.PlaybookId != playbookID || m.GetTarget().GetServers().GetServerIds()[0] != serverID {
					t.Errorf("request %v", m)
				}
				if p := params(t, r); p["ntp_server"] != "ntp.example.org" {
					t.Errorf("params %v", p)
				}
			}},
		{name: "plan typed params", args: []string{"playbooks", "plan", playbookID, "--label", "env=prod", "--param", "max_sessions=4", "--param", "strict=true",
			"--param", "allowed=alice", "--param", "allowed=bob", "--param", "level=high", "--include-maintenance"},
			check: func(t *testing.T, r *recorder) {
				m := r.reqs["PlanPlaybook"].(*apiv1.PlanPlaybookRequest)
				if m.GetTarget().GetLabels().GetMatch()["env"] != "prod" || !m.IncludeMaintenance {
					t.Errorf("request %v", m)
				}
				p := params(t, r)
				l, _ := p["allowed"].([]any)
				if p["max_sessions"] != float64(4) || p["strict"] != true || len(l) != 2 || l[1] != "bob" || p["level"] != "high" {
					t.Errorf("params %v", p)
				}
			}},
		{name: "plan cluster with roles", args: []string{"playbooks", "plan", "harden", "--cluster", clusterIDValid, "--role", "worker"},
			check: func(t *testing.T, r *recorder) {
				c := r.reqs["PlanPlaybook"].(*apiv1.PlanPlaybookRequest).GetTarget().GetCluster()
				if c.GetClusterId() != clusterIDValid || len(c.GetRoles()) != 1 || c.GetRoles()[0] != "worker" {
					t.Errorf("target %v", c)
				}
			}},
		{name: "plan destructive shows the confirmation", args: []string{"playbooks", "plan", "wipe-users", "--server", serverID},
			wantOut: []string{"Destructive:  yes", "--confirm-name wipe-users"}},
		{name: "plan json", args: []string{"-o", "json", "playbooks", "plan", "harden", "--server", "web1"}, wantOut: []string{`"id": "` + planID + `"`, `"skip_reason": "offline"`}},
		{name: "plan without target", args: []string{"playbooks", "plan", "harden"}, wantCode: exitUsage, wantErr: []string{"exactly one target"}},
		{name: "plan with two targets", args: []string{"playbooks", "plan", "harden", "--server", "web1", "--label", "a=b"}, wantCode: exitUsage, wantErr: []string{"exactly one target"}},
		{name: "plan role without cluster", args: []string{"playbooks", "plan", "harden", "--server", "web1", "--role", "x"}, wantCode: exitUsage, wantErr: []string{"--role needs --cluster"}},
		{name: "plan unknown parameter", args: []string{"playbooks", "plan", "harden", "--server", "web1", "--param", "nope=1"}, wantCode: exitUsage, wantErr: []string{`no parameter "nope"`}},
		{name: "plan bad int", args: []string{"playbooks", "plan", "harden", "--server", "web1", "--param", "max_sessions=many"}, wantCode: exitUsage, wantErr: []string{"not an integer"}},
		{name: "plan bad bool", args: []string{"playbooks", "plan", "harden", "--server", "web1", "--param", "strict=maybe"}, wantCode: exitUsage},
		{name: "plan param without value", args: []string{"playbooks", "plan", "harden", "--server", "web1", "--param", "strict"}, wantCode: exitUsage, wantErr: []string{"name=value"}},
		{name: "plan string param twice", args: []string{"playbooks", "plan", "harden", "--server", "web1", "--param", "level=a", "--param", "level=b"}, wantCode: exitUsage},
		{name: "plan unknown playbook", args: []string{"playbooks", "plan", "doom", "--server", "web1"}, wantCode: exitError, wantErr: []string{`playbook "doom" not found`}},
		{name: "plan bad playbook ref", args: []string{"playbooks", "plan", "../x", "--server", "web1"}, wantCode: exitUsage, wantErr: []string{"invalid playbook"},
			check: func(t *testing.T, r *recorder) {
				if r.count("ListPlaybooks") != 0 {
					t.Error("invalid reference sent to the panel")
				}
			}},

		{name: "run", args: []string{"playbooks", "run", planID, "--batch-size", "2", "--pause", "30s"}, wantOut: []string{"Run " + planID + " started as rollout " + planRolloutID},
			check: func(t *testing.T, r *recorder) {
				m := r.reqs["RunPlaybook"].(*apiv1.RunPlaybookRequest)
				if m.PlanId != planID || m.GetStrategy().GetBatchSize() != 2 || m.GetStrategy().GetPauseBetweenSeconds() != 30 || m.ConfirmName != "" {
					t.Errorf("request %v", m)
				}
			}},
		{name: "run without strategy flags", args: []string{"playbooks", "run", planID},
			check: func(t *testing.T, r *recorder) {
				if r.reqs["RunPlaybook"].(*apiv1.RunPlaybookRequest).Strategy != nil {
					t.Error("strategy sent without flags")
				}
			}},
		{name: "run json", args: []string{"playbooks", "run", planID, "-o", "json"}, wantOut: []string{`"rollout_id": "` + planRolloutID + `"`}},
		{name: "run destructive without confirm-name fails client-side", args: []string{"playbooks", "run", planWipeID}, wantCode: exitUsage,
			wantErr: []string{"destructive", "--confirm-name wipe-users"},
			check: func(t *testing.T, r *recorder) {
				if r.count("RunPlaybook") != 0 {
					t.Error("RunPlaybook called without confirmation")
				}
			}},
		{name: "run destructive with wrong confirm-name", args: []string{"playbooks", "run", planWipeID, "--confirm-name", "wipe"}, wantCode: exitUsage,
			wantErr: []string{"does not match"},
			check: func(t *testing.T, r *recorder) {
				if r.count("RunPlaybook") != 0 {
					t.Error("RunPlaybook called with a wrong confirmation")
				}
			}},
		{name: "run destructive confirmed", args: []string{"playbooks", "run", planWipeID, "--confirm-name", "wipe-users"}, wantOut: []string{"started as rollout"},
			check: func(t *testing.T, r *recorder) {
				if r.reqs["RunPlaybook"].(*apiv1.RunPlaybookRequest).ConfirmName != "wipe-users" {
					t.Error("confirm_name not sent")
				}
			}},
		{name: "run needs a dangerous token", args: []string{"playbooks", "run", planAdminID}, wantCode: exitError,
			wantErr: []string{"permission_denied", "fresh second factor", `"dangerous" flag`}},
		{name: "run wait", args: []string{"playbooks", "run", planID, "--wait", "--poll-interval", "1ms"},
			wantOut: []string{"status: running", "Status:      succeeded", "Install chrony"},
			check: func(t *testing.T, r *recorder) {
				if r.count("GetRun") != 3 {
					t.Errorf("GetRun calls = %d, want 3 (check, running, final)", r.count("GetRun"))
				}
			}},
		{name: "run wait json", args: []string{"playbooks", "run", planID, "--wait", "--poll-interval", "1ms", "-o", "json"},
			wantOut: []string{`"status": "PLAYBOOK_RUN_STATUS_SUCCEEDED"`}, notOut: []string{"status: running"}},
		{name: "run wait failed", args: []string{"playbooks", "run", planFailID, "--wait", "--poll-interval", "1ms"}, wantCode: exitFailed,
			wantOut: []string{"dpkg lock held"}, wantErr: []string{"run " + planFailID + " failed"}},
		{name: "run bad id", args: []string{"playbooks", "run", "harden"}, wantCode: exitUsage, wantErr: []string{"invalid run id"}},
		{name: "run unknown", args: []string{"playbooks", "run", serverID}, wantCode: exitError, wantErr: []string{"not_found"}},
		{name: "run bad pause", args: []string{"playbooks", "run", planID, "--pause", "1500ms"}, wantCode: exitUsage},
		{name: "run bad poll interval", args: []string{"playbooks", "run", planID, "--wait", "--poll-interval", "0s"}, wantCode: exitUsage},

		{name: "runs get planned", args: []string{"playbooks", "runs", "get", planID}, wantOut: []string{"Status:      planned", "Install chrony", "skipped: offline"}},
		{name: "runs get json", args: []string{"-o", "json", "playbooks", "runs", "get", planID}, wantOut: []string{`"status": "PLAYBOOK_RUN_STATUS_PLANNED"`, `"plan": {`}},
		{name: "runs get bad id", args: []string{"playbooks", "runs", "get", "x"}, wantCode: exitUsage},
		{name: "help lists playbooks", args: []string{"help"}, wantOut: []string{"playbooks plan", "playbooks runs get"}},
	}
	runCmdCases(t, srv, rec, tests)
}
