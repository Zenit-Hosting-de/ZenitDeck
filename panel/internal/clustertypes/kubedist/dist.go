package kubedist

import (
	"fmt"
	"regexp"
	"strconv"
)

// Distribution names (= cluster type names).
const (
	TypeK3s  = "k3s"
	TypeRKE2 = "rke2"
)

// Node roles (k8s_memberships.role).
const (
	RoleControlPlane = "control-plane"
	RoleWorker       = "worker"
)

// Port is a port (range) a node needs (preflight: must be free and allowed by
// the firewall).
type Port struct {
	From     int    `json:"from"`
	To       int    `json:"to,omitempty"` // 0 = single port
	Protocol string `json:"protocol"`     // "tcp" | "udp"
}

func (p Port) String() string {
	if p.To > p.From {
		return fmt.Sprintf("%d-%d/%s", p.From, p.To, p.Protocol)
	}
	return fmt.Sprintf("%d/%s", p.From, p.Protocol)
}

// Distribution describes the differences between k3s and RKE2.
type Distribution struct {
	Name string
	// versionRe matches the release names, e.g. v1.31.4+k3s1 / v1.31.4+rke2r1.
	versionRe *regexp.Regexp
	// CNIs are the supported values of ClusterConfig.CNI (first = default).
	CNIs []string
	// Ingresses are the supported ingress controllers (first = default).
	Ingresses []string
	// StorageClasses are the supported bundled storage provisioners (first = default).
	StorageClasses []string
	// JoinPort is the registration port of the server URL (k3s 6443, RKE2 9345).
	JoinPort int
	// ServerPorts / WorkerPorts are checked by the preflight (8.1).
	ServerPorts []Port
	WorkerPorts []Port
	// Units are the systemd units of the server and agent role (health checks).
	ServerUnit string
	WorkerUnit string
}

// K3s describes k3s.
func K3s() Distribution {
	return Distribution{
		Name:           TypeK3s,
		versionRe:      regexp.MustCompile(`^v1\.(\d{1,2})\.(\d{1,3})\+k3s(\d{1,2})$`),
		CNIs:           []string{"flannel", "none"},
		Ingresses:      []string{"traefik", "none"},
		StorageClasses: []string{"local-path", "none"},
		JoinPort:       6443,
		ServerPorts: []Port{{From: 6443, Protocol: "tcp"}, {From: 10250, Protocol: "tcp"},
			{From: 2379, To: 2380, Protocol: "tcp"}, {From: 8472, Protocol: "udp"}},
		WorkerPorts: []Port{{From: 10250, Protocol: "tcp"}, {From: 8472, Protocol: "udp"}},
		ServerUnit:  "k3s.service",
		WorkerUnit:  "k3s-agent.service",
	}
}

// RKE2 describes RKE2.
func RKE2() Distribution {
	return Distribution{
		Name:           TypeRKE2,
		versionRe:      regexp.MustCompile(`^v1\.(\d{1,2})\.(\d{1,3})\+rke2r(\d{1,2})$`),
		CNIs:           []string{"canal", "calico", "cilium", "none"},
		Ingresses:      []string{"ingress-nginx", "none"},
		StorageClasses: []string{"none"},
		JoinPort:       9345,
		ServerPorts: []Port{{From: 9345, Protocol: "tcp"}, {From: 6443, Protocol: "tcp"}, {From: 10250, Protocol: "tcp"},
			{From: 2379, To: 2381, Protocol: "tcp"}, {From: 8472, Protocol: "udp"}},
		WorkerPorts: []Port{{From: 10250, Protocol: "tcp"}, {From: 8472, Protocol: "udp"}},
		ServerUnit:  "rke2-server.service",
		WorkerUnit:  "rke2-agent.service",
	}
}

// Version is a parsed release name.
type Version struct {
	Minor, Patch, Build int
	Raw                 string
}

// ParseVersion parses a release name of the distribution.
func (d Distribution) ParseVersion(s string) (Version, error) {
	m := d.versionRe.FindStringSubmatch(s)
	if m == nil {
		return Version{}, fmt.Errorf("invalid %s version %q", d.Name, truncate(s, 40))
	}
	minor, _ := strconv.Atoi(m[1])
	patch, _ := strconv.Atoi(m[2])
	build, _ := strconv.Atoi(m[3])
	return Version{Minor: minor, Patch: patch, Build: build, Raw: s}, nil
}

// Compare returns -1, 0 or 1.
func (v Version) Compare(o Version) int {
	for _, d := range [][2]int{{v.Minor, o.Minor}, {v.Patch, o.Patch}, {v.Build, o.Build}} {
		switch {
		case d[0] < d[1]:
			return -1
		case d[0] > d[1]:
			return 1
		}
	}
	return 0
}

// Unit returns the systemd unit of a role.
func (d Distribution) Unit(role string) string {
	if role == RoleControlPlane {
		return d.ServerUnit
	}
	return d.WorkerUnit
}

// Ports returns the ports of a role.
func (d Distribution) Ports(role string) []Port {
	if role == RoleControlPlane {
		return append([]Port(nil), d.ServerPorts...)
	}
	return append([]Port(nil), d.WorkerPorts...)
}

func truncate(s string, n int) string { return sanitizeText(s, n) }
