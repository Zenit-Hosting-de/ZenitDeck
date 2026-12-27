package clusters

import (
	"encoding/json"
	"net/netip"
	"regexp"
	"sort"
	"strings"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
)

// Membership roles (k8s_memberships.role).
const (
	RoleControlPlane = "control-plane"
	RoleWorker       = "worker"
	RoleEtcd         = "etcd"
)

// Match kinds of a suggestion.
const (
	MatchMachineID  = "machine-id"
	MatchIPHostname = "ip+hostname"
)

// ValidRole reports whether r is a membership role.
func ValidRole(r string) bool {
	return r == RoleControlPlane || r == RoleWorker || r == RoleEtcd
}

// Node is the part of a Kubernetes node used for linking.
type Node struct {
	Name        string
	MachineID   string
	Hostname    string
	InternalIPs []netip.Addr
	Role        string
}

// machineIDRe is the format of /etc/machine-id (and nodeInfo.machineID).
var machineIDRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

func normMachineID(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if !machineIDRe.MatchString(s) {
		return ""
	}
	return s
}

// RoleOf derives the membership role from the node labels.
func RoleOf(labels map[string]string) string {
	for _, l := range []string{"node-role.kubernetes.io/control-plane", "node-role.kubernetes.io/master"} {
		if _, ok := labels[l]; ok {
			return RoleControlPlane
		}
	}
	if _, ok := labels["node-role.kubernetes.io/etcd"]; ok {
		return RoleEtcd
	}
	return RoleWorker
}

// NodeFrom extracts the linking data of a node (untrusted cluster data).
func NodeFrom(n *corev1.Node) Node {
	if n == nil {
		return Node{}
	}
	out := Node{
		Name:      textutil.Clean(n.Name, 253),
		MachineID: normMachineID(n.Status.NodeInfo.MachineID),
		Role:      RoleOf(n.Labels),
	}
	for _, a := range n.Status.Addresses {
		switch a.Type {
		case corev1.NodeInternalIP:
			if ip, err := netip.ParseAddr(strings.TrimSpace(a.Address)); err == nil {
				out.InternalIPs = append(out.InternalIPs, ip.Unmap())
			}
		case corev1.NodeHostName:
			if out.Hostname == "" {
				out.Hostname = textutil.Clean(strings.ToLower(strings.TrimSpace(a.Address)), 253)
			}
		}
	}
	if out.Hostname == "" {
		out.Hostname = textutil.Clean(strings.ToLower(strings.TrimSpace(n.Labels["kubernetes.io/hostname"])), 253)
	}
	return out
}

// Server is an unlinked ZenitDeck server with its inventory fields.
type Server struct {
	ID        uuid.UUID
	Name      string
	MachineID string
	Hostname  string
	IPs       []netip.Addr
}

// ServerFrom parses a server's stored inventory (protojson of
// agentv1.Inventory). Invalid inventories yield a server without fields.
func ServerFrom(id uuid.UUID, name string, inventory []byte) Server {
	s := Server{ID: id, Name: name}
	var inv struct {
		Hostname   string `json:"hostname"`
		MachineID  string `json:"machineId"`
		Interfaces []struct {
			Addresses []string `json:"addresses"`
		} `json:"interfaces"`
	}
	if json.Unmarshal(inventory, &inv) != nil {
		return s
	}
	s.MachineID = normMachineID(inv.MachineID)
	s.Hostname = textutil.Clean(strings.ToLower(strings.TrimSpace(inv.Hostname)), 253)
	for _, iface := range inv.Interfaces {
		for _, a := range iface.Addresses {
			a = strings.TrimSpace(a)
			if p, err := netip.ParsePrefix(a); err == nil {
				s.IPs = append(s.IPs, p.Addr().Unmap())
			} else if ip, err := netip.ParseAddr(a); err == nil {
				s.IPs = append(s.IPs, ip.Unmap())
			}
		}
	}
	return s
}

// Suggestion proposes linking a node to a server.
type Suggestion struct {
	NodeName   string
	Role       string
	ServerID   uuid.UUID
	ServerName string
	Match      string
}

func shortHost(h string) string {
	h, _, _ = strings.Cut(h, ".")
	return h
}

func hostnameMatches(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	sa := shortHost(a)
	return sa != "" && sa == shortHost(b)
}

// Suggest matches nodes to servers: first by machine-id, then by an
// InternalIP of the node among the server's addresses plus a matching
// hostname. Only unique matches are suggested (cloned machines share a
// machine-id); every server and node appears at most once. linkedNodes are
// skipped.
func Suggest(nodes []Node, servers []Server, linkedNodes map[string]bool) []Suggestion {
	byMachine := map[string][]int{}
	for i, s := range servers {
		if s.MachineID != "" {
			byMachine[s.MachineID] = append(byMachine[s.MachineID], i)
		}
	}
	nodesByMachine := map[string]int{}
	for _, n := range nodes {
		if n.MachineID != "" {
			nodesByMachine[n.MachineID]++
		}
	}
	usedServer := map[int]bool{}
	usedNode := map[string]bool{}
	var out []Suggestion
	add := func(n Node, si int, match string) {
		usedServer[si] = true
		usedNode[n.Name] = true
		out = append(out, Suggestion{NodeName: n.Name, Role: n.Role, ServerID: servers[si].ID, ServerName: servers[si].Name, Match: match})
	}
	sorted := append([]Node(nil), nodes...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })

	for _, n := range sorted {
		if linkedNodes[n.Name] || usedNode[n.Name] || n.MachineID == "" || nodesByMachine[n.MachineID] != 1 {
			continue
		}
		if c := byMachine[n.MachineID]; len(c) == 1 && !usedServer[c[0]] {
			add(n, c[0], MatchMachineID)
		}
	}
	for _, n := range sorted {
		if linkedNodes[n.Name] || usedNode[n.Name] || len(n.InternalIPs) == 0 {
			continue
		}
		cand := -1
		ambiguous := false
		for i, s := range servers {
			if usedServer[i] || !hostnameMatches(n.Hostname, s.Hostname) || !shareIP(n.InternalIPs, s.IPs) {
				continue
			}
			if cand >= 0 {
				ambiguous = true
				break
			}
			cand = i
		}
		if cand >= 0 && !ambiguous {
			add(n, cand, MatchIPHostname)
		}
	}
	return out
}

func shareIP(a, b []netip.Addr) bool {
	for _, x := range a {
		if x.IsLoopback() || x.IsUnspecified() || x.IsLinkLocalUnicast() || x.IsLinkLocalMulticast() || x.IsMulticast() {
			continue
		}
		for _, y := range b {
			if x == y {
				return true
			}
		}
	}
	return false
}
