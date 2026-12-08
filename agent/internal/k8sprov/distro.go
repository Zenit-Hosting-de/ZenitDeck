package k8sprov

import (
	"fmt"
	"path"
	"regexp"
	"strconv"
	"unicode/utf8"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Role names used in units and results.
const (
	RoleServer = "server"
	RoleAgent  = "agent"
)

// layout describes the files of one distribution, derived from its
// DistroConfig.
type layout struct {
	name string
	cfg  *DistroConfig
}

func distroName(d agentv1.KubernetesDistribution) (string, bool) {
	switch d {
	case agentv1.KubernetesDistribution_KUBERNETES_DISTRIBUTION_K3S:
		return DistroK3s, true
	case agentv1.KubernetesDistribution_KUBERNETES_DISTRIBUTION_RKE2:
		return DistroRKE2, true
	}
	return "", false
}

func distroEnum(name string) agentv1.KubernetesDistribution {
	switch name {
	case DistroK3s:
		return agentv1.KubernetesDistribution_KUBERNETES_DISTRIBUTION_K3S
	case DistroRKE2:
		return agentv1.KubernetesDistribution_KUBERNETES_DISTRIBUTION_RKE2
	}
	return agentv1.KubernetesDistribution_KUBERNETES_DISTRIBUTION_UNSPECIFIED
}

func roleEnum(role string) agentv1.KubernetesNodeRole {
	switch role {
	case RoleServer:
		return agentv1.KubernetesNodeRole_KUBERNETES_NODE_ROLE_SERVER
	case RoleAgent:
		return agentv1.KubernetesNodeRole_KUBERNETES_NODE_ROLE_AGENT
	}
	return agentv1.KubernetesNodeRole_KUBERNETES_NODE_ROLE_UNSPECIFIED
}

func roleName(r agentv1.KubernetesNodeRole) (string, bool) {
	switch r {
	case agentv1.KubernetesNodeRole_KUBERNETES_NODE_ROLE_SERVER:
		return RoleServer, true
	case agentv1.KubernetesNodeRole_KUBERNETES_NODE_ROLE_AGENT:
		return RoleAgent, true
	}
	return "", false
}

func (l layout) binary() string { return path.Join(l.cfg.InstallDir, "bin", l.name) }

// unit returns the systemd unit name of role.
func (l layout) unit(role string) string {
	switch {
	case l.name == DistroK3s && role == RoleServer:
		return "k3s.service"
	case l.name == DistroK3s:
		return "k3s-agent.service"
	case role == RoleServer:
		return "rke2-server.service"
	default:
		return "rke2-agent.service"
	}
}

func (l layout) unitPath(role string) string { return path.Join(l.cfg.UnitDir, l.unit(role)) }
func (l layout) configFile() string          { return path.Join(l.cfg.ConfigDir, "config.yaml") }
func (l layout) kubeconfig() string          { return path.Join(l.cfg.ConfigDir, l.name+".yaml") }
func (l layout) tokenFile() string           { return path.Join(l.cfg.DataDir, "server", "token") }
func (l layout) dbDir() string               { return path.Join(l.cfg.DataDir, "server", "db") }
func (l layout) snapshotDir() string         { return path.Join(l.dbDir(), "snapshots") }
func (l layout) imagesDir() string           { return path.Join(l.cfg.DataDir, "agent", "images") }

// kubectl returns the command (absolute program path relative to the
// system root and leading arguments) of the bundled kubectl.
func (l layout) kubectl() (string, []string) {
	if l.name == DistroK3s {
		return l.binary(), []string{"kubectl"}
	}
	return path.Join(l.cfg.DataDir, "bin", "kubectl"), nil
}

// artifact is the release file with the binary for arch.
func (l layout) artifact(arch string) string {
	if l.name == DistroK3s {
		if arch == "amd64" {
			return "k3s"
		}
		return "k3s-" + arch
	}
	return "rke2.linux-" + arch + ".tar.gz"
}

func (l layout) checksumFile(arch string) string { return "sha256sum-" + arch + ".txt" }

func (l layout) airgapArtifact(arch string) string {
	if l.name == DistroK3s {
		return "k3s-airgap-images-" + arch + ".tar.zst"
	}
	return "rke2-images.linux-" + arch + ".tar.zst"
}

// supportedArch reports whether release artifacts exist for arch.
func supportedArch(arch string) bool { return arch == "amd64" || arch == "arm64" }

// Version is a parsed k3s/RKE2 version (v1.31.4+k3s1, v1.31.4+rke2r1).
type Version struct {
	Major, Minor, Patch, Rev int
	Raw                      string
}

var (
	k3sVersionRe  = regexp.MustCompile(`^v([0-9]{1,3})\.([0-9]{1,3})\.([0-9]{1,3})\+k3s([0-9]{1,3})$`)
	rke2VersionRe = regexp.MustCompile(`^v([0-9]{1,3})\.([0-9]{1,3})\.([0-9]{1,3})\+rke2r([0-9]{1,3})$`)
)

// ParseVersion parses a version of distribution name. Pre-releases are not
// accepted.
func ParseVersion(name, s string) (Version, error) {
	re := k3sVersionRe
	if name == DistroRKE2 {
		re = rke2VersionRe
	} else if name != DistroK3s {
		return Version{}, fmt.Errorf("unknown distribution %q", name)
	}
	m := re.FindStringSubmatch(s)
	if m == nil {
		return Version{}, fmt.Errorf("invalid %s version %q", name, truncate(s, 64))
	}
	v := Version{Raw: s}
	v.Major, _ = strconv.Atoi(m[1])
	v.Minor, _ = strconv.Atoi(m[2])
	v.Patch, _ = strconv.Atoi(m[3])
	v.Rev, _ = strconv.Atoi(m[4])
	return v, nil
}

// Compare returns -1, 0 or 1.
func (v Version) Compare(o Version) int {
	for _, p := range [][2]int{{v.Major, o.Major}, {v.Minor, o.Minor}, {v.Patch, o.Patch}, {v.Rev, o.Rev}} {
		if p[0] < p[1] {
			return -1
		}
		if p[0] > p[1] {
			return 1
		}
	}
	return 0
}

// The version is printable ASCII (it ends up in a proto string field and in
// the panel UI); anything after it on the line is ignored.
var installedVersionRe = regexp.MustCompile(`(?m)^(?:k3s|rke2) version (v[0-9][!-~]*)`)

// parseInstalledVersion extracts the version from "<bin> --version" output.
func parseInstalledVersion(out string) string {
	m := installedVersionRe.FindStringSubmatch(out)
	if m == nil {
		return ""
	}
	return truncate(m[1], 64)
}

func parseMajorMinor(s string) (int, int, bool) {
	m := regexp.MustCompile(`^([0-9]{1,4})\.([0-9]{1,4})`).FindStringSubmatch(s)
	if m == nil {
		return 0, 0, false
	}
	a, _ := strconv.Atoi(m[1])
	b, _ := strconv.Atoi(m[2])
	return a, b, true
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) { // do not split a UTF-8 sequence
		n--
	}
	return s[:n] + "..."
}
