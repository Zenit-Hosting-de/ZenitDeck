//go:build linux

package main

import (
	"fmt"
	"os"
	"os/user"
	"strconv"
	"syscall"
)

// prSetDumpable is PR_SET_DUMPABLE of prctl(2).
const prSetDumpable = 4

// dropPrivileges switches the whole process (all threads) from root to the
// named user and its groups, and keeps it non-dumpable: other processes of
// that user (e.g. the running panel) can neither ptrace it nor read its
// /proc/<pid>/environ or memory, which still hold what root read before the
// switch (the schema owner's database URL, docs/INSTALL.md 3.3).
func dropPrivileges(name string) error {
	u, err := user.Lookup(name)
	if err != nil {
		return err
	}
	uid, err := strconv.Atoi(u.Uid)
	if err != nil {
		return fmt.Errorf("user %s: uid %q: %w", name, u.Uid, err)
	}
	gid, err := strconv.Atoi(u.Gid)
	if err != nil {
		return fmt.Errorf("user %s: gid %q: %w", name, u.Gid, err)
	}
	if uid == 0 || gid == 0 {
		return fmt.Errorf("--run-as %s: refusing to keep root privileges", name)
	}
	groups := []int{gid}
	if ids, err := u.GroupIds(); err == nil {
		for _, s := range ids {
			if g, err := strconv.Atoi(s); err == nil && g != gid && g != 0 {
				groups = append(groups, g)
			}
		}
	}
	if err := setNonDumpable(); err != nil {
		return err
	}
	// Go applies these to all threads of the process (Go >= 1.16).
	if err := syscall.Setgroups(groups); err != nil {
		return fmt.Errorf("setgroups: %w", err)
	}
	if err := syscall.Setgid(gid); err != nil {
		return fmt.Errorf("setgid: %w", err)
	}
	if err := syscall.Setuid(uid); err != nil {
		return fmt.Errorf("setuid: %w", err)
	}
	// The uid change resets the flag to fs.suid_dumpable (1 would make the
	// process readable for the user again): set it once more.
	if err := setNonDumpable(); err != nil {
		return err
	}
	if os.Getuid() != uid || os.Geteuid() != uid || os.Getgid() != gid || os.Getegid() != gid {
		return fmt.Errorf("--run-as %s: the user switch did not take effect", name)
	}
	if syscall.Setuid(0) == nil {
		return fmt.Errorf("--run-as %s: root privileges could be regained", name)
	}
	return nil
}

func setNonDumpable() error {
	if _, _, e := syscall.RawSyscall(syscall.SYS_PRCTL, prSetDumpable, 0, 0); e != 0 {
		return fmt.Errorf("prctl(PR_SET_DUMPABLE): %w", e)
	}
	return nil
}
