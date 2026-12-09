package web

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
)

var discard = slog.New(slog.NewTextHandler(io.Discard, nil))

func TestValidReleasePath(t *testing.T) {
	tests := []struct {
		in   string
		want bool
	}{
		{"agent/1.0.0/SHA256SUMS", true},
		{"release.pub", true},
		{"", false},
		{"/etc/passwd", false},
		{"../secret", false},
		{"agent/../../secret", false},
		{"agent//x", false},
		{"agent/./x", false},
		{"agent/", false},
		{".hidden", false},
		{"agent/.git/config", false},
		{`agent\x`, false},
		{"a\x00b", false},
	}
	for _, tt := range tests {
		if got := validReleasePath(tt.in); got != tt.want {
			t.Errorf("validReleasePath(%q) = %v, want %v", tt.in, got, tt.want)
		}
	}
}

func TestReleasesHandler(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Join(dir, "agent", "1.0.0"), 0o755))
	must(os.WriteFile(filepath.Join(dir, "agent", "1.0.0", "SHA256SUMS"), []byte("sums"), 0o644))
	must(os.WriteFile(filepath.Join(dir, ".secret"), []byte("hidden"), 0o644))
	must(os.WriteFile(filepath.Join(outside, "secret"), []byte("outside"), 0o644))
	must(os.Symlink(filepath.Join(outside, "secret"), filepath.Join(dir, "escape")))

	h := ReleasesHandler("/releases/", dir, discard)
	tests := []struct {
		name     string
		method   string
		path     string
		wantCode int
		wantBody string
	}{
		{"regular file", http.MethodGet, "/releases/agent/1.0.0/SHA256SUMS", http.StatusOK, "sums"},
		{"head", http.MethodHead, "/releases/agent/1.0.0/SHA256SUMS", http.StatusOK, ""},
		{"directory", http.MethodGet, "/releases/agent/1.0.0", http.StatusNotFound, ""},
		{"directory slash", http.MethodGet, "/releases/agent/", http.StatusNotFound, ""},
		{"root", http.MethodGet, "/releases/", http.StatusNotFound, ""},
		{"missing", http.MethodGet, "/releases/agent/2.0.0/x", http.StatusNotFound, ""},
		{"hidden", http.MethodGet, "/releases/.secret", http.StatusNotFound, ""},
		{"traversal", http.MethodGet, "/releases/agent/../../etc/passwd", http.StatusNotFound, ""},
		{"symlink escape", http.MethodGet, "/releases/escape", http.StatusNotFound, ""},
		{"post", http.MethodPost, "/releases/agent/1.0.0/SHA256SUMS", http.StatusMethodNotAllowed, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(tt.method, "/", nil)
			req.URL.Path = tt.path // bypass client side cleaning
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tt.wantCode {
				t.Fatalf("code = %d, want %d", rec.Code, tt.wantCode)
			}
			if tt.wantBody != "" && rec.Body.String() != tt.wantBody {
				t.Fatalf("body = %q", rec.Body.String())
			}
		})
	}
}

func TestSPAHandler(t *testing.T) {
	withIndex := fstest.MapFS{
		"index.html":      {Data: []byte("<html>app</html>")},
		"main.js":         {Data: []byte("js")},
		"assets/logo.svg": {Data: []byte("<svg/>")},
		".gitkeep":        {Data: nil},
	}
	empty := fstest.MapFS{".gitkeep": {Data: nil}}
	tests := []struct {
		name     string
		fsys     fstest.MapFS
		method   string
		path     string
		wantCode int
		wantBody string
	}{
		{"index", withIndex, http.MethodGet, "/", http.StatusOK, "<html>app</html>"},
		{"asset", withIndex, http.MethodGet, "/main.js", http.StatusOK, "js"},
		{"nested asset", withIndex, http.MethodGet, "/assets/logo.svg", http.StatusOK, "<svg/>"},
		{"client route", withIndex, http.MethodGet, "/servers/123", http.StatusOK, "<html>app</html>"},
		{"missing asset", withIndex, http.MethodGet, "/missing.js", http.StatusNotFound, ""},
		{"directory falls back", withIndex, http.MethodGet, "/assets", http.StatusOK, "<html>app</html>"},
		{"hidden file", withIndex, http.MethodGet, "/.gitkeep", http.StatusNotFound, ""},
		{"api prefix", withIndex, http.MethodGet, "/zenitdeck.api.v1.AuthService/Me", http.StatusNotFound, ""},
		{"post", withIndex, http.MethodPost, "/", http.StatusMethodNotAllowed, ""},
		{"no frontend", empty, http.MethodGet, "/", http.StatusOK, noFrontendNotice},
		{"no frontend route", empty, http.MethodGet, "/servers", http.StatusOK, noFrontendNotice},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := SPAHandler(tt.fsys, "/zenitdeck.")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(tt.method, tt.path, nil))
			if rec.Code != tt.wantCode {
				t.Fatalf("code = %d, want %d", rec.Code, tt.wantCode)
			}
			if tt.wantBody != "" && rec.Body.String() != tt.wantBody {
				t.Fatalf("body = %q", rec.Body.String())
			}
		})
	}
}

func TestEmbeddedDist(t *testing.T) {
	// Only .gitkeep may exist; the handler must still answer.
	rec := httptest.NewRecorder()
	SPAHandler(Dist()).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("code = %d", rec.Code)
	}
}

func releasePubPEM(t *testing.T) []byte {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
}

func TestInstallScriptHandler(t *testing.T) {
	pub := releasePubPEM(t)
	setup := func(t *testing.T, files map[string]string) string {
		dir := t.TempDir()
		for name, content := range files {
			p := filepath.Join(dir, filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	tests := []struct {
		name        string
		files       map[string]string
		version     string
		wantCode    int
		wantVersion string
	}{
		{"latest resolved", map[string]string{"release.pub": string(pub), "agent/latest": "1.2.3\n"}, "latest", http.StatusOK, "1.2.3"},
		{"pinned version", map[string]string{"release.pub": string(pub)}, "0.9.0", http.StatusOK, "0.9.0"},
		{"missing key", map[string]string{"agent/latest": "1.2.3"}, "latest", http.StatusServiceUnavailable, ""},
		{"invalid key", map[string]string{"release.pub": "garbage", "agent/latest": "1.2.3"}, "latest", http.StatusServiceUnavailable, ""},
		{"missing latest", map[string]string{"release.pub": string(pub)}, "latest", http.StatusServiceUnavailable, ""},
		{"malicious latest", map[string]string{"release.pub": string(pub), "agent/latest": "1.0'; rm -rf /"}, "latest", http.StatusServiceUnavailable, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := setup(t, tt.files)
			h := InstallScriptHandler(InstallScriptOptions{PanelURL: "https://deck.example.org", ReleasesDir: dir, AgentVersion: tt.version}, discard)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/install.sh", nil))
			if rec.Code != tt.wantCode {
				t.Fatalf("code = %d, want %d: %s", rec.Code, tt.wantCode, rec.Body.String())
			}
			if tt.wantCode != http.StatusOK {
				return
			}
			body := rec.Body.String()
			for _, want := range []string{
				"DEFAULT_VERSION='" + tt.wantVersion + "'",
				"PANEL_URL='https://deck.example.org'",
				strings.TrimSpace(string(pub)),
				"openssl pkeyutl -verify -pubin",
				`ENROLL_ARGS=(enroll --panel "$PANEL_URL" --ca "$CA")`,
				`ZENITDECK_ENROLL_TOKEN="$TOKEN" "$INSTALL_PATH" "${ENROLL_ARGS[@]}"`,
				"--force",
				"restore_previous",
			} {
				if !strings.Contains(body, want) {
					t.Errorf("script does not contain %q", want)
				}
			}
			if bash, err := exec.LookPath("bash"); err == nil {
				cmd := exec.Command(bash, "-n")
				cmd.Stdin = strings.NewReader(body)
				if out, err := cmd.CombinedOutput(); err != nil || len(out) > 0 {
					t.Fatalf("bash -n: %v %s", err, out)
				}
			}
		})
	}
}

func TestShellQuote(t *testing.T) {
	tests := []struct{ in, want string }{
		{"abc", "'abc'"},
		{"it's", `'it'"'"'s'`},
		{"", "''"},
	}
	for _, tt := range tests {
		if got := shellQuote(tt.in); got != tt.want {
			t.Errorf("shellQuote(%q) = %s, want %s", tt.in, got, tt.want)
		}
	}
}

func TestAssetCacheControl(t *testing.T) {
	const immutable = "public, max-age=31536000, immutable"
	tests := map[string]string{
		"main-3KREOHTT.js":                               immutable,
		"styles-R6M7C66F.css":                            immutable,
		"chunk--byK6p1-.js":                              immutable,
		"chunk-B9cG-VrI.js":                              immutable,
		"media/inter-cyrillic-400-normal-G4TQJ72A.woff2": immutable,
		"theme-init.js":                                  "public, max-age=3600",
		"favicon.ico":                                    "public, max-age=3600",
		"main.js":                                        "public, max-age=3600",
		"assets/logo-ABCDEFGH.svg":                       "public, max-age=3600",
		"theme-settings.js":                              "public, max-age=3600",
		"logo-ABCDEFGH.svg":                              "public, max-age=3600",
		"media/inter-latin-400-normal-55WT6UWF.woff2.map": "public, max-age=3600",
		"polyfills-ABCDEFGH.js":                           immutable,
		"index.html":                                      "public, max-age=3600",
	}
	for name, want := range tests {
		if got := assetCacheControl(name); got != want {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
	fsys := fstest.MapFS{
		"index.html":       {Data: []byte("<html>app</html>")},
		"main-3KREOHTT.js": {Data: []byte("js")},
	}
	h := SPAHandler(fsys)
	for path, want := range map[string]string{"/main-3KREOHTT.js": immutable, "/": "no-cache", "/servers/1": "no-cache"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if got := rec.Header().Get("Cache-Control"); got != want {
			t.Errorf("%s: Cache-Control %q, want %q", path, got, want)
		}
	}
}
