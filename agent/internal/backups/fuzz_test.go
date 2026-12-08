package backups

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func FuzzCleanEntryName(f *testing.F) {
	for _, s := range []string{"a/b", "../x", "a/../../x", "/abs", `\x`, "a//b/./c/", ".", "./", "a/..", "a\x00b"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, name string) {
		c, err := cleanEntryName(name)
		if err != nil {
			return
		}
		if strings.HasPrefix(c, "/") || c == ".." || strings.HasPrefix(c, "../") || strings.Contains(c, "/../") ||
			strings.HasSuffix(c, "/..") || strings.ContainsRune(c, 0) {
			t.Fatalf("cleanEntryName(%q) = %q escapes the target", name, c)
		}
	})
}

func FuzzParseEndpoint(f *testing.F) {
	for _, s := range []string{"https://s3.example.com", "https://s3.example.com:9000/", "http://10.0.0.1:9000", "https://u:p@h", "https://h/path", "ftp://h", "https://[::1]:443"} {
		f.Add(s, true)
	}
	f.Fuzz(func(t *testing.T, raw string, allowHTTP bool) {
		u, err := ParseEndpoint(raw, allowHTTP)
		if err != nil {
			return
		}
		schemeOK := u.Scheme == "https" || (allowHTTP && u.Scheme == "http")
		if !schemeOK || u.User != nil || u.Path != "" ||
			u.RawQuery != "" || u.Fragment != "" || u.Hostname() == "" {
			t.Fatalf("ParseEndpoint(%q) accepted %#v", raw, u)
		}
	})
}

func FuzzParseSummary(f *testing.F) {
	f.Add([]byte(`{"message_type":"status"}` + "\n" + `{"message_type":"summary","snapshot_id":"abc","total_files_processed":3}` + "\n"))
	f.Fuzz(func(t *testing.T, out []byte) {
		_, _ = parseSummary(out)
	})
}

// FuzzDecrypt: arbitrary (tampered) ciphertext must be rejected with an
// error, never panic, and never yield data for a wrong key.
func FuzzDecrypt(f *testing.F) {
	key := bytes.Repeat([]byte{7}, 32)
	var buf bytes.Buffer
	ew, err := NewEncryptWriter(&buf, key)
	if err != nil {
		f.Fatal(err)
	}
	_, _ = ew.Write([]byte("hello backup"))
	_ = ew.Close()
	f.Add(buf.Bytes())
	f.Add(buf.Bytes()[:len(buf.Bytes())-1])
	f.Fuzz(func(t *testing.T, ct []byte) {
		dr, err := NewDecryptReader(bytes.NewReader(ct), key)
		if err != nil {
			return
		}
		plain, err := readAllLimited(dr, 1<<20)
		// The only ciphertexts that exist under this key encrypt "hello
		// backup" (each fuzz worker process encrypts it again with a fresh
		// nonce, so the bytes cannot be compared with buf). Anything else
		// that decrypts without error - a truncated object yielding a
		// prefix, or a forgery - means the authentication is incomplete.
		if err == nil && !bytes.Equal(plain, []byte("hello backup")) {
			t.Fatalf("modified ciphertext accepted: %q", plain)
		}
	})
}

func readAllLimited(r io.Reader, limit int) ([]byte, error) {
	var out []byte
	b := make([]byte, 4096)
	for len(out) < limit {
		n, err := r.Read(b)
		out = append(out, b[:n]...)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return out, nil
			}
			return out, err
		}
	}
	return out, nil
}

// FuzzExtractTar extracts arbitrary archives (built from fuzzed entry names
// and link targets) and checks that nothing is created next to the target.
func FuzzExtractTar(f *testing.F) {
	f.Add("a/b.txt", "", byte(tar.TypeReg), "link", "..", byte(tar.TypeSymlink), "link/x", byte(tar.TypeReg))
	f.Add("d", "", byte(tar.TypeDir), "d/l", "/", byte(tar.TypeSymlink), "d/l/outside", byte(tar.TypeReg))
	f.Add("f", "../outside", byte(tar.TypeSymlink), "f", "", byte(tar.TypeReg), "g", byte(tar.TypeLink))
	f.Fuzz(func(t *testing.T, n1, l1 string, t1 byte, n2, l2 string, t2 byte, n3 string, t3 byte) {
		base := t.TempDir()
		target := filepath.Join(base, "target")
		if err := os.Mkdir(target, 0o700); err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		for _, e := range []struct {
			name, link string
			typ        byte
		}{{n1, l1, t1}, {n2, l2, t2}, {n3, "../outside", t3}} {
			h := &tar.Header{Name: e.name, Linkname: e.link, Typeflag: e.typ, Mode: 0o4755, ModTime: time.Unix(1, 0)}
			if e.typ == tar.TypeReg {
				h.Size = 1
			}
			if tw.WriteHeader(h) != nil {
				return
			}
			if e.typ == tar.TypeReg {
				_, _ = tw.Write([]byte("x"))
			}
		}
		_ = tw.Close()
		root, err := os.OpenRoot(target)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		for _, overwrite := range []bool{false, true} {
			_, _ = extractTar(context.Background(), bytes.NewReader(buf.Bytes()), root, extractOptions{Overwrite: overwrite})
		}
		entries, err := os.ReadDir(base)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || entries[0].Name() != "target" {
			t.Fatalf("entries outside the target: %v", entries)
		}
		// No setuid/setgid bits are restored.
		_ = filepath.WalkDir(target, func(p string, d os.DirEntry, err error) error {
			if err != nil || d.Type()&os.ModeSymlink != 0 {
				return nil
			}
			if fi, err := os.Lstat(p); err == nil && fi.Mode()&(os.ModeSetuid|os.ModeSetgid) != 0 {
				t.Fatalf("%s restored with %v", p, fi.Mode())
			}
			return nil
		})
	})
}
