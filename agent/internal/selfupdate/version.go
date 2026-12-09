package selfupdate

import (
	"regexp"
	"strconv"
	"strings"
)

// versionRe matches release directory names (panel releases.ValidVersion).
var versionRe = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z._+-]{0,63}$`)

// ValidVersion reports whether v is an acceptable target version.
func ValidVersion(v string) bool { return versionRe.MatchString(v) && v != "latest" }

type semver struct {
	major, minor, patch int
	pre                 string
}

// parseSemver parses "[v]MAJOR.MINOR.PATCH[-pre][+build]".
func parseSemver(v string) (semver, bool) {
	v = strings.TrimPrefix(v, "v")
	if i := strings.IndexByte(v, '+'); i >= 0 {
		v = v[:i]
	}
	var s semver
	core := v
	if i := strings.IndexByte(v, '-'); i >= 0 {
		core, s.pre = v[:i], v[i+1:]
		if s.pre == "" {
			return semver{}, false
		}
	}
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return semver{}, false
	}
	nums := [3]int{}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || p == "" {
			return semver{}, false
		}
		nums[i] = n
	}
	s.major, s.minor, s.patch = nums[0], nums[1], nums[2]
	return s, true
}

// CompareVersions compares two semantic versions. ok is false when either
// version is not a semantic version (e.g. "dev"); then no ordering exists.
func CompareVersions(a, b string) (cmp int, ok bool) {
	va, oka := parseSemver(a)
	vb, okb := parseSemver(b)
	if !oka || !okb {
		return 0, false
	}
	for _, d := range [][2]int{{va.major, vb.major}, {va.minor, vb.minor}, {va.patch, vb.patch}} {
		if d[0] != d[1] {
			if d[0] < d[1] {
				return -1, true
			}
			return 1, true
		}
	}
	return comparePre(va.pre, vb.pre), true
}

// comparePre orders pre-release identifiers per semver 2.0.0 §11.
func comparePre(a, b string) int {
	switch {
	case a == b:
		return 0
	case a == "":
		return 1
	case b == "":
		return -1
	}
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(pa) && i < len(pb); i++ {
		na, ea := strconv.Atoi(pa[i])
		nb, eb := strconv.Atoi(pb[i])
		switch {
		case ea == nil && eb == nil:
			if na != nb {
				if na < nb {
					return -1
				}
				return 1
			}
		case ea == nil:
			return -1
		case eb == nil:
			return 1
		default:
			if c := strings.Compare(pa[i], pb[i]); c != 0 {
				return c
			}
		}
	}
	switch {
	case len(pa) < len(pb):
		return -1
	case len(pa) > len(pb):
		return 1
	}
	return 0
}

// IsDowngrade reports whether installing target replaces current with an
// older version. A running development build (no semantic version) has no
// order, so nothing is a downgrade from it. From a release, however, a target
// that is not a semantic version cannot be shown to be newer and counts as a
// downgrade: otherwise a signed non-release build could replace a release
// without allow_downgrade.
func IsDowngrade(current, target string) bool {
	if _, ok := parseSemver(current); !ok {
		return false
	}
	if _, ok := parseSemver(target); !ok {
		return true
	}
	c, _ := CompareVersions(target, current)
	return c < 0
}
