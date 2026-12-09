package releases

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

type keyPair struct {
	pub  ed25519.PublicKey
	priv ed25519.PrivateKey
}

func newKey(t *testing.T) keyPair {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return keyPair{pub, priv}
}

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// makeRelease writes a signed release tree like assemble-agent-release.sh.
func makeRelease(t *testing.T, dir string, k keyPair, version string, payload string) {
	t.Helper()
	vdir := filepath.Join(dir, AgentDir, version)
	var sums bytes.Buffer
	for _, arch := range []string{"amd64", "arm64"} {
		name := "zenitdeck-agent-linux-" + arch
		data := []byte(payload + "-" + arch)
		writeFile(t, filepath.Join(vdir, name), data)
		writeFile(t, filepath.Join(vdir, name+SigSuffix), ed25519.Sign(k.priv, data))
		sum := sha256.Sum256(data)
		fmt.Fprintf(&sums, "%s  %s\n", hex.EncodeToString(sum[:]), name)
	}
	writeFile(t, filepath.Join(vdir, SumsFile), sums.Bytes())
	writeFile(t, filepath.Join(vdir, SumsFile+SigSuffix), ed25519.Sign(k.priv, sums.Bytes()))
	writeFile(t, filepath.Join(dir, PublicKeyFile), marshalPublicKeyPEM(k.pub))
	writeFile(t, filepath.Join(dir, AgentDir, LatestFile), []byte(version+"\n"))
}

func readString(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestImport(t *testing.T) {
	k := newKey(t)
	other := newKey(t)
	fp := Fingerprint(k.pub)

	tests := []struct {
		name string
		// prepare builds source and destination; it returns import options.
		prepare      func(t *testing.T, src, dest string) ImportOptions
		wantErr      error
		wantErrText  string
		wantImported []string
		wantLatest   string
		wantKey      bool
		// oldKeyLeft: versions signed with the previous key remain after a
		// rotation, so Inspect must report them.
		oldKeyLeft bool
	}{
		{
			name: "first import with fingerprint",
			prepare: func(t *testing.T, src, dest string) ImportOptions {
				makeRelease(t, src, k, "v1.0.0", "a")
				return ImportOptions{Dest: dest, Fingerprint: fp[:7] + strings.ToUpper(fp[7:])}
			},
			wantImported: []string{"v1.0.0"}, wantLatest: "v1.0.0", wantKey: true,
		},
		{
			name: "first import with public key file",
			prepare: func(t *testing.T, src, dest string) ImportOptions {
				makeRelease(t, src, k, "v1.0.0", "a")
				return ImportOptions{Dest: dest, PublicKeyPEM: marshalPublicKeyPEM(k.pub)}
			},
			wantImported: []string{"v1.0.0"}, wantLatest: "v1.0.0", wantKey: true,
		},
		{
			name: "first import without trust anchor",
			prepare: func(t *testing.T, src, dest string) ImportOptions {
				makeRelease(t, src, k, "v1.0.0", "a")
				return ImportOptions{Dest: dest}
			},
			wantErr: ErrNoTrustAnchor,
		},
		{
			name: "fingerprint of another key",
			prepare: func(t *testing.T, src, dest string) ImportOptions {
				makeRelease(t, src, k, "v1.0.0", "a")
				return ImportOptions{Dest: dest, Fingerprint: Fingerprint(other.pub)}
			},
			wantErr: ErrKeyMismatch,
		},
		{
			name: "pinned key is trusted for later imports",
			prepare: func(t *testing.T, src, dest string) ImportOptions {
				makeRelease(t, dest, k, "v1.0.0", "a")
				makeRelease(t, src, k, "v1.1.0", "b")
				return ImportOptions{Dest: dest}
			},
			wantImported: []string{"v1.1.0"}, wantLatest: "v1.1.0",
		},
		{
			name: "source signed with a different key than the pinned one",
			prepare: func(t *testing.T, src, dest string) ImportOptions {
				makeRelease(t, dest, k, "v1.0.0", "a")
				makeRelease(t, src, other, "v1.1.0", "b")
				return ImportOptions{Dest: dest}
			},
			wantErr: ErrKeyMismatch,
		},
		{
			name: "key rotation needs confirmation",
			prepare: func(t *testing.T, src, dest string) ImportOptions {
				makeRelease(t, dest, k, "v1.0.0", "a")
				makeRelease(t, src, other, "v2.0.0", "b")
				return ImportOptions{Dest: dest, Fingerprint: Fingerprint(other.pub)}
			},
			wantErr: ErrKeyChange,
		},
		{
			name: "confirmed key rotation",
			prepare: func(t *testing.T, src, dest string) ImportOptions {
				makeRelease(t, dest, k, "v1.0.0", "a")
				makeRelease(t, src, other, "v2.0.0", "b")
				return ImportOptions{Dest: dest, Fingerprint: Fingerprint(other.pub), RotateKey: true}
			},
			wantImported: []string{"v2.0.0"}, wantLatest: "v2.0.0", wantKey: true, oldKeyLeft: true,
		},
		{
			name: "tampered binary",
			prepare: func(t *testing.T, src, dest string) ImportOptions {
				makeRelease(t, src, k, "v1.0.0", "a")
				writeFile(t, filepath.Join(src, AgentDir, "v1.0.0", "zenitdeck-agent-linux-amd64"), []byte("evil"))
				return ImportOptions{Dest: dest, Fingerprint: fp}
			},
			wantErr: ErrChecksum,
		},
		{
			name: "tampered SHA256SUMS",
			prepare: func(t *testing.T, src, dest string) ImportOptions {
				makeRelease(t, src, k, "v1.0.0", "a")
				p := filepath.Join(src, AgentDir, "v1.0.0", SumsFile)
				writeFile(t, p, append([]byte(readString(t, p)), '\n'))
				return ImportOptions{Dest: dest, Fingerprint: fp}
			},
			wantErr: ErrBadSignature,
		},
		{
			name: "bad per-artifact signature",
			prepare: func(t *testing.T, src, dest string) ImportOptions {
				makeRelease(t, src, k, "v1.0.0", "a")
				writeFile(t, filepath.Join(src, AgentDir, "v1.0.0", "zenitdeck-agent-linux-arm64.sig"), make([]byte, 64))
				return ImportOptions{Dest: dest, Fingerprint: fp}
			},
			wantErr: ErrBadSignature,
		},
		{
			name: "same release twice is unchanged",
			prepare: func(t *testing.T, src, dest string) ImportOptions {
				makeRelease(t, src, k, "v1.0.0", "a")
				makeRelease(t, dest, k, "v1.0.0", "a")
				return ImportOptions{Dest: dest}
			},
			wantLatest: "v1.0.0",
		},
		{
			name: "different content for an installed version",
			prepare: func(t *testing.T, src, dest string) ImportOptions {
				makeRelease(t, dest, k, "v1.0.0", "a")
				makeRelease(t, src, k, "v1.0.0", "b")
				return ImportOptions{Dest: dest}
			},
			wantErr: ErrVersionExists,
		},
		{
			name: "replace an installed version",
			prepare: func(t *testing.T, src, dest string) ImportOptions {
				makeRelease(t, dest, k, "v1.0.0", "a")
				makeRelease(t, src, k, "v1.0.0", "b")
				return ImportOptions{Dest: dest, Replace: true}
			},
			wantImported: []string{"v1.0.0"}, wantLatest: "v1.0.0",
		},
		{
			name: "keep latest",
			prepare: func(t *testing.T, src, dest string) ImportOptions {
				makeRelease(t, dest, k, "v1.0.0", "a")
				makeRelease(t, src, k, "v1.1.0", "b")
				return ImportOptions{Dest: dest, Latest: LatestKeep}
			},
			wantImported: []string{"v1.1.0"}, wantLatest: "v1.0.0",
		},
		{
			name: "explicit latest must exist",
			prepare: func(t *testing.T, src, dest string) ImportOptions {
				makeRelease(t, src, k, "v1.1.0", "b")
				return ImportOptions{Dest: dest, Fingerprint: fp, Latest: "v9"}
			},
			wantErrText: "neither imported nor installed",
		},
		{
			name: "empty source",
			prepare: func(t *testing.T, src, dest string) ImportOptions {
				writeFile(t, filepath.Join(src, PublicKeyFile), marshalPublicKeyPEM(k.pub))
				return ImportOptions{Dest: dest, Fingerprint: fp}
			},
			wantErr: ErrNoRelease,
		},
		{
			name: "SHA256SUMS without agent binary",
			prepare: func(t *testing.T, src, dest string) ImportOptions {
				vdir := filepath.Join(src, AgentDir, "v1")
				data := []byte("x")
				sum := sha256.Sum256(data)
				sums := []byte(hex.EncodeToString(sum[:]) + "  other\n")
				writeFile(t, filepath.Join(vdir, "other"), data)
				writeFile(t, filepath.Join(vdir, SumsFile), sums)
				writeFile(t, filepath.Join(vdir, SumsFile+SigSuffix), ed25519.Sign(k.priv, sums))
				writeFile(t, filepath.Join(src, PublicKeyFile), marshalPublicKeyPEM(k.pub))
				return ImportOptions{Dest: dest, Fingerprint: fp}
			},
			wantErrText: "lists no zenitdeck-agent",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src, dest := t.TempDir(), filepath.Join(t.TempDir(), "releases")
			opts := tt.prepare(t, src, dest)
			res, err := Import(src, opts)
			switch {
			case tt.wantErr != nil:
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("err = %v, want %v", err, tt.wantErr)
				}
				return
			case tt.wantErrText != "":
				if err == nil || !strings.Contains(err.Error(), tt.wantErrText) {
					t.Fatalf("err = %v, want %q", err, tt.wantErrText)
				}
				return
			case err != nil:
				t.Fatal(err)
			}
			if !slices.Equal(res.Imported, tt.wantImported) {
				t.Fatalf("imported %v, want %v", res.Imported, tt.wantImported)
			}
			if res.Latest != tt.wantLatest {
				t.Fatalf("latest %q, want %q", res.Latest, tt.wantLatest)
			}
			if res.KeyInstalled != tt.wantKey {
				t.Fatalf("key installed %v, want %v", res.KeyInstalled, tt.wantKey)
			}
			st, err := Inspect(dest)
			if err != nil {
				t.Fatal(err)
			}
			if st.OK() == tt.oldKeyLeft {
				t.Fatalf("destination OK = %v, want %v:\n%s", st.OK(), !tt.oldKeyLeft, st)
			}
			if st.Fingerprint != res.Fingerprint {
				t.Fatalf("fingerprint %s, result %s", st.Fingerprint, res.Fingerprint)
			}
			// No staging leftovers, artifacts executable, metadata readable.
			ents, _ := os.ReadDir(filepath.Join(dest, AgentDir))
			for _, e := range ents {
				if strings.HasPrefix(e.Name(), ".") {
					t.Fatalf("leftover %s", e.Name())
				}
			}
			for _, v := range res.Imported {
				fi, err := os.Stat(filepath.Join(dest, AgentDir, v, "zenitdeck-agent-linux-amd64"))
				if err != nil || fi.Mode().Perm() != 0o755 {
					t.Fatalf("binary mode %v err %v", fi.Mode(), err)
				}
				fi, err = os.Stat(filepath.Join(dest, AgentDir, v, SumsFile))
				if err != nil || fi.Mode().Perm() != 0o644 {
					t.Fatalf("SHA256SUMS mode %v err %v", fi.Mode(), err)
				}
			}
			// A second identical import changes nothing.
			res2, err := Import(src, ImportOptions{Dest: dest, Latest: opts.Latest, Replace: false})
			if err != nil {
				t.Fatalf("second import: %v", err)
			}
			if len(res2.Imported) != 0 || res2.KeyInstalled {
				t.Fatalf("second import changed something: %+v", res2)
			}
		})
	}
}

func TestParseSums(t *testing.T) {
	h := strings.Repeat("ab", 32)
	tests := []struct {
		name    string
		in      string
		want    []string
		wantErr bool
	}{
		{"text mode", h + "  zenitdeck-agent-linux-amd64\n", []string{"zenitdeck-agent-linux-amd64"}, false},
		{"binary mode", h + " *zenitdeck-agent-linux-arm64\n", []string{"zenitdeck-agent-linux-arm64"}, false},
		{"crlf and blank lines", h + "  a\r\n\n" + h + "  b\n", []string{"a", "b"}, false},
		{"path traversal", h + "  ../etc/passwd\n", nil, true},
		{"subdirectory", h + "  x/y\n", nil, true},
		{"hidden", h + "  .x\n", nil, true},
		{"duplicate", h + "  a\n" + h + "  a\n", nil, true},
		{"short hash", "abcd  a\n", nil, true},
		{"single space", h + " a\n", nil, true},
		{"signature listed", h + "  a.sig\n", nil, true},
		{"empty", "\n", nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseSums([]byte(tt.in))
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			var names []string
			for _, e := range got {
				names = append(names, e.Name)
			}
			if !slices.Equal(names, tt.want) {
				t.Fatalf("got %v, want %v", names, tt.want)
			}
		})
	}
}

type tarEntry struct {
	name string
	typ  byte
	body string
	link string
}

func makeTarGz(t *testing.T, entries []tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		hdr := &tar.Header{Name: e.name, Typeflag: e.typ, Mode: 0o644, Size: int64(len(e.body)), Linkname: e.link}
		if e.typ != tar.TypeReg {
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if e.typ == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestExtractArchive(t *testing.T) {
	tests := []struct {
		name    string
		entries []tarEntry
		want    map[string]string
		wantErr bool
	}{
		{"files and dirs", []tarEntry{
			{name: "./", typ: tar.TypeDir},
			{name: "./agent/", typ: tar.TypeDir},
			{name: "./agent/latest", typ: tar.TypeReg, body: "v1\n"},
			{name: "release.pub", typ: tar.TypeReg, body: "k"},
		}, map[string]string{"agent/latest": "v1\n", "release.pub": "k"}, false},
		{"parent segment", []tarEntry{{name: "../x", typ: tar.TypeReg, body: "x"}}, nil, true},
		{"nested parent segment", []tarEntry{{name: "agent/../../x", typ: tar.TypeReg, body: "x"}}, nil, true},
		{"absolute", []tarEntry{{name: "/etc/x", typ: tar.TypeReg, body: "x"}}, nil, true},
		{"symlink", []tarEntry{{name: "l", typ: tar.TypeSymlink, link: "/etc"}}, nil, true},
		{"hardlink", []tarEntry{{name: "l", typ: tar.TypeLink, link: "x"}}, nil, true},
		{"duplicate file", []tarEntry{{name: "a", typ: tar.TypeReg, body: "1"}, {name: "a", typ: tar.TypeReg, body: "2"}}, nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			err := ExtractArchive(bytes.NewReader(makeTarGz(t, tt.entries)), dir)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			for name, body := range tt.want {
				if got := readString(t, filepath.Join(dir, name)); got != body {
					t.Fatalf("%s = %q, want %q", name, got, body)
				}
			}
		})
	}
	if err := ExtractArchive(strings.NewReader("not gzip"), t.TempDir()); err == nil {
		t.Fatal("non-gzip input accepted")
	}
}

// archiveOf packs a directory tree into a tar.gz like the release workflow
// (tar -C dist/releases -czf ... .).
func archiveOf(t *testing.T, dir string) []byte {
	t.Helper()
	var entries []tarEntry
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		if d.IsDir() {
			entries = append(entries, tarEntry{name: "./" + filepath.ToSlash(rel) + "/", typ: tar.TypeDir})
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		entries = append(entries, tarEntry{name: "./" + filepath.ToSlash(rel), typ: tar.TypeReg, body: string(b)})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return makeTarGz(t, entries)
}

func TestPrepareSource(t *testing.T) {
	k := newKey(t)
	tree := t.TempDir()
	makeRelease(t, tree, k, "v1.2.3", "x")
	archive := archiveOf(t, tree)
	archivePath := filepath.Join(t.TempDir(), "zenitdeck-agent-releases-v1.2.3.tar.gz")
	writeFile(t, archivePath, archive)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/release.tar.gz":
			_, _ = w.Write(archive)
		case "/redirect-http":
			http.Redirect(w, r, "http://example.invalid/release.tar.gz", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tests := []struct {
		name    string
		source  string
		wantErr string
	}{
		{"directory", tree, ""},
		{"archive file", archivePath, ""},
		{"https URL", srv.URL + "/release.tar.gz", ""},
		{"plain http URL", "http://example.invalid/release.tar.gz", "https"},
		{"redirect to http", srv.URL + "/redirect-http", "non-https"},
		{"not found", srv.URL + "/missing", "HTTP 404"},
		{"missing path", filepath.Join(tree, "nope"), "no such file"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmp := t.TempDir()
			dir, cleanup, err := PrepareSource(context.Background(), tt.source, tmp, FetchOptions{Client: srv.Client()})
			defer cleanup()
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			dest := filepath.Join(t.TempDir(), "releases")
			res, err := Import(dir, ImportOptions{Dest: dest, Fingerprint: Fingerprint(k.pub)})
			if err != nil {
				t.Fatal(err)
			}
			if res.Latest != "v1.2.3" || !slices.Equal(res.Imported, []string{"v1.2.3"}) {
				t.Fatalf("result %+v", res)
			}
			cleanup()
			if ents, _ := os.ReadDir(tmp); len(ents) != 0 {
				t.Fatalf("temporary data left: %v", ents)
			}
		})
	}
}

func TestInspect(t *testing.T) {
	k := newKey(t)
	tests := []struct {
		name    string
		prepare func(t *testing.T, dir string)
		wantOK  bool
		wantErr string // substring of String()
	}{
		{"empty", func(t *testing.T, dir string) {}, false, "release.pub missing"},
		{"valid", func(t *testing.T, dir string) { makeRelease(t, dir, k, "v1", "a") }, true, "ok"},
		{"latest dangling", func(t *testing.T, dir string) {
			makeRelease(t, dir, k, "v1", "a")
			writeFile(t, filepath.Join(dir, AgentDir, LatestFile), []byte("v2\n"))
		}, false, "not installed"},
		{"corrupted binary", func(t *testing.T, dir string) {
			makeRelease(t, dir, k, "v1", "a")
			writeFile(t, filepath.Join(dir, AgentDir, "v1", "zenitdeck-agent-linux-amd64"), []byte("x"))
		}, false, "checksum mismatch"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			tt.prepare(t, dir)
			st, err := Inspect(dir)
			if err != nil {
				t.Fatal(err)
			}
			if st.OK() != tt.wantOK {
				t.Fatalf("OK = %v, want %v\n%s", st.OK(), tt.wantOK, st)
			}
			if !strings.Contains(st.String(), tt.wantErr) {
				t.Fatalf("status lacks %q:\n%s", tt.wantErr, st)
			}
		})
	}
}

func TestNormalizeFingerprint(t *testing.T) {
	h := strings.Repeat("A", 64)
	for _, tt := range []struct {
		in, want string
		ok       bool
	}{
		{"sha256:" + h, "sha256:" + strings.ToLower(h), true},
		{" sha256:" + h + "\n", "sha256:" + strings.ToLower(h), true},
		{h, "", false},
		{"sha256:" + h[:63], "", false},
		{"sha1:" + h, "", false},
	} {
		got, err := NormalizeFingerprint(tt.in)
		if (err == nil) != tt.ok || got != tt.want {
			t.Errorf("NormalizeFingerprint(%q) = %q, %v", tt.in, got, err)
		}
	}
}

func TestResolveAgentVersion(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := ResolveAgentVersion(dir, ""); !errors.Is(err, ErrUnknownVersion) {
		t.Errorf("no latest: err = %v", err)
	}
	write("agent/v1.2.0/zenitdeck-agent-linux-amd64", "bin")
	write("agent/v1.2.0/zenitdeck-agent-linux-amd64.sig", "sig")
	write("agent/v1.1.0/zenitdeck-agent-linux-amd64", "unsigned")
	write("agent/latest", "v1.2.0\n")
	for in, want := range map[string]string{"": "v1.2.0", "latest": "v1.2.0", "v1.2.0": "v1.2.0"} {
		if got, err := ResolveAgentVersion(dir, in); err != nil || got != want {
			t.Errorf("ResolveAgentVersion(%q) = %q, %v", in, got, err)
		}
	}
	for _, v := range []string{"v1.1.0", "v9.9.9"} {
		if _, err := ResolveAgentVersion(dir, v); !errors.Is(err, ErrUnknownVersion) {
			t.Errorf("%s: err = %v", v, err)
		}
	}
	if _, err := ResolveAgentVersion(dir, "../etc"); err == nil {
		t.Error("path traversal accepted")
	}
	if _, err := ResolveAgentVersion("", "v1.2.0"); err == nil {
		t.Error("empty dir accepted")
	}
}
