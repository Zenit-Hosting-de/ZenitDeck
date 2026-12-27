package accounts

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// ErrSymlink is returned when home, ~/.ssh or the key file is a symbolic link.
var ErrSymlink = errors.New("refusing to follow a symbolic link")

// fstatFD is replaced in unit tests to simulate root-owned descriptors without
// requiring root privileges.
var fstatFD = unix.Fstat

// The key file lives in a directory the user controls. All access below the
// home directory therefore goes through directory file descriptors with
// O_NOFOLLOW (openat-style), and ownership and mode are set on the open
// descriptors, so that the user cannot redirect the root-privileged agent
// to another file by swapping path components (TOCTOU).

// openDirAt walks the slash-separated components of rel below baseFD using
// openat with O_DIRECTORY|O_NOFOLLOW so that no intermediate or final symlink
// is followed. baseFD is never closed by openDirAt.
func openDirAt(baseFD int, rel, displayPath string) (int, error) {
	if rel == "" {
		fd, err := unix.FcntlInt(uintptr(baseFD), unix.F_DUPFD_CLOEXEC, 0)
		if err != nil {
			return -1, &os.PathError{Op: "open", Path: displayPath, Err: err}
		}
		return fd, nil
	}
	cur := baseFD
	closeCur := false
	for _, part := range strings.Split(rel, "/") {
		if part == "" || part == "." || part == ".." {
			if closeCur {
				_ = unix.Close(cur)
			}
			return -1, &os.PathError{Op: "open", Path: displayPath, Err: unix.EINVAL}
		}
		next, err := openAtNoFollow(cur, part, unix.O_RDONLY|unix.O_DIRECTORY, 0)
		if closeCur {
			_ = unix.Close(cur)
		}
		if err != nil {
			if errors.Is(err, ErrSymlink) {
				return -1, fmt.Errorf("%s: %w", displayPath, err)
			}
			var pe *os.PathError
			if errors.As(err, &pe) {
				return -1, &os.PathError{Op: "open", Path: displayPath, Err: pe.Err}
			}
			return -1, err
		}
		cur = next
		closeCur = true
	}
	return cur, nil
}

// openDir opens an absolute, clean directory path component-by-component with
// O_DIRECTORY|O_NOFOLLOW so that no symlink in any component is followed.
func openDir(path string) (int, error) {
	if !absClean(path) {
		return -1, &os.PathError{Op: "open", Path: path, Err: unix.EINVAL}
	}
	rootFD, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, &os.PathError{Op: "open", Path: "/", Err: err}
	}
	if path == "/" {
		return rootFD, nil
	}
	fd, err := openDirAt(rootFD, strings.TrimPrefix(path, "/"), path)
	_ = unix.Close(rootFD)
	return fd, err
}

// openHomeDir opens home relative to root without following any symlink in
// home's path components. When root is "/", every component from "/" is walked
// with O_DIRECTORY|O_NOFOLLOW.
func openHomeDir(root, home string) (int, error) {
	if !absClean(home) {
		return -1, &os.PathError{Op: "open", Path: home, Err: unix.EINVAL}
	}
	if root == "" {
		root = "/"
	} else {
		root = filepath.Clean(root)
	}
	if root == "/" {
		return openDir(home)
	}
	rootFD, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, &os.PathError{Op: "open", Path: root, Err: err}
	}
	fd, err := openDirAt(rootFD, strings.TrimPrefix(home, "/"), filepath.Join(root, home))
	_ = unix.Close(rootFD)
	return fd, err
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
	if st.Uid != uid {
		return fmt.Errorf("%s is owned by uid %d, expected %d", what, st.Uid, uid)
	}
	return nil
}

func sameFile(a, b unix.Stat_t) bool {
	return a.Dev == b.Dev && a.Ino == b.Ino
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
// uid, never through a symlink) and, if present, ~/.ssh (owned by uid, never
// through a symlink).
func openKeyLocation(root, home, sshDir, file string, uid, gid uint32) (*keyLocation, error) {
	homeFD, err := openHomeDir(root, home)
	if err != nil {
		return nil, err
	}
	l := &keyLocation{homeFD: homeFD, sshFD: -1, sshDir: sshDir, file: file, uid: uid, gid: gid}
	var st unix.Stat_t
	if err := fstatFD(homeFD, &st); err != nil {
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
		if err := fstatFD(l.sshFD, &st); err != nil {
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
// open descriptor. A missing directory is created under a random temporary
// name, chowned and chmodded via its descriptor, and moved into place with
// RENAME_NOREPLACE so a pre-existing or root-owned directory is never chowned.
func (l *keyLocation) ensureSSHDir() error {
	if l.sshFD < 0 {
		var rnd [8]byte
		if _, err := rand.Read(rnd[:]); err != nil {
			return err
		}
		tmp := "." + l.sshDir + ".zenitdeck-" + hex.EncodeToString(rnd[:])
		if err := unix.Mkdirat(l.homeFD, tmp, 0o700); err != nil {
			return &os.PathError{Op: "mkdir", Path: l.sshDir, Err: err}
		}
		fd, err := openAtNoFollow(l.homeFD, tmp, unix.O_RDONLY|unix.O_DIRECTORY, 0)
		if err != nil {
			_ = unix.Unlinkat(l.homeFD, tmp, unix.AT_REMOVEDIR)
			return err
		}
		failTmp := func(err error) error {
			_ = unix.Close(fd)
			_ = unix.Unlinkat(l.homeFD, tmp, unix.AT_REMOVEDIR)
			return err
		}
		var st unix.Stat_t
		if err := fstatFD(fd, &st); err != nil {
			return failTmp(err)
		}
		if st.Uid != uint32(os.Geteuid()) {
			return failTmp(fmt.Errorf("%s temporary directory is owned by uid %d, expected %d", l.sshDir, st.Uid, os.Geteuid()))
		}
		if err := unix.Fchown(fd, int(l.uid), int(l.gid)); err != nil {
			return failTmp(fmt.Errorf("chown %s: %w", l.sshDir, err))
		}
		if err := unix.Fchmod(fd, 0o700); err != nil {
			return failTmp(fmt.Errorf("chmod %s: %w", l.sshDir, err))
		}
		if err := unix.Renameat2(l.homeFD, tmp, l.homeFD, l.sshDir, unix.RENAME_NOREPLACE); err != nil {
			_ = failTmp(err)
			if !errors.Is(err, unix.EEXIST) {
				return fmt.Errorf("rename %s: %w", l.sshDir, err)
			}
			fd, err = openAtNoFollow(l.homeFD, l.sshDir, unix.O_RDONLY|unix.O_DIRECTORY, 0)
			if err != nil {
				return err
			}
			if err := fstatFD(fd, &st); err != nil {
				_ = unix.Close(fd)
				return err
			}
			if err := checkOwner(&st, l.uid, l.sshDir); err != nil {
				_ = unix.Close(fd)
				return err
			}
			l.sshFD = fd
		} else {
			l.sshFD = fd
			_ = unix.Fsync(l.homeFD)
			return nil
		}
	}
	var st unix.Stat_t
	if err := fstatFD(l.sshFD, &st); err != nil {
		return err
	}
	if err := checkOwner(&st, l.uid, l.sshDir); err != nil {
		return err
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
// The file must be a regular file with a single link, owned by the user
// (a hard link to e.g. /etc/shadow is refused) and not larger than limit.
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
	if err := fstatFD(fd, &st); err != nil {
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
// that is a symlink, hard link, non-regular file or owned by another user is
// refused. It returns the stat of the written file for post-write verification.
func (l *keyLocation) write(data []byte) (unix.Stat_t, error) {
	var st unix.Stat_t
	if err := unix.Fstatat(l.sshFD, l.file, &st, unix.AT_SYMLINK_NOFOLLOW); err == nil {
		if st.Mode&unix.S_IFMT == unix.S_IFLNK {
			return unix.Stat_t{}, fmt.Errorf("%s: %w", l.file, ErrSymlink)
		}
		if st.Mode&unix.S_IFMT != unix.S_IFREG {
			return unix.Stat_t{}, fmt.Errorf("%s is not a regular file", l.file)
		}
		if st.Nlink != 1 {
			return unix.Stat_t{}, fmt.Errorf("%s has %d hard links", l.file, st.Nlink)
		}
		if err := checkOwner(&st, l.uid, l.file); err != nil {
			return unix.Stat_t{}, err
		}
	} else if !errors.Is(err, unix.ENOENT) {
		return unix.Stat_t{}, err
	}
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return unix.Stat_t{}, err
	}
	tmp := "." + l.file + ".zenitdeck-" + hex.EncodeToString(rnd[:])
	fd, err := openAtNoFollow(l.sshFD, tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, 0o600)
	if err != nil {
		return unix.Stat_t{}, err
	}
	f := os.NewFile(uintptr(fd), tmp)
	fail := func(err error) (unix.Stat_t, error) {
		_ = f.Close()
		_ = unix.Unlinkat(l.sshFD, tmp, 0)
		return unix.Stat_t{}, err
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
	var written unix.Stat_t
	if err := fstatFD(fd, &written); err != nil {
		return fail(err)
	}
	if err := f.Close(); err != nil {
		_ = unix.Unlinkat(l.sshFD, tmp, 0)
		return unix.Stat_t{}, err
	}
	if err := unix.Renameat(l.sshFD, tmp, l.sshFD, l.file); err != nil {
		_ = unix.Unlinkat(l.sshFD, tmp, 0)
		return unix.Stat_t{}, fmt.Errorf("rename key file: %w", err)
	}
	_ = unix.Fsync(l.sshFD)
	return written, nil
}

// verifyPath re-opens home, ~/.ssh and the key file from root without
// following symlinks and verifies their ownership and (dev, ino) match the
// open descriptors and written key file.
func (l *keyLocation) verifyPath(root, home string, keyStat unix.Stat_t) error {
	if l.homeFD < 0 || l.sshFD < 0 {
		return errors.New("key location is not open")
	}
	var wantHome, wantSSH unix.Stat_t
	if err := fstatFD(l.homeFD, &wantHome); err != nil {
		return err
	}
	if err := fstatFD(l.sshFD, &wantSSH); err != nil {
		return err
	}
	homeFD, err := openHomeDir(root, home)
	if err != nil {
		return err
	}
	defer unix.Close(homeFD)
	var gotHome unix.Stat_t
	if err := fstatFD(homeFD, &gotHome); err != nil {
		return err
	}
	if !sameFile(gotHome, wantHome) {
		return fmt.Errorf("home directory %s changed", home)
	}
	if err := checkOwner(&gotHome, l.uid, "home directory "+home); err != nil {
		return err
	}
	sshFD, err := openAtNoFollow(homeFD, l.sshDir, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return err
	}
	defer unix.Close(sshFD)
	var gotSSH unix.Stat_t
	if err := fstatFD(sshFD, &gotSSH); err != nil {
		return err
	}
	if !sameFile(gotSSH, wantSSH) {
		return fmt.Errorf("%s directory changed", l.sshDir)
	}
	if err := checkOwner(&gotSSH, l.uid, l.sshDir); err != nil {
		return err
	}
	fileFD, err := openAtNoFollow(sshFD, l.file, unix.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fileFD)
	var gotFile unix.Stat_t
	if err := fstatFD(fileFD, &gotFile); err != nil {
		return err
	}
	if gotFile.Mode&unix.S_IFMT != unix.S_IFREG {
		return fmt.Errorf("%s is not a regular file", l.file)
	}
	if gotFile.Nlink != 1 {
		return fmt.Errorf("%s has %d hard links", l.file, gotFile.Nlink)
	}
	if !sameFile(gotFile, keyStat) {
		return fmt.Errorf("%s changed", l.file)
	}
	return checkOwner(&gotFile, l.uid, l.file)
}
