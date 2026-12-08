package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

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
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%d\t%s\n", safe(p.Id), safe(p.Name), dash(p.Title), yesNo(p.Builtin), yesNo(p.Destructive),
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
	// An ID match wins over a name match (a name may look like a UUID).
	var byName *apiv1.Playbook
	for _, p := range res.Msg.Playbooks {
		if idErr == nil && p.Id == id.String() {
			return p, nil
		}
		if p.Name == ref && byName == nil {
			byName = p
		}
	}
	if byName != nil {
		return byName, nil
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
		run := "zenitdeck playbooks run " + safe(p.GetId())
		if p.GetDestructive() {
			run += " --confirm-name " + safe(p.GetPlaybookName())
		}
		fmt.Fprintf(w, "\nRun it with: %s (before %s)\n", run, fmtTime(p.GetExpiresAt()))
	})
}

func printPlan(w io.Writer, p *apiv1.PlaybookPlan) {
	fmt.Fprintf(w, "Plan:\t%s\nPlaybook:\t%s\nDestructive:\t%s\nParameters:\t%s\nExpires:\t%s\n",
		safe(p.GetId()), safe(p.GetPlaybookName()), yesNo(p.GetDestructive()), dash(p.GetParamsJson()), fmtTime(p.GetExpiresAt()))
	for _, warn := range p.GetWarnings() {
		fmt.Fprintf(w, "Warning:\t%s\n", safe(warn))
	}
	fmt.Fprintln(w, "\nSERVER\tSTEP\tKIND\tACTION\tNOTE")
	for _, s := range p.GetServers() {
		server := safe(s.GetServerName())
		if s.GetSkipped() {
			fmt.Fprintf(w, "%s\t-\t-\t-\tskipped: %s\n", server, dash(s.GetSkipReason()))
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
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", server, safe(st.GetName()), safe(st.GetKind()), dash(st.GetSummary()), dash(note))
		}
		for _, warn := range s.GetWarnings() {
			fmt.Fprintf(w, "%s\t-\t-\t-\twarning: %s\n", server, safe(warn))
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
	wait := fs.Bool("wait", false, "poll the run until it ends, then print the result")
	follow := fs.Bool("follow", false, "poll the run and print each step change until it ends")
	dryRun := fs.Bool("dry-run", false, "check the plan and the confirmation, print what would be started; start nothing")
	poll := fs.Duration("poll-interval", 2*time.Second, "with --wait/--follow: time between status checks")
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
	if *wait && *follow {
		return usagef("--wait and --follow are mutually exclusive")
	}
	if *dryRun && (*wait || *follow) {
		return usagef("--dry-run cannot be combined with --wait or --follow")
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
	if *dryRun {
		return c.printDryRun(cur, strategy)
	}
	ctx, cancel := c.call()
	res, err := cl.Playbooks.RunPlaybook(ctx, connect.NewRequest(&apiv1.RunPlaybookRequest{PlanId: id, Strategy: strategy, ConfirmName: *confirm}))
	cancel()
	if err != nil {
		return err
	}
	if !*wait && !*follow {
		return c.print(res.Msg, func(w io.Writer) {
			fmt.Fprintf(w, "Run %s started as rollout %s (follow with: zenitdeck playbooks runs get %s)\n", safe(res.Msg.RunId), safe(res.Msg.RolloutId), safe(res.Msg.RunId))
		})
	}
	if c.output != "json" {
		c.printf("Run %s started as rollout %s.\n", safe(res.Msg.RunId), safe(res.Msg.RolloutId))
	}
	if *follow {
		return c.followRun(cl, res.Msg.RunId, *poll)
	}
	return c.waitRun(cl, res.Msg.RunId, *poll)
}

// printDryRun prints what "playbooks run" would start. A run that is no longer
// planned cannot be started; that is reported as failure (exit 3).
func (c *cmdCtx) printDryRun(cur *apiv1.GetPlaybookRunResponse, strategy *apiv1.RolloutStrategy) error {
	r := cur.GetRun()
	if err := c.print(cur, func(w io.Writer) {
		fmt.Fprintf(w, "Dry run: nothing is started.\n\n")
		printRun(w, r)
		s := "panel default"
		if strategy != nil {
			s = fmt.Sprintf("batch size %d, max failures %d, pause %ds", strategy.GetBatchSize(), strategy.GetMaxFailures(), strategy.GetPauseBetweenSeconds())
		}
		fmt.Fprintf(w, "\nStrategy:\t%s\n", s)
	}); err != nil {
		return err
	}
	if st := r.GetStatus(); st != apiv1.PlaybookRunStatus_PLAYBOOK_RUN_STATUS_PLANNED {
		return &failedError{msg: fmt.Sprintf("run %s is %s and cannot be started: plan the playbook again", r.GetId(), runStatus(st))}
	}
	// The panel marks plans expired only in its maintenance loop; a plan past
	// expires_at is refused by RunPlaybook although its status is still planned.
	if exp := r.GetPlan().GetExpiresAt(); exp != nil && !exp.AsTime().After(c.env.Now()) {
		return &failedError{msg: fmt.Sprintf("the plan of run %s expired at %s and cannot be started: plan the playbook again", r.GetId(), fmtTime(exp))}
	}
	return nil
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
			c.printf("%s status: %s\n", c.env.Now().Local().Format("15:04:05"), runStatus(st))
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
		safe(r.GetId()), safe(r.GetPlaybookName()), runStatus(r.GetStatus()), dash(r.GetRolloutId()), r.GetServerCount(), dash(r.GetParamsJson()),
		fmtTime(r.GetCreatedAt()), dash(r.GetCreatedBy()), fmtTime(r.GetStartedAt()), fmtTime(r.GetFinishedAt()))
	if len(r.GetSteps()) == 0 {
		if r.GetPlan() != nil {
			printPlan(w, r.GetPlan())
		}
		return
	}
	fmt.Fprintln(w, "SERVER\t#\tSTEP\tKIND\tSTATUS\tERROR")
	for _, s := range r.GetSteps() {
		fmt.Fprintf(w, "%s\t%d\t%s\t%s\t%s\t%s\n", safe(s.GetServerName()), s.GetIndex()+1, safe(s.GetName()), safe(s.GetKind()),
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

// ---------------------------------------------------------------- show

// stepWhen is the condition of a definition step.
type stepWhen struct {
	Facts map[string][]string `json:"facts"`
	Param string              `json:"param"`
}

// definitionView is the part of a playbook definition "playbooks show" prints.
type definitionView struct {
	Parameters []struct {
		Name        string          `json:"name"`
		Label       string          `json:"label"`
		Description string          `json:"description"`
		Type        string          `json:"type"`
		Required    bool            `json:"required"`
		Default     json.RawMessage `json:"default"`
		Options     []string        `json:"options"`
	} `json:"parameters"`
	Steps []struct {
		ID              string    `json:"id"`
		Name            string    `json:"name"`
		Kind            string    `json:"kind"`
		When            *stepWhen `json:"when"`
		ContinueOnError bool      `json:"continue_on_error"`
	} `json:"steps"`
}

func runPlaybooksShow(c *cmdCtx, args []string) error {
	fs := c.flags()
	defOnly := fs.Bool("definition", false, "print only the definition JSON (indented)")
	pos, err := c.parse(fs, args, 1, 1)
	if err != nil {
		return err
	}
	if _, idErr := uuid.Parse(pos[0]); idErr != nil && !playbookNameRE.MatchString(pos[0]) {
		return usagef("invalid playbook %q", pos[0])
	}
	cl, err := c.api()
	if err != nil {
		return err
	}
	var pb *apiv1.Playbook
	if id, idErr := uuid.Parse(pos[0]); idErr == nil {
		ctx, cancel := c.call()
		defer cancel()
		res, err := cl.Playbooks.GetPlaybook(ctx, connect.NewRequest(&apiv1.GetPlaybookRequest{Id: id.String()}))
		if err != nil {
			return err
		}
		pb = res.Msg.GetPlaybook()
	} else if pb, err = c.resolvePlaybook(cl, pos[0]); err != nil {
		return err
	}
	if *defOnly {
		var buf bytes.Buffer
		// Trimmed: json.Indent keeps trailing whitespace (a \r there would be
		// escaped outside a string and break the JSON).
		if err := json.Indent(&buf, bytes.TrimSpace([]byte(pb.GetDefinitionJson())), "", "  "); err != nil {
			return fmt.Errorf("playbook %s: definition: %w", safe(pb.GetName()), err)
		}
		return c.writeJSON(buf.Bytes())
	}
	var def definitionView
	if err := json.Unmarshal([]byte(pb.GetDefinitionJson()), &def); err != nil {
		return fmt.Errorf("playbook %s: definition: %w", pb.GetName(), err)
	}
	return c.print(&apiv1.GetPlaybookResponse{Playbook: pb}, func(w io.Writer) {
		fmt.Fprintf(w, "ID:\t%s\nName:\t%s\nTitle:\t%s\nDescription:\t%s\nBuiltin:\t%s\nDestructive:\t%s\nActions:\t%s\nUpdated:\t%s by %s\n",
			safe(pb.GetId()), safe(pb.GetName()), dash(pb.GetTitle()), dash(pb.GetDescription()), yesNo(pb.GetBuiltin()), yesNo(pb.GetDestructive()),
			dash(strings.Join(pb.GetActionKinds(), ",")), fmtTime(pb.GetUpdatedAt()), dash(pb.GetUpdatedBy()))
		if len(def.Parameters) > 0 {
			fmt.Fprintln(w, "\nPARAMETER\tTYPE\tREQUIRED\tDEFAULT\tDESCRIPTION")
			for _, p := range def.Parameters {
				desc := p.Description
				if desc == "" {
					desc = p.Label
				}
				if len(p.Options) > 0 {
					desc = strings.TrimSpace(desc + " (" + strings.Join(p.Options, "|") + ")")
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", safe(p.Name), safe(p.Type), yesNo(p.Required), dash(string(p.Default)), dash(desc))
			}
		}
		fmt.Fprintln(w, "\n#\tSTEP\tNAME\tKIND\tWHEN\tON ERROR")
		for i, s := range def.Steps {
			onErr := "stop"
			if s.ContinueOnError {
				onErr = "continue"
			}
			fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\n", i+1, safe(s.ID), safe(s.Name), safe(s.Kind), dash(whenString(s.When)), onErr)
		}
		if pb.GetDestructive() {
			fmt.Fprintf(w, "\nDestructive: \"playbooks run\" needs --confirm-name %s\n", safe(pb.GetName()))
		}
	})
}

// whenString renders a step condition, e.g. "os_family=debian|ubuntu, param strict".
func whenString(w *stepWhen) string {
	if w == nil {
		return ""
	}
	parts := make([]string, 0, len(w.Facts)+1)
	for k, v := range w.Facts {
		parts = append(parts, k+"="+strings.Join(v, "|"))
	}
	sort.Strings(parts)
	if w.Param != "" {
		parts = append(parts, "param "+w.Param)
	}
	return strings.Join(parts, ", ")
}

// ---------------------------------------------------------------- runs

func runPlaybookRunsList(c *cmdCtx, args []string) error {
	fs := c.flags()
	playbook := fs.String("playbook", "", "only runs of this playbook (id or name)")
	limit := fs.Uint("limit", 0, "maximum number of runs (0 = panel default 50, at most 200)")
	if _, err := c.parse(fs, args, 0, 0); err != nil {
		return err
	}
	if *limit > 200 {
		return usagef("--limit must be at most 200")
	}
	cl, err := c.api()
	if err != nil {
		return err
	}
	req := &apiv1.ListPlaybookRunsRequest{Limit: uint32(*limit)} //nolint:gosec // bounded above
	if *playbook != "" {
		if id, idErr := uuid.Parse(*playbook); idErr == nil {
			req.PlaybookId = id.String()
		} else {
			pb, err := c.resolvePlaybook(cl, *playbook)
			if err != nil {
				return err
			}
			req.PlaybookId = pb.GetId()
		}
	}
	ctx, cancel := c.call()
	defer cancel()
	res, err := cl.Playbooks.ListRuns(ctx, connect.NewRequest(req))
	if err != nil {
		return err
	}
	return c.print(res.Msg, func(w io.Writer) {
		fmt.Fprintln(w, "ID\tPLAYBOOK\tSTATUS\tSERVERS\tCREATED\tBY\tFINISHED")
		for _, r := range res.Msg.GetRuns() {
			fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%s\t%s\t%s\n", safe(r.GetId()), safe(r.GetPlaybookName()), runStatus(r.GetStatus()), r.GetServerCount(),
				fmtTime(r.GetCreatedAt()), dash(r.GetCreatedBy()), fmtTime(r.GetFinishedAt()))
		}
	})
}

// stepCounts are the step results of one server.
type stepCounts struct {
	name                                                         string
	total, succeeded, failed, ignored, skipped, running, pending int
}

func (s *stepCounts) add(st apiv1.PlaybookStepStatus) {
	s.total++
	switch st {
	case apiv1.PlaybookStepStatus_PLAYBOOK_STEP_STATUS_SUCCEEDED:
		s.succeeded++
	case apiv1.PlaybookStepStatus_PLAYBOOK_STEP_STATUS_FAILED:
		s.failed++
	case apiv1.PlaybookStepStatus_PLAYBOOK_STEP_STATUS_FAILED_IGNORED:
		s.ignored++
	case apiv1.PlaybookStepStatus_PLAYBOOK_STEP_STATUS_SKIPPED:
		s.skipped++
	case apiv1.PlaybookStepStatus_PLAYBOOK_STEP_STATUS_RUNNING:
		s.running++
	default:
		s.pending++
	}
}

func (s *stepCounts) state() string {
	switch {
	case s.failed > 0:
		return "failed"
	case s.running > 0:
		return "running"
	case s.pending > 0 && s.pending < s.total:
		return "running"
	case s.pending > 0:
		return "pending"
	}
	return "done"
}

// serverCounts groups the step results of a run per server (in the order the
// servers first appear).
func serverCounts(r *apiv1.PlaybookRun) []*stepCounts {
	var out []*stepCounts
	idx := map[string]*stepCounts{}
	for _, st := range r.GetSteps() {
		key := st.GetServerId() + "\x00" + st.GetServerName()
		sc, ok := idx[key]
		if !ok {
			sc = &stepCounts{name: safe(st.GetServerName())}
			idx[key] = sc
			out = append(out, sc)
		}
		sc.add(st.GetStatus())
	}
	return out
}

func runPlaybookRunsStatus(c *cmdCtx, args []string) error {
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
	return c.print(res, func(w io.Writer) { printRunStatus(w, res.GetRun()) })
}

func printRunStatus(w io.Writer, r *apiv1.PlaybookRun) {
	fmt.Fprintf(w, "Run:\t%s\nPlaybook:\t%s\nStatus:\t%s\nRollout:\t%s\nStarted:\t%s\nFinished:\t%s\n",
		safe(r.GetId()), safe(r.GetPlaybookName()), runStatus(r.GetStatus()), dash(r.GetRolloutId()), fmtTime(r.GetStartedAt()), fmtTime(r.GetFinishedAt()))
	counts := serverCounts(r)
	if len(counts) == 0 {
		if r.GetStatus() == apiv1.PlaybookRunStatus_PLAYBOOK_RUN_STATUS_PLANNED {
			fmt.Fprintf(w, "\nNot started yet: zenitdeck playbooks run %s\n", safe(r.GetId()))
		}
		return
	}
	fmt.Fprintln(w, "\nSERVER\tSTATE\tSTEPS\tOK\tFAILED\tIGNORED\tSKIPPED\tRUNNING\tPENDING")
	for _, s := range counts {
		fmt.Fprintf(w, "%s\t%s\t%d\t%d\t%d\t%d\t%d\t%d\t%d\n", s.name, s.state(), s.total, s.succeeded, s.failed, s.ignored, s.skipped, s.running, s.pending)
	}
}

func runPlaybookRunsLog(c *cmdCtx, args []string) error {
	fs := c.flags()
	follow := fs.Bool("follow", false, "keep polling and print step changes until the run ends")
	fs.BoolVar(follow, "f", false, "short for --follow")
	poll := fs.Duration("poll-interval", 2*time.Second, "with --follow: time between status checks")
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
	cl, err := c.api()
	if err != nil {
		return err
	}
	if *follow {
		return c.followRun(cl, id, *poll)
	}
	res, err := c.getRun(cl, id)
	if err != nil {
		return err
	}
	steps := loggedSteps(res.GetRun())
	if c.output == "json" {
		for _, st := range steps {
			if err := c.printJSONLine(st); err != nil {
				return err
			}
		}
		return nil
	}
	return c.writeTable(func(w io.Writer) {
		for _, st := range steps {
			writeStepLine(w, st)
		}
		fmt.Fprintf(w, "run %s: %s\n", safe(res.GetRun().GetId()), runStatus(res.GetRun().GetStatus()))
	})
}

// loggedSteps returns the steps of a run that have started (not pending) in
// the order they happened.
func loggedSteps(r *apiv1.PlaybookRun) []*apiv1.PlaybookRunStep {
	var out []*apiv1.PlaybookRunStep
	for _, st := range r.GetSteps() {
		switch st.GetStatus() {
		case apiv1.PlaybookStepStatus_PLAYBOOK_STEP_STATUS_UNSPECIFIED, apiv1.PlaybookStepStatus_PLAYBOOK_STEP_STATUS_PENDING:
			continue
		}
		out = append(out, st)
	}
	sort.SliceStable(out, func(i, j int) bool {
		ti, tj := stepTime(out[i]), stepTime(out[j])
		if !ti.Equal(tj) {
			return ti.Before(tj)
		}
		if out[i].GetServerName() != out[j].GetServerName() {
			return out[i].GetServerName() < out[j].GetServerName()
		}
		return out[i].GetIndex() < out[j].GetIndex()
	})
	return out
}

// stepTime is the time of the latest state change of a step.
func stepTime(st *apiv1.PlaybookRunStep) time.Time {
	switch {
	case st.GetFinishedAt() != nil:
		return st.GetFinishedAt().AsTime()
	case st.GetStartedAt() != nil:
		return st.GetStartedAt().AsTime()
	}
	return time.Time{}
}

func writeStepLine(w io.Writer, st *apiv1.PlaybookRunStep) {
	ts := "-"
	if t := stepTime(st); !t.IsZero() {
		ts = t.Local().Format("15:04:05")
	}
	line := fmt.Sprintf("%s\t%s\t#%d\t%s\t%s\t%s", ts, safe(st.GetServerName()), st.GetIndex()+1, safe(st.GetName()), safe(st.GetKind()),
		enumName(st.GetStatus().String(), "PLAYBOOK_STEP_STATUS_"))
	if e := safe(st.GetError()); e != "" {
		line += "\t" + e
	}
	fmt.Fprintln(w, line)
}

// printJSONLine writes msg as one line of JSON (JSON lines for streams).
func (c *cmdCtx) printJSONLine(msg proto.Message) error {
	b, err := marshalJSON(msg, "")
	if err != nil {
		return err
	}
	return c.writeJSON(b)
}

// followRun polls a run and prints every step whose status changed (as a log
// line) and every change of the run status until the run reached a final
// status. With -o json both are JSON lines: a step is a PlaybookRunStep
// object, a run status change is a GetPlaybookRunResponse object ({"run":
// {...}} without steps and plan). It fails unless the run succeeded.
func (c *cmdCtx) followRun(cl *Clients, id string, every time.Duration) error {
	seen := map[string]apiv1.PlaybookStepStatus{}
	last := apiv1.PlaybookRunStatus_PLAYBOOK_RUN_STATUS_UNSPECIFIED
	for {
		cur, err := c.getRun(cl, id)
		if err != nil {
			return err
		}
		r := cur.GetRun()
		var changed []*apiv1.PlaybookRunStep
		for _, st := range loggedSteps(r) {
			key := st.GetServerId() + "/" + st.GetServerName() + "/" + strconv.FormatUint(uint64(st.GetIndex()), 10)
			if seen[key] == st.GetStatus() {
				continue
			}
			seen[key] = st.GetStatus()
			changed = append(changed, st)
		}
		st := r.GetStatus()
		statusChanged := st != last
		last = st
		if c.output == "json" {
			for _, s := range changed {
				if err := c.printJSONLine(s); err != nil {
					return err
				}
			}
			if statusChanged {
				if err := c.printJSONLine(&apiv1.GetPlaybookRunResponse{Run: runSummary(r)}); err != nil {
					return err
				}
			}
		} else {
			if err := c.writeTable(func(w io.Writer) {
				for _, s := range changed {
					writeStepLine(w, s)
				}
			}); err != nil {
				return err
			}
			if statusChanged {
				c.printf("%s run %s: %s\n", c.env.Now().Local().Format("15:04:05"), id, runStatus(st))
			}
		}
		if runFinal(st) {
			if st != apiv1.PlaybookRunStatus_PLAYBOOK_RUN_STATUS_SUCCEEDED {
				return &failedError{msg: fmt.Sprintf("run %s %s", id, runStatus(st))}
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

// runSummary returns r without its steps and plan (for status lines).
func runSummary(r *apiv1.PlaybookRun) *apiv1.PlaybookRun {
	out, ok := proto.Clone(r).(*apiv1.PlaybookRun)
	if !ok || out == nil {
		return &apiv1.PlaybookRun{}
	}
	out.Steps, out.Plan = nil, nil
	return out
}
