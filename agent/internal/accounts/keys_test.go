package accounts

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/crypto/ssh"
	"golang.org/x/sys/unix"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

func setKeys(user string, keys ...*agentv1.AuthorizedKey) *agentv1.SSHKeyAction {
	return &agentv1.SSHKeyAction{Op: &agentv1.SSHKeyAction_SetManagedKeys_{SetManagedKeys: &agentv1.SSHKeyAction_SetManagedKeys{User: user, Keys: keys}}}
}

func listKeys(user string) *agentv1.SSHKeyAction {
	return &agentv1.SSHKeyAction{Op: &agentv1.SSHKeyAction_ListKeys_{ListKeys: &agentv1.SSHKeyAction_ListKeys{User: user}}}
}

func statT(t *testing.T, p string) *syscall.Stat_t {
	t.Helper()
	fi, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Sys().(*syscall.Stat_t)
}

func TestSetManagedKeysCreatesFiles(t *testing.T) {
	ctx := context.Background()
	root := newTestRoot(t)
	m, _ := newTestManager(t, root, nil)
	k1, k2 := ed25519Key(t), ecdsaKey(t)

	res, err := m.DoSSHKeyAction(ctx, setKeys("alice", protoKey(k1, "k1", "no-pty"), protoKey(k2, "k2")))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.GetManaged()) != 2 || len(res.GetForeign()) != 0 || res.GetManaged()[0].GetFingerprint() != ssh.FingerprintSHA256(k1) {
		t.Fatalf("result = %v", res)
	}
	dir := filepath.Join(root, "home/alice/.ssh")
	file := filepath.Join(dir, "authorized_keys")
	ds, fs := statT(t, dir), statT(t, file)
	if ds.Mode&0o7777 != 0o700 || ds.Uid != testUID() || ds.Gid != testGID() {
		t.Fatalf(".ssh mode %o owner %d:%d", ds.Mode&0o7777, ds.Uid, ds.Gid)
	}
	if fs.Mode&0o7777 != 0o600 || fs.Uid != testUID() || fs.Gid != testGID() {
		t.Fatalf("file mode %o owner %d:%d", fs.Mode&0o7777, fs.Uid, fs.Gid)
	}
	data, _ := os.ReadFile(file)
	if !strings.HasPrefix(string(data), BeginMarker+"\n") || !strings.HasSuffix(string(data), EndMarker+"\n") ||
		!strings.Contains(string(data), "\nno-pty ssh-ed25519 ") {
		t.Fatalf("content = %q", data)
	}

	list, err := m.DoSSHKeyAction(ctx, listKeys("alice"))
	if err != nil || len(list.GetManaged()) != 2 || list.GetManaged()[0].GetComment() != "k1" {
		t.Fatalf("list = %v, %v", list, err)
	}

	// Removing all keys removes the block but keeps the (now empty) file.
	if _, err := m.DoSSHKeyAction(ctx, setKeys("alice")); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(file); len(data) != 0 {
		t.Fatalf("content after removal = %q", data)
	}
}

func TestSetManagedKeysPreservesForeignAndIsIdempotent(t *testing.T) {
	ctx := context.Background()
	root := newTestRoot(t)
	m, _ := newTestManager(t, root, nil)
	dir := filepath.Join(root, "home/alice/.ssh")
	file := filepath.Join(dir, "authorized_keys")
	foreign := ed25519Key(t)
	head := "# my own keys\r\n" + keyLine(foreign, "mine") + "   \n\n"
	tail := "command=\"/bin/backup\" " + keyLine(ed25519Key(t), "backup") // no final newline
	writeFile(t, file, head+BeginMarker+"\nstale\n"+EndMarker+"\n"+tail, 0o644)
	if err := os.Chown(dir, int(testUID()), int(testGID())); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(file, int(testUID()), int(testGID())); err != nil {
		t.Fatal(err)
	}

	k := ed25519Key(t)
	res, err := m.DoSSHKeyAction(ctx, setKeys("alice", protoKey(k, "managed")))
	if err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(file)
	want := head + BeginMarker + "\n" + blockNote + "\n" + keyLine(k, "managed") + "\n" + EndMarker + "\n" + tail
	if string(data) != want {
		t.Fatalf("content:\n got %q\nwant %q", data, want)
	}
	if len(res.GetForeign()) != 2 || res.GetForeign()[0].GetFingerprint() != ssh.FingerprintSHA256(foreign) || res.GetForeign()[0].GetComment() != "mine" {
		t.Fatalf("foreign = %v", res.GetForeign())
	}
	if fi, _ := os.Stat(file); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v", fi.Mode())
	}

	// Same keys again: no rewrite (same inode).
	ino := statT(t, file).Ino
	if _, err := m.DoSSHKeyAction(ctx, setKeys("alice", protoKey(k, "managed"))); err != nil {
		t.Fatal(err)
	}
	if statT(t, file).Ino != ino {
		t.Fatal("unchanged keys rewrote the file")
	}
	if data2, _ := os.ReadFile(file); string(data2) != want {
		t.Fatal("content changed")
	}
}

func TestKeyFileSymlinkAndLinkRefusal(t *testing.T) {
	ctx := context.Background()
	k := ed25519Key(t)
	tests := []struct {
		name  string
		setup func(t *testing.T, root string)
		list  bool // list must fail too
	}{
		{"ssh dir is symlink", func(t *testing.T, root string) {
			target := filepath.Join(root, "etc")
			if err := os.Symlink(target, filepath.Join(root, "home/alice/.ssh")); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"ssh dir is dangling symlink", func(t *testing.T, root string) {
			if err := os.Symlink(filepath.Join(root, "nowhere"), filepath.Join(root, "home/alice/.ssh")); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"key file is symlink", func(t *testing.T, root string) {
			dir := filepath.Join(root, "home/alice/.ssh")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			_ = os.Chown(dir, int(testUID()), int(testGID()))
			if err := os.Symlink(filepath.Join(root, "etc/shadow"), filepath.Join(dir, "authorized_keys")); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"key file is hard link", func(t *testing.T, root string) {
			dir := filepath.Join(root, "home/alice/.ssh")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			_ = os.Chown(dir, int(testUID()), int(testGID()))
			if err := os.Link(filepath.Join(root, "etc/shadow"), filepath.Join(dir, "authorized_keys")); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"key file is a directory", func(t *testing.T, root string) {
			if err := os.MkdirAll(filepath.Join(root, "home/alice/.ssh/authorized_keys"), 0o700); err != nil {
				t.Fatal(err)
			}
			_ = os.Chown(filepath.Join(root, "home/alice/.ssh"), int(testUID()), int(testGID()))
		}, true},
		{"ssh dir is a file", func(t *testing.T, root string) {
			writeFile(t, filepath.Join(root, "home/alice/.ssh"), "x", 0o600)
		}, true},
		{"ssh dir owned by another user", func(t *testing.T, root string) {
			if os.Getuid() != 0 {
				t.Skip("needs root to chown")
			}
			dir := filepath.Join(root, "home/alice/.ssh")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chown(dir, 4242, 4242); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"home owned by another user", func(t *testing.T, root string) {
			if os.Getuid() != 0 {
				t.Skip("needs root to chown")
			}
			if err := os.Chown(filepath.Join(root, "home/alice"), 4242, 4242); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"home is symlink", func(t *testing.T, root string) {
			if err := os.RemoveAll(filepath.Join(root, "home/alice")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(root, "etc"), filepath.Join(root, "home/alice")); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"home is dangling symlink", func(t *testing.T, root string) {
			if err := os.RemoveAll(filepath.Join(root, "home/alice")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(root, "nowhere"), filepath.Join(root, "home/alice")); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"home parent is symlink", func(t *testing.T, root string) {
			alt := filepath.Join(root, "alt")
			if err := os.MkdirAll(filepath.Join(alt, "alice"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Chown(filepath.Join(alt, "alice"), int(testUID()), int(testGID())); err != nil {
				t.Fatal(err)
			}
			if err := os.RemoveAll(filepath.Join(root, "home")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(alt, filepath.Join(root, "home")); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"home missing", func(t *testing.T, root string) {
			if err := os.RemoveAll(filepath.Join(root, "home/alice")); err != nil {
				t.Fatal(err)
			}
		}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := newTestRoot(t)
			tt.setup(t, root)
			shadowBefore, _ := os.ReadFile(filepath.Join(root, "etc/shadow"))
			m, _ := newTestManager(t, root, nil)
			if _, err := m.DoSSHKeyAction(ctx, setKeys("alice", protoKey(k, "k"))); err == nil {
				t.Fatal("set accepted")
			}
			_, err := m.DoSSHKeyAction(ctx, listKeys("alice"))
			if tt.list && err == nil {
				t.Fatal("list accepted")
			}
			if !tt.list && err != nil {
				t.Fatalf("list: %v", err)
			}
			if shadowAfter, _ := os.ReadFile(filepath.Join(root, "etc/shadow")); string(shadowAfter) != string(shadowBefore) {
				t.Fatal("link target modified")
			}
			if _, err := os.Stat(filepath.Join(root, "etc/authorized_keys")); err == nil {
				t.Fatal("file written through symlink")
			}
		})
	}
}

func TestSymlinkErrorIsTyped(t *testing.T) {
	root := newTestRoot(t)
	if err := os.Symlink(filepath.Join(root, "etc"), filepath.Join(root, "home/alice/.ssh")); err != nil {
		t.Fatal(err)
	}
	m, _ := newTestManager(t, root, nil)
	_, err := m.DoSSHKeyAction(context.Background(), setKeys("alice", protoKey(ed25519Key(t), "k")))
	if !errors.Is(err, ErrSymlink) {
		t.Fatalf("err = %v", err)
	}
}

func TestSSHKeyActionRefusals(t *testing.T) {
	k := ed25519Key(t)
	r2048, _ := rsaKeys(t)
	tests := []struct {
		name   string
		action *agentv1.SSHKeyAction
		mutate func(*Config)
	}{
		{"root", setKeys("root", protoKey(k, "k")), nil},
		{"system user without flag", setKeys("svc", protoKey(k, "k")), func(c *Config) { c.AllowSystemAccounts = true }},
		{"unknown user", setKeys("carol", protoKey(k, "k")), nil},
		{"invalid name", listKeys("../root"), nil},
		{"weak rsa", setKeys("alice", protoKey(r2048, "k")), nil},
		{"command option", setKeys("alice", protoKey(k, "k", "command=/bin/sh")), nil},
		{"too many keys", setKeys("alice", protoKey(k, "a"), protoKey(ed25519Key(t), "b")), func(c *Config) { c.MaxKeys = 1 }},
		{"empty action", &agentv1.SSHKeyAction{}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := newTestRoot(t)
			m, _ := newTestManager(t, root, tt.mutate)
			if err := m.ValidateSSHKeyAction(tt.action); err == nil {
				t.Fatal("validate accepted")
			}
			if _, err := m.DoSSHKeyAction(context.Background(), tt.action); err == nil {
				t.Fatal("execute accepted")
			}
			if _, err := os.Stat(filepath.Join(root, "home/alice/.ssh")); err == nil {
				t.Fatal(".ssh created")
			}
		})
	}
}

func TestSetEmptyKeysWithoutFileCreatesNothing(t *testing.T) {
	root := newTestRoot(t)
	m, _ := newTestManager(t, root, nil)
	if _, err := m.DoSSHKeyAction(context.Background(), setKeys("alice")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "home/alice/.ssh")); err == nil {
		t.Fatal(".ssh created for empty key list")
	}
}

func TestRestoreconOnSELinux(t *testing.T) {
	root := newTestRoot(t)
	writeFile(t, filepath.Join(root, "sys/fs/selinux/enforce"), "1", 0o644)
	m, fr := newTestManager(t, root, func(c *Config) {
		c.Distro = DistroRHEL
		c.Commands = map[string]string{CmdRestorecon: "/usr/sbin/restorecon"}
	})
	if _, err := m.DoSSHKeyAction(context.Background(), setKeys("alice", protoKey(ed25519Key(t), "k"))); err != nil {
		t.Fatal(err)
	}
	if got := fr.commands(); len(got) != 1 || got[0] != "/usr/sbin/restorecon /home/alice/.ssh /home/alice/.ssh/authorized_keys" {
		t.Fatalf("commands = %q", got)
	}
}

func TestOpenDirRejectsSymlinksAndUncleanPaths(t *testing.T) {
	base := t.TempDir()
	realDir := filepath.Join(base, "real")
	if err := os.MkdirAll(filepath.Join(realDir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(base, "link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		path    string
		symlink bool
	}{
		{"leaf symlink", linkDir, true},
		{"intermediate symlink", filepath.Join(linkDir, "sub"), true},
		{"relative path", "home/alice", false},
		{"unclean dotdot", base + "/real/../real", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fd, err := openDir(tc.path)
			if err == nil {
				_ = unix.Close(fd)
				t.Fatalf("openDir(%q) succeeded", tc.path)
			}
			if tc.symlink && !errors.Is(err, ErrSymlink) {
				t.Fatalf("openDir(%q) err = %v, want ErrSymlink", tc.path, err)
			}
		})
	}
	// Legitimate non-symlink path succeeds.
	fd, err := openDir(filepath.Join(realDir, "sub"))
	if err != nil {
		t.Fatalf("openDir real path: %v", err)
	}
	_ = unix.Close(fd)
}

func TestCheckOwnerRejectsRootForNonRoot(t *testing.T) {
	if err := checkOwner(&unix.Stat_t{Uid: 0}, 1000, "test"); err == nil {
		t.Fatal("root owner accepted for non-root target uid")
	}
	if err := checkOwner(&unix.Stat_t{Uid: 1001}, 1000, "test"); err == nil {
		t.Fatal("mismatched owner accepted")
	}
	if err := checkOwner(&unix.Stat_t{Uid: 0}, 0, "test"); err != nil {
		t.Fatalf("root owner rejected for root target uid: %v", err)
	}
	if err := checkOwner(&unix.Stat_t{Uid: 1000}, 1000, "test"); err != nil {
		t.Fatalf("matching owner rejected: %v", err)
	}
}

func TestRootOwnedSSHRejectedForNonRoot(t *testing.T) {
	ctx := context.Background()
	k := ed25519Key(t)

	t.Run("real root-owned home directory", func(t *testing.T) {
		if loc, err := openKeyLocation("/", "/etc", ".ssh", "authorized_keys", 1000, 1000); err == nil {
			loc.close()
			t.Fatal("root-owned /etc accepted as home for non-root uid")
		}
	})

	stubRootInode := func(t *testing.T, path string) {
		t.Helper()
		var target unix.Stat_t
		if err := unix.Lstat(path, &target); err != nil {
			t.Fatal(err)
		}
		orig := fstatFD
		fstatFD = func(fd int, st *unix.Stat_t) error {
			if err := orig(fd, st); err != nil {
				return err
			}
			if sameFile(*st, target) {
				st.Uid = 0
			}
			return nil
		}
		t.Cleanup(func() { fstatFD = orig })
	}

	for _, tc := range []struct {
		name      string
		targetRel string
		setupFile bool
	}{
		{"root-owned home", "home/alice", false},
		{"root-owned ssh dir", "home/alice/.ssh", true},
		{"root-owned key file", "home/alice/.ssh/authorized_keys", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := newTestRoot(t)
			file := filepath.Join(root, "home/alice/.ssh/authorized_keys")
			secret := keyLine(ed25519Key(t), "root-secret") + "\n"
			if tc.setupFile {
				writeFile(t, file, secret, 0o600)
			}
			stubRootInode(t, filepath.Join(root, tc.targetRel))
			m, _ := newTestManager(t, root, nil)
			if _, err := m.DoSSHKeyAction(ctx, listKeys("alice")); err == nil {
				t.Fatal("list accepted root-owned target for non-root user")
			}
			if _, err := m.DoSSHKeyAction(ctx, setKeys("alice", protoKey(k, "attacker"))); err == nil {
				t.Fatal("set accepted root-owned target for non-root user")
			}
			if tc.setupFile {
				got, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				if string(got) != secret {
					t.Fatalf("key file modified: got %q", got)
				}
			} else if _, err := os.Stat(filepath.Join(root, "home/alice/.ssh")); err == nil {
				t.Fatal(".ssh created in root-owned home")
			}
		})
	}
}

func TestEnsureSSHDirRejectsUnexpectedOwner(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("test simulates uid 0 mismatch as non-root")
	}
	root := newTestRoot(t)
	loc, err := openKeyLocation(root, "/home/alice", ".ssh", "authorized_keys", testUID(), testGID())
	if err != nil {
		t.Fatal(err)
	}
	defer loc.close()
	orig := fstatFD
	fstatFD = func(fd int, st *unix.Stat_t) error {
		if err := orig(fd, st); err != nil {
			return err
		}
		if st.Mode&unix.S_IFMT == unix.S_IFDIR {
			st.Uid = 0
		}
		return nil
	}
	t.Cleanup(func() { fstatFD = orig })
	if err := loc.ensureSSHDir(); err == nil {
		t.Fatal("ensureSSHDir accepted mismatched owner")
	}
	entries, err := os.ReadDir(filepath.Join(root, "home/alice"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("unexpected files left behind: %v", entries)
	}
}

type runnerFunc func(context.Context, Command) (Result, error)

func (f runnerFunc) Run(ctx context.Context, c Command) (Result, error) { return f(ctx, c) }

func TestRelabelTOCTOURefusals(t *testing.T) {
	ctx := context.Background()
	setup := func(t *testing.T) (string, *Manager, *fakeRunner, *keyLocation, unix.Stat_t) {
		t.Helper()
		root := newTestRoot(t)
		writeFile(t, filepath.Join(root, "sys/fs/selinux/enforce"), "1", 0o644)
		m, fr := newTestManager(t, root, func(c *Config) {
			c.Distro = DistroRHEL
			c.Commands = map[string]string{CmdRestorecon: "/usr/sbin/restorecon"}
		})
		loc, err := openKeyLocation(root, "/home/alice", ".ssh", "authorized_keys", testUID(), testGID())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(loc.close)
		if err := loc.ensureSSHDir(); err != nil {
			t.Fatal(err)
		}
		keyStat, err := loc.write([]byte("ssh-ed25519 AAAA test\n"))
		if err != nil {
			t.Fatal(err)
		}
		return root, m, fr, loc, keyStat
	}

	tests := []struct {
		name      string
		mutate    func(t *testing.T, root string)
		wantErrIs error
	}{
		{"ssh dir swapped with symlink", func(t *testing.T, root string) {
			dir := filepath.Join(root, "home/alice/.ssh")
			if err := os.Rename(dir, dir+".orig"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(dir+".orig", dir); err != nil {
				t.Fatal(err)
			}
		}, ErrSymlink},
		{"home swapped with symlink", func(t *testing.T, root string) {
			home := filepath.Join(root, "home/alice")
			if err := os.Rename(home, home+".orig"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(home+".orig", home); err != nil {
				t.Fatal(err)
			}
		}, ErrSymlink},
		{"key file swapped with symlink", func(t *testing.T, root string) {
			file := filepath.Join(root, "home/alice/.ssh/authorized_keys")
			if err := os.Remove(file); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(root, "etc/shadow"), file); err != nil {
				t.Fatal(err)
			}
		}, ErrSymlink},
		{"key file replaced with different inode", func(t *testing.T, root string) {
			file := filepath.Join(root, "home/alice/.ssh/authorized_keys")
			if err := os.Rename(file, file+".old"); err != nil {
				t.Fatal(err)
			}
			writeFile(t, file, "replaced\n", 0o600)
		}, nil},
		{"key file gained hard link", func(t *testing.T, root string) {
			file := filepath.Join(root, "home/alice/.ssh/authorized_keys")
			if err := os.Link(file, file+".hard"); err != nil {
				t.Fatal(err)
			}
		}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root, m, fr, loc, keyStat := setup(t)
			tt.mutate(t, root)
			err := m.relabel(ctx, "/home/alice", loc, keyStat)
			if err == nil {
				t.Fatal("relabel succeeded after mutation")
			}
			if tt.wantErrIs != nil && !errors.Is(err, tt.wantErrIs) {
				t.Fatalf("err = %v, want %v", err, tt.wantErrIs)
			}
			if got := fr.commands(); len(got) != 0 {
				t.Fatalf("restorecon ran despite TOCTOU mutation: %q", got)
			}
		})
	}

	t.Run("swapped during restorecon", func(t *testing.T) {
		root, m, _, loc, keyStat := setup(t)
		m.runner = runnerFunc(func(context.Context, Command) (Result, error) {
			file := filepath.Join(root, "home/alice/.ssh/authorized_keys")
			_ = os.Rename(file, file+".old")
			_ = os.WriteFile(file, []byte("swapped\n"), 0o600)
			return Result{}, nil
		})
		err := m.relabel(ctx, "/home/alice", loc, keyStat)
		if err == nil || !strings.Contains(err.Error(), "path changed during relabel") {
			t.Fatalf("err = %v, want path changed during relabel", err)
		}
	})
}
