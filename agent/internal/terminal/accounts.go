package terminal

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// Account is a resolved login user.
type Account struct {
	Name   string
	UID    uint32
	GID    uint32
	Groups []uint32 // supplementary groups incl. the primary group, sorted
	Home   string
	Shell  string
}

// maxAccountFileSize bounds the account databases read by the agent.
const maxAccountFileSize = 16 << 20

func readSmallFile(path string) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // path from local configuration
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Size() > maxAccountFileSize {
		return nil, fmt.Errorf("%s: not a regular file or too large", path)
	}
	// Read through the descriptor that was checked (not the path again, which
	// may have been replaced in between) and bound the read: the size can
	// grow after Stat.
	data, err := io.ReadAll(io.LimitReader(f, maxAccountFileSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxAccountFileSize {
		return nil, fmt.Errorf("%s: too large", path)
	}
	return data, nil
}

// ErrUnknownUser is returned when the login user is not in /etc/passwd.
var ErrUnknownUser = errors.New("unknown user")

// lookupPasswd finds name in a passwd(5) file.
func lookupPasswd(data []byte, name string) (Account, error) {
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 4096), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Split(line, ":")
		if len(f) != 7 || f[0] != name {
			continue
		}
		uid, err := strconv.ParseUint(f[2], 10, 32)
		if err != nil {
			return Account{}, fmt.Errorf("passwd entry of %q: invalid uid", name)
		}
		gid, err := strconv.ParseUint(f[3], 10, 32)
		if err != nil {
			return Account{}, fmt.Errorf("passwd entry of %q: invalid gid", name)
		}
		return Account{Name: name, UID: uint32(uid), GID: uint32(gid), Home: f[5], Shell: f[6]}, nil
	}
	if err := sc.Err(); err != nil {
		return Account{}, err
	}
	return Account{}, fmt.Errorf("%w %q", ErrUnknownUser, name)
}

// supplementaryGroups returns the gids of group(5) entries listing name as
// member, plus primary, sorted and deduplicated.
func supplementaryGroups(data []byte, name string, primary uint32) []uint32 {
	out := []uint32{primary}
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 4096), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Split(line, ":")
		if len(f) != 4 {
			continue
		}
		gid, err := strconv.ParseUint(f[2], 10, 32)
		if err != nil {
			continue
		}
		if slices.Contains(strings.Split(f[3], ","), name) {
			out = append(out, uint32(gid))
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// shellListed reports whether shell is a line of a shells(5) file.
func shellListed(data []byte, shell string) bool {
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") && line == shell {
			return true
		}
	}
	return false
}

// Resolve looks up the login user and the shell to run. It is used both
// during verification (ActionHandler.Validate) and again when the stream
// starts. shell is the requested shell ("" = login shell from passwd); it
// must be an absolute, clean path listed in the shells file.
func Resolve(cfg Config, user, shell string) (Account, error) {
	pw, err := readSmallFile(cfg.PasswdFile)
	if err != nil {
		return Account{}, fmt.Errorf("read passwd: %w", err)
	}
	acc, err := lookupPasswd(pw, user)
	if err != nil {
		return Account{}, err
	}
	if shell == "" {
		shell = acc.Shell
	}
	if !filepath.IsAbs(shell) || filepath.Clean(shell) != shell || !shellPathRe.MatchString(shell) {
		return Account{}, fmt.Errorf("shell %q is not a clean absolute path", shell)
	}
	shells, err := readSmallFile(cfg.ShellsFile)
	if err != nil {
		return Account{}, fmt.Errorf("read shells: %w", err)
	}
	if !shellListed(shells, shell) {
		return Account{}, fmt.Errorf("shell %q is not listed in %s", shell, cfg.ShellsFile)
	}
	acc.Shell = shell
	if !filepath.IsAbs(acc.Home) {
		acc.Home = "/"
	}
	gr, err := readSmallFile(cfg.GroupFile)
	if err != nil {
		return Account{}, fmt.Errorf("read group: %w", err)
	}
	acc.Groups = supplementaryGroups(gr, user, acc.GID)
	return acc, nil
}
