package main

import (
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

// ---------------------------------------------------------------- helpers

func fmtTime(t *timestamppb.Timestamp) string {
	if t == nil {
		return "-"
	}
	return t.AsTime().Local().Format("2006-01-02 15:04")
}

// dash returns s cleaned for terminal output (see safe), or "-" if that is
// empty.
func dash(s string) string {
	s = safe(s)
	if s == "" {
		return "-"
	}
	return s
}

func enumName(s, prefix string) string {
	return strings.ToLower(strings.TrimPrefix(s, prefix))
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

func validID(s, what string) (string, error) {
	id, err := uuid.Parse(s)
	if err != nil || id == uuid.Nil {
		return "", usagef("invalid %s %q (expected a UUID)", what, s)
	}
	return id.String(), nil
}

var (
	serverNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,252}$`)
	clusterIDRE  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)
)

// validClusterID reports whether id is a safe Kubernetes cluster identifier
// (non-nil UUID or matching ^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$).
func validClusterID(id string) bool {
	if !clusterIDRE.MatchString(id) {
		return false
	}
	if u, err := uuid.Parse(id); err == nil && u == uuid.Nil {
		return false
	}
	return true
}

// resolveServer accepts a server id or an exact server name.
func (c *cmdCtx) resolveServer(cl *Clients, ref string) (string, error) {
	if id, err := uuid.Parse(ref); err == nil && id != uuid.Nil {
		return id.String(), nil
	}
	if !serverNameRE.MatchString(ref) {
		return "", usagef("invalid server %q", ref)
	}
	ctx, cancel := c.call()
	defer cancel()
	res, err := cl.Servers.ListServers(ctx, connect.NewRequest(&apiv1.ListServersRequest{}))
	if err != nil {
		return "", err
	}
	for _, s := range res.Msg.Servers {
		if s.Name == ref {
			return s.Id, nil
		}
	}
	return "", fmt.Errorf("server %q not found", ref)
}

// resolveK8sCluster accepts a Kubernetes cluster id or name.
func (c *cmdCtx) resolveK8sCluster(cl *Clients, ref string) (string, error) {
	if id, err := uuid.Parse(ref); err == nil && id != uuid.Nil {
		return id.String(), nil
	}
	if !serverNameRE.MatchString(ref) {
		return "", usagef("invalid cluster %q", ref)
	}
	ctx, cancel := c.call()
	defer cancel()
	res, err := cl.K8s.ListClusters(ctx, connect.NewRequest(&apiv1.ListK8SClustersRequest{}))
	if err != nil {
		return "", err
	}
	for _, k := range res.Msg.Clusters {
		if k.Name == ref {
			if !validClusterID(k.Id) {
				return "", fmt.Errorf("invalid cluster id returned by panel for %q", ref)
			}
			return k.Id, nil
		}
	}
	return "", fmt.Errorf("kubernetes cluster %q not found", ref)
}

// ---------------------------------------------------------------- servers

func runServersList(c *cmdCtx, args []string) error {
	fs := c.flags()
	labels := labelMap{}
	fs.Var(labels, "label", "label selector key=value (repeatable)")
	cluster := fs.String("cluster", "", "only members of this logical cluster (id)")
	if _, err := c.parse(fs, args, 0, 0); err != nil {
		return err
	}
	if *cluster != "" {
		id, err := validID(*cluster, "cluster id")
		if err != nil {
			return err
		}
		*cluster = id
	}
	cl, err := c.api()
	if err != nil {
		return err
	}
	ctx, cancel := c.call()
	defer cancel()
	res, err := cl.Servers.ListServers(ctx, connect.NewRequest(&apiv1.ListServersRequest{Labels: labels, ClusterId: *cluster}))
	if err != nil {
		return err
	}
	return c.print(res.Msg, func(w io.Writer) {
		fmt.Fprintln(w, "ID\tNAME\tSTATUS\tOS\tAGENT\tLAST SEEN\tLABELS")
		for _, s := range res.Msg.Servers {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", safe(s.Id), safe(s.Name), enumName(s.Status.String(), "SERVER_STATUS_"),
				dash(s.GetInventory().GetOsName()), dash(s.AgentVersion), fmtTime(s.LastSeenAt), dash(labelMap(s.Labels).String()))
		}
	})
}

func runServersGet(c *cmdCtx, args []string) error {
	fs := c.flags()
	pos, err := c.parse(fs, args, 1, 1)
	if err != nil {
		return err
	}
	cl, err := c.api()
	if err != nil {
		return err
	}
	id, err := c.resolveServer(cl, pos[0])
	if err != nil {
		return err
	}
	ctx, cancel := c.call()
	defer cancel()
	res, err := cl.Servers.GetServer(ctx, connect.NewRequest(&apiv1.GetServerRequest{Id: id}))
	if err != nil {
		return err
	}
	return c.print(res.Msg, func(w io.Writer) {
		s := res.Msg.GetServer()
		inv := s.GetInventory()
		rows := [][2]string{
			{"ID", safe(s.GetId())}, {"Name", safe(s.GetName())}, {"Status", enumName(s.GetStatus().String(), "SERVER_STATUS_")},
			{"Hostname", dash(inv.GetHostname())}, {"OS", dash(inv.GetOsName() + " " + inv.GetOsVersion())},
			{"Kernel", dash(inv.GetKernel())}, {"Arch", dash(inv.GetArch())}, {"CPUs", fmt.Sprint(inv.GetCpuCount())},
			{"Memory", fmt.Sprintf("%.1f GiB", float64(inv.GetMemoryTotalBytes())/(1<<30))},
			{"Agent", dash(s.GetAgentVersion())}, {"Last seen", fmtTime(s.GetLastSeenAt())},
			{"Labels", dash(labelMap(s.GetLabels()).String())},
		}
		if s.ClockOffsetMs != nil {
			rows = append(rows, [2]string{"Clock offset", fmt.Sprintf("%d ms", s.GetClockOffsetMs())})
		}
		for _, r := range rows {
			fmt.Fprintf(w, "%s:\t%s\n", r[0], r[1])
		}
	})
}

func runServersPing(c *cmdCtx, args []string) error {
	fs := c.flags()
	pos, err := c.parse(fs, args, 1, 1)
	if err != nil {
		return err
	}
	cl, err := c.api()
	if err != nil {
		return err
	}
	id, err := c.resolveServer(cl, pos[0])
	if err != nil {
		return err
	}
	ctx, cancel := c.call()
	defer cancel()
	res, err := cl.Servers.PingServer(ctx, connect.NewRequest(&apiv1.PingServerRequest{Id: id}))
	if err != nil {
		return err
	}
	return c.print(res.Msg, func(w io.Writer) {
		fmt.Fprintf(w, "%s: %d ms\n", pos[0], res.Msg.RoundTripMs)
	})
}

// ---------------------------------------------------------------- services

// unitRE matches systemd unit names (and globs for --pattern).
var (
	unitRE    = regexp.MustCompile(`^[A-Za-z0-9:_.@\\-]{1,256}$`)
	unitGlob  = regexp.MustCompile(`^[A-Za-z0-9:_.@\\*?\[\]-]{1,256}$`)
	unitState = regexp.MustCompile(`^[a-z-]{1,32}$`)
)

func runServicesList(c *cmdCtx, args []string) error {
	fs := c.flags()
	var patterns, states stringList
	fs.Var(&patterns, "pattern", "glob on unit names, e.g. nginx*.service (repeatable)")
	fs.Var(&states, "state", "active, sub or load state, e.g. failed (repeatable)")
	pos, err := c.parse(fs, args, 1, 1)
	if err != nil {
		return err
	}
	if len(patterns) > 32 || len(states) > 16 {
		return usagef("at most 32 patterns and 16 states")
	}
	for _, p := range patterns {
		if !unitGlob.MatchString(p) {
			return usagef("invalid pattern %q", p)
		}
	}
	for _, s := range states {
		if !unitState.MatchString(s) {
			return usagef("invalid state %q", s)
		}
	}
	cl, err := c.api()
	if err != nil {
		return err
	}
	id, err := c.resolveServer(cl, pos[0])
	if err != nil {
		return err
	}
	ctx, cancel := c.call()
	defer cancel()
	res, err := cl.Units.ListUnits(ctx, connect.NewRequest(&apiv1.ListUnitsRequest{ServerId: id, Patterns: patterns, States: states}))
	if err != nil {
		return err
	}
	return c.print(res.Msg, func(w io.Writer) {
		fmt.Fprintln(w, "UNIT\tLOAD\tACTIVE\tSUB\tENABLED\tDESCRIPTION")
		for _, u := range res.Msg.Units {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", safe(u.Name), safe(u.LoadState), safe(u.ActiveState), safe(u.SubState), dash(u.UnitFileState), safe(u.Description))
		}
	})
}

func runServicesRestart(c *cmdCtx, args []string) error {
	fs := c.flags()
	pos, err := c.parse(fs, args, 2, 2)
	if err != nil {
		return err
	}
	if !unitRE.MatchString(pos[1]) {
		return usagef("invalid unit name %q", pos[1])
	}
	cl, err := c.api()
	if err != nil {
		return err
	}
	id, err := c.resolveServer(cl, pos[0])
	if err != nil {
		return err
	}
	ctx, cancel := c.call()
	defer cancel()
	res, err := cl.Units.ControlUnit(ctx, connect.NewRequest(&apiv1.ControlUnitRequest{
		ServerId: id, Unit: pos[1], Op: agentv1.UnitOperation_UNIT_OPERATION_RESTART}))
	if err != nil {
		return err
	}
	return c.print(res.Msg, func(w io.Writer) {
		u := res.Msg.GetUnit()
		fmt.Fprintf(w, "%s restarted: %s (%s)\n", pos[1], dash(u.GetActiveState()), dash(u.GetSubState()))
	})
}

// agentVersionRE mirrors the release version names of the panel.
var agentVersionRE = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z._+-]{0,63}$`)

// runServersAgentUpdate starts an agent self-update (one job per server):
// the agents fetch the signed release from the panel, verify it against
// their embedded release key, replace their binary and restart.
func runServersAgentUpdate(c *cmdCtx, args []string) error {
	fs := c.flags()
	labels := labelMap{}
	fs.Var(labels, "label", "select servers by label key=value (repeatable)")
	version := fs.String("version", "", "target agent version (default: agent/latest of the panel)")
	allowDowngrade := fs.Bool("allow-downgrade", false, "permit an older version (needs a dangerous token / fresh second factor)")
	wait := fs.Bool("wait", false, "follow the jobs until they end")
	pos, err := c.parse(fs, args, 0, -1)
	if err != nil {
		return err
	}
	if len(pos) == 0 && len(labels) == 0 {
		return usagef("name at least one SERVER or --label")
	}
	if *version != "" && *version != "latest" && !agentVersionRE.MatchString(*version) {
		return usagef("invalid --version %q", *version)
	}
	cl, err := c.api()
	if err != nil {
		return err
	}
	ids := make([]string, 0, len(pos))
	for _, s := range pos {
		id, err := c.resolveServer(cl, s)
		if err != nil {
			return err
		}
		ids = append(ids, id)
	}
	if len(labels) > 0 {
		ctx, cancel := c.call()
		res, err := cl.Servers.ListServers(ctx, connect.NewRequest(&apiv1.ListServersRequest{Labels: labels}))
		cancel()
		if err != nil {
			return err
		}
		for _, s := range res.Msg.Servers {
			ids = append(ids, s.Id)
		}
		if len(ids) == 0 {
			return usagef("no server matches the labels")
		}
	}
	ctx, cancel := c.call()
	defer cancel()
	res, err := cl.Updates.UpdateAgents(ctx, connect.NewRequest(&apiv1.UpdateAgentsRequest{
		ServerIds: ids, Version: *version, AllowDowngrade: *allowDowngrade}))
	if err != nil {
		return err
	}
	if !*wait || c.output != "json" {
		if err := c.print(res.Msg, func(w io.Writer) { printAgentUpdateTargets(w, res.Msg) }); err != nil || !*wait {
			return err
		}
	}
	var failed []string
	for _, t := range res.Msg.Targets {
		if t.JobId == "" {
			continue
		}
		if c.output != "json" {
			c.printf("%s: following job %s\n", safe(t.ServerName), safe(t.JobId))
		}
		if err := c.watchJob(cl, t.JobId); err != nil {
			var fe *failedError
			if !errors.As(err, &fe) {
				return err
			}
			failed = append(failed, t.ServerName)
		}
	}
	if len(failed) > 0 {
		return &failedError{msg: fmt.Sprintf("agent update failed on %d server(s): %s", len(failed), safe(strings.Join(failed, ", ")))}
	}
	return nil
}

func printAgentUpdateTargets(w io.Writer, m *apiv1.UpdateAgentsResponse) {
	fmt.Fprintf(w, "Target version %s\n", safe(m.Version))
	fmt.Fprintln(w, "SERVER\tCURRENT\tJOB\tSKIPPED")
	for _, t := range m.Targets {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", safe(t.ServerName), dash(t.CurrentVersion), dash(t.JobId), dash(t.SkippedReason))
	}
}

// ---------------------------------------------------------------- updates

func runUpdatesPlan(c *cmdCtx, args []string) error {
	fs := c.flags()
	var servers stringList
	labels := labelMap{}
	fs.Var(&servers, "server", "server id or name (repeatable)")
	fs.Var(labels, "label", "label selector key=value (repeatable)")
	packages := fs.Bool("packages", false, "list the packages")
	if _, err := c.parse(fs, args, 0, 0); err != nil {
		return err
	}
	cl, err := c.api()
	if err != nil {
		return err
	}
	ids := make([]string, 0, len(servers))
	for _, s := range servers {
		id, err := c.resolveServer(cl, s)
		if err != nil {
			return err
		}
		ids = append(ids, id)
	}
	ctx, cancel := c.call()
	defer cancel()
	res, err := cl.Updates.ListUpdates(ctx, connect.NewRequest(&apiv1.ListUpdatesRequest{
		ServerIds: ids, Labels: labels, SummaryOnly: !*packages && c.output != "json"}))
	if err != nil {
		return err
	}
	return c.print(res.Msg, func(w io.Writer) {
		if *packages {
			fmt.Fprintln(w, "SERVER\tPACKAGE\tCURRENT\tNEW\tSECURITY\tORIGIN")
			for _, s := range res.Msg.Servers {
				for _, p := range s.Updates {
					fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", safe(s.ServerName), safe(p.Name), safe(p.CurrentVersion), safe(p.NewVersion), yesNo(p.Security), dash(p.Origin))
				}
			}
			return
		}
		fmt.Fprintln(w, "SERVER\tCONNECTED\tUPDATES\tSECURITY\tREBOOT REQUIRED\tREFRESHED\tERROR")
		for _, s := range res.Msg.Servers {
			fmt.Fprintf(w, "%s\t%s\t%d\t%d\t%s\t%s\t%s\n", safe(s.ServerName), yesNo(s.Connected), s.TotalCount, s.SecurityCount,
				yesNo(s.RebootRequired), fmtTime(s.RefreshedAt), dash(s.RefreshError))
		}
	})
}

var packageRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.+_:~-]{0,127}$`)

func runUpdatesApply(c *cmdCtx, args []string) error {
	fs := c.flags()
	mode := fs.String("mode", "all", "all, security or names")
	var names stringList
	fs.Var(&names, "package", "package name for --mode names (repeatable)")
	reboot := fs.String("reboot", "never", "never, if-required or always (reboots need a dangerous token)")
	autoremove := fs.Bool("autoremove", false, "remove no longer needed dependencies")
	wait := fs.Bool("wait", false, "follow the job until it ends")
	pos, err := c.parse(fs, args, 1, 1)
	if err != nil {
		return err
	}
	req := &apiv1.InstallUpdatesRequest{Autoremove: *autoremove}
	switch *mode {
	case "all":
		req.Mode = apiv1.InstallMode_INSTALL_MODE_ALL
	case "security":
		req.Mode = apiv1.InstallMode_INSTALL_MODE_SECURITY
	case "names":
		req.Mode = apiv1.InstallMode_INSTALL_MODE_NAMES
	default:
		return usagef("--mode must be all, security or names")
	}
	if (req.Mode == apiv1.InstallMode_INSTALL_MODE_NAMES) != (len(names) > 0) {
		return usagef("--package is required with --mode names and not allowed otherwise")
	}
	if len(names) > 500 {
		return usagef("at most 500 packages")
	}
	for _, n := range names {
		if !packageRE.MatchString(n) {
			return usagef("invalid package name %q", n)
		}
	}
	req.Names = names
	switch *reboot {
	case "never":
		req.RebootPolicy = apiv1.RebootPolicy_REBOOT_POLICY_NEVER
	case "if-required":
		req.RebootPolicy = apiv1.RebootPolicy_REBOOT_POLICY_IF_REQUIRED
	case "always":
		req.RebootPolicy = apiv1.RebootPolicy_REBOOT_POLICY_ALWAYS
	default:
		return usagef("--reboot must be never, if-required or always")
	}
	cl, err := c.api()
	if err != nil {
		return err
	}
	if req.ServerId, err = c.resolveServer(cl, pos[0]); err != nil {
		return err
	}
	ctx, cancel := c.call()
	defer cancel()
	res, err := cl.Updates.InstallUpdates(ctx, connect.NewRequest(req))
	if err != nil {
		return err
	}
	if !*wait {
		return c.print(res.Msg, func(w io.Writer) {
			fmt.Fprintf(w, "Job %s started (follow with: zenitdeck jobs watch %s)\n", safe(res.Msg.JobId), safe(res.Msg.JobId))
		})
	}
	if c.output != "json" {
		c.printf("Job %s started.\n", safe(res.Msg.JobId))
	}
	return c.watchJob(cl, res.Msg.JobId)
}

// ---------------------------------------------------------------- clusters

func runClustersList(c *cmdCtx, args []string) error {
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
	res, err := cl.Clusters.ListClusters(ctx, connect.NewRequest(&apiv1.ListClustersRequest{}))
	if err != nil {
		return err
	}
	return c.print(res.Msg, func(w io.Writer) {
		fmt.Fprintln(w, "ID\tNAME\tTYPE\tMEMBERS\tDESCRIPTION")
		for _, k := range res.Msg.Clusters {
			fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%s\n", safe(k.Id), safe(k.Name), safe(k.Type), k.MemberCount, dash(k.Description))
		}
	})
}

// ---------------------------------------------------------------- rollouts

func runRolloutsStatus(c *cmdCtx, args []string) error {
	fs := c.flags()
	cluster := fs.String("cluster", "", "only rollouts of this logical cluster (id)")
	active := fs.Bool("active", false, "only pending, running and paused rollouts")
	pos, err := c.parse(fs, args, 0, 1)
	if err != nil {
		return err
	}
	cl, err := c.api()
	if err != nil {
		return err
	}
	ctx, cancel := c.call()
	defer cancel()
	if len(pos) == 1 {
		id, err := validID(pos[0], "rollout id")
		if err != nil {
			return err
		}
		res, err := cl.Rollouts.GetRollout(ctx, connect.NewRequest(&apiv1.GetRolloutRequest{RolloutId: id}))
		if err != nil {
			return err
		}
		return c.print(res.Msg, func(w io.Writer) {
			r := res.Msg.GetRollout()
			fmt.Fprintf(w, "Rollout:\t%s (%s)\nStatus:\t%s\nBatch:\t%d/%d\nSteps:\t%d ok, %d failed, %d skipped of %d\nError:\t%s\n\n",
				safe(r.GetName()), safe(r.GetId()), enumName(r.GetStatus().String(), "ROLLOUT_STATUS_"), min(r.GetCurrentBatch()+1, r.GetTotalBatches()),
				r.GetTotalBatches(), r.GetStepsSucceeded(), r.GetStepsFailed(), r.GetStepsSkipped(), r.GetStepsTotal(), dash(r.GetError()))
			fmt.Fprintln(w, "BATCH\tSERVER\tSTATUS\tMESSAGE")
			for _, b := range r.GetBatches() {
				for _, s := range b.GetSteps() {
					msg := s.GetMessage()
					if s.GetError() != "" {
						msg = s.GetError()
					}
					fmt.Fprintf(w, "%d\t%s\t%s\t%s\n", b.GetIndex()+1, safe(s.GetServerName()), enumName(s.GetStatus().String(), "ROLLOUT_STEP_STATUS_"), dash(msg))
				}
			}
		})
	}
	req := &apiv1.ListRolloutsRequest{PageSize: 100}
	if *cluster != "" {
		if req.ClusterId, err = validID(*cluster, "cluster id"); err != nil {
			return err
		}
	}
	if *active {
		req.Statuses = []apiv1.RolloutStatus{apiv1.RolloutStatus_ROLLOUT_STATUS_PENDING, apiv1.RolloutStatus_ROLLOUT_STATUS_RUNNING,
			apiv1.RolloutStatus_ROLLOUT_STATUS_PAUSED, apiv1.RolloutStatus_ROLLOUT_STATUS_PAUSED_ON_FAILURE}
	}
	res, err := cl.Rollouts.ListRollouts(ctx, connect.NewRequest(req))
	if err != nil {
		return err
	}
	return c.print(res.Msg, func(w io.Writer) {
		fmt.Fprintln(w, "ID\tNAME\tSTATUS\tBATCH\tOK\tFAILED\tCREATED")
		for _, r := range res.Msg.Rollouts {
			fmt.Fprintf(w, "%s\t%s\t%s\t%d/%d\t%d\t%d\t%s\n", safe(r.Id), safe(r.Name), enumName(r.Status.String(), "ROLLOUT_STATUS_"),
				min(r.CurrentBatch+1, r.TotalBatches), r.TotalBatches, r.StepsSucceeded, r.StepsFailed, fmtTime(r.CreatedAt))
		}
	})
}

// ---------------------------------------------------------------- alerts

func runAlertsList(c *cmdCtx, args []string) error {
	fs := c.flags()
	var states stringList
	fs.Var(&states, "state", "pending, firing or resolved (repeatable; default: pending and firing)")
	server := fs.String("server", "", "only alerts of this server (id or name)")
	limit := fs.Uint("limit", 50, "maximum number of alerts (1..200)")
	if _, err := c.parse(fs, args, 0, 0); err != nil {
		return err
	}
	if *limit < 1 || *limit > 200 {
		return usagef("--limit must be 1..200")
	}
	req := &apiv1.ListAlertsRequest{PageSize: uint32(*limit)}
	if len(states) == 0 {
		states = stringList{"pending", "firing"}
	}
	for _, s := range states {
		v, ok := apiv1.AlertState_value["ALERT_STATE_"+strings.ToUpper(s)]
		if !ok || v == 0 {
			return usagef("invalid state %q", s)
		}
		req.States = append(req.States, apiv1.AlertState(v))
	}
	cl, err := c.api()
	if err != nil {
		return err
	}
	if *server != "" {
		if req.ServerId, err = c.resolveServer(cl, *server); err != nil {
			return err
		}
	}
	ctx, cancel := c.call()
	defer cancel()
	res, err := cl.Alerts.ListAlerts(ctx, connect.NewRequest(req))
	if err != nil {
		return err
	}
	return c.print(res.Msg, func(w io.Writer) {
		fmt.Fprintln(w, "ID\tSEVERITY\tSTATE\tRULE\tSERVER\tSINCE\tACKED BY")
		for _, a := range res.Msg.Alerts {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", safe(a.Id), enumName(a.Severity.String(), "ALERT_SEVERITY_"),
				enumName(a.State.String(), "ALERT_STATE_"), safe(a.RuleName), dash(a.ServerName), fmtTime(a.StartedAt), dash(a.AcknowledgedBy))
		}
	})
}

func runAlertsAck(c *cmdCtx, args []string) error {
	fs := c.flags()
	comment := fs.String("comment", "", "comment (at most 1024 characters)")
	pos, err := c.parse(fs, args, 1, 1)
	if err != nil {
		return err
	}
	id, err := validID(pos[0], "alert id")
	if err != nil {
		return err
	}
	if len(*comment) > 1024 || strings.ContainsRune(*comment, 0) {
		return usagef("invalid comment")
	}
	cl, err := c.api()
	if err != nil {
		return err
	}
	ctx, cancel := c.call()
	defer cancel()
	res, err := cl.Alerts.AcknowledgeAlert(ctx, connect.NewRequest(&apiv1.AcknowledgeAlertRequest{AlertId: id, Comment: *comment}))
	if err != nil {
		return err
	}
	return c.print(res.Msg, func(w io.Writer) {
		fmt.Fprintf(w, "Alert %s acknowledged.\n", id)
	})
}

// ---------------------------------------------------------------- jobs

func runJobsWatch(c *cmdCtx, args []string) error {
	fs := c.flags()
	pos, err := c.parse(fs, args, 1, 1)
	if err != nil {
		return err
	}
	id, err := validID(pos[0], "job id")
	if err != nil {
		return err
	}
	cl, err := c.api()
	if err != nil {
		return err
	}
	return c.watchJob(cl, id)
}

func jobFinal(s apiv1.JobState) bool {
	return s == apiv1.JobState_JOB_STATE_SUCCEEDED || s == apiv1.JobState_JOB_STATE_FAILED || s == apiv1.JobState_JOB_STATE_CANCELED
}

// maxWatchReconnects bounds reconnects of a job watch (the panel ends
// streams after auth.max_stream_duration).
const maxWatchReconnects = 20

// watchRetryDelay is the pause before a job watch reconnects.
var watchRetryDelay = time.Second

// watchJob follows a job (reconnecting after the server ended the stream)
// and fails when the job did not succeed. JSON output prints one event per line.
func (c *cmdCtx) watchJob(cl *Clients, id string) error {
	var after uint64
	for attempt := 0; ; attempt++ {
		final, err := c.watchJobOnce(cl, id, &after)
		if final != apiv1.JobState_JOB_STATE_UNSPECIFIED {
			if final != apiv1.JobState_JOB_STATE_SUCCEEDED {
				return &failedError{msg: fmt.Sprintf("job %s %s", id, enumName(final.String(), "JOB_STATE_"))}
			}
			return nil
		}
		code := connect.CodeOf(err)
		retry := err == nil || code == connect.CodeUnavailable || code == connect.CodeDeadlineExceeded
		if !retry || attempt >= maxWatchReconnects || c.ctx.Err() != nil {
			if err == nil {
				err = errors.New("job stream ended")
			}
			return err
		}
		// The stream ended without a final state: check the job, then reconnect.
		ctx, cancel := c.call()
		res, gerr := cl.Updates.GetJob(ctx, connect.NewRequest(&apiv1.GetJobRequest{JobId: id}))
		cancel()
		if gerr != nil {
			return gerr
		}
		if st := res.Msg.GetJob().GetState(); jobFinal(st) {
			if c.output != "json" {
				c.printf("job %s: %s\n", id, enumName(st.String(), "JOB_STATE_"))
			}
			if st != apiv1.JobState_JOB_STATE_SUCCEEDED {
				return &failedError{msg: fmt.Sprintf("job %s %s: %s", id, enumName(st.String(), "JOB_STATE_"), res.Msg.GetJob().GetError())}
			}
			return nil
		}
		select {
		case <-c.ctx.Done():
			return c.ctx.Err()
		case <-time.After(watchRetryDelay):
		}
	}
}

func (c *cmdCtx) watchJobOnce(cl *Clients, id string, after *uint64) (apiv1.JobState, error) {
	stream, err := cl.Updates.WatchJob(c.ctx, connect.NewRequest(&apiv1.WatchJobRequest{JobId: id, AfterSeq: *after}))
	if err != nil {
		return 0, err
	}
	defer stream.Close()
	for stream.Receive() {
		ev := stream.Msg()
		*after = max(*after, ev.Seq)
		if c.output == "json" {
			b, err := marshalJSON(ev, "")
			if err != nil {
				return 0, err
			}
			if err := c.writeJSON(b); err != nil {
				return 0, err
			}
		} else {
			line := safe(ev.Message)
			if ev.Kind == apiv1.JobEventKind_JOB_EVENT_KIND_STATE {
				line = "state: " + enumName(ev.State.String(), "JOB_STATE_")
				if m := safe(ev.Message); m != "" {
					line += " (" + m + ")"
				}
			}
			pct := ""
			if ev.Percent >= 0 && ev.Kind == apiv1.JobEventKind_JOB_EVENT_KIND_PROGRESS {
				pct = fmt.Sprintf(" [%3d%%]", ev.Percent)
			}
			c.printf("%s%s %s\n", ev.GetTime().AsTime().Local().Format("15:04:05"), pct, line)
		}
		if ev.Kind == apiv1.JobEventKind_JOB_EVENT_KIND_STATE && jobFinal(ev.State) {
			return ev.State, nil
		}
	}
	return 0, stream.Err()
}

// ---------------------------------------------------------------- k8s

func runK8sClustersList(c *cmdCtx, args []string) error {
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
	res, err := cl.K8s.ListClusters(ctx, connect.NewRequest(&apiv1.ListK8SClustersRequest{}))
	if err != nil {
		return err
	}
	return c.print(res.Msg, func(w io.Writer) {
		fmt.Fprintln(w, "ID\tNAME\tSTATUS\tDISTRIBUTION\tVERSION\tNODES\tMODE")
		for _, k := range res.Msg.Clusters {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%d/%d\t%s\n", safe(k.Id), safe(k.Name), enumName(k.Status.String(), "K8S_CLUSTER_STATUS_"),
				dash(k.Distribution), dash(k.Version), k.ReadyNodeCount, k.NodeCount, enumName(k.Mode.String(), "K8S_AGENT_MODE_"))
		}
	})
}

// ---------------------------------------------------------------- tokens

func tokenStatus(t *apiv1.APIToken, now time.Time) string {
	switch {
	case t.RevokedAt != nil:
		return "revoked"
	case t.ExpiresAt != nil && !t.ExpiresAt.AsTime().After(now):
		return "expired"
	}
	return "active"
}

func runTokensList(c *cmdCtx, args []string) error {
	fs := c.flags()
	all := fs.Bool("all", false, "tokens of all users (admin)")
	ended := fs.Bool("include-ended", false, "also revoked and expired tokens")
	if _, err := c.parse(fs, args, 0, 0); err != nil {
		return err
	}
	cl, err := c.api()
	if err != nil {
		return err
	}
	ctx, cancel := c.call()
	defer cancel()
	res, err := cl.Tokens.ListTokens(ctx, connect.NewRequest(&apiv1.ListAPITokensRequest{AllUsers: *all, IncludeEnded: *ended}))
	if err != nil {
		return err
	}
	sort.SliceStable(res.Msg.Tokens, func(i, j int) bool {
		return res.Msg.Tokens[i].GetCreatedAt().AsTime().After(res.Msg.Tokens[j].GetCreatedAt().AsTime())
	})
	now := c.env.Now()
	return c.print(res.Msg, func(w io.Writer) {
		fmt.Fprintln(w, "ID\tNAME\tUSER\tROLE\tDANGEROUS\tPREFIX\tSTATUS\tEXPIRES\tLAST USED")
		for _, t := range res.Msg.Tokens {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", safe(t.Id), safe(t.Name), safe(t.Username), roleName(t.Role), yesNo(t.Dangerous),
				safe(t.Prefix), tokenStatus(t, now), fmtTime(t.ExpiresAt), fmtTime(t.LastUsedAt))
		}
	})
}

func runTokensCreate(c *cmdCtx, args []string) error {
	fs := c.flags()
	name := fs.String("name", "", "token name (required)")
	role := fs.String("role", "", "readonly, operator or admin (default: your role)")
	expires := fs.String("expires", "", "lifetime (e.g. 720h) or RFC 3339 time (default: panel default)")
	if _, err := c.parse(fs, args, 0, 0); err != nil {
		return err
	}
	if *name == "" || len(*name) > 64 {
		return usagef("--name is required (at most 64 characters)")
	}
	req := &apiv1.CreateAPITokenRequest{Name: *name}
	if *role != "" {
		v, ok := apiv1.Role_value["ROLE_"+strings.ToUpper(*role)]
		if !ok || v == 0 {
			return usagef("--role must be readonly, operator or admin")
		}
		req.Role = apiv1.Role(v)
	}
	if *expires != "" {
		if d, err := time.ParseDuration(*expires); err == nil {
			if d <= 0 {
				return usagef("--expires must be positive")
			}
			req.ExpiresAt = timestamppb.New(c.env.Now().Add(d))
		} else if t, err := time.Parse(time.RFC3339, *expires); err == nil {
			req.ExpiresAt = timestamppb.New(t)
		} else {
			return usagef("--expires must be a duration like 720h or an RFC 3339 time")
		}
	}
	cl, err := c.api()
	if err != nil {
		return err
	}
	ctx, cancel := c.call()
	defer cancel()
	res, err := cl.Tokens.CreateToken(ctx, connect.NewRequest(req))
	if err != nil {
		return err
	}
	return c.print(res.Msg, func(w io.Writer) {
		t := res.Msg.GetToken()
		fmt.Fprintf(w, "Token %q created (id %s, role %s, expires %s).\n", safe(t.GetName()), safe(t.GetId()), roleName(t.GetRole()), fmtTime(t.GetExpiresAt()))
		fmt.Fprintf(w, "Secret (shown only once):\n%s\n", safe(res.Msg.GetSecret()))
	})
}

func runTokensRevoke(c *cmdCtx, args []string) error {
	fs := c.flags()
	pos, err := c.parse(fs, args, 1, 1)
	if err != nil {
		return err
	}
	id, err := validID(pos[0], "token id")
	if err != nil {
		return err
	}
	cl, err := c.api()
	if err != nil {
		return err
	}
	ctx, cancel := c.call()
	defer cancel()
	res, err := cl.Tokens.RevokeToken(ctx, connect.NewRequest(&apiv1.RevokeAPITokenRequest{Id: id}))
	if err != nil {
		return err
	}
	return c.print(res.Msg, func(w io.Writer) {
		fmt.Fprintf(w, "Token %s revoked.\n", id)
	})
}
