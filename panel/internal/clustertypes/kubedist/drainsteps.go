package kubedist

import (
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes"
)

// Kubernetes node operation steps (Phase 2 step 4, node management). They are
// executed through the Kubernetes API of the cluster, impersonated as the
// user who confirmed the run (panel/internal/k8s/nodes.StepExecutor), not by
// node agents.
const (
	// StepDrain cordons NodeName and evicts its pods (PodDisruptionBudgets
	// respected, DaemonSet pods ignored).
	StepDrain StepKind = "drain"
	// StepUncordon makes NodeName schedulable again.
	StepUncordon StepKind = "uncordon"
)

// K8sOp names of clustertypes.K8sOperation (ARCHITECTURE.md 7: cordon,
// drain, uncordon, wait-node-ready; plus delete-node).
const (
	K8sOpCordon        = "cordon"
	K8sOpDrain         = "drain"
	K8sOpUncordon      = "uncordon"
	K8sOpWaitNodeReady = "wait-node-ready"
	K8sOpDeleteNode    = "delete-node"
)

// IsK8sNodeStep reports whether a step runs through the Kubernetes API of the
// cluster (drain, uncordon) rather than a node agent or the database.
func IsK8sNodeStep(k StepKind) bool { return k == StepDrain || k == StepUncordon }

// DrainStepOptions configure AddDrainSteps.
type DrainStepOptions struct {
	// DrainTimeout of each drain step.
	DrainTimeout time.Duration
	// UncordonTimeout of each uncordon step (default 1 minute).
	UncordonTimeout time.Duration
}

// drainWarnings are the warnings of BuildRemove/BuildUpgrade that the drain
// steps make obsolete.
var drainWarnings = []string{
	"The nodes are not drained: cordon and drain them first, workloads on them are terminated.",
	"Nodes are upgraded in place without drain; pods restart with the kubelet.",
}

// AddDrainSteps integrates node drains into a remove or upgrade plan
// (other operations are returned unchanged):
//
//   - remove: before the first step that touches a removed node (deleting
//     the node object of a control-plane server, uninstalling a worker), the
//     node is drained. Drains of nodes whose first step shares a batch run in
//     parallel, in a batch of their own.
//   - upgrade: before the upgrade step of a node it is drained; after the
//     last wait_ready step of the node it is uncordoned. The pause of a batch
//     moves to the uncordon batch after it. Drains and uncordons of tolerable
//     (worker) steps are tolerable as well. A single-node cluster is
//     upgraded in place without drain (its pods could not move).
//
// Batches are renumbered from 1. The plan warnings about missing drains are
// removed.
func AddDrainSteps(pl Plan, o DrainStepOptions) (Plan, error) {
	if pl.Operation != OperationRemove && pl.Operation != OperationUpgrade {
		return pl, nil
	}
	if o.DrainTimeout <= 0 {
		return Plan{}, errors.New("drain timeout must be positive")
	}
	if o.UncordonTimeout <= 0 {
		o.UncordonTimeout = time.Minute
	}
	// A single node cannot be drained (its pods have nowhere to go): keep
	// the in-place upgrade.
	nodeNames := map[string]bool{}
	for _, s := range pl.Steps {
		if s.NodeName != "" {
			nodeNames[s.NodeName] = true
		}
	}
	if pl.Operation == OperationUpgrade && len(nodeNames) < 2 {
		return pl, nil
	}
	// Group the steps by batch in ascending order.
	var order []int
	byBatch := map[int][]Step{}
	for _, s := range pl.Steps {
		if _, ok := byBatch[s.Batch]; !ok {
			order = append(order, s.Batch)
		}
		byBatch[s.Batch] = append(byBatch[s.Batch], s)
	}
	slices.Sort(order)

	disruptive := func(s Step) bool {
		switch pl.Operation {
		case OperationRemove:
			return s.Kind == StepDeleteNode || (s.Kind == StepAgent && s.Op != nil && s.Op.Kind == OpUninstall)
		default: // upgrade
			return s.Kind == StepAgent && s.Op != nil && s.Op.Kind == OpUpgrade
		}
	}
	// Last wait_ready batch per node (upgrade: uncordon after it).
	lastWait := map[string]int{}
	if pl.Operation == OperationUpgrade {
		for _, b := range order {
			for _, s := range byBatch[b] {
				if s.Kind == StepWaitReady && s.NodeName != "" {
					lastWait[s.NodeName] = b
				}
			}
		}
	}

	drained := map[string]bool{}
	out := pl
	out.Steps = nil
	batch := 0
	emit := func(steps []Step) {
		if len(steps) == 0 {
			return
		}
		batch++
		for _, s := range steps {
			s.Batch = batch
			out.Steps = append(out.Steps, s)
		}
	}
	for _, b := range order {
		steps := slices.Clone(byBatch[b])
		var drains []Step
		for _, s := range steps {
			if !disruptive(s) || s.NodeName == "" || drained[s.NodeName] {
				continue
			}
			drained[s.NodeName] = true
			drains = append(drains, Step{Name: "drain " + s.NodeName, Kind: StepDrain, ServerID: s.ServerID, Role: s.Role,
				NodeName: s.NodeName, TimeoutSeconds: secs(o.DrainTimeout), Tolerable: s.Tolerable})
		}
		emit(drains)
		var uncordons []Step
		pause := 0
		for _, s := range steps {
			if s.Kind == StepWaitReady && drained[s.NodeName] && lastWait[s.NodeName] == b {
				uncordons = append(uncordons, Step{Name: "uncordon " + s.NodeName, Kind: StepUncordon, ServerID: s.ServerID,
					Role: s.Role, NodeName: s.NodeName, TimeoutSeconds: secs(o.UncordonTimeout), Tolerable: s.Tolerable})
			}
		}
		if len(uncordons) > 0 {
			for i := range steps {
				pause = max(pause, steps[i].PauseAfterSeconds)
				steps[i].PauseAfterSeconds = 0
			}
			uncordons[len(uncordons)-1].PauseAfterSeconds = pause
		}
		emit(steps)
		emit(uncordons)
	}
	out.Warnings = slices.DeleteFunc(slices.Clone(pl.Warnings), func(w string) bool { return slices.Contains(drainWarnings, w) })
	if len(drained) > 0 {
		names := make([]string, 0, len(drained))
		for n := range drained {
			names = append(names, n)
		}
		slices.Sort(names)
		out.Warnings = append(out.Warnings, "Nodes are drained first (PodDisruptionBudgets respected, DaemonSet pods ignored): "+
			strings.Join(names, ", ")+".")
	}
	return out, nil
}

// K8sOperationOf maps the Kubernetes steps of a plan to the generic
// clustertypes.K8sOperation (nil for other steps). Wiring: ToClusterPlan
// sets Step.K8sOp from it (cs.K8sOp = K8sOperationOf(s); Target
// k8s_cluster).
func K8sOperationOf(s Step) *clustertypes.K8sOperation {
	t := time.Duration(s.TimeoutSeconds) * time.Second
	switch s.Kind {
	case StepDrain:
		return &clustertypes.K8sOperation{Op: K8sOpDrain, Node: s.NodeName, Timeout: t}
	case StepUncordon:
		return &clustertypes.K8sOperation{Op: K8sOpUncordon, Node: s.NodeName, Timeout: t}
	case StepDeleteNode:
		return &clustertypes.K8sOperation{Op: K8sOpDeleteNode, Node: s.NodeName, Timeout: t}
	case StepWaitReady:
		return &clustertypes.K8sOperation{Op: K8sOpWaitNodeReady, Node: s.NodeName, Timeout: t}
	}
	return nil
}
