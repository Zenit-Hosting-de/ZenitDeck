package main

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/playbooks"
	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/security"
)

// TestDefinitionFixtures checks that the example definitions are accepted by
// the panel's own parser after the CLI read them (YAML converted to JSON).
func TestDefinitionFixtures(t *testing.T) {
	c := &cmdCtx{env: newTestEnv(t).env}
	for _, f := range []string{"testdata/playbook-ntp.yaml", "testdata/playbook-ntp.json"} {
		def, name, err := c.readDefinition(f)
		if err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		if name != "ntp-setup" {
			t.Errorf("%s: name %q", f, name)
		}
		d, err := playbooks.Parse([]byte(def), playbooks.DefaultLimits())
		if err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		if d.Name != "ntp-setup" {
			t.Errorf("%s: parsed name %q", f, d.Name)
		}
	}
}

func TestPlaybookManagement(t *testing.T) {
	srv, rec := newFakePanel(t)
	dir := t.TempDir()
	write := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	renamed := write("renamed.yaml", "name: ntp-v2\nsteps: []\n")
	builtinName := write("harden.json", `{"name":"harden","steps":[]}`)
	badJSON := write("bad.json", `{"name":"x",}`)
	badYAML := write("bad.yaml", "name: [unclosed\n")
	dupKey := write("dup.yaml", "name: ntp-setup\nname: other\n")
	list := write("list.yaml", "- name: ntp-setup\n")
	noName := write("noname.json", `{"title":"x","steps":[]}`)
	badName := write("badname.yaml", "name: Bad Name\n")
	empty := write("empty.yaml", "\n\n")
	bom := write("bom.json", "\xef\xbb\xbf"+`{"name":"new-one","steps":[]}`)
	jsonNoExt := write("def", `{"name":"new-one","steps":[{"id":"a"}]}`)
	big := write("big.json", `{"name":"new-one","x":"`+strings.Repeat("a", maxDefinitionFile)+`"}`)
	noCalls := func(procs ...string) func(t *testing.T, r *recorder) {
		return func(t *testing.T, r *recorder) {
			for _, p := range procs {
				if r.count(p) != 0 {
					t.Errorf("%s called: %v", p, r.calls)
				}
			}
		}
	}
	sentDef := func(t *testing.T, r *recorder, proc string) map[string]any {
		t.Helper()
		var def string
		switch m := r.reqs[proc].(type) {
		case *apiv1.CreatePlaybookRequest:
			def = m.DefinitionJson
		case *apiv1.UpdatePlaybookRequest:
			def = m.DefinitionJson
		default:
			t.Fatalf("%s not called: %v", proc, r.calls)
		}
		out := map[string]any{}
		if err := json.Unmarshal([]byte(def), &out); err != nil {
			t.Fatalf("definition sent is not JSON: %v\n%s", err, def)
		}
		return out
	}
	const yamlFile, jsonFile = "testdata/playbook-ntp.yaml", "testdata/playbook-ntp.json"
	tests := []cmdCase{
		{name: "help lists the write commands", args: []string{"help"}, wantOut: []string{"playbooks create --file", "playbooks update PLAYBOOK --file", "playbooks delete PLAYBOOK --confirm-name NAME"}},

		{name: "create from yaml conflicts", args: []string{"playbooks", "create", "--file", yamlFile}, wantCode: exitError,
			wantErr: []string{"already_exists", `"ntp-setup" exists`},
			check: func(t *testing.T, r *recorder) {
				d := sentDef(t, r, "CreatePlaybook")
				steps, _ := d["steps"].([]any)
				params, _ := d["parameters"].([]any)
				if d["name"] != "ntp-setup" || len(steps) != 2 || len(params) != 2 || !strings.Contains(d["description"].(string), "chrony") {
					t.Errorf("definition %v", d)
				}
				if p, _ := params[1].(map[string]any); p["default"] != true {
					t.Errorf("bool default not kept: %v", p)
				}
			}},
		{name: "create from json keeps the bytes", args: []string{"playbooks", "create", "-f", bom}, wantOut: []string{"Playbook new-one created (id " + playbookOwnID + ", 0 steps)."},
			check: func(t *testing.T, r *recorder) {
				if got := r.reqs["CreatePlaybook"].(*apiv1.CreatePlaybookRequest).DefinitionJson; got != `{"name":"new-one","steps":[]}` {
					t.Errorf("definition %q", got)
				}
			}},
		{name: "create json without extension", args: []string{"playbooks", "create", "--file", jsonNoExt, "-o", "json"},
			wantOut: []string{`"name": "new-one"`, `"step_count": 1`}},
		{name: "create without file", args: []string{"playbooks", "create"}, wantCode: exitUsage, wantErr: []string{"--file is required"}, check: noCalls("CreatePlaybook")},
		{name: "create missing file", args: []string{"playbooks", "create", "-f", filepath.Join(dir, "nope.yaml")}, wantCode: exitError, wantErr: []string{"no such file"}},
		{name: "create bad json", args: []string{"playbooks", "create", "-f", badJSON}, wantCode: exitUsage, wantErr: []string{"invalid JSON"}, check: noCalls("CreatePlaybook")},
		{name: "create bad yaml", args: []string{"playbooks", "create", "-f", badYAML}, wantCode: exitUsage, wantErr: []string{"invalid YAML"}, check: noCalls("CreatePlaybook")},
		{name: "create duplicate yaml key", args: []string{"playbooks", "create", "-f", dupKey}, wantCode: exitUsage, wantErr: []string{"invalid YAML"}, check: noCalls("CreatePlaybook")},
		{name: "create list instead of object", args: []string{"playbooks", "create", "-f", list}, wantCode: exitUsage, wantErr: []string{"must be an object"}, check: noCalls("CreatePlaybook")},
		{name: "create without name", args: []string{"playbooks", "create", "-f", noName}, wantCode: exitUsage, wantErr: []string{"needs a name"}, check: noCalls("CreatePlaybook")},
		{name: "create bad name", args: []string{"playbooks", "create", "-f", badName}, wantCode: exitUsage, wantErr: []string{"needs a name"}, check: noCalls("CreatePlaybook")},
		{name: "create empty", args: []string{"playbooks", "create", "-f", empty}, wantCode: exitUsage, wantErr: []string{"empty definition"}, check: noCalls("CreatePlaybook")},
		{name: "create too large", args: []string{"playbooks", "create", "-f", big}, wantCode: exitUsage, wantErr: []string{"larger than"}, check: noCalls("CreatePlaybook")},
		{name: "create extra argument", args: []string{"playbooks", "create", "-f", jsonFile, "x"}, wantCode: exitUsage},

		{name: "update by name from yaml", args: []string{"playbooks", "update", "ntp-setup", "--file", yamlFile}, wantOut: []string{"Playbook ntp-setup updated (id " + playbookOwnID + ", 2 steps)."},
			check: func(t *testing.T, r *recorder) {
				if r.reqs["UpdatePlaybook"].(*apiv1.UpdatePlaybookRequest).Id != playbookOwnID || sentDef(t, r, "UpdatePlaybook")["title"] != "NTP einrichten" {
					t.Errorf("request %v", r.reqs["UpdatePlaybook"])
				}
			}},
		{name: "update by id", args: []string{"playbooks", "update", playbookOwnID, "-f", jsonFile, "-o", "json"}, wantOut: []string{`"id": "` + playbookOwnID + `"`}},
		{name: "update rename needs flag", args: []string{"playbooks", "update", "ntp-setup", "-f", renamed}, wantCode: exitUsage,
			wantErr: []string{`named "ntp-v2"`, "--allow-rename"}, check: noCalls("UpdatePlaybook")},
		{name: "update rename allowed", args: []string{"playbooks", "update", "ntp-setup", "-f", renamed, "--allow-rename"}, wantOut: []string{"Playbook ntp-v2 updated"}},
		{name: "update builtin refused client-side", args: []string{"playbooks", "update", "harden", "-f", builtinName}, wantCode: exitUsage,
			wantErr: []string{"built in", "playbooks show harden --definition"}, check: noCalls("UpdatePlaybook")},
		{name: "update unknown", args: []string{"playbooks", "update", "doom", "-f", jsonFile}, wantCode: exitError, wantErr: []string{`playbook "doom" not found`}},
		{name: "update bad ref", args: []string{"playbooks", "update", "../x", "-f", jsonFile}, wantCode: exitUsage, wantErr: []string{"invalid playbook"},
			check: noCalls("ListPlaybooks", "UpdatePlaybook")},
		{name: "update bad file checked before the panel", args: []string{"playbooks", "update", "ntp-setup", "-f", badJSON}, wantCode: exitUsage,
			check: noCalls("ListPlaybooks", "UpdatePlaybook")},
		{name: "update without file", args: []string{"playbooks", "update", "ntp-setup"}, wantCode: exitUsage, wantErr: []string{"--file is required"}},

		{name: "delete confirmed", args: []string{"playbooks", "delete", "ntp-setup", "--confirm-name", "ntp-setup"}, wantOut: []string{"Playbook ntp-setup (" + playbookOwnID + ") deleted."},
			check: func(t *testing.T, r *recorder) {
				if r.reqs["DeletePlaybook"].(*apiv1.DeletePlaybookRequest).Id != playbookOwnID {
					t.Errorf("request %v", r.reqs["DeletePlaybook"])
				}
			}},
		{name: "delete by id json", args: []string{"playbooks", "delete", playbookOwnID, "--confirm-name", "ntp-setup", "-o", "json"}, wantOut: []string{"{}"}},
		{name: "delete without confirmation", args: []string{"playbooks", "delete", "ntp-setup"}, wantCode: exitUsage, wantErr: []string{"--confirm-name"},
			check: noCalls("ListPlaybooks", "DeletePlaybook")},
		{name: "delete wrong confirmation", args: []string{"playbooks", "delete", playbookOwnID, "--confirm-name", "harden"}, wantCode: exitUsage,
			wantErr: []string{"does not match"}, check: noCalls("DeletePlaybook")},
		{name: "delete builtin", args: []string{"playbooks", "delete", "harden", "--confirm-name", "harden"}, wantCode: exitUsage, wantErr: []string{"built in"},
			check: noCalls("DeletePlaybook")},
		{name: "delete refused by the panel", args: []string{"playbooks", "delete", "wipe-users", "--confirm-name", "wipe-users"}, wantCode: exitError,
			wantErr: []string{"failed_precondition"}},
		{name: "delete bad ref", args: []string{"playbooks", "delete", "Bad", "--confirm-name", "Bad"}, wantCode: exitUsage, check: noCalls("ListPlaybooks")},
	}
	runCmdCases(t, srv, rec, tests)

	t.Run("create from stdin", func(t *testing.T) {
		*rec = recorder{}
		te := newTestEnv(t)
		te.writeConfig(t, Config{PanelURL: srv.URL, CAFingerprint: security.Fingerprint(srv.Certificate().Raw), Token: testToken})
		te.env.Stdin = strings.NewReader("name: from-stdin\nsteps: []\n")
		if code := te.run("playbooks", "create", "-f", "-"); code != exitOK {
			t.Fatalf("exit %d: %s", code, te.stderr)
		}
		if got := rec.reqs["CreatePlaybook"].(*apiv1.CreatePlaybookRequest).DefinitionJson; got != `{"name":"from-stdin","steps":[]}` {
			t.Errorf("definition %q", got)
		}
	})
}

// TestFollowJSONLines checks that --follow with -o json prints one JSON
// object per line: steps (PlaybookRunStep) and run status changes
// ({"run": {...}} without steps and plan).
func TestFollowJSONLines(t *testing.T) {
	srv, rec := newFakePanel(t)
	fp := security.Fingerprint(srv.Certificate().Raw)
	for _, tc := range []struct {
		name       string
		args       []string
		code       int
		wantStatus []string
		wantSteps  int
	}{
		{name: "run follow", args: []string{"playbooks", "run", planID, "--follow", "--poll-interval", "1ms", "-o", "json"}, code: exitOK,
			wantStatus: []string{"PLAYBOOK_RUN_STATUS_RUNNING", "PLAYBOOK_RUN_STATUS_SUCCEEDED"}, wantSteps: 1},
		{name: "runs log follow", args: []string{"-o", "json", "playbooks", "runs", "log", runProgressID, "-f", "--poll-interval", "1ms"}, code: exitFailed,
			wantStatus: []string{"PLAYBOOK_RUN_STATUS_RUNNING", "PLAYBOOK_RUN_STATUS_FAILED"}, wantSteps: 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			*rec = recorder{}
			te := newTestEnv(t)
			te.writeConfig(t, Config{PanelURL: srv.URL, CAFingerprint: fp, Token: testToken})
			if code := te.run(tc.args...); code != tc.code {
				t.Fatalf("exit %d, want %d: %s", code, tc.code, te.stderr)
			}
			var statuses []string
			steps := 0
			sc := bufio.NewScanner(strings.NewReader(te.stdout.String()))
			for sc.Scan() {
				var line map[string]json.RawMessage
				if err := json.Unmarshal(sc.Bytes(), &line); err != nil {
					t.Fatalf("not a JSON line: %q", sc.Text())
				}
				if raw, ok := line["run"]; ok {
					var run map[string]any
					if err := json.Unmarshal(raw, &run); err != nil {
						t.Fatal(err)
					}
					if _, ok := run["steps"]; ok {
						t.Errorf("run line with steps: %s", raw)
					}
					if _, ok := run["plan"]; ok {
						t.Errorf("run line with plan: %s", raw)
					}
					statuses = append(statuses, run["status"].(string))
					continue
				}
				if _, ok := line["server_id"]; !ok {
					t.Errorf("unexpected line %q", sc.Text())
				}
				steps++
			}
			if strings.Join(statuses, ",") != strings.Join(tc.wantStatus, ",") {
				t.Errorf("run statuses %v, want %v", statuses, tc.wantStatus)
			}
			if steps != tc.wantSteps {
				t.Errorf("%d step lines, want %d:\n%s", steps, tc.wantSteps, te.stdout)
			}
		})
	}
}
