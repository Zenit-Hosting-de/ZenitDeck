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
		{name: "help lists playbooks", args: []string{"help"}, wantOut: []string{"playbooks plan", "playbooks runs get", "playbooks show", "playbooks runs list", "playbooks runs status", "playbooks runs log"}},

		{name: "show by name", args: []string{"playbooks", "show", "harden"},
			wantOut: []string{"Server härten", "ntp_server", "string", "NTP server", "max_sessions", "4", "low|high", "chrony", "Install chrony",
				"os_family=rhel|fedora, param strict", "continue", "stop"},
			notOut: []string{"needs --confirm-name"},
			check: func(t *testing.T, r *recorder) {
				if r.count("ListPlaybooks") != 1 || r.count("GetPlaybook") != 0 {
					t.Errorf("calls %v", r.calls)
				}
			}},
		{name: "show by id", args: []string{"playbooks", "show", playbookID}, wantOut: []string{"Hardens a server", "Updated:", "by system"},
			check: func(t *testing.T, r *recorder) {
				if r.reqs["GetPlaybook"].(*apiv1.GetPlaybookRequest).Id != playbookID || r.count("ListPlaybooks") != 0 {
					t.Errorf("calls %v", r.calls)
				}
			}},
		{name: "show destructive", args: []string{"playbooks", "show", "wipe-users"}, wantOut: []string{"Destructive:  yes", "needs --confirm-name wipe-users"}},
		{name: "show json", args: []string{"playbooks", "show", playbookID, "-o", "json"}, wantOut: []string{`"playbook": {`, `"definition_json":`}},
		{name: "show definition", args: []string{"playbooks", "show", "harden", "--definition"}, wantOut: []string{"{\n  \"name\": \"harden\",", `"continue_on_error": true`}},
		{name: "show unknown id", args: []string{"playbooks", "show", serverID}, wantCode: exitError, wantErr: []string{"not_found"}},
		{name: "show bad ref", args: []string{"playbooks", "show", "Bad Name"}, wantCode: exitUsage, wantErr: []string{"invalid playbook"},
			check: func(t *testing.T, r *recorder) {
				if len(r.calls) != 0 {
					t.Errorf("calls %v", r.calls)
				}
			}},
		{name: "show missing arg", args: []string{"playbooks", "show"}, wantCode: exitUsage, wantErr: []string{"missing arguments"}},

		{name: "run dry-run", args: []string{"playbooks", "run", planID, "--dry-run", "--batch-size", "3"},
			wantOut: []string{"Dry run: nothing is started", "Status:      planned", "Install chrony", "batch size 3"},
			check: func(t *testing.T, r *recorder) {
				if r.count("RunPlaybook") != 0 {
					t.Error("RunPlaybook called in a dry run")
				}
			}},
		{name: "run dry-run default strategy json", args: []string{"playbooks", "run", planID, "--dry-run", "-o", "json"},
			wantOut: []string{`"status": "PLAYBOOK_RUN_STATUS_PLANNED"`}, notOut: []string{"Dry run"}},
		{name: "run dry-run destructive checks confirmation", args: []string{"playbooks", "run", planWipeID, "--dry-run"}, wantCode: exitUsage,
			wantErr: []string{"--confirm-name wipe-users"}},
		{name: "run dry-run destructive confirmed", args: []string{"playbooks", "run", planWipeID, "--dry-run", "--confirm-name", "wipe-users"},
			wantOut: []string{"Dry run", "wipe-users"},
			check: func(t *testing.T, r *recorder) {
				if r.count("RunPlaybook") != 0 {
					t.Error("RunPlaybook called in a dry run")
				}
			}},
		{name: "run dry-run expired", args: []string{"playbooks", "run", planExpiredID, "--dry-run"}, wantCode: exitFailed,
			wantOut: []string{"Status:      expired"}, wantErr: []string{"cannot be started", "plan the playbook again"}},
		{name: "run dry-run plan past expiry", args: []string{"playbooks", "run", planStaleID, "--dry-run"}, wantCode: exitFailed,
			wantOut: []string{"Status:      planned"}, wantErr: []string{"expired at", "plan the playbook again"},
			check: func(t *testing.T, r *recorder) {
				if r.count("RunPlaybook") != 0 {
					t.Error("RunPlaybook called in a dry run")
				}
			}},
		{name: "run dry-run with wait", args: []string{"playbooks", "run", planID, "--dry-run", "--wait"}, wantCode: exitUsage},
		{name: "run wait and follow", args: []string{"playbooks", "run", planID, "--wait", "--follow"}, wantCode: exitUsage, wantErr: []string{"mutually exclusive"}},
		{name: "run follow", args: []string{"playbooks", "run", planID, "--follow", "--poll-interval", "1ms"},
			wantOut: []string{"started as rollout", "run " + planID + ": running", "web1", "#1", "Install chrony", "succeeded", "run " + planID + ": succeeded"}},
		{name: "run follow failed", args: []string{"playbooks", "run", planFailID, "--follow", "--poll-interval", "1ms"}, wantCode: exitFailed,
			wantOut: []string{"dpkg lock held"}, wantErr: []string{"run " + planFailID + " failed"}},

		{name: "runs list", args: []string{"playbooks", "runs", "list"}, wantOut: []string{runProgressID, "running", planID, "planned", "bob"},
			check: func(t *testing.T, r *recorder) {
				if m := r.reqs["ListRuns"].(*apiv1.ListPlaybookRunsRequest); m.PlaybookId != "" || m.Limit != 0 {
					t.Errorf("request %v", m)
				}
			}},
		{name: "runs list by playbook name", args: []string{"playbooks", "runs", "list", "--playbook", "harden", "--limit", "10"},
			check: func(t *testing.T, r *recorder) {
				if m := r.reqs["ListRuns"].(*apiv1.ListPlaybookRunsRequest); m.PlaybookId != playbookID || m.Limit != 10 {
					t.Errorf("request %v", m)
				}
			}},
		{name: "runs list by playbook id", args: []string{"playbooks", "runs", "list", "--playbook", playbookID},
			check: func(t *testing.T, r *recorder) {
				if r.count("ListPlaybooks") != 0 || r.reqs["ListRuns"].(*apiv1.ListPlaybookRunsRequest).PlaybookId != playbookID {
					t.Errorf("calls %v", r.calls)
				}
			}},
		{name: "runs list json", args: []string{"-o", "json", "playbooks", "runs", "list"}, wantOut: []string{`"runs": [`, `"created_by": "alice"`}},
		{name: "runs list limit too high", args: []string{"playbooks", "runs", "list", "--limit", "201"}, wantCode: exitUsage},
		{name: "runs list unknown playbook", args: []string{"playbooks", "runs", "list", "--playbook", "doom"}, wantCode: exitError, wantErr: []string{"not found"}},
		{name: "runs list extra arg", args: []string{"playbooks", "runs", "list", "x"}, wantCode: exitUsage},

		{name: "runs status running", args: []string{"playbooks", "runs", "status", runProgressID},
			wantOut: []string{"Status:    running", "SERVER", "web1    running", "web2    pending"}},
		{name: "runs status planned", args: []string{"playbooks", "runs", "status", planID}, wantOut: []string{"Not started yet: zenitdeck playbooks run " + planID}},
		{name: "runs status json", args: []string{"playbooks", "runs", "status", runProgressID, "-o", "json"}, wantOut: []string{`"steps": [`}},
		{name: "runs status bad id", args: []string{"playbooks", "runs", "status", "harden"}, wantCode: exitUsage},

		{name: "runs log", args: []string{"playbooks", "runs", "log", runProgressID}, wantOut: []string{"web1", "#1", "chrony", "running", "run " + runProgressID + ": running"},
			notOut: []string{"pending"}},
		{name: "runs log json", args: []string{"playbooks", "runs", "log", runProgressID, "-o", "json"},
			wantOut: []string{`{"server_id":"` + serverID + `"`, `"status":"PLAYBOOK_STEP_STATUS_RUNNING"`}},
		{name: "runs log follow", args: []string{"playbooks", "runs", "log", runProgressID, "-f", "--poll-interval", "1ms"}, wantCode: exitFailed,
			wantOut: []string{"failed_ignored", "read-only fs", "dpkg lock held", ": failed"}, wantErr: []string{"run " + runProgressID + " failed"},
			check: func(t *testing.T, r *recorder) {
				if r.count("GetRun") != 3 {
					t.Errorf("GetRun calls = %d, want 3", r.count("GetRun"))
				}
			}},
		{name: "runs log follow bad interval", args: []string{"playbooks", "runs", "log", runProgressID, "--follow", "--poll-interval", "-1s"}, wantCode: exitUsage},
		{name: "runs log unknown", args: []string{"playbooks", "runs", "log", serverID}, wantCode: exitError, wantErr: []string{"not_found"}},
	}
	runCmdCases(t, srv, rec, tests)
}

func TestOneLineDropsControlCharacters(t *testing.T) {
	for in, want := range map[string]string{
		"read-only\nfs":                   "read-only fs",
		"  a\t b \r\n":                    "a b",
		"\x1b[31mred\x1b[0m \x1b]0;x\x07": "[31mred[0m ]0;x",
		"c1\u009bjunk":                    "c1junk",
		"ünïcode ok":                      "ünïcode ok",
	} {
		if got := oneLine(in); got != want {
			t.Errorf("oneLine(%q) = %q, want %q", in, got, want)
		}
	}
}
