package kubedist

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes"
)

// stepLine renders a step as "batch:kind:node" for comparisons.
func stepLine(s Step) string { return fmt.Sprintf("%d:%s:%s", s.Batch, s.Kind, s.NodeName) }

func TestAddDrainSteps(t *testing.T) {
	k3s := newProvider(t, K3s(), nil)
	o := DrainStepOptions{DrainTimeout: 15 * time.Minute}
	strategy := clustertypes.RolloutStrategy{BatchSize: 2, MaxFailures: 1, PauseBetween: 30 * time.Second}

	tests := []struct {
		name  string
		build func() (Plan, error)
		check func(t *testing.T, in, out Plan)
	}{
		{"remove drains before the first disruptive step", func() (Plan, error) {
			return k3s.BuildRemove(nodes("cp", "cp", "cp", "w", "w"), []Node{{ServerID: sid(2)}, {ServerID: sid(4)}, {ServerID: sid(5)}})
		}, func(t *testing.T, in, out Plan) {
			drains := kindsOf(out, StepDrain)
			if len(drains) != 3 {
				t.Fatalf("drains = %v", drains)
			}
			for _, d := range drains {
				first := firstIndex(out, func(s Step) bool { return s.NodeName == d.NodeName && s.Kind != StepDrain })
				di := firstIndex(out, func(s Step) bool { return s.NodeName == d.NodeName && s.Kind == StepDrain })
				if di > first || out.Steps[di].Batch >= out.Steps[first].Batch {
					t.Errorf("drain of %s not before its first step", d.NodeName)
				}
			}
			if len(kindsOf(out, StepUncordon)) != 0 {
				t.Error("remove must not uncordon")
			}
			if slices.ContainsFunc(out.Warnings, func(w string) bool { return strings.Contains(w, "not drained") }) {
				t.Errorf("warning kept: %v", out.Warnings)
			}
		}},
		{"upgrade drains and uncordons every node", func() (Plan, error) {
			return k3s.BuildUpgrade(cfgK3s(t, nil), nodes("cp", "cp", "w", "w", "w"), "v1.32.1+k3s1", strategy)
		}, func(t *testing.T, in, out Plan) {
			if n := len(kindsOf(out, StepDrain)); n != 5 {
				t.Fatalf("drains = %d", n)
			}
			if n := len(kindsOf(out, StepUncordon)); n != 5 {
				t.Fatalf("uncordons = %d", n)
			}
			for _, n := range []string{"cp-1", "cp-2", "w-1", "w-2", "w-3"} {
				d := firstIndex(out, func(s Step) bool { return s.NodeName == n && s.Kind == StepDrain })
				u := firstIndex(out, func(s Step) bool { return s.NodeName == n && s.Op != nil && s.Op.Kind == OpUpgrade })
				w := lastIndex(out, func(s Step) bool { return s.NodeName == n && s.Kind == StepWaitReady })
				c := firstIndex(out, func(s Step) bool { return s.NodeName == n && s.Kind == StepUncordon })
				if d < 0 || u < 0 || w < 0 || c < 0 {
					t.Fatalf("%s: missing steps in %v", n, lines(out))
				}
				if b := out.Steps; b[d].Batch >= b[u].Batch || b[u].Batch >= b[w].Batch || b[w].Batch >= b[c].Batch {
					t.Errorf("%s: order drain<upgrade<wait<uncordon broken: %v", n, lines(out))
				}
				if out.Steps[d].Tolerable != out.Steps[u].Tolerable {
					t.Errorf("%s: drain tolerable must follow the upgrade step", n)
				}
			}
			// The pause moved from the wait batch to the uncordon batch.
			pauses := 0
			for _, s := range out.Steps {
				if s.PauseAfterSeconds > 0 {
					pauses++
					if s.Kind != StepUncordon {
						t.Errorf("pause on %s step", s.Kind)
					}
				}
			}
			inPauses := 0
			for _, s := range in.Steps {
				if s.PauseAfterSeconds > 0 {
					inPauses++
				}
			}
			if pauses != inPauses {
				t.Errorf("pauses = %d, want %d", pauses, inPauses)
			}
		}},
		{"single node upgrade unchanged", func() (Plan, error) {
			return k3s.BuildUpgrade(cfgK3s(t, nil), nodes("cp"), "v1.32.1+k3s1", clustertypes.RolloutStrategy{BatchSize: 1})
		}, func(t *testing.T, in, out Plan) {
			if !slices.Equal(lines(in), lines(out)) {
				t.Errorf("changed: %v", lines(out))
			}
		}},
		{"create unchanged", func() (Plan, error) { return k3s.BuildCreate(cfgK3s(t, nil), nodes("cp", "w")) },
			func(t *testing.T, in, out Plan) {
				if !slices.Equal(lines(in), lines(out)) {
					t.Errorf("changed: %v", lines(out))
				}
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in, err := tt.build()
			if err != nil {
				t.Fatal(err)
			}
			out, err := AddDrainSteps(in, o)
			if err != nil {
				t.Fatal(err)
			}
			// Batches are consecutive from 1 and ascending.
			prev := 0
			for _, s := range out.Steps {
				if s.Batch < prev || s.Batch > prev+1 {
					t.Fatalf("batches not consecutive: %v", lines(out))
				}
				prev = s.Batch
			}
			tt.check(t, in, out)
		})
	}
	if _, err := AddDrainSteps(Plan{Operation: OperationRemove}, DrainStepOptions{}); err == nil {
		t.Error("zero drain timeout accepted")
	}
}

func TestK8sOperationOf(t *testing.T) {
	tests := []struct {
		kind StepKind
		op   string
	}{
		{StepDrain, K8sOpDrain}, {StepUncordon, K8sOpUncordon}, {StepDeleteNode, K8sOpDeleteNode},
		{StepWaitReady, K8sOpWaitNodeReady}, {StepAgent, ""},
	}
	for _, tt := range tests {
		got := K8sOperationOf(Step{Kind: tt.kind, NodeName: "n", TimeoutSeconds: 5})
		if tt.op == "" {
			if got != nil {
				t.Errorf("%s: got %+v", tt.kind, got)
			}
			continue
		}
		if got == nil || got.Op != tt.op || got.Node != "n" || got.Timeout != 5*time.Second {
			t.Errorf("%s: got %+v", tt.kind, got)
		}
	}
}

func kindsOf(p Plan, k StepKind) []Step {
	var out []Step
	for _, s := range p.Steps {
		if s.Kind == k {
			out = append(out, s)
		}
	}
	return out
}

func firstIndex(p Plan, f func(Step) bool) int { return slices.IndexFunc(p.Steps, f) }

func lastIndex(p Plan, f func(Step) bool) int {
	for i := len(p.Steps) - 1; i >= 0; i-- {
		if f(p.Steps[i]) {
			return i
		}
	}
	return -1
}

func lines(p Plan) []string {
	out := make([]string, 0, len(p.Steps))
	for _, s := range p.Steps {
		out = append(out, stepLine(s))
	}
	return out
}
