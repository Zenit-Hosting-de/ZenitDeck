package setup

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"syscall"
)

// maxEnvFileSize bounds the root-only environment files read by
// ReadRootOnlyEnv (a few lines in practice).
const maxEnvFileSize = 64 << 10

// migrationEnvKey is the variable with the schema owner's database URL
// (dbconn.MigrationEnv).
const migrationEnvKey = "ZENITDECK_MIGRATION_DATABASE_URL" // #nosec G101 -- name of an environment variable

// rootOnlyOwner is the uid a root-only environment file must belong to
// (tests use their own uid).
var rootOnlyOwner uint32

// ReadRootOnlyEnv returns the value of key from an EnvironmentFile that only
// root may read, e.g. migrate.env with the schema owner's password
// (docs/INSTALL.md 3.3). The file must be a regular file owned by uid 0 that
// grants nothing to group or others: a file the panel user can read would
// already have leaked the credential, so it is refused rather than used.
// The syntax is the subset of systemd's EnvironmentFile that
// install-panel.sh and "zenitdeck-panel init" write: KEY=VALUE lines, # and
// ; comments, optional matching quotes around the whole value; the last
// assignment wins. A missing key is an error.
func ReadRootOnlyEnv(path, key string) (string, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return "", fmt.Errorf("%s is a symlink (refusing to follow)", path)
		}
		return "", err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", path)
	}
	if fi.Mode()&(fs.ModeSetuid|fs.ModeSetgid) != 0 {
		return "", fmt.Errorf("%s sets setuid/setgid bit; it must be 0600 root:root (chmod 0600 %s)", path, path)
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		return "", fmt.Errorf("%s has mode %04o; it holds a database password and must be 0600 root:root (chmod 0600 %s)", path, perm, path)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Uid != rootOnlyOwner {
		return "", fmt.Errorf("%s is owned by uid %d; it must be owned by root (chown root:root %s)", path, st.Uid, path)
	}
	b, err := io.ReadAll(io.LimitReader(f, maxEnvFileSize+1))
	defer clear(b)
	if err != nil {
		return "", err
	}
	if len(b) > maxEnvFileSize {
		return "", fmt.Errorf("%s is larger than %d bytes", path, maxEnvFileSize)
	}
	v, ok := parseEnvValue(b, key)
	if !ok {
		return "", fmt.Errorf("%s does not set %s", path, key)
	}
	return v, nil
}

// parseEnvValue returns the last assignment of key in an environment file.
func parseEnvValue(b []byte, key string) (string, bool) {
	var (
		val   string
		found bool
	)
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 0, 4096), maxEnvFileSize+1)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(k) != key {
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		}
		val, found = v, true
	}
	if sc.Err() != nil {
		return "", false
	}
	return val, found && val != ""
}
