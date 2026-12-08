package terminal

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// FuzzAccountFiles feeds arbitrary passwd, group and shells content to the
// lookups used to pick the uid, gid, groups and shell of a terminal.
func FuzzAccountFiles(f *testing.F) {
	f.Add([]byte("root:x:0:0:root:/root:/bin/bash\nalice:x:1000:1000::/home/alice:/bin/sh\n"),
		[]byte("root:x:0:\nwheel:x:10:alice,bob\nusers:x:100:alice\n"), []byte("/bin/sh\n# x\n/bin/bash\n"), "alice", "/bin/sh")
	f.Add([]byte("alice:x:abc:1::/:/bin/sh\nalice:x:5:5::/:/bin/sh\n"), []byte("g:x:1:alice,\n"), []byte(" /bin/sh \n"), "alice", "/bin/sh")
	f.Add([]byte("#alice:x:0:0::/:/bin/sh\n"), []byte(""), []byte(""), "#alice", "")
	f.Fuzz(func(t *testing.T, passwd, group, shells []byte, name, shell string) {
		acc, err := lookupPasswd(passwd, name)
		if err == nil {
			if acc.Name != name || strings.Contains(acc.Shell, ":") || strings.Contains(acc.Home, ":") {
				t.Fatalf("inconsistent account %+v for %q", acc, name)
			}
		}
		gids := supplementaryGroups(group, name, 42)
		if !slices.IsSorted(gids) || !slices.Contains(gids, 42) || len(slices.Compact(slices.Clone(gids))) != len(gids) {
			t.Fatalf("groups %v not sorted, unique and with primary", gids)
		}
		if shellListed(shells, shell) {
			if shell == "" || strings.TrimSpace(shell) != shell || strings.HasPrefix(shell, "#") || strings.Contains(shell, "\n") {
				t.Fatalf("shell %q accepted", shell)
			}
		}
	})
}

// TestReadSmallFileBounded checks that readSmallFile rejects special and
// oversized files.
func TestReadSmallFileBounded(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "passwd")
	if err := os.WriteFile(p, []byte("root:x:0:0::/root:/bin/sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if b, err := readSmallFile(p); err != nil || string(b) != "root:x:0:0::/root:/bin/sh\n" {
		t.Fatalf("read: %q %v", b, err)
	}
	if err := os.Truncate(p, maxAccountFileSize+1); err != nil {
		t.Fatal(err)
	}
	if _, err := readSmallFile(p); err == nil {
		t.Fatal("oversized file accepted")
	}
	if _, err := readSmallFile(dir); err == nil {
		t.Fatal("directory accepted")
	}
	if _, err := readSmallFile("/dev/zero"); err == nil {
		t.Fatal("device accepted")
	}
}
