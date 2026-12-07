package accounts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/drift"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// DriftKindName is the drift kind of SSH keys (cluster_config_items.kind).
const DriftKindName = "ssh_keys"

// EffectiveResolver returns the effective keys of a unix user on a server
// (*Resolver).
type EffectiveResolver interface {
	Effective(ctx context.Context, serverID uuid.UUID, user string) ([]EffectiveKey, error)
}

var _ EffectiveResolver = (*Resolver)(nil)

// SSHKeysSpec is the spec of an "ssh_keys" configuration item: the managed
// authorized_keys block of UnixUser must contain exactly the effective keys
// of the server (library assignments to the server and its clusters plus
// inline keys, without expired keys).
//
// Spec: {"unix_user": "deploy"}
//
// The desired keys are not part of the spec: they come from the key library
// (SSHKeyLibraryService), so assigning a key to the cluster changes the
// desired state of all members without editing the item.
type SSHKeysSpec struct {
	UnixUser string `json:"unix_user"`
}

// SSHKeysObserved is the observed state stored in drift_reports.observed.
type SSHKeysObserved struct {
	ServerID uuid.UUID `json:"server_id"`
	UnixUser string    `json:"unix_user"`
	// Managed are the fingerprints in the managed block (sorted).
	Managed []string `json:"managed"`
	// Expected are the fingerprints of the effective keys at observation time.
	Expected []string `json:"expected"`
	// ForeignCount is the number of entries outside the managed block
	// (informative, never reconciled).
	ForeignCount int `json:"foreign_count"`
}

// DriftKind implements drift.Kind for "ssh_keys".
type DriftKind struct {
	proto    Protocol
	resolver EffectiveResolver
	timeout  time.Duration
	maxKeys  int
}

var _ drift.Kind = (*DriftKind)(nil)

// NewDriftKind returns the kind. resolver is usually Syncer.Resolver() or
// NewResolver(sqlc.New(pool), nil).
func NewDriftKind(p Protocol, r EffectiveResolver, cfg Config) (*DriftKind, error) {
	if p == nil || r == nil {
		return nil, errors.New("accounts: missing dependency")
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &DriftKind{proto: p, resolver: r, timeout: 10 * time.Second, maxKeys: cfg.MaxKeysPerUser}, nil
}

// RegisterDriftKind registers the "ssh_keys" kind with a drift registry
// (drift.Checker.Registry()).
func RegisterDriftKind(reg *drift.Registry, p Protocol, r EffectiveResolver, cfg Config) error {
	k, err := NewDriftKind(p, r, cfg)
	if err != nil {
		return err
	}
	return reg.Register(k)
}

// Name implements drift.Kind.
func (*DriftKind) Name() string { return DriftKindName }

// Description implements drift.Kind.
func (*DriftKind) Description() string {
	return "SSH keys of a unix user from the key library (ZenitDeck-managed authorized_keys block)"
}

// Schema implements drift.Kind.
func (*DriftKind) Schema() []byte {
	return []byte(`{"type":"object","additionalProperties":false,"required":["unix_user"],` +
		`"properties":{"unix_user":{"type":"string","pattern":"^[a-z_][a-z0-9_-]{0,31}$"}}}`)
}

func (*DriftKind) parse(spec json.RawMessage) (SSHKeysSpec, error) {
	var s SSHKeysSpec
	if len(spec) == 0 {
		return s, errors.New("spec is empty")
	}
	dec := json.NewDecoder(bytes.NewReader(spec))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return s, fmt.Errorf("invalid spec: %w", err)
	}
	if dec.More() {
		return s, errors.New("invalid spec: trailing data")
	}
	if err := ValidateUnixName(s.UnixUser); err != nil {
		return s, err
	}
	return s, nil
}

// Validate implements drift.Kind.
func (k *DriftKind) Validate(spec json.RawMessage, _ drift.Limits) (json.RawMessage, error) {
	s, err := k.parse(spec)
	if err != nil {
		return nil, err
	}
	return json.Marshal(s)
}

// ObserveAction implements drift.Kind. The target server is taken from the
// action envelope (gateway.Execute sets agent_id, which equals the server
// id, before it calls Set), so the decoder can resolve the expected keys of
// exactly that server.
func (k *DriftKind) ObserveAction(spec json.RawMessage) (drift.Action, func(*agentv1.ActionResult) (json.RawMessage, error), error) {
	s, err := k.parse(spec)
	if err != nil {
		return drift.Action{}, nil, err
	}
	call := k.proto.GetAuthorizedKeys(s.UnixUser)
	var agentID string
	act := drift.Action{
		Summary: "read authorized_keys of " + s.UnixUser,
		Set: func(e *agentv1.ActionEnvelope) {
			agentID = e.GetAgentId()
			call.Set(e)
		},
	}
	decode := func(res *agentv1.ActionResult) (json.RawMessage, error) {
		serverID, err := uuid.Parse(agentID)
		if err != nil {
			return nil, errors.New("target server unknown")
		}
		ak, err := call.Decode(res)
		if err != nil {
			return nil, err
		}
		ctx, cancel := context.WithTimeout(context.Background(), k.timeout)
		defer cancel()
		want, err := k.resolver.Effective(ctx, serverID, s.UnixUser)
		if err != nil {
			return nil, fmt.Errorf("resolve expected keys: %w", err)
		}
		obs := SSHKeysObserved{
			ServerID: serverID, UnixUser: s.UnixUser, Managed: []string{}, Expected: Fingerprints(want),
			ForeignCount: len(ak.Foreign),
		}
		for _, m := range ak.Managed {
			fp := m.Fingerprint
			if fp == "" && m.Line != "" {
				if _, f, _, err := FingerprintOfLine(m.Line); err == nil {
					fp = f
				}
			}
			if fp != "" && !slices.Contains(obs.Managed, fp) {
				obs.Managed = append(obs.Managed, fp)
			}
		}
		sort.Strings(obs.Managed)
		return json.Marshal(obs)
	}
	return act, decode, nil
}

// Compare implements drift.Kind.
func (k *DriftKind) Compare(spec, observed json.RawMessage) ([]drift.Diff, error) {
	s, err := k.parse(spec)
	if err != nil {
		return nil, err
	}
	var obs SSHKeysObserved
	if err := json.Unmarshal(observed, &obs); err != nil {
		return nil, fmt.Errorf("invalid observed state: %w", err)
	}
	if obs.UnixUser != s.UnixUser {
		return nil, errors.New("observation is for another unix user")
	}
	return CompareFingerprints(obs.Expected, obs.Managed), nil
}

// CompareFingerprints returns the differences between expected and managed
// fingerprints (missing keys first, then unexpected ones, each sorted).
func CompareFingerprints(expected, managed []string) []drift.Diff {
	var diffs []drift.Diff
	exp := slices.Clone(expected)
	sort.Strings(exp)
	got := slices.Clone(managed)
	sort.Strings(got)
	for _, fp := range exp {
		if !slices.Contains(got, fp) {
			diffs = append(diffs, drift.Diff{Path: "keys." + fp, Expected: "present", Actual: "<missing>"})
		}
	}
	for _, fp := range got {
		if !slices.Contains(exp, fp) {
			diffs = append(diffs, drift.Diff{Path: "keys." + fp, Expected: "<absent>", Actual: "present"})
		}
	}
	return diffs
}

// ReconcileAction implements drift.Kind: the managed block is replaced with
// the effective keys resolved now.
func (k *DriftKind) ReconcileAction(spec, observed json.RawMessage, _ drift.Limits) (drift.Action, error) {
	s, err := k.parse(spec)
	if err != nil {
		return drift.Action{}, err
	}
	var obs SSHKeysObserved
	if err := json.Unmarshal(observed, &obs); err != nil {
		return drift.Action{}, fmt.Errorf("invalid observed state: %w", err)
	}
	if obs.ServerID == uuid.Nil {
		return drift.Action{}, errors.New("observation without server")
	}
	ctx, cancel := context.WithTimeout(context.Background(), k.timeout)
	defer cancel()
	want, err := k.resolver.Effective(ctx, obs.ServerID, s.UnixUser)
	if err != nil {
		return drift.Action{}, fmt.Errorf("resolve expected keys: %w", err)
	}
	if len(want) > k.maxKeys {
		return drift.Action{}, fmt.Errorf("%d keys exceed the limit of %d", len(want), k.maxKeys)
	}
	call := k.proto.SetManagedKeys(s.UnixUser, Lines(want))
	return drift.Action{
		Summary: fmt.Sprintf("set %d managed SSH keys of %s", len(want), s.UnixUser),
		Set: func(e *agentv1.ActionEnvelope) {
			if e.GetAgentId() != obs.ServerID.String() {
				// Never push the keys resolved for one server to another one.
				return
			}
			call.Set(e)
		},
		Check: func(res *agentv1.ActionResult) error {
			_, err := call.Decode(res)
			return err
		},
	}, nil
}
