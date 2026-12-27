package releases

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
)

// ErrUnknownVersion reports that the requested agent version is not installed below
// releases_dir (or has no signed agent binary).
var ErrUnknownVersion = errors.New("agent version not available in the releases directory")

// ResolveAgentVersion resolves the target version of an agent self-update:
// "" and "latest" name the version in agent/latest. The version directory
// must contain at least one agent binary with its per-binary signature
// (zenitdeck-agent-linux-<arch> and .sig), which is what the agent
// downloads. The signatures themselves are verified by the agent against
// its embedded release key; the panel never vouches for a binary.
func ResolveAgentVersion(dir, version string) (string, error) {
	if dir == "" {
		return "", errors.New("releases_dir is not configured")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	if version == "" || version == LatestFile {
		latest, err := readLatest(root)
		if err != nil {
			return "", err
		}
		if latest == "" {
			return "", fmt.Errorf("%w: agent/latest missing", ErrUnknownVersion)
		}
		version = latest
	}
	if !ValidVersion(version) {
		return "", fmt.Errorf("invalid version %q", textutil.Clean(version, maxErrValueLen))
	}
	f, err := root.Open(AgentDir + "/" + version)
	if errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("%w: %s", ErrUnknownVersion, version)
	}
	if err != nil {
		return "", err
	}
	defer f.Close()
	ents, err := f.ReadDir(-1)
	if err != nil {
		return "", fmt.Errorf("%w: %s", ErrUnknownVersion, version)
	}
	names := map[string]bool{}
	for _, e := range ents {
		if e.Type().IsRegular() {
			names[e.Name()] = true
		}
	}
	for n := range names {
		if strings.HasPrefix(n, "zenitdeck-agent-linux-") && !strings.HasSuffix(n, SigSuffix) && names[n+SigSuffix] {
			return version, nil
		}
	}
	return "", fmt.Errorf("%w: %s has no signed agent binary", ErrUnknownVersion, version)
}
