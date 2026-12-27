// Package releases imports signed agent releases into the panel's
// releases_dir (docs/RELEASES.md) and inspects what is installed there.
//
// The panel never signs anything (docs/SECURITY.md 4.10). It only copies
// artifacts that verify against the release public key the operator trusts:
// either the key already pinned in <releases_dir>/release.pub or a key whose
// fingerprint ("sha256:<hex>" of the DER encoding, as printed by
// "install.sh --show-key") the operator passes explicitly. Every file is
// verified before anything becomes visible below releases_dir; versions are
// moved into place with a rename and agent/latest is replaced atomically, so
// a running panel never serves a half imported release.
package releases

import (
	"bufio"
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
)

// Layout names below releases_dir (docs/RELEASES.md).
const (
	PublicKeyFile = "release.pub"
	AgentDir      = "agent"
	LatestFile    = "latest"
	SumsFile      = "SHA256SUMS"
	SigSuffix     = ".sig"
)

// Limits protecting the importer against oversized or malicious input.
const (
	maxSmallFile    = 64 << 10 // release.pub, latest, SHA256SUMS, signatures
	maxArtifactSize = 1 << 30  // a single release artifact
	maxErrValueLen  = 128      // untrusted values echoed in errors/metadata
)

var (
	// versionRe matches the version names the panel serves (web.versionRe).
	versionRe = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z._+-]{0,63}$`)
	// fileNameRe matches artifact names listed in SHA256SUMS.
	fileNameRe = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z._+-]{0,127}$`)
	// fingerprintRe matches "sha256:<64 hex>".
	fingerprintRe = regexp.MustCompile(`^sha256:[0-9a-fA-F]{64}$`)
)

// Errors returned by Import.
var (
	// ErrNoTrustAnchor: neither releases_dir/release.pub nor an explicit
	// fingerprint or key tells the importer which key to trust.
	ErrNoTrustAnchor = errors.New("no trusted release key: pass the published fingerprint (--fingerprint sha256:...) or the public key (--public-key FILE)")
	// ErrKeyMismatch: the source is signed with a key other than the trusted one.
	ErrKeyMismatch = errors.New("release key mismatch")
	// ErrKeyChange: the trusted key differs from the pinned release.pub and the
	// rotation was not confirmed.
	ErrKeyChange = errors.New("release key differs from the pinned release.pub (key rotation requires --rotate-key)")
	// ErrBadSignature: SHA256SUMS or an artifact signature does not verify.
	ErrBadSignature = errors.New("release signature invalid")
	// ErrChecksum: an artifact does not match SHA256SUMS.
	ErrChecksum = errors.New("checksum mismatch")
	// ErrVersionExists: the version is installed with different content.
	ErrVersionExists = errors.New("version already installed with different content (use --replace)")
	// ErrNoRelease: the source contains no agent release.
	ErrNoRelease = errors.New("source contains no agent release")
)

// ValidVersion reports whether v is an acceptable version directory name.
func ValidVersion(v string) bool {
	return versionRe.MatchString(v) && v != LatestFile
}

// ParsePublicKeyPEM parses a PEM "PUBLIC KEY" (PKIX) Ed25519 key and returns
// the key and its DER encoding.
func ParsePublicKeyPEM(data []byte) (ed25519.PublicKey, []byte, error) {
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "PUBLIC KEY" {
		return nil, nil, errors.New(`expected a PEM "PUBLIC KEY" block`)
	}
	k, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, nil, err
	}
	pub, ok := k.(ed25519.PublicKey)
	if !ok {
		return nil, nil, fmt.Errorf("release key must be Ed25519, got %T", k)
	}
	return pub, block.Bytes, nil
}

// Fingerprint returns "sha256:<hex>" of the DER encoding of pub; this is the
// value install.sh --show-key prints.
func Fingerprint(pub ed25519.PublicKey) string {
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		// Marshaling a valid Ed25519 key cannot fail.
		panic(err)
	}
	sum := sha256.Sum256(der)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// NormalizeFingerprint validates fp and returns it lower case.
func NormalizeFingerprint(fp string) (string, error) {
	fp = strings.TrimSpace(fp)
	if !fingerprintRe.MatchString(fp) {
		return "", fmt.Errorf("invalid fingerprint %q (expected sha256:<64 hex>)", textutil.Clean(fp, maxErrValueLen))
	}
	return strings.ToLower(fp), nil
}

func marshalPublicKeyPEM(pub ed25519.PublicKey) []byte {
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		panic(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
}

// SumEntry is one line of a SHA256SUMS file.
type SumEntry struct {
	Name string
	Hash []byte
}

// ParseSums parses a sha256sum style file ("<hex>  <name>" or "<hex> *<name>").
// Names must be plain file names; duplicates are rejected.
func ParseSums(data []byte) ([]SumEntry, error) {
	var out []SumEntry
	seen := map[string]bool{}
	sc := bufio.NewScanner(bytes.NewReader(data))
	n := 0
	for sc.Scan() {
		n++
		line := strings.TrimRight(sc.Text(), "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		hexSum, name, ok := strings.Cut(line, " ")
		if !ok || len(hexSum) != 64 {
			return nil, fmt.Errorf("%s line %d: malformed", SumsFile, n)
		}
		// "<hex>  name" (text mode) or "<hex> *name" (binary mode).
		switch {
		case strings.HasPrefix(name, " "), strings.HasPrefix(name, "*"):
			name = name[1:]
		default:
			return nil, fmt.Errorf("%s line %d: malformed", SumsFile, n)
		}
		sum, err := hex.DecodeString(hexSum)
		if err != nil {
			return nil, fmt.Errorf("%s line %d: %w", SumsFile, n, err)
		}
		if !fileNameRe.MatchString(name) || name == SumsFile || strings.HasSuffix(name, SigSuffix) {
			return nil, fmt.Errorf("%s line %d: invalid file name %q", SumsFile, n, textutil.Clean(name, maxErrValueLen))
		}
		if seen[name] {
			return nil, fmt.Errorf("%s line %d: duplicate entry %q", SumsFile, n, name)
		}
		seen[name] = true
		out = append(out, SumEntry{Name: name, Hash: sum})
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s is empty", SumsFile)
	}
	return out, nil
}

// readLimited reads at most limit bytes of name from root.
func readLimited(root *os.Root, name string, limit int64) ([]byte, error) {
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", name)
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%s exceeds %d bytes", name, limit)
	}
	return b, nil
}

func verifySig(pub ed25519.PublicKey, data, sig []byte, what string) error {
	if len(sig) != ed25519.SignatureSize || !ed25519.Verify(pub, data, sig) {
		return fmt.Errorf("%w: %s", ErrBadSignature, what)
	}
	return nil
}

// verifiedVersion is a release version whose signature and checksums were
// checked; files are the names to copy.
type verifiedVersion struct {
	version string
	sums    []byte
	files   []string // listed artifacts and their optional .sig files
}

// verifyVersion checks <dir>/SHA256SUMS{,.sig} and every listed artifact in
// the version directory rooted at vroot.
func verifyVersion(vroot *os.Root, version string, pub ed25519.PublicKey) (verifiedVersion, error) {
	vv := verifiedVersion{version: version}
	sums, err := readLimited(vroot, SumsFile, maxSmallFile)
	if err != nil {
		return vv, fmt.Errorf("agent/%s: %w", version, err)
	}
	sig, err := readLimited(vroot, SumsFile+SigSuffix, maxSmallFile)
	if err != nil {
		return vv, fmt.Errorf("agent/%s: %w", version, err)
	}
	if err := verifySig(pub, sums, sig, "agent/"+version+"/"+SumsFile); err != nil {
		return vv, err
	}
	entries, err := ParseSums(sums)
	if err != nil {
		return vv, fmt.Errorf("agent/%s: %w", version, err)
	}
	hasAgent := false
	for _, e := range entries {
		if strings.HasPrefix(e.Name, "zenitdeck-agent-") {
			hasAgent = true
		}
		got, err := hashFile(vroot, e.Name)
		if err != nil {
			return vv, fmt.Errorf("agent/%s: %w", version, err)
		}
		if subtle.ConstantTimeCompare(got, e.Hash) != 1 {
			return vv, fmt.Errorf("%w: agent/%s/%s", ErrChecksum, version, e.Name)
		}
		vv.files = append(vv.files, e.Name)
		// Per-artifact signatures (written by assemble-agent-release.sh) are
		// optional, but when present they must verify too.
		if asig, err := readLimited(vroot, e.Name+SigSuffix, maxSmallFile); err == nil {
			data, err := readAll(vroot, e.Name)
			if err != nil {
				return vv, err
			}
			if err := verifySig(pub, data, asig, "agent/"+version+"/"+e.Name); err != nil {
				return vv, err
			}
			vv.files = append(vv.files, e.Name+SigSuffix)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return vv, fmt.Errorf("agent/%s: %w", version, err)
		}
	}
	if !hasAgent {
		return vv, fmt.Errorf("agent/%s: %s lists no zenitdeck-agent-* binary", version, SumsFile)
	}
	vv.sums = sums
	vv.files = append(vv.files, SumsFile, SumsFile+SigSuffix)
	return vv, nil
}

func hashFile(root *os.Root, name string) ([]byte, error) {
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", name)
	}
	if st.Size() > maxArtifactSize {
		return nil, fmt.Errorf("%s exceeds %d bytes", name, maxArtifactSize)
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, maxArtifactSize+1))
	if err != nil {
		return nil, err
	}
	if n > maxArtifactSize {
		return nil, fmt.Errorf("%s exceeds %d bytes", name, maxArtifactSize)
	}
	return h.Sum(nil), nil
}

func readAll(root *os.Root, name string) ([]byte, error) {
	return readLimited(root, name, maxArtifactSize)
}

// listVersions returns the version directories below <root>/agent, sorted.
// Hidden entries (staging directories) and invalid names are skipped.
func listVersions(root *os.Root) ([]string, error) {
	f, err := root.Open(AgentDir)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	ents, err := f.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range ents {
		if e.IsDir() && ValidVersion(e.Name()) {
			out = append(out, e.Name())
		}
	}
	slices.Sort(out)
	return out, nil
}

// readLatest returns the trimmed content of agent/latest ("" if absent).
func readLatest(root *os.Root) (string, error) {
	b, err := readLimited(root, AgentDir+"/"+LatestFile, maxSmallFile)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

// readKey reads and parses release.pub; ok is false if it does not exist.
func readKey(root *os.Root) (pub ed25519.PublicKey, ok bool, err error) {
	b, err := readLimited(root, PublicKeyFile, maxSmallFile)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	pub, _, err = ParsePublicKeyPEM(b)
	if err != nil {
		return nil, false, fmt.Errorf("%s: %w", PublicKeyFile, err)
	}
	return pub, true, nil
}
