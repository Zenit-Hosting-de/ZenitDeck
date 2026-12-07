// Package drift implements the shared configuration items of logical clusters
// and their drift detection (Phase 1 step 5, docs/ARCHITECTURE.md 6.1 and 8).
//
// # Item kinds
//
// A configuration item (table cluster_config_items) has a kind and a JSON spec.
// Kinds are pluggable (Registry): each one validates and normalizes its spec,
// observes the current state of a server through typed agent actions, compares
// desired and observed state into a list of Diff entries, and produces the
// agent action that reconciles a drifted server. Built in:
//
//   - "sysctl":   kernel parameters (SysctlAction get / apply+persist)
//   - "ntp":      time synchronization (TimeSyncAction status, TimeSyncConfigure)
//   - "packages": packages installed / absent (PackageStateAction query / ensure)
//
// "ssh_keys" and "firewall" are registered later (Phase 1 steps 8/9) with
// Registry.Register; nothing else in the package needs to change.
//
// # Drift check
//
// Checker is the handler of the job kind "drift.check": it observes every
// item on every member it applies to (members with one of the item's roles,
// or all members) and stores the latest result per (item, server) in
// drift_reports. Reconciling is a staged rollout (panel/internal/rollout,
// action "reconcile") which calls Checker.ReconcileItem per server and item.
package drift

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gateway"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Agent is the subset of *gateway.Gateway used to observe and reconcile.
type Agent interface {
	IsConnected(agentID uuid.UUID) bool
	Execute(ctx context.Context, r gateway.Request) (*agentv1.ActionResult, error)
}

var _ Agent = (*gateway.Gateway)(nil)

// Diff is one difference between the desired and the observed state.
type Diff struct {
	Path     string `json:"path"`
	Expected string `json:"expected"`
	Actual   string `json:"actual"`
}

// Action is a typed agent action produced by a kind.
type Action struct {
	// Summary describes the change for logs and step results.
	Summary string
	// Set assigns the action to the envelope (gateway.Request.Set).
	Set func(*agentv1.ActionEnvelope)
	// Check validates the action result (nil = status OK is enough).
	Check func(*agentv1.ActionResult) error
	// Long marks actions that may take minutes (package installation); they
	// get Config.ApplyTimeout instead of Config.ObserveTimeout.
	Long bool
}

// ErrNotReconcilable is returned by ReconcileAction for drift that no agent
// action can fix (e.g. a clock that is not synchronized although the
// configured servers are correct).
var ErrNotReconcilable = errors.New("drift cannot be reconciled automatically")

// Kind is a configuration item kind.
type Kind interface {
	// Name is the stored kind ("sysctl").
	Name() string
	// Description is a short English description for the UI.
	Description() string
	// Schema is the JSON schema of the spec (for the UI editor).
	Schema() []byte
	// Validate checks spec strictly and returns its normalized form, which is
	// what gets stored.
	Validate(spec json.RawMessage, lim Limits) (json.RawMessage, error)
	// ObserveAction returns the read-only agent action for spec and a decoder
	// turning its result into the observed JSON document.
	ObserveAction(spec json.RawMessage) (Action, func(*agentv1.ActionResult) (json.RawMessage, error), error)
	// Compare returns the differences; empty means in sync.
	Compare(spec, observed json.RawMessage) ([]Diff, error)
	// ReconcileAction returns the agent action that brings a server from
	// observed to spec (ErrNotReconcilable if impossible).
	ReconcileAction(spec, observed json.RawMessage, lim Limits) (Action, error)
}

// Limits bound item specs and agent actions (from Config).
type Limits struct {
	MaxSysctlKeys   int
	MaxPackages     int
	MaxNTPServers   int
	PackagesTimeout time.Duration
}

// Registry holds the item kinds.
type Registry struct {
	mu    sync.RWMutex
	kinds map[string]Kind
}

var kindNameRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

// NewRegistry returns a registry with the given kinds.
func NewRegistry(kinds ...Kind) (*Registry, error) {
	r := &Registry{kinds: map[string]Kind{}}
	for _, k := range kinds {
		if err := r.Register(k); err != nil {
			return nil, err
		}
	}
	return r, nil
}

// DefaultRegistry returns a registry with the built in kinds sysctl, ntp and
// packages.
func DefaultRegistry() *Registry {
	r, err := NewRegistry(Sysctl{}, NTP{}, Packages{})
	if err != nil {
		panic(err) // static input
	}
	return r
}

// Register adds a kind (e.g. "ssh_keys" in a later step).
func (r *Registry) Register(k Kind) error {
	if k == nil || !kindNameRe.MatchString(k.Name()) {
		return errors.New("drift: invalid kind")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, dup := r.kinds[k.Name()]; dup {
		return fmt.Errorf("drift: kind %q registered twice", k.Name())
	}
	r.kinds[k.Name()] = k
	return nil
}

// Get returns a kind.
func (r *Registry) Get(name string) (Kind, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	k, ok := r.kinds[name]
	return k, ok
}

// Kinds returns all kinds sorted by name.
func (r *Registry) Kinds() []Kind {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Kind, 0, len(r.kinds))
	for _, k := range r.kinds {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name() < out[j].Name() })
	return out
}

// Applies reports whether an item restricted to itemRoles applies to a member
// with memberRoles (empty itemRoles = all members).
func Applies(itemRoles, memberRoles []string) bool {
	if len(itemRoles) == 0 {
		return true
	}
	for _, r := range itemRoles {
		if slices.Contains(memberRoles, r) {
			return true
		}
	}
	return false
}

// decodeStrict unmarshals JSON rejecting unknown fields and trailing data.
func decodeStrict(b []byte, v any) error {
	if len(b) == 0 {
		return errors.New("spec is empty")
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("invalid spec: %w", err)
	}
	if dec.More() {
		return errors.New("invalid spec: trailing data")
	}
	return nil
}

func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err) // only plain structs and maps
	}
	return b
}
