package accounts

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// SudoFilePrefix is the prefix of the managed drop-ins in the sudoers
// directory. User names cannot contain '.', so the file names are never
// skipped by sudo's includedir (which ignores names containing '.' or
// ending in '~').
const SudoFilePrefix = "zenitdeck-"

const sudoHeader = "# Managed by ZenitDeck. Do not edit; changes are overwritten.\n"

// RenderSudoers returns the content of the managed drop-in for user, or ""
// for SUDO_LEVEL_NONE. Parameters must have been validated.
func RenderSudoers(user string, level agentv1.SudoLevel, cmds []string) (string, error) {
	target := "ALL"
	if len(cmds) > 0 {
		target = strings.Join(cmds, ", ")
	}
	switch level {
	case agentv1.SudoLevel_SUDO_LEVEL_NONE:
		return "", nil
	case agentv1.SudoLevel_SUDO_LEVEL_FULL:
		return sudoHeader + user + " ALL=(ALL:ALL) " + target + "\n", nil
	case agentv1.SudoLevel_SUDO_LEVEL_NOPASSWD:
		return sudoHeader + user + " ALL=(ALL:ALL) NOPASSWD: " + target + "\n", nil
	}
	return "", fmt.Errorf("invalid sudo level %v", level)
}

// ParseSudoers reads back a managed drop-in. Content not written by
// RenderSudoers yields SUDO_LEVEL_UNSPECIFIED.
func ParseSudoers(user, content string) (agentv1.SudoLevel, []string) {
	if content == "" {
		return agentv1.SudoLevel_SUDO_LEVEL_NONE, nil
	}
	prefix := user + " ALL=(ALL:ALL) "
	for _, l := range strings.Split(content, "\n") {
		rest, ok := strings.CutPrefix(l, prefix)
		if !ok {
			continue
		}
		level := agentv1.SudoLevel_SUDO_LEVEL_FULL
		if r, ok := strings.CutPrefix(rest, "NOPASSWD: "); ok {
			level, rest = agentv1.SudoLevel_SUDO_LEVEL_NOPASSWD, r
		}
		if rest == "ALL" {
			return level, nil
		}
		cmds := strings.Split(rest, ", ")
		if ValidateSudoCommands(cmds) != nil {
			return agentv1.SudoLevel_SUDO_LEVEL_UNSPECIFIED, nil
		}
		return level, cmds
	}
	return agentv1.SudoLevel_SUDO_LEVEL_UNSPECIFIED, nil
}

func (m *Manager) sudoersDir() string { return m.path(m.cfg.SudoersDir) }

func (m *Manager) sudoFile(user string) string {
	return filepath.Join(m.sudoersDir(), SudoFilePrefix+user)
}

// readSudo returns the managed sudo level of user.
func (m *Manager) readSudo(user string) (agentv1.SudoLevel, []string) {
	fd, err := unix.Open(m.sudoFile(user), unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if errors.Is(err, unix.ENOENT) {
		return agentv1.SudoLevel_SUDO_LEVEL_NONE, nil
	}
	if err != nil {
		return agentv1.SudoLevel_SUDO_LEVEL_UNSPECIFIED, nil
	}
	f := os.NewFile(uintptr(fd), user)
	defer f.Close()
	buf := make([]byte, 64<<10)
	n, _ := f.Read(buf)
	return ParseSudoers(user, string(buf[:n]))
}

var lstatSudoers = func(path string) (unix.Stat_t, error) {
	var st unix.Stat_t
	err := unix.Lstat(path, &st)
	return st, err
}

// checkSudoersDir verifies that the drop-in directory is a real directory
// owned by root and not writable by others.
func (m *Manager) checkSudoersDir() error {
	statFn := m.sudoersStat
	if statFn == nil {
		statFn = lstatSudoers
	}
	st, err := statFn(m.sudoersDir())
	if err != nil {
		return fmt.Errorf("sudoers directory: %w", err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return fmt.Errorf("sudoers directory %s is not a directory", m.cfg.SudoersDir)
	}
	if st.Uid != 0 {
		return fmt.Errorf("sudoers directory %s is owned by uid %d, expected 0", m.cfg.SudoersDir, st.Uid)
	}
	if st.Mode&0o022 != 0 {
		return fmt.Errorf("sudoers directory %s is group or world writable", m.cfg.SudoersDir)
	}
	return nil
}

// installSudo writes (content != "") or removes (content == "") the managed
// drop-in. The new content is written to a temporary file in the sudoers
// directory whose name contains '.', so sudo ignores it, checked with
// "visudo -cf" and renamed into place with mode 0440.
func (m *Manager) installSudo(ctx context.Context, user, content string) error {
	if err := m.checkSudoersDir(); err != nil {
		return err
	}
	target := m.sudoFile(user)
	if content == "" {
		if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove sudo drop-in: %w", err)
		}
		return nil
	}
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return err
	}
	tmp := filepath.Join(m.sudoersDir(), "."+SudoFilePrefix+user+".tmp-"+hex.EncodeToString(rnd[:]))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|unix.O_NOFOLLOW, 0o440) //nolint:gosec // G302: sudoers drop-ins must be 0440
	if err != nil {
		return fmt.Errorf("create sudo drop-in: %w", err)
	}
	cleanup := func() { _ = os.Remove(tmp) }
	if err := f.Chmod(0o440); err != nil {
		_ = f.Close()
		cleanup()
		return err
	}
	if _, err := f.WriteString(content); err != nil {
		_ = f.Close()
		cleanup()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		cleanup()
		return err
	}
	if err := f.Close(); err != nil {
		cleanup()
		return err
	}
	if err := m.run(ctx, CmdVisudo, "-c", "-q", "-f", tmp); err != nil {
		cleanup()
		return fmt.Errorf("sudoers check: %w", err)
	}
	if err := os.Rename(tmp, target); err != nil {
		cleanup()
		return fmt.Errorf("install sudo drop-in: %w", err)
	}
	if d, err := os.Open(m.sudoersDir()); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}
