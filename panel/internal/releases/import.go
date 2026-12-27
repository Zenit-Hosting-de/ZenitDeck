package releases

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
)

// Latest modes of ImportOptions.Latest besides an explicit version.
const (
	// LatestAuto takes the version from the source's agent/latest (if the
	// source has one), otherwise the only imported version.
	LatestAuto = "auto"
	// LatestKeep leaves agent/latest untouched.
	LatestKeep = "keep"
)

// ImportOptions controls Import.
type ImportOptions struct {
	// Dest is the panel's releases_dir. It is created (0755) if missing.
	Dest string
	// Fingerprint ("sha256:<hex>") of the release key to trust. Required for
	// the first import into an empty releases_dir unless PublicKeyPEM is set.
	Fingerprint string
	// PublicKeyPEM is the release key to trust (PEM "PUBLIC KEY").
	PublicKeyPEM []byte
	// RotateKey accepts a trusted key that differs from the pinned
	// <Dest>/release.pub and replaces it.
	RotateKey bool
	// Replace overwrites an installed version whose content differs.
	Replace bool
	// Latest is LatestAuto (default when empty), LatestKeep or a version.
	Latest string
	// Versions restricts the import to these versions (default: all).
	Versions []string
}

// ImportResult describes what Import changed.
type ImportResult struct {
	Fingerprint  string   // fingerprint of the trusted release key
	KeyInstalled bool     // release.pub was written (first import or rotation)
	Imported     []string // versions copied into Dest
	Unchanged    []string // versions already present with identical content
	Latest       string   // agent/latest after the import ("" if unset)
	LatestSet    bool     // agent/latest was written
}

// Import verifies the release tree in src (layout of docs/RELEASES.md:
// release.pub, agent/latest, agent/<version>/...) and copies it into
// opts.Dest. Only files listed in a verified SHA256SUMS (plus their .sig
// files) are copied. Import is idempotent: importing the same release twice
// changes nothing.
func Import(src string, opts ImportOptions) (ImportResult, error) {
	var res ImportResult
	if opts.Dest == "" {
		return res, errors.New("destination releases directory missing")
	}
	sroot, err := os.OpenRoot(src)
	if err != nil {
		return res, fmt.Errorf("open source: %w", err)
	}
	defer sroot.Close()
	if err := os.MkdirAll(opts.Dest, 0o755); err != nil { // #nosec G301 -- public release artifacts, read by the panel user
		return res, fmt.Errorf("create releases directory: %w", err)
	}
	droot, err := os.OpenRoot(opts.Dest)
	if err != nil {
		return res, fmt.Errorf("open releases directory: %w", err)
	}
	defer droot.Close()

	trusted, writeKey, err := resolveTrust(sroot, droot, opts)
	if err != nil {
		return res, err
	}
	res.Fingerprint = Fingerprint(trusted)

	versions, err := listVersions(sroot)
	if errors.Is(err, fs.ErrNotExist) || (err == nil && len(versions) == 0) {
		return res, ErrNoRelease
	}
	if err != nil {
		return res, fmt.Errorf("read source: %w", err)
	}
	if len(opts.Versions) > 0 {
		for _, v := range opts.Versions {
			if !slices.Contains(versions, v) {
				return res, fmt.Errorf("version %q not found in source (has %v)", textutil.Clean(v, maxErrValueLen), versions)
			}
		}
		versions = opts.Versions
	}

	// Verify everything before changing the destination.
	verified := make([]verifiedVersion, 0, len(versions))
	for _, v := range versions {
		vroot, err := sroot.OpenRoot(filepath.Join(AgentDir, v))
		if err != nil {
			return res, err
		}
		vv, err := verifyVersion(vroot, v, trusted)
		vroot.Close()
		if err != nil {
			return res, err
		}
		verified = append(verified, vv)
	}

	latest, err := resolveLatest(sroot, droot, opts.Latest, versions)
	if err != nil {
		return res, err
	}

	if err := droot.MkdirAll(AgentDir, 0o755); err != nil {
		return res, err
	}
	for _, vv := range verified {
		changed, err := installVersion(sroot, droot, vv, opts.Replace)
		if err != nil {
			return res, err
		}
		if changed {
			res.Imported = append(res.Imported, vv.version)
		} else {
			res.Unchanged = append(res.Unchanged, vv.version)
		}
	}
	// The key is written after the versions it verifies and before latest
	// points at them, so install.sh never sees a version it cannot verify.
	if writeKey {
		if err := writeAtomic(droot, PublicKeyFile, marshalPublicKeyPEM(trusted), 0o644); err != nil {
			return res, err
		}
		res.KeyInstalled = true
	}
	current, err := readLatest(droot)
	if err != nil {
		return res, err
	}
	res.Latest = textutil.Clean(current, maxErrValueLen)
	if latest != "" && latest != current {
		if err := writeAtomic(droot, filepath.Join(AgentDir, LatestFile), []byte(latest+"\n"), 0o644); err != nil {
			return res, err
		}
		res.Latest, res.LatestSet = latest, true
	}
	return res, nil
}

// resolveTrust decides which key the source must be signed with and whether
// release.pub has to be (re)written.
func resolveTrust(sroot, droot *os.Root, opts ImportOptions) (ed25519.PublicKey, bool, error) {
	pinned, hasPinned, err := readKey(droot)
	if err != nil {
		return nil, false, fmt.Errorf("releases directory: %w", err)
	}
	srcKey, hasSrc, err := readKey(sroot)
	if err != nil {
		return nil, false, fmt.Errorf("source: %w", err)
	}
	var fp string
	if opts.Fingerprint != "" {
		if fp, err = NormalizeFingerprint(opts.Fingerprint); err != nil {
			return nil, false, err
		}
	}

	var trusted ed25519.PublicKey
	switch {
	case len(opts.PublicKeyPEM) > 0:
		k, _, err := ParsePublicKeyPEM(opts.PublicKeyPEM)
		if err != nil {
			return nil, false, fmt.Errorf("public key: %w", err)
		}
		if fp != "" && Fingerprint(k) != fp {
			return nil, false, fmt.Errorf("%w: --public-key has fingerprint %s, expected %s", ErrKeyMismatch, Fingerprint(k), fp)
		}
		trusted = k
	case fp != "":
		switch {
		case hasSrc && Fingerprint(srcKey) == fp:
			trusted = srcKey
		case hasPinned && Fingerprint(pinned) == fp:
			trusted = pinned
		default:
			got := "none"
			if hasSrc {
				got = Fingerprint(srcKey)
			}
			return nil, false, fmt.Errorf("%w: source release.pub has fingerprint %s, expected %s", ErrKeyMismatch, got, fp)
		}
	case hasPinned:
		trusted = pinned
	default:
		return nil, false, ErrNoTrustAnchor
	}

	if hasSrc && !srcKey.Equal(trusted) {
		return nil, false, fmt.Errorf("%w: source release.pub (%s) is not the trusted key (%s)", ErrKeyMismatch, Fingerprint(srcKey), Fingerprint(trusted))
	}
	if hasPinned && !pinned.Equal(trusted) {
		if !opts.RotateKey {
			return nil, false, fmt.Errorf("%w: pinned %s, trusted %s", ErrKeyChange, Fingerprint(pinned), Fingerprint(trusted))
		}
		return trusted, true, nil
	}
	return trusted, !hasPinned, nil
}

func resolveLatest(sroot, droot *os.Root, mode string, imported []string) (string, error) {
	switch mode {
	case LatestKeep:
		return "", nil
	case "", LatestAuto:
		v, err := readLatest(sroot)
		if err != nil {
			return "", fmt.Errorf("source: %w", err)
		}
		if v != "" && slices.Contains(imported, v) {
			return v, nil
		}
		if len(imported) == 1 {
			return imported[0], nil
		}
		return "", nil
	default:
		if !ValidVersion(mode) {
			return "", fmt.Errorf("invalid latest version %q", textutil.Clean(mode, maxErrValueLen))
		}
		if slices.Contains(imported, mode) {
			return mode, nil
		}
		if st, err := droot.Stat(filepath.Join(AgentDir, mode)); err == nil && st.IsDir() {
			return mode, nil
		}
		return "", fmt.Errorf("latest version %q is neither imported nor installed", mode)
	}
}

// installVersion copies a verified version into a hidden staging directory
// and renames it into place. It reports whether the destination changed.
func installVersion(sroot, droot *os.Root, vv verifiedVersion, replace bool) (bool, error) {
	target := filepath.Join(AgentDir, vv.version)
	existing, err := readLimited(droot, filepath.Join(target, SumsFile), maxSmallFile)
	switch {
	case err == nil && bytes.Equal(existing, vv.sums):
		if complete(droot, target, vv.files) {
			return false, nil
		}
	case err == nil, !errors.Is(err, fs.ErrNotExist):
		if !replace {
			return false, fmt.Errorf("agent/%s: %w", vv.version, ErrVersionExists)
		}
	default:
		// Version directory without SHA256SUMS (e.g. an aborted manual copy).
		if _, serr := droot.Stat(target); serr == nil && !replace {
			return false, fmt.Errorf("agent/%s: %w", vv.version, ErrVersionExists)
		}
	}

	staging := filepath.Join(AgentDir, ".import-"+vv.version+"-"+randSuffix())
	if err := droot.Mkdir(staging, 0o755); err != nil {
		return false, err
	}
	cleanup := func() { _ = droot.RemoveAll(staging) }
	for _, name := range vv.files {
		mode := os.FileMode(0o644)
		if !isMeta(name) {
			mode = 0o755
		}
		if err := copyFile(sroot, filepath.Join(AgentDir, vv.version, name), droot, filepath.Join(staging, name), mode); err != nil {
			cleanup()
			return false, err
		}
	}
	// Re-verify the copies: the source could have changed after verification.
	staged, err := droot.OpenRoot(staging)
	if err != nil {
		cleanup()
		return false, err
	}
	verr := verifyCopiedSums(staged, vv)
	staged.Close()
	if verr != nil {
		cleanup()
		return false, verr
	}

	if _, err := droot.Stat(target); err == nil {
		old := filepath.Join(AgentDir, ".old-"+vv.version+"-"+randSuffix())
		if err := droot.Rename(target, old); err != nil {
			cleanup()
			return false, err
		}
		if err := droot.Rename(staging, target); err != nil {
			_ = droot.Rename(old, target)
			cleanup()
			return false, err
		}
		_ = droot.RemoveAll(old)
	} else if err := droot.Rename(staging, target); err != nil {
		cleanup()
		return false, err
	}
	syncDir(droot, AgentDir)
	return true, nil
}

// verifyCopiedSums checks the staged files against the verified SHA256SUMS.
func verifyCopiedSums(root *os.Root, vv verifiedVersion) error {
	sums, err := readLimited(root, SumsFile, maxSmallFile)
	if err != nil {
		return err
	}
	if !bytes.Equal(sums, vv.sums) {
		return fmt.Errorf("agent/%s: %s changed during import", vv.version, SumsFile)
	}
	entries, err := ParseSums(sums)
	if err != nil {
		return err
	}
	for _, e := range entries {
		got, err := hashFile(root, e.Name)
		if err != nil {
			return err
		}
		if !bytes.Equal(got, e.Hash) {
			return fmt.Errorf("%w: agent/%s/%s changed during import", ErrChecksum, vv.version, e.Name)
		}
	}
	return nil
}

func complete(root *os.Root, dir string, files []string) bool {
	for _, f := range files {
		st, err := root.Stat(filepath.Join(dir, f))
		if err != nil || !st.Mode().IsRegular() {
			return false
		}
	}
	return true
}

func isMeta(name string) bool {
	return name == SumsFile || filepath.Ext(name) == SigSuffix
}

func copyFile(sroot *os.Root, src string, droot *os.Root, dst string, mode os.FileMode) error {
	in, err := sroot.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := droot.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	n, err := io.Copy(out, io.LimitReader(in, maxArtifactSize+1))
	if err != nil {
		out.Close()
		return err
	}
	if n > maxArtifactSize {
		out.Close()
		return fmt.Errorf("%s exceeds %d bytes", textutil.Clean(src, maxErrValueLen), maxArtifactSize)
	}
	// The umask may have reduced the mode; releases must be world readable
	// for the panel user.
	if err := out.Chmod(mode); err != nil {
		out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// writeAtomic writes data to a hidden temporary file next to name and renames
// it over name.
func writeAtomic(root *os.Root, name string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(name)
	tmp := filepath.Join(dir, "."+filepath.Base(name)+".tmp-"+randSuffix())
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_, werr := f.Write(data)
	if werr == nil {
		werr = f.Chmod(mode)
	}
	if werr == nil {
		werr = f.Sync()
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		_ = root.Remove(tmp)
		return werr
	}
	if err := root.Rename(tmp, name); err != nil {
		_ = root.Remove(tmp)
		return err
	}
	syncDir(root, dir)
	return nil
}

func syncDir(root *os.Root, dir string) {
	if d, err := root.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
}

func randSuffix() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
