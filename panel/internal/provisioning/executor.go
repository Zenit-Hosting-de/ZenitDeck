package provisioning

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/kubedist"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/nodes"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// execution is the state of one run while the job executes it.
type execution struct {
	m       *Manager
	job     *jobs.Job
	run     Run
	params  runParams
	cluster sqlc.ProvGetProvisioningRow
	dist    kubedist.Distribution
	meta    kubedist.RunMeta

	mu       sync.Mutex
	sec      secrets
	failures int
}

// stateDuring is the provisioning state while a run of op executes.
func stateDuring(op kubedist.Operation) string {
	switch op {
	case kubedist.OperationCreate:
		return StateProvisioning
	case kubedist.OperationUpgrade:
		return StateUpgrading
	case kubedist.OperationRestore:
		return StateRestoring
	case kubedist.OperationJoin, kubedist.OperationRemove:
		return StateChanging
	}
	return "" // backups do not change the state
}

// stateAfterFailure is the provisioning state after a failed run: a failed
// create or restore leaves an unusable cluster; after other operations the
// cluster keeps working (the error is recorded).
func stateAfterFailure(op kubedist.Operation) string {
	switch op {
	case kubedist.OperationCreate, kubedist.OperationRestore:
		return StateFailed
	}
	return StateActive
}

// handleRun is the job handler of KindRun.
func (m *Manager) handleRun(ctx context.Context, j *jobs.Job) (any, error) {
	var p runPayload
	if err := j.Decode(&p); err != nil {
		return nil, err
	}
	bg := context.WithoutCancel(ctx)
	row, err := m.q.ProvGetRun(ctx, p.RunID)
	if err != nil {
		return nil, fmt.Errorf("load run %s: %w", p.RunID, err)
	}
	run, err := decodeRun(row)
	if err != nil {
		m.finish(bg, run, RunFailed, err.Error())
		return nil, err
	}
	if run.Status != RunQueued && run.Status != RunRunning {
		return map[string]string{"status": run.Status}, nil
	}
	e := &execution{m: m, job: j, run: run, meta: kubedist.RunMeta{RequestedBy: "k8s.provision:" + run.ConfirmedBy, AuditID: run.ID.String()}}
	if err := json.Unmarshal(row.Params, &e.params); err != nil {
		m.finish(bg, run, RunFailed, "decode params: "+err.Error())
		return nil, err
	}
	if err := e.load(ctx); err != nil {
		m.finish(bg, run, RunFailed, err.Error())
		return nil, err
	}
	if err := m.q.ProvStartRun(ctx, run.ID); err != nil {
		m.finish(bg, run, RunFailed, err.Error())
		return nil, err
	}
	if st := stateDuring(run.Operation); st != "" {
		if err := m.q.ProvSetState(ctx, sqlc.ProvSetStateParams{ClusterID: run.ClusterID, State: st}); err != nil {
			m.finish(bg, run, RunFailed, err.Error())
			return nil, err
		}
	}
	runErr := e.execute(ctx)
	switch {
	case runErr == nil:
		if err := m.q.ProvSetState(bg, sqlc.ProvSetStateParams{ClusterID: run.ClusterID, State: StateActive}); err != nil {
			m.d.Log.Error("set cluster state", "cluster", run.ClusterID, "err", err)
		}
		m.finish(bg, run, RunSucceeded, "")
		return map[string]any{"run_id": run.ID, "status": RunSucceeded, "failures": e.failures}, nil
	case ctx.Err() != nil:
		msg := "canceled: " + context.Cause(ctx).Error()
		m.setStateAfter(bg, run, msg)
		m.finish(bg, run, RunCanceled, msg)
		return nil, runErr
	default:
		msg := clip(runErr.Error(), 2000)
		m.setStateAfter(bg, run, msg)
		m.finish(bg, run, RunFailed, msg)
		return nil, runErr
	}
}

func (m *Manager) setStateAfter(ctx context.Context, run Run, msg string) {
	st := stateAfterFailure(run.Operation)
	if run.Operation == kubedist.OperationBackup {
		// Keep the state, record the error only.
		pr, err := m.q.ProvGetProvisioning(ctx, run.ClusterID)
		if err != nil {
			return
		}
		st = pr.State
	}
	if err := m.q.ProvSetState(ctx, sqlc.ProvSetStateParams{ClusterID: run.ClusterID, State: st,
		Error: clip(fmt.Sprintf("%s run %s: %s", run.Operation, run.ID, msg), 2000)}); err != nil {
		m.d.Log.Error("set cluster state", "cluster", run.ClusterID, "err", err)
	}
}

func (m *Manager) finish(ctx context.Context, run Run, status, msg string) {
	if err := m.q.ProvSkipOpenSteps(ctx, run.ID); err != nil {
		m.d.Log.Error("skip open steps", "run", run.ID, "err", err)
	}
	if err := m.q.ProvFinishRun(ctx, sqlc.ProvFinishRunParams{ID: run.ID, Status: status, Error: clip(msg, 2000)}); err != nil {
		m.d.Log.Error("finish run", "run", run.ID, "err", err)
	}
	m.d.Log.Info("provisioning run finished", "run", run.ID, "cluster", run.ClusterID, "operation", run.Operation, "status", status)
}

func (e *execution) load(ctx context.Context) error {
	row, err := e.m.q.ProvGetProvisioning(ctx, e.run.ClusterID)
	if err != nil {
		return fmt.Errorf("load provisioned cluster: %w", err)
	}
	e.cluster = row
	if e.sec, err = e.m.clusterSecrets(row.ClusterID, row.SecretsEnc); err != nil {
		return err
	}
	p, err := e.m.Provider(e.run.Distribution)
	if err != nil {
		return err
	}
	e.dist = p.Distribution()
	return nil
}

// execute runs the batches in order; steps of one batch run in parallel.
// Steps already succeeded (from an earlier attempt) are skipped.
func (e *execution) execute(ctx context.Context) error {
	done := map[int]bool{}
	rows, err := e.m.q.ProvListSteps(ctx, e.run.ID)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if r.Status == StepSucceeded {
			done[int(r.Idx)] = true
		}
	}
	batches := map[int][]int{}
	var order []int
	for i, s := range e.run.Plan.Steps {
		if _, ok := batches[s.Batch]; !ok {
			order = append(order, s.Batch)
		}
		batches[s.Batch] = append(batches[s.Batch], i)
	}
	slices.Sort(order)
	e.failures = e.run.Failures
	for bi, b := range order {
		if err := ctx.Err(); err != nil {
			return err
		}
		e.job.Progress(fmt.Sprintf("batch %d of %d", bi+1, len(order)), bi*100/len(order))
		if err := e.m.q.ProvSetRunProgress(ctx, sqlc.ProvSetRunProgressParams{ID: e.run.ID, CurrentBatch: int32(b), Failures: int32(e.failures)}); err != nil {
			return err
		}
		var idxs []int
		for _, i := range batches[b] {
			if !done[i] {
				idxs = append(idxs, i)
			}
		}
		errs := make([]error, len(idxs))
		var wg sync.WaitGroup
		for k, i := range idxs {
			wg.Go(func() { errs[k] = e.runStep(ctx, i) })
		}
		wg.Wait()
		pause := 0
		for k, i := range idxs {
			s := e.run.Plan.Steps[i]
			pause = max(pause, s.PauseAfterSeconds)
			if errs[k] == nil {
				continue
			}
			if !s.Tolerable || ctx.Err() != nil {
				return fmt.Errorf("step %q: %w", s.Name, errs[k])
			}
			e.failures++
			e.job.Logf("tolerated failure %d of max %d: %s: %v", e.failures, e.run.Plan.MaxFailures, s.Name, errs[k])
			if e.failures > e.run.Plan.MaxFailures {
				return fmt.Errorf("step %q: %w (more than %d tolerated failures)", s.Name, errs[k], e.run.Plan.MaxFailures)
			}
		}
		if err := e.m.q.ProvSetRunProgress(ctx, sqlc.ProvSetRunProgressParams{ID: e.run.ID, CurrentBatch: int32(b), Failures: int32(e.failures)}); err != nil {
			return err
		}
		if pause > 0 && bi < len(order)-1 {
			e.job.Logf("pausing %ds", pause)
			if err := e.m.sleep(ctx, time.Duration(pause)*time.Second); err != nil {
				return err
			}
		}
	}
	e.job.Progress("done", 100)
	return nil
}

func (e *execution) runStep(ctx context.Context, i int) error {
	s := e.run.Plan.Steps[i]
	key := sqlc.ProvStartStepParams{RunID: e.run.ID, Idx: int32(i)}
	if err := e.m.q.ProvStartStep(ctx, key); err != nil {
		return err
	}
	e.job.Log("start: " + s.Name)
	timeout := time.Duration(s.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = e.m.cfg.Timeouts.Action.Duration
	}
	sctx, cancel := context.WithTimeout(ctx, timeout)
	msg, err := e.step(sctx, s)
	cancel()
	status, errMsg := StepSucceeded, ""
	if err != nil {
		status, errMsg = StepFailed, clip(err.Error(), 2000)
		e.job.Logf("failed: %s: %s", s.Name, errMsg)
	} else {
		e.job.Log("done: " + s.Name)
	}
	if ferr := e.m.q.ProvFinishStep(context.WithoutCancel(ctx), sqlc.ProvFinishStepParams{RunID: e.run.ID, Idx: int32(i),
		Status: status, Message: clip(msg, 2000), Error: errMsg}); ferr != nil && err == nil {
		return ferr
	}
	return err
}

func (e *execution) step(ctx context.Context, s kubedist.Step) (string, error) {
	var sid uuid.UUID
	if s.ServerID != "" {
		var err error
		if sid, err = uuid.Parse(s.ServerID); err != nil {
			return "", fmt.Errorf("invalid server id in plan")
		}
	}
	// Kubernetes writes (delete node, drain) are impersonated as the user who
	// confirmed the run.
	ctx = nodes.WithActor(ctx, e.run.ConfirmedBy)
	switch s.Kind {
	case kubedist.StepDrain, kubedist.StepUncordon:
		if e.m.d.K8sSteps == nil {
			return "", errors.New("node drain is not configured")
		}
		// Per-pod progress goes to the log only; the batch percentage stays.
		return e.m.d.K8sSteps.ExecuteStep(ctx, e.run.ClusterID, e.run.ConfirmedBy, s, logOnly{e.job})
	case kubedist.StepAgent:
		if s.Op == nil {
			return "", errors.New("agent step without op")
		}
		return e.agentStep(ctx, sid, *s.Op)
	case kubedist.StepWaitReady:
		return e.waitReady(ctx, sid, s.Role)
	case kubedist.StepBootstrap:
		return e.bootstrap(ctx, sid)
	case kubedist.StepDeleteNode:
		if e.m.d.Nodes == nil {
			return "", errors.New("node deletion is not configured (NodeDeleter)")
		}
		if err := e.m.d.Nodes.DeleteNode(ctx, e.run.ClusterID, s.NodeName); err != nil {
			return "", err
		}
		return "node " + s.NodeName + " deleted", nil
	case kubedist.StepMembershipAdd:
		return e.addMembership(ctx, sid, s)
	case kubedist.StepMembershipRemove:
		return e.removeMembership(ctx, sid)
	case kubedist.StepFinalize:
		return e.finalize(ctx)
	}
	return "", fmt.Errorf("unknown step kind %q", s.Kind)
}

// agentStep fills the runtime fields of op and runs it.
func (e *execution) agentStep(ctx context.Context, sid uuid.UUID, op kubedist.NodeOp) (string, error) {
	// Deep copies of the pointers that get credentials (the plan stays clean).
	if op.Snapshot != nil {
		c := *op.Snapshot
		if c.S3 != nil {
			t := *c.S3
			c.S3 = &t
		}
		op.Snapshot = &c
	}
	if op.Restore != nil {
		c := *op.Restore
		if c.S3 != nil {
			t := *c.S3
			c.S3 = &t
		}
		op.Restore = &c
	}
	if op.Install != nil {
		c := *op.Install
		if c.Etcd != nil {
			ec := *c.Etcd
			if ec.S3 != nil {
				t := *ec.S3
				ec.S3 = &t
			}
			c.Etcd = &ec
		}
		op.Install = &c
	}
	if op.S3 != nil {
		t := *op.S3
		op.S3 = &t
	}
	e.mu.Lock()
	sec := e.sec
	e.mu.Unlock()
	for _, t := range op.S3Targets() {
		t.AccessKey, t.SecretKey = sec.S3AccessKey, sec.S3SecretKey
	}
	if op.NeedsToken() {
		op.Token = sec.Token
	}
	if op.NeedsServerURL() && op.ServerURL == "" {
		jid, err := uuid.Parse(op.JoinServerID)
		if err != nil {
			return "", errors.New("join step without server url or join server")
		}
		if op.ServerURL, err = e.m.serverURL(ctx, jid, e.dist.JoinPort); err != nil {
			return "", fmt.Errorf("registration address of the join server: %w", err)
		}
	}
	if err := op.Validate(); err != nil {
		return "", err
	}
	if err := op.ValidateRuntime(); err != nil {
		return "", err
	}
	res, err := e.m.d.Agent.Run(ctx, sid, op, e.meta)
	if err != nil {
		return "", err
	}
	switch op.Kind {
	case kubedist.OpReadJoinToken:
		if err := e.storeToken(ctx, res.Token); err != nil {
			return "", err
		}
		return "join token stored encrypted", nil
	case kubedist.OpEtcdSnapshot:
		return e.recordSnapshots(ctx, sid, op, res)
	case kubedist.OpInstall, kubedist.OpUpgrade:
		if res.Version != "" {
			return "installed " + res.Version, nil
		}
	}
	return res.Message, nil
}

func (e *execution) storeToken(ctx context.Context, token string) error {
	probe := kubedist.NodeOp{Kind: kubedist.OpInstall, Token: token, ServerURL: "https://127.0.0.1:1"}
	if err := probe.ValidateRuntime(); err != nil {
		return errors.New("the server returned an invalid join token")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	next := e.sec
	next.Token = token
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	enc, err := e.m.d.Sealer.Seal(raw, clusterAAD(e.run.ClusterID))
	if err != nil {
		return err
	}
	if err := e.m.q.ProvSetSecrets(ctx, sqlc.ProvSetSecretsParams{ClusterID: e.run.ClusterID, SecretsEnc: enc}); err != nil {
		return err
	}
	e.sec = next
	return nil
}

func (e *execution) recordSnapshots(ctx context.Context, sid uuid.UUID, op kubedist.NodeOp, res kubedist.OpResult) (string, error) {
	kind := SnapshotManual
	if e.run.Operation == kubedist.OperationUpgrade {
		kind = SnapshotPreUpgrade
	}
	snaps := res.Snapshots
	if res.CreatedName != "" {
		// The agent may report more snapshots than the one it created.
		var created []kubedist.SnapshotInfo
		for _, sn := range snaps {
			if sn.Name == res.CreatedName {
				created = append(created, sn)
			}
		}
		if len(created) == 0 {
			created = []kubedist.SnapshotInfo{{Name: res.CreatedName}}
		}
		snaps = created
	}
	if len(snaps) == 0 {
		return "", errors.New("the snapshot was not reported by the agent")
	}
	storage := op.Snapshot.Storage
	for _, sn := range snaps {
		if err := e.m.insertSnapshot(ctx, e.run.ClusterID, sid, storage, op.Snapshot.S3, sn, kind, e.run.ConfirmedBy); err != nil {
			return "", err
		}
	}
	return "snapshot " + snaps[0].Name, nil
}

func (m *Manager) insertSnapshot(ctx context.Context, clusterID, serverID uuid.UUID, storage string, s3 *kubedist.S3Target,
	sn kubedist.SnapshotInfo, kind, by string) error {
	id, err := uuid.NewV7()
	if err != nil {
		return err
	}
	created := sn.Created
	if created.IsZero() {
		created = m.now()
	}
	sv := uuid.NullUUID{UUID: serverID, Valid: storage == kubedist.StorageLocal}
	_, err = m.q.ProvInsertSnapshot(ctx, sqlc.ProvInsertSnapshotParams{ID: id, K8sClusterID: clusterID, Name: clip(sn.Name, 255),
		Location: kubedist.SnapshotLocation(storage, serverID, s3, sn.Name), Storage: storage, ServerID: sv,
		Size: max(sn.Size, 0), Kind: kind, CreatedBy: by, CreatedAt: created})
	return err
}

// waitReady polls the local node status until the node is Ready.
func (e *execution) waitReady(ctx context.Context, sid uuid.UUID, role string) (string, error) {
	op := kubedist.NodeOp{Kind: kubedist.OpNodeStatus, Distribution: e.run.Distribution}
	var last string
	for {
		actx, cancel := context.WithTimeout(ctx, e.m.cfg.Timeouts.Status.Duration)
		res, err := e.m.d.Agent.Run(actx, sid, op, e.meta)
		cancel()
		switch {
		case err != nil:
			last = err.Error()
		case res.Status == nil:
			last = "no status reported"
		case res.Status.Ready(role):
			return fmt.Sprintf("Ready (%s %s)", res.Status.Version, res.Status.UnitState), nil
		default:
			last = fmt.Sprintf("installed=%t unit=%s api_ready=%t", res.Status.Installed, res.Status.UnitState, res.Status.APIReady)
		}
		if err := e.m.sleep(ctx, e.m.cfg.WaitPollInterval.Duration); err != nil {
			return "", fmt.Errorf("node not Ready in time (last: %s)", clip(last, 300))
		}
	}
}

func (e *execution) bootstrap(ctx context.Context, sid uuid.UUID) (string, error) {
	if e.m.d.Renderer == nil {
		return "", errors.New("the cluster agent manifest renderer is not configured")
	}
	mode := e.params.AgentMode
	if mode == "" {
		mode = e.cluster.AgentMode
	}
	manifest, err := e.m.d.Renderer.RenderBootstrapManifest(ctx, BootstrapRequest{ClusterID: e.run.ClusterID,
		ClusterName: e.run.ClusterName, AgentMode: mode, RequestedBy: e.run.ConfirmedBy})
	if err != nil {
		return "", fmt.Errorf("render the cluster agent manifest: %w", err)
	}
	op := kubedist.NodeOp{Kind: kubedist.OpApplyBootstrapManifest, Distribution: e.run.Distribution, Manifest: manifest}
	if err := op.ValidateRuntime(); err != nil {
		return "", err
	}
	res, err := e.m.d.Agent.Run(ctx, sid, op, e.meta)
	if err != nil {
		return "", err
	}
	return res.Message, nil
}

func (e *execution) addMembership(ctx context.Context, sid uuid.UUID, s kubedist.Step) (string, error) {
	n, err := e.m.q.ProvAddMembership(ctx, sqlc.ProvAddMembershipParams{ServerID: sid, K8sClusterID: e.run.ClusterID,
		Role: s.Role, NodeName: s.NodeName, ConfirmedBy: e.run.ConfirmedBy})
	if err != nil {
		return "", err
	}
	if n == 0 {
		cur, err := e.m.q.ProvGetMembership(ctx, sid)
		if err != nil {
			return "", err
		}
		if cur.K8sClusterID != e.run.ClusterID {
			return "", fmt.Errorf("server %s is a node of another Kubernetes cluster", sid)
		}
	}
	return "membership recorded", nil
}

func (e *execution) removeMembership(ctx context.Context, sid uuid.UUID) (string, error) {
	if _, err := e.m.q.ProvRemoveMembership(ctx, sqlc.ProvRemoveMembershipParams{ServerID: sid, K8sClusterID: e.run.ClusterID}); err != nil {
		return "", err
	}
	// Removing the init server: the next control-plane server (by join
	// time) becomes the one restores run on.
	if e.cluster.InitServerID.Valid && e.cluster.InitServerID.UUID == sid {
		nodes, err := e.m.q.ProvListNodes(ctx, e.run.ClusterID)
		if err != nil {
			return "", err
		}
		next := uuid.NullUUID{}
		for _, n := range nodes {
			if n.Role == kubedist.RoleControlPlane && n.ServerID != sid {
				next = uuid.NullUUID{UUID: n.ServerID, Valid: true}
				break
			}
		}
		if err := e.m.q.ProvSetInitServer(ctx, sqlc.ProvSetInitServerParams{ClusterID: e.run.ClusterID, InitServerID: next}); err != nil {
			return "", err
		}
	}
	return "membership removed", nil
}

func (e *execution) finalize(ctx context.Context) (string, error) {
	if e.run.Operation != kubedist.OperationUpgrade {
		return "cluster active", nil
	}
	target := e.run.Plan.TargetVersion
	var spec map[string]any
	if err := json.Unmarshal(e.cluster.Spec, &spec); err != nil {
		return "", err
	}
	spec["version"] = target
	raw, err := json.Marshal(spec)
	if err != nil {
		return "", err
	}
	err = pgx.BeginFunc(ctx, e.m.d.Pool, func(tx pgx.Tx) error {
		q := e.m.q.WithTx(tx)
		if err := q.ProvSetSpec(ctx, sqlc.ProvSetSpecParams{ClusterID: e.run.ClusterID, Spec: raw}); err != nil {
			return err
		}
		return q.ProvSetK8sClusterVersion(ctx, sqlc.ProvSetK8sClusterVersionParams{ID: e.run.ClusterID, Version: target, Config: raw})
	})
	if err != nil {
		return "", err
	}
	return "version " + target + " recorded", nil
}

// serverURL resolves the registration address of a server.
func (m *Manager) serverURL(ctx context.Context, sid uuid.UUID, port int) (string, error) {
	if m.d.Addresses != nil {
		return m.d.Addresses.ServerURL(ctx, sid, port)
	}
	rows, err := m.q.ProvGetServers(ctx, []uuid.UUID{sid})
	if err != nil {
		return "", err
	}
	if len(rows) == 0 {
		return "", fmt.Errorf("%w: server %s", ErrNotFound, sid)
	}
	var inv agentv1.Inventory
	if err := inventoryOpts.Unmarshal(rows[0].Inventory, &inv); err != nil {
		return "", errors.New("the server has no inventory")
	}
	host := InventoryAddress(&inv)
	if host == "" {
		return "", errors.New("no usable address in the server inventory; set server_url in the cluster configuration")
	}
	return kubedist.NormalizeServerURL("https://" + net.JoinHostPort(host, strconv.Itoa(port)))
}

// InventoryAddress picks the registration address of a server: the first
// global unicast IPv4 address of a physical interface, else IPv6, else any
// interface, else the hostname.
func InventoryAddress(inv *agentv1.Inventory) string {
	var best netip.Addr
	rank := func(a netip.Addr, physical bool) int {
		r := 0
		if a.Is4() {
			r += 2
		}
		if physical {
			r += 4
		}
		return r
	}
	bestRank := -1
	for _, itf := range inv.GetInterfaces() {
		for _, s := range itf.GetAddresses() {
			a, err := netip.ParseAddr(s)
			if err != nil {
				p, perr := netip.ParsePrefix(s)
				if perr != nil {
					continue
				}
				a = p.Addr()
			}
			a = a.Unmap()
			if !a.IsGlobalUnicast() || a.Zone() != "" {
				continue
			}
			if r := rank(a, itf.GetPhysical()); r > bestRank {
				best, bestRank = a, r
			}
		}
	}
	if best.IsValid() {
		return best.String()
	}
	return inv.GetHostname()
}

// logOnly forwards drain progress messages to the job log without changing
// the job's progress percentage.
type logOnly struct{ j *jobs.Job }

func (l logOnly) Progress(msg string, _ int) { l.j.Log(msg) }
func (l logOnly) Log(msg string)             { l.j.Log(msg) }
