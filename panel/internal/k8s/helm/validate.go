package helm

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/Masterminds/semver/v3"
)

// Validation errors (wrapped with ErrInvalid; the API maps them to
// InvalidArgument).
var (
	ErrInvalid  = errors.New("invalid argument")
	ErrNotFound = errors.New("not found")
	// ErrOCIDisabled is returned for oci:// repositories when helm.allow_oci
	// is off.
	ErrOCIDisabled = errors.New("OCI registries are disabled (helm.allow_oci)")
	// ErrNoIndex is returned when an HTTP repository has no cached index yet.
	ErrNoIndex = errors.New("the repository index has not been fetched yet")
	// ErrPlanChanged is returned by apply jobs whose inputs no longer match
	// the reviewed plan.
	ErrPlanChanged = errors.New("chart, values or release changed since the plan: plan again")
	// ErrTooLarge is returned for downloads and values above the limits.
	ErrTooLarge = errors.New("size limit exceeded")
)

func invalidf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

var (
	dnsLabelRe  = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	chartNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
)

// MaxReleaseNameLen is Helm's limit (release Secrets are named
// sh.helm.release.v1.<name>.v<revision>).
const MaxReleaseNameLen = 53

// ValidateRepositoryName checks a repository name (DNS label).
func ValidateRepositoryName(s string) error {
	if !dnsLabelRe.MatchString(s) {
		return invalidf("repository name must be a DNS label (lowercase letters, digits and '-', at most 63)")
	}
	return nil
}

// ValidateNamespace checks a Kubernetes namespace name.
func ValidateNamespace(s string) error {
	if !dnsLabelRe.MatchString(s) {
		return invalidf("namespace must be a DNS label (lowercase letters, digits and '-', at most 63)")
	}
	return nil
}

// ValidateReleaseName checks a release name (DNS label, at most 53).
func ValidateReleaseName(s string) error {
	if len(s) > MaxReleaseNameLen || !dnsLabelRe.MatchString(s) {
		return invalidf("release name must be a DNS label of at most %d characters", MaxReleaseNameLen)
	}
	return nil
}

// ValidateChartName checks a chart name (no paths, no "..").
func ValidateChartName(s string) error {
	if !chartNameRe.MatchString(s) || strings.Contains(s, "..") {
		return invalidf("invalid chart name")
	}
	return nil
}

// ValidateVersion checks an exact chart version (SemVer 2, at most 128).
func ValidateVersion(s string) error {
	if len(s) > 128 {
		return invalidf("invalid chart version")
	}
	if _, err := semver.StrictNewVersion(strings.TrimPrefix(s, "v")); err != nil {
		if _, err2 := semver.NewVersion(s); err2 != nil {
			return invalidf("invalid chart version")
		}
	}
	return nil
}

// NormalizeRepositoryURL validates a repository URL and returns its
// canonical form (no trailing slash). HTTP repositories need https:// (or
// http:// with AllowHTTP); OCI repositories oci://host[:port][/path] (and
// AllowOCI). User info, query and fragment are refused: credentials are
// stored encrypted, never in the URL.
func (c Config) NormalizeRepositoryURL(raw string, oci bool) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 2048 {
		return "", invalidf("url must be 1..2048 characters")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", invalidf("url cannot be parsed")
	}
	if u.User != nil {
		return "", invalidf("url must not contain credentials")
	}
	if u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return "", invalidf("url must not contain a query or fragment")
	}
	if u.Host == "" || strings.ContainsAny(u.Host, " \t") {
		return "", invalidf("url needs a host")
	}
	if strings.Contains(u.Path, "..") || strings.Contains(u.Path, "//") {
		return "", invalidf("url path must not contain '..' or '//'")
	}
	switch {
	case oci:
		if u.Scheme != "oci" {
			return "", invalidf("OCI repositories need an oci:// url")
		}
		if !c.AllowOCI {
			return "", ErrOCIDisabled
		}
		if !ociPathRe.MatchString(strings.Trim(u.Path, "/")) {
			return "", invalidf("invalid OCI repository path")
		}
	case u.Scheme == "https":
	case u.Scheme == "http":
		if !c.AllowHTTP {
			return "", invalidf("http:// repositories are not allowed (helm.allow_http); use https://")
		}
	case u.Scheme == "oci":
		return "", invalidf("oci:// urls need the OCI flag")
	default:
		return "", invalidf("url scheme must be https:// (or oci:// for OCI registries)")
	}
	u.Host = strings.ToLower(u.Host)
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = ""
	return u.String(), nil
}

// ociPathRe is the repository path part of an OCI reference (empty allowed).
var ociPathRe = regexp.MustCompile(`^([a-z0-9]+([._-][a-z0-9]+)*(/[a-z0-9]+([._-][a-z0-9]+)*)*)?$`)

func originPort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return "443"
	case "http":
		return "80"
	}
	return ""
}

// sameOrigin reports whether two URLs have the same scheme, host and port
// (credentials are only sent to the repository's origin).
func sameOrigin(a, b string) bool {
	ua, err1 := url.Parse(a)
	ub, err2 := url.Parse(b)
	if err1 != nil || err2 != nil {
		return false
	}
	return strings.EqualFold(ua.Scheme, ub.Scheme) &&
		strings.EqualFold(ua.Hostname(), ub.Hostname()) &&
		originPort(ua) == originPort(ub)
}

// checkFetchURL checks a URL that is about to be downloaded (chart URLs of
// an index, redirects).
func (c Config) checkFetchURL(u *url.URL) error {
	switch u.Scheme {
	case "https":
	case "http":
		if !c.AllowHTTP {
			return invalidf("refusing to download over http:// (helm.allow_http is off)")
		}
	default:
		return invalidf("refusing to download from a %q url", u.Scheme)
	}
	if u.Host == "" || u.User != nil {
		return invalidf("refusing to download from %q", u.Redacted())
	}
	return nil
}
