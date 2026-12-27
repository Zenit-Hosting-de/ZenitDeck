package accounts

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"golang.org/x/crypto/ssh"
	"golang.org/x/sys/unix"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// fakeRunner records commands and returns scripted results per program
// basename.
type fakeRunner struct {
	mu      sync.Mutex
	calls   []Command
	results map[string]Result
	errs    map[string]error
}

func (f *fakeRunner) Run(_ context.Context, c Command) (Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, c)
	base := filepath.Base(c.Path)
	if err := f.errs[base]; err != nil {
		return Result{}, err
	}
	return f.results[base], nil
}

func (f *fakeRunner) commands() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.calls))
	for _, c := range f.calls {
		out = append(out, c.Path+" "+strings.Join(c.Args, " "))
	}
	return out
}

// testUID is a regular uid the tests use for "alice" (root can chown to it;
// otherwise the current uid is used so that chown works without privileges).
func testUID() uint32 {
	if uid := os.Getuid(); uid != 0 {
		return uint32(uid)
	}
	return 1000
}

func testGID() uint32 {
	if os.Getuid() != 0 {
		return uint32(os.Getgid())
	}
	return 1000
}

func writeFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

// newTestRoot creates a fake system root with account databases. Users:
// root (0), daemon (1), alice (testUID), bob (testUID+1, locked, no
// password), svc (500, system). Groups: root, sudo, shadow, alice, bob,
// devs (2000, members alice), svc (500).
func newTestRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	uid, gid := testUID(), testGID()
	writeFile(t, filepath.Join(root, "etc/passwd"), fmt.Sprintf(`root:x:0:0:root:/root:/bin/bash
daemon:x:1:1:daemon:/usr/sbin:/usr/sbin/nologin
alice:x:%d:%d:Alice A:/home/alice:/bin/bash
bob:x:%d:%d::/home/bob:/bin/bash
svc:x:500:500:Service:/var/lib/svc:/usr/sbin/nologin
`, uid, gid, uid+1, uid+1), 0o644)
	writeFile(t, filepath.Join(root, "etc/group"), fmt.Sprintf(`root:x:0:
sudo:x:27:
shadow:x:42:
alice:x:%d:
bob:x:%d:
devs:x:2000:alice
ops:x:2001:
svc:x:500:
`, gid, uid+1), 0o644)
	writeFile(t, filepath.Join(root, "etc/shadow"), `root:$6$abc:19000:0:99999:7:::
alice:$6$xyz:19000:0:99999:7:::
bob:!:19000:0:99999:7:::
svc:*:19000:0:99999:7:::
`, 0o600)
	writeFile(t, filepath.Join(root, "etc/login.defs"), "UID_MIN 1000\nUID_MAX 60000\nGID_MIN 1000\nGID_MAX 60000\n", 0o644)
	writeFile(t, filepath.Join(root, "etc/shells"), "# shells\n/bin/sh\n/bin/bash\n/usr/bin/zsh\n", 0o644)
	if err := os.MkdirAll(filepath.Join(root, "etc/sudoers.d"), 0o750); err != nil {
		t.Fatal(err)
	}
	for _, h := range []string{"home/alice", "home/bob"} {
		if err := os.MkdirAll(filepath.Join(root, h), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chown(filepath.Join(root, "home/alice"), int(uid), int(gid)); err != nil {
		t.Fatal(err)
	}
	return root
}

func newTestManager(t *testing.T, root string, mutate func(*Config)) (*Manager, *fakeRunner) {
	t.Helper()
	cfg := DefaultConfig()
	cfg.Distro = DistroDebian
	if mutate != nil {
		mutate(&cfg)
	}
	fr := &fakeRunner{results: map[string]Result{}, errs: map[string]error{}}
	m, err := New(cfg, Options{Root: root, Runner: fr})
	if err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() != 0 {
		uid := uint32(os.Geteuid())
		m.sudoersStat = func(path string) (unix.Stat_t, error) {
			st, err := lstatSudoers(path)
			if err == nil && st.Uid == uid {
				st.Uid = 0
			}
			return st, err
		}
	}
	return m, fr
}

func ed25519Key(t *testing.T) ssh.PublicKey {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pk, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return pk
}

func ecdsaKey(t *testing.T) ssh.PublicKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pk, err := ssh.NewPublicKey(&k.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return pk
}

var (
	rsaOnce sync.Once
	rsa2048 ssh.PublicKey
	rsa3072 ssh.PublicKey
)

func rsaKeys(t *testing.T) (ssh.PublicKey, ssh.PublicKey) {
	t.Helper()
	rsaOnce.Do(func() {
		for _, bits := range []int{2048, 3072} {
			k, err := rsa.GenerateKey(rand.Reader, bits)
			if err != nil {
				panic(err)
			}
			pk, err := ssh.NewPublicKey(&k.PublicKey)
			if err != nil {
				panic(err)
			}
			if bits == 2048 {
				rsa2048 = pk
			} else {
				rsa3072 = pk
			}
		}
	})
	return rsa2048, rsa3072
}

func protoKey(pk ssh.PublicKey, comment string, opts ...string) *agentv1.AuthorizedKey {
	return &agentv1.AuthorizedKey{Type: pk.Type(), Key: base64.StdEncoding.EncodeToString(pk.Marshal()), Comment: comment, Options: opts}
}

func keyLine(pk ssh.PublicKey, comment string) string {
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pk))) + " " + comment
}
