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
	"syscall"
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

// applyFile sets ownership and mode on an already-open file descriptor so
// symlink/rename races cannot redirect chown or chmod to another path.
func (o Owner) applyFile(f *os.File, path string, mode fs.FileMode) error {
	if o.set() {
		if err := f.Chown(o.UID, o.GID); err != nil {
			return fmt.Errorf("chown %s: %w", path, err)
		}
	}
	if err := f.Chmod(mode); err != nil {
		return fmt.Errorf("chmod %s: %w", path, err)
	}
	return nil
}

// writeExclusive creates path atomically with data and mode. It never replaces
// an existing file (ErrExists), refuses symlinks and non-regular targets, and
// removes its temporary file on error. The content and metadata are synced
// before publishing, so a crash cannot leave a truncated key behind that a
// later run would keep.
func writeExclusive(path string, data []byte, mode fs.FileMode, owner Owner) (err error) {
	if fi, lerr := os.Lstat(path); lerr == nil {
		if fi.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("%s is a symlink (refusing to use)", path)
		}
		if !fi.Mode().IsRegular() {
			return fmt.Errorf("%s exists and is not a regular file", path)
		}
		return fmt.Errorf("%s: %w", path, ErrExists)
	} else if !errors.Is(lerr, fs.ErrNotExist) {
		return lerr
	}

	dir := filepath.Dir(path)
	// os.CreateTemp uses O_CREATE|O_EXCL with mode 0600, so secret bytes are
	// never readable by group or others while being written.
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*") // #nosec G304 -- operator supplied path
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() {
		if tmp != "" {
			_ = os.Remove(tmp)
		}
	}()

	if _, err = f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err = owner.applyFile(f, tmp, mode); err != nil {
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

	// os.Link atomically publishes the file without overwriting an existing
	// entry or following a symlink at path.
	if err = os.Link(tmp, path); err != nil {
		if errors.Is(err, fs.ErrExist) {
			if fi, lerr := os.Lstat(path); lerr == nil {
				if fi.Mode()&fs.ModeSymlink != 0 {
					return fmt.Errorf("%s is a symlink (refusing to use)", path)
				}
				if !fi.Mode().IsRegular() {
					return fmt.Errorf("%s exists and is not a regular file", path)
				}
			}
			return fmt.Errorf("%s: %w", path, ErrExists)
		}
		return err
	}
	if err = os.Remove(tmp); err != nil {
		return err
	}
	tmp = ""
	return syncDir(dir)
}

// ensureDir creates dir (and missing parents with mode 0755) and applies
// mode and owner to dir itself when it is created. An existing directory is
// left as it is; symlinks and non-directories are refused.
func ensureDir(dir string, mode fs.FileMode, owner Owner) (created bool, err error) {
	fi, err := os.Lstat(dir)
	switch {
	case err == nil:
		if fi.Mode()&fs.ModeSymlink != 0 {
			return false, fmt.Errorf("%s is a symlink (refusing to use)", dir)
		}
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
	if err := os.Mkdir(dir, 0o700); err != nil {
		if errors.Is(err, fs.ErrExist) {
			fi, lerr := os.Lstat(dir)
			if lerr != nil {
				return false, lerr
			}
			if fi.Mode()&fs.ModeSymlink != 0 {
				return false, fmt.Errorf("%s is a symlink (refusing to use)", dir)
			}
			if !fi.IsDir() {
				return false, fmt.Errorf("%s exists and is not a directory", dir)
			}
			return false, nil
		}
		return false, err
	}
	d, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0) // #nosec G304 -- directory we just created
	if err != nil {
		_ = os.Remove(dir)
		return false, err
	}
	if err := owner.applyFile(d, dir, mode); err != nil {
		_ = d.Close()
		_ = os.Remove(dir)
		return false, err
	}
	if err := d.Sync(); err != nil && !errors.Is(err, os.ErrInvalid) {
		_ = d.Close()
		_ = os.Remove(dir)
		return false, err
	}
	if err := d.Close(); err != nil {
		_ = os.Remove(dir)
		return false, err
	}
	return true, syncDir(filepath.Dir(dir))
}

// syncDir makes a rename or create in dir durable.
func syncDir(dir string) error {
	d, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0) // #nosec G304 -- directory of a path we just wrote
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
// unsafe, or returns "" when they are fine: secrets must be regular files
// that are not readable or writable by "other" and not writable by the group.
func SecretModeProblem(mode fs.FileMode) string {
	perm := mode.Perm()
	switch {
	case mode&fs.ModeSymlink != 0:
		return "is a symlink (refusing to follow)"
	case !mode.IsRegular():
		return "is not a regular file"
	case mode&(fs.ModeSetuid|fs.ModeSetgid) != 0:
		return fmt.Sprintf("mode %04o sets setuid/setgid bit (expected 0600 or 0640)", perm)
	case perm&0o007 != 0:
		return fmt.Sprintf("mode %04o grants access to all users (expected 0600 or 0640)", perm)
	case perm&0o020 != 0:
		return fmt.Sprintf("mode %04o lets the group write (expected 0600 or 0640)", perm)
	}
	return ""
}
