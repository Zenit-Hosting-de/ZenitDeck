// Package setup implements the operator tooling of the panel that runs
// outside "serve": generating the initial configuration and key material
// ("zenitdeck-panel init"), importing signed agent releases into the
// releases directory ("releases import"), the container health probe
// ("healthcheck") and the installation preflight ("check").
//
// Nothing in this package overwrites existing files: every writer creates its
// target exclusively, so running a command twice keeps what the operator has
// already configured (docs/INSTALL.md).
package setup

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// ErrExists reports that a target file already exists and was kept.
var ErrExists = errors.New("file exists")

// Owner is the optional owner of created files and directories. A negative
// UID or GID keeps the value of the creating process. Changing ownership
// needs root; it is only attempted when a field is set.
type Owner struct {
	UID int
	GID int
}

// NoOwner keeps the ownership of the creating process.
var NoOwner = Owner{UID: -1, GID: -1}

func (o Owner) set() bool { return o.UID >= 0 || o.GID >= 0 }

// apply sets ownership and mode of path. The mode is applied explicitly
// because the umask of the caller may have narrowed it on creation.
func (o Owner) apply(path string, mode fs.FileMode) error {
	if o.set() {
		if err := os.Lchown(path, o.UID, o.GID); err != nil {
			return fmt.Errorf("chown %s: %w", path, err)
		}
	}
	if err := os.Chmod(path, mode); err != nil {
		return fmt.Errorf("chmod %s: %w", path, err)
	}
	return nil
}

// writeExclusive creates path with data and mode. It never replaces an
// existing file (ErrExists) and removes a partially written file on error.
// The content is synced before it returns, so a crash cannot leave a
// truncated key behind that a later run would keep.
func writeExclusive(path string, data []byte, mode fs.FileMode, owner Owner) (err error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode) // #nosec G304 -- operator supplied path
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("%s: %w", path, ErrExists)
		}
		return err
	}
	defer func() {
		if err != nil {
			_ = os.Remove(path)
		}
	}()
	// Restrict ownership and mode before any secret byte is written.
	if err = owner.apply(path, mode); err != nil {
		_ = f.Close()
		return err
	}
	if _, err = f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

// ensureDir creates dir (and missing parents with mode 0755) and applies
// mode and owner to dir itself when it is created. An existing directory is
// left as it is.
func ensureDir(dir string, mode fs.FileMode, owner Owner) (created bool, err error) {
	fi, err := os.Stat(dir)
	switch {
	case err == nil:
		if !fi.IsDir() {
			return false, fmt.Errorf("%s exists and is not a directory", dir)
		}
		return false, nil
	case !errors.Is(err, fs.ErrNotExist):
		return false, err
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil { // #nosec G301 -- parents such as /etc or /var/lib are world readable
		return false, err
	}
	if err := os.Mkdir(dir, mode); err != nil {
		return false, err
	}
	return true, owner.apply(dir, mode)
}

// syncDir makes a rename or create in dir durable.
func syncDir(dir string) error {
	d, err := os.Open(dir) // #nosec G304 -- directory of a path we just wrote
	if err != nil {
		return err
	}
	defer d.Close()
	if err := d.Sync(); err != nil && !errors.Is(err, os.ErrInvalid) {
		return err
	}
	return nil
}

// SecretModeProblem describes why the permissions of a secret file are
// unsafe, or returns "" when they are fine: secrets must not be readable or
// writable by "other" and not writable by the group.
func SecretModeProblem(mode fs.FileMode) string {
	perm := mode.Perm()
	switch {
	case perm&0o007 != 0:
		return fmt.Sprintf("mode %04o grants access to all users (expected 0600 or 0640)", perm)
	case perm&0o020 != 0:
		return fmt.Sprintf("mode %04o lets the group write (expected 0600 or 0640)", perm)
	}
	return ""
}
