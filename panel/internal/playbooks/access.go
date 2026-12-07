package playbooks

import (
	"errors"
	"slices"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
)

// ErrForbidden means: the actor may not run the actions of a plan (mapped to
// PermissionDenied).
var ErrForbidden = errors.New("permission denied")

// Requirement is the access a run needs. RunPlaybook itself needs the
// operator role; steps that change local users or sudo rights need what
// AccountService needs for the same change (SECURITY.md 4.6): admin plus a
// fresh second factor.
type Requirement struct {
	MinRole  auth.Role
	FreshMFA bool
	// Kinds are the action kinds that raised the requirement (for errors and
	// the audit log).
	Kinds []ActionKind
}

// adminKinds need admin plus a fresh second factor.
var adminKinds = []ActionKind{KindUser, KindSudo}

// RequirementFor returns the access needed to run steps of the given kinds.
func RequirementFor(kinds []ActionKind) Requirement {
	r := Requirement{MinRole: auth.RoleOperator}
	for _, k := range kinds {
		if slices.Contains(adminKinds, k) {
			r.MinRole, r.FreshMFA = auth.RoleAdmin, true
			if !slices.Contains(r.Kinds, k) {
				r.Kinds = append(r.Kinds, k)
			}
		}
	}
	return r
}

// kinds returns the action kinds of every step that will run.
func (p Plan) kinds() []ActionKind {
	var out []ActionKind
	for _, srv := range p.RunServers() {
		for _, st := range srv.Steps {
			if !st.Skipped && !slices.Contains(out, st.Kind) {
				out = append(out, st.Kind)
			}
		}
	}
	return out
}
