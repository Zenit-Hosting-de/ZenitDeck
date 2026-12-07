package accounts

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

// ErrSymlink is returned when ~/.ssh or the key file is a symbolic link.
var ErrSymlink = errors.New("refusing to follow a symbolic link")

// The key file lives in a directory the user controls. All access below the
// home directory therefore goes through directory file descriptors with
// O_NOFOLLOW (openat-style), and ownership and mode are set on the open
// descriptors, so that the user cannot redirect the root-privileged agent
// to another file by swapping path components (TOCTOU).

func openDir(path string) (int, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return fd, nil
}

// openAtNoFollow opens name below dirfd without following a symlink and
// reports a symlink as ErrSymlink.
func openAtNoFollow(dirfd int, name string, flags int, mode uint32) (int, error) {
	fd, err := unix.Openat(dirfd, name, flags|unix.O_NOFOLLOW|unix.O_CLOEXEC, mode)
	if err == nil {
		return fd, nil
	}
	if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ENXIO) {
		var st unix.Stat_t
		if unix.Fstatat(dirfd, name, &st, unix.AT_SYMLINK_NOFOLLOW) == nil && st.Mode&unix.S_IFMT == unix.S_IFLNK {
			return -1, fmt.Errorf("%s: %w", name, ErrSymlink)
		}
	}
	return -1, &os.PathError{Op: "open", Path: name, Err: err}
}

func checkOwner(st *unix.Stat_t, uid uint32, what string) error {
	if st.Uid != uid && st.Uid != 0 {
		return fmt.Errorf("%s is owned by uid %d, expected %d or root", what, st.Uid, uid)
	}
	return nil
}

// keyLocation holds open descriptors for home and ~/.ssh.
type keyLocation struct {
	homeFD int
	sshFD  int // -1 if ~/.ssh does not exist
	sshDir string
	file   string
	uid    uint32
	gid    uint32
}

func (l *keyLocation) close() {
	if l.sshFD >= 0 {
		_ = unix.Close(l.sshFD)
	}
	if l.homeFD >= 0 {
		_ = unix.Close(l.homeFD)
	}
}

// openKeyLocation opens the home directory (which must exist and belong to
// uid or root) and, if present, ~/.ssh (never through a symlink).
func openKeyLocation(home, sshDir, file string, uid, gid uint32) (*keyLocation, error) {
	homeFD, err := openDir(home)
	if err != nil {
		return nil, err
	}
	l := &keyLocation{homeFD: homeFD, sshFD: -1, sshDir: sshDir, file: file, uid: uid, gid: gid}
	var st unix.Stat_t
	if err := unix.Fstat(homeFD, &st); err != nil {
		l.close()
		return nil, err
	}
	if err := checkOwner(&st, uid, "home directory "+home); err != nil {
		l.close()
		return nil, err
	}
	fd, err := openAtNoFollow(homeFD, sshDir, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	switch {
	case err == nil:
		l.sshFD = fd
	case errors.Is(err, unix.ENOENT):
	default:
		l.close()
		return nil, err
	}
	if l.sshFD >= 0 {
		if err := unix.Fstat(l.sshFD, &st); err != nil {
			l.close()
			return nil, err
		}
		if err := checkOwner(&st, uid, sshDir); err != nil {
			l.close()
			return nil, err
		}
	}
	return l, nil
}

// ensureSSHDir creates ~/.ssh if missing and sets owner and mode 0700 on the
// open descriptor.
func (l *keyLocation) ensureSSHDir() error {
	if l.sshFD < 0 {
		if err := unix.Mkdirat(l.homeFD, l.sshDir, 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
			return &os.PathError{Op: "mkdir", Path: l.sshDir, Err: err}
		}
		fd, err := openAtNoFollow(l.homeFD, l.sshDir, unix.O_RDONLY|unix.O_DIRECTORY, 0)
		if err != nil {
			return err
		}
		l.sshFD = fd
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil {
			return err
		}
		if err := checkOwner(&st, l.uid, l.sshDir); err != nil {
			return err
		}
	}
	if err := unix.Fchown(l.sshFD, int(l.uid), int(l.gid)); err != nil {
		return fmt.Errorf("chown %s: %w", l.sshDir, err)
	}
	if err := unix.Fchmod(l.sshFD, 0o700); err != nil {
		return fmt.Errorf("chmod %s: %w", l.sshDir, err)
	}
	return nil
}

// read returns the content of the key file; exists is false if it is missing.
// The file must be a regular file with a single link, owned by the user or
// root (a hard link to e.g. /etc/shadow is refused) and not larger than limit.
func (l *keyLocation) read(limit int) (data []byte, exists bool, err error) {
	if l.sshFD < 0 {
		return nil, false, nil
	}
	fd, err := openAtNoFollow(l.sshFD, l.file, unix.O_RDONLY|unix.O_NONBLOCK, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	f := os.NewFile(uintptr(fd), l.file)
	defer f.Close()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return nil, false, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return nil, false, fmt.Errorf("%s is not a regular file", l.file)
	}
	if st.Nlink != 1 {
		return nil, false, fmt.Errorf("%s has %d hard links", l.file, st.Nlink)
	}
	if err := checkOwner(&st, l.uid, l.file); err != nil {
		return nil, false, err
	}
	data, err = io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil {
		return nil, false, err
	}
	if len(data) > limit {
		return nil, false, fmt.Errorf("%s is larger than %d bytes", l.file, limit)
	}
	return data, true, nil
}

// write replaces the key file atomically: a new temporary file (O_EXCL,
// O_NOFOLLOW) in ~/.ssh gets the content, owner and mode 0600 through its
// descriptor, is synced and renamed over the key file. An existing key file
// that is a symlink is refused.
func (l *keyLocation) write(data []byte) error {
	var st unix.Stat_t
	if err := unix.Fstatat(l.sshFD, l.file, &st, unix.AT_SYMLINK_NOFOLLOW); err == nil {
		if st.Mode&unix.S_IFMT == unix.S_IFLNK {
			return fmt.Errorf("%s: %w", l.file, ErrSymlink)
		}
		if st.Mode&unix.S_IFMT != unix.S_IFREG {
			return fmt.Errorf("%s is not a regular file", l.file)
		}
	} else if !errors.Is(err, unix.ENOENT) {
		return err
	}
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return err
	}
	tmp := "." + l.file + ".zenitdeck-" + hex.EncodeToString(rnd[:])
	fd, err := openAtNoFollow(l.sshFD, tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), tmp)
	fail := func(err error) error {
		_ = f.Close()
		_ = unix.Unlinkat(l.sshFD, tmp, 0)
		return err
	}
	if err := unix.Fchown(fd, int(l.uid), int(l.gid)); err != nil {
		return fail(fmt.Errorf("chown key file: %w", err))
	}
	if err := unix.Fchmod(fd, 0o600); err != nil {
		return fail(fmt.Errorf("chmod key file: %w", err))
	}
	if _, err := f.Write(data); err != nil {
		return fail(err)
	}
	if err := f.Sync(); err != nil {
		return fail(err)
	}
	if err := f.Close(); err != nil {
		_ = unix.Unlinkat(l.sshFD, tmp, 0)
		return err
	}
	if err := unix.Renameat(l.sshFD, tmp, l.sshFD, l.file); err != nil {
		_ = unix.Unlinkat(l.sshFD, tmp, 0)
		return fmt.Errorf("rename key file: %w", err)
	}
	_ = unix.Fsync(l.sshFD)
	return nil
}
