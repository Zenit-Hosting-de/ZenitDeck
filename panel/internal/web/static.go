package web

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"embed"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"text/template"
	"time"
)

// distFS holds the frontend build. The all: prefix makes the pattern valid even
// when the directory only contains .gitkeep (no frontend built yet).
//
//go:embed all:dist
var distFS embed.FS

//go:embed install.sh.tmpl
var installScriptTemplate string

// Dist returns the embedded frontend build rooted at dist/.
func Dist() fs.FS {
	sub, err := fs.Sub(distFS, "dist")
	if err != nil {
		panic(err) // the directory is embedded at compile time
	}
	return sub
}

// noFrontendNotice is served when the binary was built without the frontend.
const noFrontendNotice = "ZenitDeck panel is running, but this build does not contain the web frontend.\n" +
	"Build panel-frontend and copy the result to panel/internal/web/dist before building the panel.\n"

// SPAHandler serves the single page application from fsys. Existing files are
// served as is; unknown paths without a file extension fall back to index.html
// so client side routes work. Hidden files are never served and directories are
// never listed. apiPrefixes are answered with 404 instead of the fallback.
func SPAHandler(fsys fs.FS, apiPrefixes ...string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		for _, p := range apiPrefixes {
			if strings.HasPrefix(r.URL.Path, p) {
				http.NotFound(w, r)
				return
			}
		}
		name := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
		if hasHiddenSegment(name) {
			http.NotFound(w, r)
			return
		}
		if name != "" {
			if data, ok := readRegular(fsys, name); ok {
				serveBytes(w, r, name, data, assetCacheControl(name))
				return
			}
			if path.Ext(name) != "" {
				http.NotFound(w, r)
				return
			}
		}
		index, ok := readRegular(fsys, "index.html")
		if !ok {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("Cache-Control", "no-cache")
			_, _ = io.WriteString(w, noFrontendNotice)
			return
		}
		serveBytes(w, r, "index.html", index, "no-cache")
	})
}

// hashedAssetRe matches the content hashed file names of the Angular build
// (main-3KREOHTT.js, chunk--byK6p1-.js, media/inter-...-G4TQJ72A.woff2): an
// 8 character hash before the extension. At the top level only the bundle
// names the builder emits qualify, so a file copied verbatim from public/
// whose name happens to end in "-" plus 8 characters (theme-settings.js) is
// never cached for a year; media/ holds only builder output. Files copied
// verbatim (assets/, favicon.ico, theme-init.js) do not match.
var hashedAssetRe = regexp.MustCompile(`^(?:(?:main|polyfills|styles|scripts|chunk|worker)-[A-Za-z0-9_-]{8}\.(?:js|mjs|css)` +
	`|media/[A-Za-z0-9._-]+-[A-Za-z0-9_-]{8}\.(?:woff2?|ttf|otf|eot|svg|png|jpe?g|gif|webp|avif|ico))$`)

// assetCacheControl returns the cache policy of a static file: content
// hashed build output never changes under its name and is cached for a year,
// everything else is revalidated after an hour.
func assetCacheControl(name string) string {
	if hashedAssetRe.MatchString(name) {
		return "public, max-age=31536000, immutable"
	}
	return "public, max-age=3600"
}

func readRegular(fsys fs.FS, name string) ([]byte, bool) {
	st, err := fs.Stat(fsys, name)
	if err != nil || !st.Mode().IsRegular() {
		return nil, false
	}
	data, err := fs.ReadFile(fsys, name)
	if err != nil {
		return nil, false
	}
	return data, true
}

func serveBytes(w http.ResponseWriter, r *http.Request, name string, data []byte, cache string) {
	if ct := mime.TypeByExtension(path.Ext(name)); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.Header().Set("Cache-Control", cache)
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(data))
}

func hasHiddenSegment(name string) bool {
	for _, seg := range strings.Split(name, "/") {
		if strings.HasPrefix(seg, ".") {
			return true
		}
	}
	return false
}

// ReleasesHandler serves regular files below dir for requests under prefix.
// Directories are never listed, hidden files are not served, and os.Root keeps
// every access (including symlinks) inside dir.
func ReleasesHandler(prefix, dir string, log *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		rel, ok := strings.CutPrefix(r.URL.Path, prefix)
		if !ok || !validReleasePath(rel) {
			http.NotFound(w, r)
			return
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			log.Warn("releases directory unavailable", "dir", dir, "err", err)
			http.NotFound(w, r)
			return
		}
		defer root.Close()
		f, err := root.Open(filepath.FromSlash(rel))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil || !st.Mode().IsRegular() {
			http.NotFound(w, r)
			return
		}
		ct := mime.TypeByExtension(path.Ext(rel))
		if ct == "" {
			ct = "application/octet-stream"
		}
		w.Header().Set("Content-Type", ct)
		w.Header().Set("Cache-Control", "no-cache")
		http.ServeContent(w, r, path.Base(rel), st.ModTime(), f)
	})
}

// validReleasePath accepts clean, relative slash separated paths without hidden
// or parent segments.
func validReleasePath(rel string) bool {
	if rel == "" || strings.HasPrefix(rel, "/") || strings.Contains(rel, "\\") || strings.ContainsRune(rel, 0) {
		return false
	}
	if path.Clean(rel) != rel {
		return false
	}
	return !hasHiddenSegment(rel)
}

// InstallScriptOptions configures the install.sh handler.
type InstallScriptOptions struct {
	// PanelURL is the public base URL of the panel.
	PanelURL string
	// ReleasesDir contains release.pub and agent/<version>/...; see docs/RELEASES.md.
	ReleasesDir string
	// AgentVersion is the default agent version; "latest" is resolved through
	// <ReleasesDir>/agent/latest.
	AgentVersion string
}

// InstallScriptData is the template input of install.sh.
type InstallScriptData struct {
	PanelURL     string
	Version      string
	PublicKeyPEM string
}

// ErrReleaseUnavailable is returned when the release metadata needed to build a
// verifiable install script is missing or invalid.
var ErrReleaseUnavailable = errors.New("release metadata unavailable")

var versionRe = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z._+-]{0,63}$`)

// LoadInstallScriptData reads the release public key and resolves the agent version.
func LoadInstallScriptData(opts InstallScriptOptions) (InstallScriptData, error) {
	root, err := os.OpenRoot(opts.ReleasesDir)
	if err != nil {
		return InstallScriptData{}, fmt.Errorf("%w: releases directory: %w", ErrReleaseUnavailable, err)
	}
	defer root.Close()
	pubPEM, err := readSmall(root, "release.pub")
	if err != nil {
		return InstallScriptData{}, fmt.Errorf("%w: release.pub: %w", ErrReleaseUnavailable, err)
	}
	pub, err := ParseReleasePublicKey(pubPEM)
	if err != nil {
		return InstallScriptData{}, fmt.Errorf("%w: release.pub: %w", ErrReleaseUnavailable, err)
	}
	version := opts.AgentVersion
	if version == "" || version == "latest" {
		b, err := readSmall(root, filepath.Join("agent", "latest"))
		if err != nil {
			return InstallScriptData{}, fmt.Errorf("%w: agent/latest: %w", ErrReleaseUnavailable, err)
		}
		version = strings.TrimSpace(string(b))
	}
	if !versionRe.MatchString(version) || version == "latest" {
		return InstallScriptData{}, fmt.Errorf("%w: invalid agent version %q", ErrReleaseUnavailable, version)
	}
	return InstallScriptData{PanelURL: opts.PanelURL, Version: version, PublicKeyPEM: pub}, nil
}

func readSmall(root *os.Root, name string) ([]byte, error) {
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 16<<10))
	if err != nil {
		return nil, err
	}
	return b, nil
}

// ParseReleasePublicKey validates a PEM encoded Ed25519 public key and returns it
// re-encoded canonically (without trailing newline), so nothing but the key
// itself ends up in the script.
func ParseReleasePublicKey(data []byte) (string, error) {
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "PUBLIC KEY" {
		return "", errors.New("expected a PEM \"PUBLIC KEY\" block")
	}
	key, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return "", err
	}
	if _, ok := key.(ed25519.PublicKey); !ok {
		return "", fmt.Errorf("release key must be Ed25519, got %T", key)
	}
	out := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: block.Bytes})
	return strings.TrimRight(string(out), "\n"), nil
}

// ReleaseKeyFingerprint returns "sha256:<hex>" of the DER encoded release
// public key in <releasesDir>/release.pub, the key install.sh verifies the
// agent with (install.sh --show-key prints the same value).
func ReleaseKeyFingerprint(releasesDir string) (string, error) {
	root, err := os.OpenRoot(releasesDir)
	if err != nil {
		return "", fmt.Errorf("%w: releases directory: %w", ErrReleaseUnavailable, err)
	}
	defer root.Close()
	pubPEM, err := readSmall(root, "release.pub")
	if err != nil {
		return "", fmt.Errorf("%w: release.pub: %w", ErrReleaseUnavailable, err)
	}
	canonical, err := ParseReleasePublicKey(pubPEM)
	if err != nil {
		return "", fmt.Errorf("%w: release.pub: %w", ErrReleaseUnavailable, err)
	}
	return PublicKeyFingerprint(canonical)
}

// PublicKeyFingerprint returns "sha256:<hex>" of the DER bytes of a PEM
// "PUBLIC KEY" block.
func PublicKeyFingerprint(pemKey string) (string, error) {
	block, _ := pem.Decode([]byte(pemKey))
	if block == nil || block.Type != "PUBLIC KEY" {
		return "", errors.New("expected a PEM \"PUBLIC KEY\" block")
	}
	sum := sha256.Sum256(block.Bytes)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

var installTmpl = template.Must(template.New("install.sh").Funcs(template.FuncMap{"sq": shellQuote}).Parse(installScriptTemplate))

// RenderInstallScript renders install.sh.
func RenderInstallScript(w io.Writer, d InstallScriptData) error {
	return installTmpl.Execute(w, d)
}

// shellQuote quotes s as a single POSIX shell word.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

// InstallScriptHandler serves install.sh. Release metadata is read per request so
// new releases are picked up without restart. Without a valid release public key
// the handler answers 503: an unverifiable script is never served.
func InstallScriptHandler(opts InstallScriptOptions, log *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		data, err := LoadInstallScriptData(opts)
		if err != nil {
			log.Warn("install.sh unavailable", "err", err)
			w.Header().Set("Retry-After", "300")
			http.Error(w, "install.sh is unavailable: the panel has no valid agent release metadata "+
				"(release.pub and agent/latest in the releases directory, see docs/RELEASES.md). "+
				"Refusing to serve a script that could not verify the agent binary.", http.StatusServiceUnavailable)
			return
		}
		var buf bytes.Buffer
		if err := RenderInstallScript(&buf, data); err != nil {
			log.Error("render install.sh", "err", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		http.ServeContent(w, r, "install.sh", time.Time{}, bytes.NewReader(buf.Bytes()))
	})
}
