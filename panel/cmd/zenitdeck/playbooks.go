package main

import (
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

// ---------------------------------------------------------------- playbooks

// playbookNameRE matches playbook names (panel/internal/playbooks).
var playbookNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,62}$`)

// paramNameRE matches parameter names of a definition.
var paramNameRE = regexp.MustCompile(`^[a-z][a-z0-9_]{0,39}$`)

func runPlaybooksList(c *cmdCtx, args []string) error {
	fs := c.flags()
	if _, err := c.parse(fs, args, 0, 0); err != nil {
		return err
	}
	cl, err := c.api()
	if err != nil {
		return err
	}
	ctx, cancel := c.call()
	defer cancel()
	res, err := cl.Playbooks.ListPlaybooks(ctx, connect.NewRequest(&apiv1.ListPlaybooksRequest{}))
	if err != nil {
		return err
	}
	// The JSON schema is large and only useful to editors.
	res.Msg.SchemaJson = ""
	return c.print(res.Msg, func(w io.Writer) {
		fmt.Fprintln(w, "ID\tNAME\tTITLE\tBUILTIN\tDESTRUCTIVE\tSTEPS\tACTIONS")
		for _, p := range res.Msg.Playbooks {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%d\t%s\n", p.Id, p.Name, dash(p.Title), yesNo(p.Builtin), yesNo(p.Destructive),
				p.StepCount, dash(strings.Join(p.ActionKinds, ",")))
		}
	})
}

// resolvePlaybook accepts a playbook id or name and returns the playbook.
func (c *cmdCtx) resolvePlaybook(cl *Clients, ref string) (*apiv1.Playbook, error) {
	id, idErr := uuid.Parse(ref)
	if idErr != nil && !playbookNameRE.MatchString(ref) {
		return nil, usagef("invalid playbook %q", ref)
	}
	ctx, cancel := c.call()
	defer cancel()
	res, err := cl.Playbooks.ListPlaybooks(ctx, connect.NewRequest(&apiv1.ListPlaybooksRequest{}))
	if err != nil {
		return nil, err
	}
	for _, p := range res.Msg.Playbooks {
		if (idErr == nil && p.Id == id.String()) || p.Name == ref {
			return p, nil
		}
	}
	return nil, fmt.Errorf("playbook %q not found", ref)
}

// definitionParams is the part of a playbook definition the CLI reads.
type definitionParams struct {
	Parameters []struct {
		Name string `json:"name"`
		Type string `json:"type"`
	} `json:"parameters"`
}

// buildParams converts repeated --param name=value flags into the params
// JSON object, typed by the playbook definition: int and bool are parsed,
// list parameters collect every value given for the name (in order), string
// and enum values are passed as they are. The panel validates the values.
func buildParams(pb *apiv1.Playbook, raw []string) (string, error) {
	if len(raw) == 0 {
		return "", nil
	}
	var def definitionParams
	if err := json.Unmarshal([]byte(pb.GetDefinitionJson()), &def); err != nil {
		return "", fmt.Errorf("playbook %s: definition: %w", pb.GetName(), err)
	}
	types := map[string]string{}
	for _, p := range def.Parameters {
		types[p.Name] = p.Type
	}
	out := map[string]any{}
	for _, kv := range raw {
		name, val, ok := strings.Cut(kv, "=")
		if !ok || !paramNameRE.MatchString(name) {
			return "", usagef("--param must be name=value, got %q", kv)
		}
		typ, known := types[name]
		if !known {
			return "", usagef("playbook %s has no parameter %q", pb.GetName(), name)
		}
		switch typ {
		case "int":
			n, err := strconv.ParseInt(val, 10, 64)
			if err != nil {
				return "", usagef("parameter %s: %q is not an integer", name, val)
			}
			out[name] = n
		case "bool":
			b, err := strconv.ParseBool(val)
			if err != nil {
				return "", usagef("parameter %s: %q is not true or false", name, val)
			}
			out[name] = b
		case "list":
			l, _ := out[name].([]string)
			out[name] = append(l, val)
		default:
			if _, dup := out[name]; dup {
				return "", usagef("parameter %s given more than once", name)
			}
			out[name] = val
		}
	}
	b, err := json.Marshal(out)
	return string(b), err
}

// playbookTarget builds the rollout target from --server, --label and
// --cluster/--role; exactly one kind of target is required.
func (c *cmdCtx) playbookTarget(cl *Clients, servers []string, labels labelMap, cluster string, roles []string) (*apiv1.RolloutTarget, error) {
	kinds := 0
	for _, set := range []bool{len(servers) > 0, len(labels) > 0, cluster != ""} {
		if set {
			kinds++
		}
	}
	if kinds != 1 {
		return nil, usagef("exactly one target is required: --server, --label or --cluster")
	}
	if len(roles) > 0 && cluster == "" {
		return nil, usagef("--role needs --cluster")
	}
	switch {
	case cluster != "":
		id, err := validID(cluster, "cluster id")
		if err != nil {
			return nil, err
		}
		return &apiv1.RolloutTarget{Target: &apiv1.RolloutTarget_Cluster{Cluster: &apiv1.ClusterTarget{ClusterId: id, Roles: roles}}}, nil
	case len(labels) > 0:
		return &apiv1.RolloutTarget{Target: &apiv1.RolloutTarget_Labels{Labels: &apiv1.LabelSelector{Match: labels}}}, nil
	}
	ids := make([]string, 0, len(servers))
	for _, s := range servers {
		id, err := c.resolveServer(cl, s)
		if err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return &apiv1.RolloutTarget{Target: &apiv1.RolloutTarget_Servers{Servers: &apiv1.ServerIdList{ServerIds: ids}}}, nil
}

func runPlaybooksPlan(c *cmdCtx, args []string) error {
	fs := c.flags()
	var servers, roles, params stringList
	labels := labelMap{}
	fs.Var(&servers, "server", "target server id or name (repeatable)")
	fs.Var(labels, "label", "target servers by label key=value (repeatable)")
	cluster := fs.String("cluster", "", "target the members of a logical cluster (id)")
	fs.Var(&roles, "role", "with --cluster: only members with this role (repeatable)")
	fs.Var(&params, "param", "parameter name=value (repeatable; repeat a list parameter per item)")
	maint := fs.Bool("include-maintenance", false, "include servers in a maintenance window")
	pos, err := c.parse(fs, args, 1, 1)
	if err != nil {
		return err
	}
	cl, err := c.api()
	if err != nil {
		return err
	}
	pb, err := c.resolvePlaybook(cl, pos[0])
	if err != nil {
		return err
	}
	pj, err := buildParams(pb, params)
	if err != nil {
		return err
	}
	target, err := c.playbookTarget(cl, servers, labels, *cluster, roles)
	if err != nil {
		return err
	}
	ctx, cancel := c.call()
	defer cancel()
	res, err := cl.Playbooks.PlanPlaybook(ctx, connect.NewRequest(&apiv1.PlanPlaybookRequest{
		PlaybookId: pb.Id, ParamsJson: pj, Target: target, IncludeMaintenance: *maint}))
	if err != nil {
		return err
	}
	return c.print(res.Msg, func(w io.Writer) {
		p := res.Msg.GetPlan()
		printPlan(w, p)
		run := "zenitdeck playbooks run " + p.GetId()
		if p.GetDestructive() {
			run += " --confirm-name " + p.GetPlaybookName()
		}
		fmt.Fprintf(w, "\nRun it with: %s (before %s)\n", run, fmtTime(p.GetExpiresAt()))
	})
}

func printPlan(w io.Writer, p *apiv1.PlaybookPlan) {
	fmt.Fprintf(w, "Plan:\t%s\nPlaybook:\t%s\nDestructive:\t%s\nParameters:\t%s\nExpires:\t%s\n",
		p.GetId(), p.GetPlaybookName(), yesNo(p.GetDestructive()), dash(p.GetParamsJson()), fmtTime(p.GetExpiresAt()))
	for _, warn := range p.GetWarnings() {
		fmt.Fprintf(w, "Warning:\t%s\n", warn)
	}
	fmt.Fprintln(w, "\nSERVER\tSTEP\tKIND\tACTION\tNOTE")
	for _, s := range p.GetServers() {
		if s.GetSkipped() {
			fmt.Fprintf(w, "%s\t-\t-\t-\tskipped: %s\n", s.GetServerName(), dash(s.GetSkipReason()))
			continue
		}
		for _, st := range s.GetSteps() {
			note := ""
			switch {
			case st.GetSkipped():
				note = "skipped: " + st.GetSkipReason()
			case st.GetContinueOnError():
				note = "continue on error"
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", s.GetServerName(), st.GetName(), st.GetKind(), dash(st.GetSummary()), dash(note))
		}
		for _, warn := range s.GetWarnings() {
			fmt.Fprintf(w, "%s\t-\t-\t-\twarning: %s\n", s.GetServerName(), warn)
		}
	}
}

func runFinal(s apiv1.PlaybookRunStatus) bool {
	switch s {
	case apiv1.PlaybookRunStatus_PLAYBOOK_RUN_STATUS_SUCCEEDED, apiv1.PlaybookRunStatus_PLAYBOOK_RUN_STATUS_FAILED,
		apiv1.PlaybookRunStatus_PLAYBOOK_RUN_STATUS_ABORTED, apiv1.PlaybookRunStatus_PLAYBOOK_RUN_STATUS_EXPIRED:
		return true
	}
	return false
}

func runStatus(s apiv1.PlaybookRunStatus) string {
	return enumName(s.String(), "PLAYBOOK_RUN_STATUS_")
}

func (c *cmdCtx) getRun(cl *Clients, id string) (*apiv1.GetPlaybookRunResponse, error) {
	ctx, cancel := c.call()
	defer cancel()
	res, err := cl.Playbooks.GetRun(ctx, connect.NewRequest(&apiv1.GetPlaybookRunRequest{Id: id}))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

func runPlaybooksRun(c *cmdCtx, args []string) error {
	fs := c.flags()
	confirm := fs.String("confirm-name", "", "the playbook name (required for destructive playbooks)")
	batch := fs.Uint("batch-size", 0, "servers per batch (0 = panel default)")
	maxFail := fs.Uint("max-failures", 0, "failed servers before the rollout pauses (0 = panel default)")
	pause := fs.Duration("pause", 0, "pause between batches")
	wait := fs.Bool("wait", false, "poll the run until it ends")
	poll := fs.Duration("poll-interval", 2*time.Second, "with --wait: time between status checks")
	pos, err := c.parse(fs, args, 1, 1)
	if err != nil {
		return err
	}
	id, err := validID(pos[0], "run id")
	if err != nil {
		return err
	}
	if *poll <= 0 {
		return usagef("--poll-interval must be positive")
	}
	if *pause < 0 || *pause%time.Second != 0 || *pause > 24*time.Hour {
		return usagef("--pause must be whole seconds between 0 and 24h")
	}
	cl, err := c.api()
	if err != nil {
		return err
	}
	// The plan tells whether the playbook is destructive: check the
	// confirmation before anything is started.
	cur, err := c.getRun(cl, id)
	if err != nil {
		return err
	}
	if plan := cur.GetRun().GetPlan(); plan.GetDestructive() {
		switch *confirm {
		case "":
			return usagef("playbook %s is destructive: repeat its name with --confirm-name %s", plan.GetPlaybookName(), plan.GetPlaybookName())
		case plan.GetPlaybookName():
		default:
			return usagef("--confirm-name %q does not match the playbook name %q", *confirm, plan.GetPlaybookName())
		}
	}
	var strategy *apiv1.RolloutStrategy
	if *batch > 0 || *maxFail > 0 || *pause > 0 {
		strategy = &apiv1.RolloutStrategy{BatchSize: uint32(min(*batch, 1<<31-1)), MaxFailures: uint32(min(*maxFail, 1<<31-1)), //nolint:gosec // bounded
			PauseBetweenSeconds: uint32(min(*pause/time.Second, 1<<31-1))} //nolint:gosec // bounded and non-negative
	}
	ctx, cancel := c.call()
	res, err := cl.Playbooks.RunPlaybook(ctx, connect.NewRequest(&apiv1.RunPlaybookRequest{PlanId: id, Strategy: strategy, ConfirmName: *confirm}))
	cancel()
	if err != nil {
		return err
	}
	if !*wait {
		return c.print(res.Msg, func(w io.Writer) {
			fmt.Fprintf(w, "Run %s started as rollout %s (follow with: zenitdeck playbooks runs get %s)\n", res.Msg.RunId, res.Msg.RolloutId, res.Msg.RunId)
		})
	}
	if c.output != "json" {
		fmt.Fprintf(c.env.Stdout, "Run %s started as rollout %s.\n", res.Msg.RunId, res.Msg.RolloutId)
	}
	return c.waitRun(cl, res.Msg.RunId, *poll)
}

// waitRun polls a run until it reached a final status, prints it and fails
// unless it succeeded.
func (c *cmdCtx) waitRun(cl *Clients, id string, every time.Duration) error {
	last := apiv1.PlaybookRunStatus_PLAYBOOK_RUN_STATUS_UNSPECIFIED
	for {
		cur, err := c.getRun(cl, id)
		if err != nil {
			return err
		}
		r := cur.GetRun()
		if st := r.GetStatus(); st != last && c.output != "json" && !runFinal(st) {
			fmt.Fprintf(c.env.Stdout, "%s status: %s\n", c.env.Now().Local().Format("15:04:05"), runStatus(st))
			last = st
		}
		if runFinal(r.GetStatus()) {
			if err := c.print(cur, func(w io.Writer) { printRun(w, r) }); err != nil {
				return err
			}
			if r.GetStatus() != apiv1.PlaybookRunStatus_PLAYBOOK_RUN_STATUS_SUCCEEDED {
				return &failedError{msg: fmt.Sprintf("run %s %s", id, runStatus(r.GetStatus()))}
			}
			return nil
		}
		select {
		case <-c.ctx.Done():
			return c.ctx.Err()
		case <-time.After(every):
		}
	}
}

func printRun(w io.Writer, r *apiv1.PlaybookRun) {
	fmt.Fprintf(w, "Run:\t%s\nPlaybook:\t%s\nStatus:\t%s\nRollout:\t%s\nServers:\t%d\nParameters:\t%s\nCreated:\t%s by %s\nStarted:\t%s\nFinished:\t%s\n\n",
		r.GetId(), r.GetPlaybookName(), runStatus(r.GetStatus()), dash(r.GetRolloutId()), r.GetServerCount(), dash(r.GetParamsJson()),
		fmtTime(r.GetCreatedAt()), dash(r.GetCreatedBy()), fmtTime(r.GetStartedAt()), fmtTime(r.GetFinishedAt()))
	if len(r.GetSteps()) == 0 {
		if r.GetPlan() != nil {
			printPlan(w, r.GetPlan())
		}
		return
	}
	fmt.Fprintln(w, "SERVER\t#\tSTEP\tKIND\tSTATUS\tERROR")
	for _, s := range r.GetSteps() {
		fmt.Fprintf(w, "%s\t%d\t%s\t%s\t%s\t%s\n", s.GetServerName(), s.GetIndex()+1, s.GetName(), s.GetKind(),
			enumName(s.GetStatus().String(), "PLAYBOOK_STEP_STATUS_"), dash(s.GetError()))
	}
}

func runPlaybookRunsGet(c *cmdCtx, args []string) error {
	fs := c.flags()
	pos, err := c.parse(fs, args, 1, 1)
	if err != nil {
		return err
	}
	id, err := validID(pos[0], "run id")
	if err != nil {
		return err
	}
	cl, err := c.api()
	if err != nil {
		return err
	}
	res, err := c.getRun(cl, id)
	if err != nil {
		return err
	}
	return c.print(res, func(w io.Writer) { printRun(w, res.GetRun()) })
}
