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
