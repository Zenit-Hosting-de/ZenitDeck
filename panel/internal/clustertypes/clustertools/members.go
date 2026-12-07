package clustertools

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes"
)

// Node is a parsed cluster member.
type Node struct {
	ServerID uuid.UUID
	// Name is the name of the member in the tool (Proxmox node, CRUSH host,
	// Patroni member); defaults to the server name.
	Name string
	// ServerName is the ZenitDeck server name.
	ServerName string
	// Role is the type specific role (Member.Role, else the first of
	// Member.Roles that is a known role, else the default role).
	Role  string
	Roles []string
	Facts clustertypes.ServerFacts
}

// NodeOptions controls ParseNodes.
type NodeOptions struct {
	// Names overrides tool names by server id (type configuration).
	Names map[string]string
	// NameRe validates the tool name (nil = no tool name needed).
	NameRe *regexp.Regexp
	// KnownRoles are the accepted type specific roles (empty = any).
	KnownRoles []string
	// DefaultRole is used when a member has no known role.
	DefaultRole string
	// MaxMembers bounds the members.
	MaxMembers int
}

// ParseNodes validates members: unique server ids, tool names (unique,
// matching NameRe) and roles.
func ParseNodes(ms []clustertypes.Member, o NodeOptions) ([]Node, error) {
	if o.MaxMembers > 0 && len(ms) > o.MaxMembers {
		return nil, fmt.Errorf("at most %d members", o.MaxMembers)
	}
	out := make([]Node, 0, len(ms))
	seenID, seenName := map[uuid.UUID]bool{}, map[string]bool{}
	for _, m := range ms {
		id, err := uuid.Parse(m.ServerID)
		if err != nil || id == uuid.Nil {
			return nil, fmt.Errorf("invalid server id %q", truncate(m.ServerID, 40))
		}
		if seenID[id] {
			return nil, fmt.Errorf("server %s listed twice", id)
		}
		seenID[id] = true
		n := Node{ServerID: id, ServerName: m.Facts.Name, Name: m.Facts.Name, Roles: slices.Clone(m.Roles), Facts: m.Facts}
		if v, ok := o.Names[id.String()]; ok && v != "" {
			n.Name = v
		}
		if n.ServerName == "" {
			n.ServerName = id.String()
		}
		if o.NameRe != nil {
			if !o.NameRe.MatchString(n.Name) {
				return nil, fmt.Errorf("member %s: %q is not a valid node name; set it in the cluster configuration (node_names)",
					n.ServerName, truncate(n.Name, 64))
			}
			key := strings.ToLower(n.Name)
			if seenName[key] {
				return nil, fmt.Errorf("node name %q used twice", truncate(n.Name, 64))
			}
			seenName[key] = true
		}
		n.Role = pickRole(m, o)
		if n.Role == "" && len(o.KnownRoles) > 0 && m.Role != "" {
			return nil, fmt.Errorf("member %s: unknown role %q (known: %s)", n.ServerName, truncate(m.Role, 32), strings.Join(o.KnownRoles, ", "))
		}
		if n.Role == "" {
			n.Role = o.DefaultRole
		}
		out = append(out, n)
	}
	return out, nil
}

func pickRole(m clustertypes.Member, o NodeOptions) string {
	known := func(r string) bool { return len(o.KnownRoles) == 0 || slices.Contains(o.KnownRoles, r) }
	if m.Role != "" {
		if known(m.Role) {
			return m.Role
		}
		return ""
	}
	if len(o.KnownRoles) == 0 {
		return ""
	}
	for _, r := range m.Roles {
		if known(r) {
			return r
		}
	}
	return ""
}

// HasRole reports whether a node has role r (type role or logical roles).
func (n Node) HasRole(r string) bool { return n.Role == r || slices.Contains(n.Roles, r) }

// IDMap returns server id -> node.
func IDMap(ns []Node) map[uuid.UUID]Node {
	m := make(map[uuid.UUID]Node, len(ns))
	for _, n := range ns {
		m[n.ServerID] = n
	}
	return m
}

// ByName returns lower-case tool name -> node.
func ByName(ns []Node) map[string]Node {
	m := make(map[string]Node, len(ns))
	for _, n := range ns {
		if n.Name != "" {
			m[strings.ToLower(n.Name)] = n
		}
	}
	return m
}

// Without returns ns without the servers in rm.
func Without(ns []Node, rm []Node) []Node {
	drop := IDMap(rm)
	var out []Node
	for _, n := range ns {
		if _, ok := drop[n.ServerID]; !ok {
			out = append(out, n)
		}
	}
	return out
}

// FactsChecks adds the panel side checks (online blocking when
// requireOnline, maintenance as a warning).
func FactsChecks(rep *clustertypes.PreflightReport, ns []Node, requireOnline bool) {
	for _, n := range ns {
		id := n.ServerID.String()
		if !n.Facts.Online {
			rep.Checks = append(rep.Checks, clustertypes.PreflightCheck{Name: "online", ServerID: id, Blocking: requireOnline,
				Message: n.ServerName + " is offline"})
		} else {
			rep.Checks = append(rep.Checks, clustertypes.PreflightCheck{Name: "online", ServerID: id, OK: true})
		}
		if n.Facts.InMaintenance {
			rep.Checks = append(rep.Checks, clustertypes.PreflightCheck{Name: "maintenance", ServerID: id,
				Message: n.ServerName + " is in maintenance"})
		}
	}
}

// Check appends a check.
func Check(rep *clustertypes.PreflightReport, name, serverID string, ok, blocking bool, msg string) {
	rep.Checks = append(rep.Checks, clustertypes.PreflightCheck{Name: name, ServerID: serverID, OK: ok, Blocking: blocking && !ok, Message: msg})
}

// PreflightError returns the first blocking failure as error (nil if OK).
func PreflightError(rep clustertypes.PreflightReport) error {
	for _, c := range rep.Checks {
		if !c.OK && c.Blocking {
			if c.ServerID != "" {
				return fmt.Errorf("preflight %s failed for %s: %s", c.Name, c.ServerID, c.Message)
			}
			return fmt.Errorf("preflight %s failed: %s", c.Name, c.Message)
		}
	}
	return nil
}

// ForEach runs fn for 0..n-1 with at most conc goroutines.
func ForEach(n, conc int, fn func(i int)) {
	if conc < 1 {
		conc = 1
	}
	sem := make(chan struct{}, conc)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			fn(i)
		}()
	}
	wg.Wait()
}

// ErrNoReachableMember is returned when no member could be asked.
var ErrNoReachableMember = errors.New("no member with a connected agent answered")

// FirstAnswer runs fn on the connected nodes in order until one succeeds;
// returns the node that answered. The errors of the others are collected.
func FirstAnswer[T any](ctx context.Context, a Agent, ns []Node, fn func(ctx context.Context, n Node) (T, error)) (T, Node, []string, error) {
	var zero T
	var errs []string
	for _, n := range ns {
		if ctx.Err() != nil {
			break
		}
		if !a.Connected(n.ServerID) {
			errs = append(errs, n.ServerName+": "+ErrNotConnected.Error())
			continue
		}
		v, err := fn(ctx, n)
		if err == nil {
			return v, n, errs, nil
		}
		errs = append(errs, n.ServerName+": "+Sanitize(err.Error(), 200))
	}
	return zero, Node{}, errs, ErrNoReachableMember
}

// Report is the status of a plugin cluster: the common status plus the type
// specific detail (*proxmox.Detail, *ceph.Detail, *hakeepalived.Detail,
// *hapatroni.Detail, *haredis.Detail).
type Report struct {
	Status     clustertypes.Status
	Detail     any
	ObservedAt time.Time
}

// Reporter is implemented by the plugin providers (ClusterPluginService).
type Reporter interface {
	clustertypes.Provider
	Report(ctx context.Context, c clustertypes.Cluster) (Report, error)
}

// Degrade raises the state of st to at least s and appends reason.
func Degrade(st *clustertypes.Status, s clustertypes.State, reason string) {
	if rank(s) > rank(st.State) {
		st.State = s
	}
	if reason != "" {
		st.Reasons = append(st.Reasons, reason)
	}
}

func rank(s clustertypes.State) int {
	switch s {
	case clustertypes.StateHealthy:
		return 1
	case clustertypes.StateDegraded:
		return 2
	case clustertypes.StateUnknown:
		return 3
	case clustertypes.StateCritical:
		return 4
	}
	return 0
}

// MemberStatuses returns one healthy MemberStatus per node (in order).
func MemberStatuses(ns []Node) []clustertypes.MemberStatus {
	out := make([]clustertypes.MemberStatus, len(ns))
	for i, n := range ns {
		out[i] = clustertypes.MemberStatus{ServerID: n.ServerID.String(), Healthy: true}
	}
	return out
}

// Unhealthy marks member i unhealthy with a reason.
func Unhealthy(ms []clustertypes.MemberStatus, i int, reason string) {
	ms[i].Healthy = false
	ms[i].Reasons = append(ms[i].Reasons, reason)
}

// Errors of the plugin operations (mapped to Connect codes by
// panel/internal/clusterpluginsapi). Wrap them with fmt.Errorf("%w: ...").
var (
	// ErrInvalid: invalid parameters (InvalidArgument).
	ErrInvalid = errors.New("invalid request")
	// ErrNotFound: unknown OSD, member, master (NotFound).
	ErrNotFound = errors.New("not found")
	// ErrPrecondition: the cluster state does not allow the operation
	// (FailedPrecondition).
	ErrPrecondition = errors.New("precondition failed")
)
