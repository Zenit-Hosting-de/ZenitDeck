package backups

import (
	"archive/tar"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

func TestCleanEntryName(t *testing.T) {
	cases := []struct {
		in, want string
		ok       bool
	}{
		{"a/b.txt", "a/b.txt", true},
		{"./a/./b", "a/b", true},
		{"dir/", "dir", true},
		{".", "", true},
		{"./", "", true},
		{"../etc/passwd", "", false},
		{"a/../../x", "", false},
		{"a/..", "", false},
		{"/etc/passwd", "", false},
		{`\x`, "", false},
		{"a\x00b", "", false},
		{"", "", false},
	}
	for _, tc := range cases {
		got, err := cleanEntryName(tc.in)
		if (err == nil) != tc.ok || (tc.ok && got != tc.want) {
			t.Errorf("cleanEntryName(%q) = %q, %v; want %q ok=%v", tc.in, got, err, tc.want, tc.ok)
		}
	}
}

type tarEntry struct {
	name, link, body string
	typ              byte
}

func buildTar(t *testing.T, entries []tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Typeflag: e.typ, Mode: 0o644, Linkname: e.link, Size: int64(len(e.body)), ModTime: time.Unix(1700000000, 0)}
		if e.typ == tar.TypeDir {
			h.Mode = 0o755
		}
		if e.typ != tar.TypeReg {
			h.Size = 0
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if e.typ == tar.TypeReg {
			tw.Write([]byte(e.body))
		}
	}
	tw.Close()
	return buf.Bytes()
}

// TestExtractPathTraversal: no archive entry may create or modify anything
// outside the target, whether through "..", absolute names or symlinks.
func TestExtractPathTraversal(t *testing.T) {
	cases := []struct {
		name    string
		entries []tarEntry
		wantErr bool
	}{
		{"dotdot", []tarEntry{{name: "../outside.txt", body: "x", typ: tar.TypeReg}}, true},
		{"nested dotdot", []tarEntry{{name: "a/../../outside.txt", body: "x", typ: tar.TypeReg}}, true},
		{"absolute", []tarEntry{{name: "/tmp/outside.txt", body: "x", typ: tar.TypeReg}}, true},
		{"write through symlink dir", []tarEntry{
			{name: "link", link: "..", typ: tar.TypeSymlink},
			{name: "link/outside.txt", body: "x", typ: tar.TypeReg},
		}, true},
		{"write through absolute symlink", []tarEntry{
			{name: "abs", link: "/", typ: tar.TypeSymlink},
			{name: "abs/outside.txt", body: "x", typ: tar.TypeReg},
		}, true},
		{"symlink leaf then file", []tarEntry{
			{name: "f", link: "../outside.txt", typ: tar.TypeSymlink},
			{name: "f", body: "x", typ: tar.TypeReg},
		}, true}, // without overwrite: "already exists"
		{"hardlink skipped", []tarEntry{{name: "h", link: "../outside.txt", typ: tar.TypeLink}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			target := filepath.Join(base, "target")
			os.Mkdir(target, 0o700)
			root, err := os.OpenRoot(target)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			_, err = extractTar(context.Background(), bytes.NewReader(buildTar(t, tc.entries)), root, extractOptions{})
			if (err != nil) != tc.wantErr {
				t.Fatalf("err=%v wantErr=%v", err, tc.wantErr)
			}
			if _, err := os.Lstat(filepath.Join(base, "outside.txt")); err == nil {
				t.Fatal("file created outside the target")
			}
			if _, err := os.Lstat("/outside.txt"); err == nil {
				t.Fatal("file created in /")
			}
		})
	}
}

func TestExtractOverwriteReplacesSymlinkLeaf(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "target")
	os.Mkdir(target, 0o700)
	victim := filepath.Join(target, "victim.txt")
	os.WriteFile(victim, []byte("keep"), 0o600)
	os.Symlink("victim.txt", filepath.Join(target, "f"))
	root, _ := os.OpenRoot(target)
	defer root.Close()
	data := buildTar(t, []tarEntry{{name: "f", body: "new", typ: tar.TypeReg}})
	if _, err := extractTar(context.Background(), bytes.NewReader(data), root, extractOptions{Overwrite: true}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(victim); string(b) != "keep" {
		t.Fatalf("symlink target was overwritten: %q", b)
	}
	if fi, _ := os.Lstat(filepath.Join(target, "f")); fi.Mode()&os.ModeSymlink != 0 {
		t.Fatal("leaf is still a symlink")
	}
}

func TestPrepareTarget(t *testing.T) {
	base := t.TempDir()
	rootsDir := filepath.Join(base, "restore")
	os.Mkdir(rootsDir, 0o755)
	outside := filepath.Join(base, "outside")
	os.Mkdir(outside, 0o755)
	os.Symlink(outside, filepath.Join(rootsDir, "escape"))
	os.Mkdir(filepath.Join(rootsDir, "full"), 0o755)
	os.WriteFile(filepath.Join(rootsDir, "full", "x"), nil, 0o600)
	os.Mkdir(filepath.Join(rootsDir, "empty"), 0o755)
	os.WriteFile(filepath.Join(rootsDir, "file"), nil, 0o600)
	roots := []string{rootsDir}
	cases := []struct {
		name      string
		target    string
		overwrite bool
		ok        bool
	}{
		{"new dir", filepath.Join(rootsDir, "new"), false, true},
		{"empty dir", filepath.Join(rootsDir, "empty"), false, true},
		{"non-empty", filepath.Join(rootsDir, "full"), false, false},
		{"non-empty overwrite", filepath.Join(rootsDir, "full"), true, true},
		{"is file", filepath.Join(rootsDir, "file"), true, false},
		{"symlink escape", filepath.Join(rootsDir, "escape"), true, false},
		{"below symlink escape", filepath.Join(rootsDir, "escape", "x"), false, false},
		{"missing parent", filepath.Join(rootsDir, "a", "b"), false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, _, err := prepareTarget(tc.target, roots, tc.overwrite)
			if (err == nil) != tc.ok {
				t.Fatalf("err=%v want ok=%v", err, tc.ok)
			}
			if r != nil {
				r.Close()
			}
		})
	}
	if ents, _ := os.ReadDir(outside); len(ents) != 0 {
		t.Fatal("something was created outside the roots")
	}
}

func TestSelectionPatterns(t *testing.T) {
	inc := []string{"*.conf", "data/*"}
	exc := []string{"cache", "*.tmp", "data/private"}
	cases := []struct {
		rel   string
		isDir bool
		keep  bool
	}{
		{"app.conf", false, true},
		{"sub/app.conf", false, true},
		{"app.txt", false, false},
		{"data/x.bin", false, true},
		{"data/private", true, false},
		{"data/private/x.bin", false, false},
		{"cache/a.conf", false, false},
		{"a.tmp", false, false},
		{"other", true, false},
	}
	for _, tc := range cases {
		keep, _ := selected(inc, exc, tc.rel, tc.isDir)
		if keep != tc.keep {
			t.Errorf("selected(%q) = %v, want %v", tc.rel, keep, tc.keep)
		}
	}
}

func TestWriteTarAndExtractRoundtrip(t *testing.T) {
	src := t.TempDir()
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Join(src, "a/b"), 0o755))
	must(os.MkdirAll(filepath.Join(src, "cache"), 0o755))
	must(os.WriteFile(filepath.Join(src, "a/b/c.txt"), []byte("hello"), 0o640))
	must(os.WriteFile(filepath.Join(src, "top.conf"), []byte(strings.Repeat("x", 100000)), 0o600))
	must(os.WriteFile(filepath.Join(src, "cache/skip.txt"), []byte("no"), 0o600))
	must(os.Symlink("a/b/c.txt", filepath.Join(src, "link")))
	var buf bytes.Buffer
	st, sums, err := writeTar(context.Background(), &buf, src, nil, []string{"cache"}, 100, nil)
	must(err)
	if st.Files != 2 || len(sums) != 2 {
		t.Fatalf("files=%d sums=%d", st.Files, len(sums))
	}
	if _, _, err := writeTar(context.Background(), &bytes.Buffer{}, src, nil, nil, 1, nil); err == nil {
		t.Fatal("max files not enforced")
	}
	dst := t.TempDir()
	root, _ := os.OpenRoot(dst)
	defer root.Close()
	got := map[string]FileSum{}
	_, err = extractTar(context.Background(), &buf, root, extractOptions{Sums: got})
	must(err)
	for _, s := range sums {
		if got[s.Path] != s {
			t.Fatalf("checksum mismatch for %s: %+v vs %+v", s.Path, got[s.Path], s)
		}
	}
	if l, err := os.Readlink(filepath.Join(dst, "link")); err != nil || l != "a/b/c.txt" {
		t.Fatalf("symlink not restored: %q %v", l, err)
	}
	if _, err := os.Stat(filepath.Join(dst, "cache")); err == nil {
		t.Fatal("excluded directory restored")
	}
	if fi, _ := os.Stat(filepath.Join(dst, "a/b/c.txt")); fi.Mode().Perm() != 0o640 {
		t.Fatalf("mode not restored: %v", fi.Mode())
	}
	keys := make([]string, 0, len(got))
	for k := range got {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if strings.Join(keys, ",") != "a/b/c.txt,top.conf" {
		t.Fatalf("unexpected files %v", keys)
	}
}
