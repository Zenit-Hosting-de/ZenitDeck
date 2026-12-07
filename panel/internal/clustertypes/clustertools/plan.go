package clustertools

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// StepKind is the kind of a plan step.
type StepKind string

// Step kinds.
const (
	// StepAgent runs Action on ServerID once.
	StepAgent StepKind = "agent"
	// StepPoll runs Action on ServerID every Poll until the condition Until
	// holds or Timeout expires (failure).
	StepPoll StepKind = "poll"
	// StepWait pauses for Timeout (settling).
	StepWait StepKind = "wait"
	// StepMembershipAdd / StepMembershipRemove change the logical cluster
	// membership in the panel database.
	StepMembershipAdd    StepKind = "membership_add"
	StepMembershipRemove StepKind = "membership_remove"
	// StepFinalize marks the operation as done in the panel.
	StepFinalize StepKind = "finalize"
)

// Poll conditions (Step.Until).
const (
	// UntilCephSafeToDestroy: CephOsdSafety.safe_to_destroy is true.
	UntilCephSafeToDestroy = "ceph_safe_to_destroy"
	// UntilPveQuorate: PveClusterStatus.quorate is true.
	UntilPveQuorate = "pve_quorate"
)

// Runtime secrets (Step.Runtime).
const (
	// RuntimePveRootPassword: PveJoin.password of a password mode join.
	RuntimePveRootPassword = "pve_root_password" //nolint:gosec // G101: marker name, the secret is supplied at run time
)

// Step is one step of a plan. Steps with the same Batch run in parallel.
type Step struct {
	Name     string
	Batch    int
	Kind     StepKind
	ServerID string
	Role     string
	Action   *agentv1.ActionEnvelope
	Timeout  time.Duration
	Poll     time.Duration
	Until    string
	// Runtime lists secrets the executor fills in right before the step runs.
	Runtime []string
}

// Plan is the neutral plan of a cluster tool provider.
type Plan struct {
	Type        string
	Operation   string
	Summary     string
	Steps       []Step
	Warnings    []string
	Destructive bool
}

// Builder appends steps with batch numbers.
type Builder struct {
	p     Plan
	batch int
}

// NewBuilder starts a plan.
func NewBuilder(typ, op, summary string) *Builder {
	return &Builder{p: Plan{Type: typ, Operation: op, Summary: summary}}
}

// Next starts a new batch; following Add calls run in parallel.
func (b *Builder) Next() *Builder { b.batch++; return b }

// Add appends a step to the current batch.
func (b *Builder) Add(s Step) *Builder {
	if b.batch == 0 {
		b.batch = 1
	}
	s.Batch = b.batch
	b.p.Steps = append(b.p.Steps, s)
	return b
}

// Seq appends a step in its own batch.
func (b *Builder) Seq(s Step) *Builder { return b.Next().Add(s) }

// Warn adds a warning.
func (b *Builder) Warn(format string, args ...any) *Builder {
	b.p.Warnings = append(b.p.Warnings, fmt.Sprintf(format, args...))
	return b
}

// Destructive marks the plan destructive (confirmation by name).
func (b *Builder) Destructive() *Builder { b.p.Destructive = true; return b }

// Plan returns the plan.
func (b *Builder) Plan() Plan { return b.p }

// Memberships appends one batch adding or removing the memberships.
func (b *Builder) Memberships(kind StepKind, ms []Node) *Builder {
	if len(ms) == 0 {
		return b
	}
	b.Next()
	verb := "add membership"
	if kind == StepMembershipRemove {
		verb = "remove membership"
	}
	for _, m := range ms {
		b.Add(Step{Name: fmt.Sprintf("%s %s", verb, m.Name), Kind: kind, ServerID: m.ServerID.String(), Role: m.Role})
	}
	return b
}

// Finalize appends the finalize step.
func (b *Builder) Finalize() *Builder {
	return b.Seq(Step{Name: "finalize", Kind: StepFinalize})
}

// ToClusterPlan converts a plan to clustertypes.Plan.
func ToClusterPlan(p Plan) clustertypes.Plan {
	out := clustertypes.Plan{Summary: p.Summary, Warnings: slices.Clone(p.Warnings), Destructive: p.Destructive}
	for _, s := range p.Steps {
		cs := clustertypes.Step{Name: s.Name, Batch: s.Batch}
		switch s.Kind {
		case StepAgent:
			cs.Target = clustertypes.StepTarget{Kind: clustertypes.TargetServer, ID: s.ServerID}
			cs.Action = s.Action
		case StepPoll:
			cs.Target = clustertypes.StepTarget{Kind: clustertypes.TargetServer, ID: s.ServerID}
			cs.Action = s.Action
			cs.HealthCheck = &clustertypes.HealthCheck{RequireOnline: true, Wait: s.Timeout}
		case StepWait:
			cs.Target = clustertypes.StepTarget{Kind: clustertypes.TargetPanel}
			cs.HealthCheck = &clustertypes.HealthCheck{Wait: s.Timeout}
		case StepMembershipAdd, StepMembershipRemove:
			op := "add_member"
			if s.Kind == StepMembershipRemove {
				op = "remove_member"
			}
			var roles []string
			if s.Role != "" {
				roles = []string{s.Role}
			}
			cs.Target = clustertypes.StepTarget{Kind: clustertypes.TargetPanel}
			cs.Internal = &clustertypes.InternalOp{Op: op, ServerID: s.ServerID, Roles: roles}
		case StepFinalize:
			cs.Target = clustertypes.StepTarget{Kind: clustertypes.TargetPanel}
			cs.Internal = &clustertypes.InternalOp{Op: "finalize"}
		}
		out.Steps = append(out.Steps, cs)
	}
	return out
}

// ActionJSON renders an envelope's action as compact, deterministic JSON
// (protojson randomizes whitespace; json.Compact removes it). Secrets are
// never part of planned actions.
func ActionJSON(env *agentv1.ActionEnvelope) string {
	if env == nil {
		return ""
	}
	var b []byte
	var err error
	switch a := env.GetAction().(type) {
	case *agentv1.ActionEnvelope_Clustertools:
		b, err = protojson.MarshalOptions{UseProtoNames: true}.Marshal(a.Clustertools)
	case *agentv1.ActionEnvelope_Service:
		b, err = protojson.MarshalOptions{UseProtoNames: true}.Marshal(a.Service)
	default:
		return "<unsupported>"
	}
	if err != nil {
		return "<error>"
	}
	var buf bytes.Buffer
	if json.Compact(&buf, b) != nil {
		return "<error>"
	}
	return buf.String()
}

// Render is the golden representation of a plan (stable, one step per line).
// Server ids are replaced by their index in ids (or shown verbatim).
func Render(p Plan, ids map[string]string) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "type: %s\noperation: %s\ndestructive: %v\nsummary: %s\n", p.Type, p.Operation, p.Destructive, p.Summary)
	for _, w := range p.Warnings {
		fmt.Fprintf(&sb, "warning: %s\n", w)
	}
	for i, s := range p.Steps {
		srv := s.ServerID
		if n, ok := ids[srv]; ok {
			srv = n
		}
		fmt.Fprintf(&sb, "%02d batch=%02d %-17s server=%s %q", i, s.Batch, s.Kind, srv, s.Name)
		if s.Role != "" {
			fmt.Fprintf(&sb, " role=%s", s.Role)
		}
		if s.Action != nil {
			fmt.Fprintf(&sb, " action=%s", ActionJSON(s.Action))
		}
		if s.Timeout > 0 {
			fmt.Fprintf(&sb, " timeout=%s", s.Timeout)
		}
		if s.Poll > 0 {
			fmt.Fprintf(&sb, " poll=%s until=%s", s.Poll, s.Until)
		}
		if len(s.Runtime) > 0 {
			fmt.Fprintf(&sb, " runtime=%s", strings.Join(s.Runtime, ","))
		}
		sb.WriteByte('\n')
	}
	return sb.String()
}
