package releases

import (
	"crypto/ed25519"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
)

// VersionStatus describes one installed version.
type VersionStatus struct {
	Version string
	Files   []string // artifacts listed in SHA256SUMS
	Err     error    // verification error, nil if the version verifies
}

// Status describes a releases directory.
type Status struct {
	Fingerprint string // "" if release.pub is missing
	KeyErr      error  // release.pub missing or invalid
	Latest      string
	LatestErr   error // agent/latest missing or pointing to a missing version
	Versions    []VersionStatus
}

// OK reports whether install.sh can be served and every version verifies.
func (s Status) OK() bool {
	if s.KeyErr != nil || s.LatestErr != nil {
		return false
	}
	for _, v := range s.Versions {
		if v.Err != nil {
			return false
		}
	}
	return true
}

// Inspect verifies every version in dir against dir/release.pub. It only
// fails if dir cannot be opened; problems are reported in Status.
func Inspect(dir string) (Status, error) {
	var st Status
	root, err := os.OpenRoot(dir)
	if err != nil {
		return st, err
	}
	defer root.Close()
	pub, ok, err := readKey(root)
	switch {
	case err != nil:
		st.KeyErr = err
	case !ok:
		st.KeyErr = fmt.Errorf("%s missing: install.sh answers 503 until a release is imported", PublicKeyFile)
	default:
		st.Fingerprint = Fingerprint(pub)
	}
	versions, err := listVersions(root)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return st, err
	}
	for _, v := range versions {
		vs := VersionStatus{Version: v}
		if pub == nil {
			vs.Err = errors.New("not verifiable without release.pub")
		} else {
			vs.Files, vs.Err = inspectVersion(root, v, pub)
		}
		st.Versions = append(st.Versions, vs)
	}
	latest, err := readLatest(root)
	switch {
	case err != nil:
		st.LatestErr = err
	case latest == "":
		st.LatestErr = errors.New("agent/latest missing")
	case !ValidVersion(latest):
		st.LatestErr = fmt.Errorf("agent/latest contains invalid version %q", textutil.Clean(latest, maxErrValueLen))
	default:
		st.Latest = latest
		if !hasVersion(st.Versions, latest) {
			st.LatestErr = fmt.Errorf("agent/latest points to %q, which is not installed", latest)
		}
	}
	return st, nil
}

func hasVersion(vs []VersionStatus, v string) bool {
	for _, x := range vs {
		if x.Version == v {
			return true
		}
	}
	return false
}

// String renders a human readable summary.
func (s Status) String() string {
	var b strings.Builder
	if s.KeyErr != nil {
		fmt.Fprintf(&b, "release key:  ERROR %v\n", s.KeyErr)
	} else {
		fmt.Fprintf(&b, "release key:  %s\n", s.Fingerprint)
	}
	if s.LatestErr != nil {
		fmt.Fprintf(&b, "agent/latest: ERROR %v\n", s.LatestErr)
	} else {
		fmt.Fprintf(&b, "agent/latest: %s\n", s.Latest)
	}
	if len(s.Versions) == 0 {
		b.WriteString("versions:     none\n")
	}
	for _, v := range s.Versions {
		if v.Err != nil {
			fmt.Fprintf(&b, "  %-20s ERROR %v\n", v.Version, v.Err)
			continue
		}
		fmt.Fprintf(&b, "  %-20s ok  %s\n", v.Version, strings.Join(v.Files, " "))
	}
	return b.String()
}

func inspectVersion(root *os.Root, v string, pub ed25519.PublicKey) ([]string, error) {
	vroot, err := root.OpenRoot(filepath.Join(AgentDir, v))
	if err != nil {
		return nil, err
	}
	defer vroot.Close()
	vv, err := verifyVersion(vroot, v, pub)
	var files []string
	for _, f := range vv.files {
		if !isMeta(f) {
			files = append(files, f)
		}
	}
	return files, err
}
