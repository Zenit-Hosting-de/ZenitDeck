//go:build linux

package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/dbconn"
)

// prGetDumpable is PR_GET_DUMPABLE of prctl(2).
const prGetDumpable = 3

// TestSwitchUserHelper runs in a child process of TestSwitchUser (it drops
// the privileges of the whole process).
func TestSwitchUserHelper(t *testing.T) {
	path := os.Getenv("ZD_TEST_SWITCH_USER_FILE")
	if path == "" {
		t.Skip("helper of TestSwitchUser")
	}
	// No t.TempDir: its cleanup would run without root.
	e, _, _ := newTestEnv("/nonexistent/panel.json", map[string]string{})
	if err := e.switchUser("nobody", path); err != nil {
		t.Fatalf("switchUser: %v", err)
	}
	if got := e.getenv(dbconn.MigrationEnv); got != "postgres://owner:s3cret@db/zenitdeck" {
		t.Fatalf("migration url %q", got)
	}
	if os.Getenv(dbconn.MigrationEnv) != "" {
		t.Fatal("the migration URL is in the process environment")
	}
	if os.Getuid() == 0 || os.Geteuid() == 0 || os.Getgid() == 0 {
		t.Fatalf("still root: uid %d euid %d gid %d", os.Getuid(), os.Geteuid(), os.Getgid())
	}
	if _, err := os.ReadFile(path); err == nil {
		t.Fatal("migrate.env still readable after the switch")
	}
	if d, _, e := syscall.RawSyscall(syscall.SYS_PRCTL, prGetDumpable, 0, 0); e != 0 || d != 0 {
		t.Fatalf("dumpable %d (%v): other processes of the user could read /proc/<pid>/environ and mem", d, e)
	}
	if syscall.Setuid(0) == nil {
		t.Fatal("regained root")
	}
}

func TestSwitchUser(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil { // #nosec G302 -- the child as nobody must stat inside
		t.Fatal(err)
	}
	path := filepath.Join(dir, "migrate.env")
	if err := os.WriteFile(path, []byte("# x\n"+dbconn.MigrationEnv+"=postgres://owner:s3cret@db/zenitdeck\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	child := func(t *testing.T) (string, error) {
		t.Helper()
		cmd := exec.Command(os.Args[0], "-test.run=^TestSwitchUserHelper$", "-test.v", "-test.count=1") // #nosec G204 -- the test binary itself
		cmd.Env = append(os.Environ(), "ZD_TEST_SWITCH_USER_FILE="+path)
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		err := cmd.Run()
		return out.String(), err
	}
	if out, err := child(t); err != nil || !strings.Contains(out, "--- PASS: TestSwitchUserHelper") {
		t.Fatalf("child: %v\n%s", err, out)
	}
	// A group readable file is refused before anything is switched.
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	if out, err := child(t); err == nil || !strings.Contains(out, "must be 0600") {
		t.Fatalf("group readable migrate.env accepted: %v\n%s", err, out)
	}
}

func TestSwitchUserErrors(t *testing.T) {
	e, _, _ := newTestEnv(filepath.Join(t.TempDir(), "panel.json"), map[string]string{})
	if err := e.switchUser("", "/nonexistent"); err != nil {
		t.Fatalf("without --run-as: %v", err)
	}
	if os.Geteuid() != 0 {
		if err := e.switchUser("nobody", ""); err == nil || !strings.Contains(err.Error(), "needs root") {
			t.Fatalf("non-root --run-as: %v", err)
		}
	}
	if code := run(t.Context(), []string{"--config", filepath.Join(t.TempDir(), "x.json"), "migrate", "--migration-env-file", "/x"},
		os.Stdin, &bytes.Buffer{}, &bytes.Buffer{}, func(string) string { return "" }); code != 2 {
		t.Fatalf("--migration-env-file without --run-as: exit %d", code)
	}
}
