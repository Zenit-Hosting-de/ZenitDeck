package pkgmgr

import (
	"fmt"
	"strings"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/inventory"
)

// binaries required per backend.
var backendBinary = map[string]string{NameAPT: "apt-get", NameDNF: "dnf", NamePacman: "pacman"}

// osFamilies maps os-release ID / ID_LIKE values to backends.
var osFamilies = map[string]string{
	"debian": NameAPT, "ubuntu": NameAPT, "raspbian": NameAPT, "linuxmint": NameAPT, "pop": NameAPT,
	"rhel": NameDNF, "fedora": NameDNF, "centos": NameDNF, "rocky": NameDNF, "almalinux": NameDNF, "ol": NameDNF,
	"arch": NamePacman, "archarm": NamePacman, "manjaro": NamePacman, "endeavouros": NamePacman,
}

// DetectName determines the backend name: the configured one, otherwise
// from /etc/os-release (ID, then ID_LIKE) if its binary is installed,
// otherwise the first installed binary of apt-get, dnf, pacman. It returns
// "" if none applies or the configuration says "none".
func DetectName(sys *System, configured string) (string, error) {
	switch configured {
	case "none":
		return "", nil
	case NameAPT, NameDNF, NamePacman:
		if !sys.Has(backendBinary[configured]) {
			return "", fmt.Errorf("configured package manager %q: %s not found", configured, backendBinary[configured])
		}
		return configured, nil
	case "", "auto":
	default:
		return "", fmt.Errorf("unknown package manager %q", configured)
	}
	raw, err := sys.ReadFile("/etc/os-release")
	if err != nil {
		raw, _ = sys.ReadFile("/usr/lib/os-release")
	}
	osr := inventory.ParseOSRelease(string(raw))
	ids := append([]string{osr["ID"]}, strings.Fields(osr["ID_LIKE"])...)
	for _, id := range ids {
		if name, ok := osFamilies[strings.ToLower(id)]; ok && sys.Has(backendBinary[name]) {
			return name, nil
		}
	}
	for _, name := range []string{NameAPT, NameDNF, NamePacman} {
		if sys.Has(backendBinary[name]) {
			return name, nil
		}
	}
	return "", nil
}

// New returns the backend called name.
func New(name string, sys *System, cfg Config) (Manager, error) {
	switch name {
	case NameAPT:
		return &APT{Sys: sys, Cfg: cfg}, nil
	case NameDNF:
		return &DNF{Sys: sys, Cfg: cfg}, nil
	case NamePacman:
		return &Pacman{Sys: sys, Cfg: cfg}, nil
	}
	return nil, fmt.Errorf("unknown package manager %q", name)
}

// Detect returns the backend for this host according to cfg.Manager, or
// (nil, nil) if there is none.
func Detect(sys *System, cfg Config) (Manager, error) {
	name, err := DetectName(sys, cfg.Manager)
	if err != nil || name == "" {
		return nil, err
	}
	return New(name, sys, cfg)
}
