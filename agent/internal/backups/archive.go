package backups

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
)

// FileSum is the checksum of one file of a directory source.
type FileSum struct {
	Path   string `json:"p"`
	Size   int64  `json:"s"`
	SHA256 string `json:"h"`
}

// matchPatterns reports whether rel (slash separated, relative) or one of
// its parent directories matches one of patterns. Patterns with a "/" are
// matched against the relative path, others against single path elements.
func matchPatterns(patterns []string, rel string) bool {
	if len(patterns) == 0 {
		return false
	}
	parts := strings.Split(rel, "/")
	for i := range parts {
		sub := strings.Join(parts[:i+1], "/")
		for _, p := range patterns {
			target := parts[i]
			if strings.Contains(p, "/") {
				target = sub
			}
			if ok, _ := path.Match(p, target); ok {
				return true
			}
		}
	}
	return false
}

// selected decides whether rel is part of the backup.
func selected(include, exclude []string, rel string, isDir bool) (keep, descend bool) {
	if matchPatterns(exclude, rel) {
		return false, false
	}
	if isDir {
		// Directories are always traversed; they are stored when no include
		// list exists or they are covered by it.
		return len(include) == 0 || matchPatterns(include, rel), true
	}
	return len(include) == 0 || matchPatterns(include, rel), false
}

// archiveStats summarizes a written archive.
type archiveStats struct {
	Files    uint64
	Bytes    uint64
	Skipped  uint64
	Warnings []string
}

func (a *archiveStats) warn(format string, args ...any) {
	if len(a.Warnings) < 50 {
		a.Warnings = append(a.Warnings, fmt.Sprintf(format, args...))
	}
}

// writeTar writes the selected content of root (a resolved directory) to w
// as tar and returns the checksum of every regular file. Symlinks are stored,
// never followed; sockets, devices and FIFOs are skipped. root itself is
// stored as ".".
func writeTar(ctx context.Context, w io.Writer, root string, include, exclude []string, maxFiles int, progress func(files uint64, bytes uint64)) (archiveStats, []FileSum, error) {
	return writeTarWithDenied(ctx, w, root, include, exclude, DefaultDeniedPaths, maxFiles, progress)
}

func writeTarWithDenied(ctx context.Context, w io.Writer, root string, include, exclude, denied []string, maxFiles int, progress func(files uint64, bytes uint64)) (archiveStats, []FileSum, error) {
	var st archiveStats
	var sums []FileSum
	expandedDenied := expandDeniedPaths(denied)
	tw := tar.NewWriter(w)
	buf := make([]byte, 256<<10)
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, werr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if isDeniedPath(p, expandedDenied) {
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if werr != nil {
			if rel == "." {
				return werr
			}
			st.warn("%s: %v", rel, werr)
			st.Skipped++
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		isDir := d.IsDir()
		keep, descend := true, true
		if rel != "." {
			keep, descend = selected(include, exclude, rel, isDir)
		}
		if !keep {
			if isDir && !descend {
				return fs.SkipDir
			}
			return nil
		}
		info, err := os.Lstat(p)
		if err != nil {
			st.warn("%s: %v", rel, err)
			st.Skipped++
			return nil
		}
		mode := info.Mode()
		link := ""
		switch {
		case mode.IsDir(), mode.IsRegular():
		case mode&fs.ModeSymlink != 0:
			if link, err = os.Readlink(p); err != nil {
				st.warn("%s: %v", rel, err)
				st.Skipped++
				return nil
			}
		default:
			st.Skipped++
			return nil
		}
		hdr, err := tar.FileInfoHeader(info, link)
		if err != nil {
			st.warn("%s: %v", rel, err)
			st.Skipped++
			return nil
		}
		hdr.Format = tar.FormatPAX
		hdr.Name = rel
		if isDir {
			hdr.Name = rel + "/"
		}
		if !mode.IsRegular() {
			return tw.WriteHeader(hdr)
		}
		if int(st.Files) >= maxFiles {
			return fmt.Errorf("more than %d files (backups.max_files_per_source)", maxFiles)
		}
		// O_NONBLOCK: if the entry was replaced by a FIFO after the Lstat
		// above, open must not block the backup forever (it has no effect
		// on regular files). The descriptor is then checked to be the very
		// file that was inspected.
		f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) //nolint:gosec // G122: O_NOFOLLOW, the file is checked with Fstat before use
		if err != nil {
			st.warn("%s: %v", rel, err)
			st.Skipped++
			return nil
		}
		defer f.Close()
		if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() || !os.SameFile(fi, info) {
			st.warn("%s: file was replaced while reading", rel)
			st.Skipped++
			return nil
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		h := sha256.New()
		n, err := io.CopyBuffer(io.MultiWriter(tw, h), io.LimitReader(f, hdr.Size), buf)
		if err != nil && !errors.Is(err, io.EOF) {
			return fmt.Errorf("%s: %w", rel, err)
		}
		if n < hdr.Size {
			// The file shrank while it was read: pad in fixed chunks so the
			// archive stays valid without a large allocation and record the
			// checksum of what was stored.
			st.warn("%s: file changed while reading (%d of %d bytes)", rel, n, hdr.Size)
			if err := writeZeroPad(ctx, io.MultiWriter(tw, h), hdr.Size-n); err != nil {
				return err
			}
		}
		st.Files++
		st.Bytes += uint64(hdr.Size)
		sums = append(sums, FileSum{Path: rel, Size: hdr.Size, SHA256: hex.EncodeToString(h.Sum(nil))})
		if progress != nil && st.Files%1000 == 0 {
			progress(st.Files, st.Bytes)
		}
		return nil
	})
	if err != nil {
		return st, nil, err
	}
	return st, sums, tw.Close()
}

const zeroPadChunkSize = 32 << 10

func writeZeroPad(ctx context.Context, w io.Writer, rem int64) error {
	var zeros [zeroPadChunkSize]byte
	for rem > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		chunk := min(rem, int64(len(zeros)))
		if _, err := w.Write(zeros[:chunk]); err != nil {
			return err
		}
		rem -= chunk
	}
	return nil
}

// cleanEntryName validates an archive entry name and returns it relative
// and clean ("" for the root). Absolute names, ".." and NUL are rejected:
// together with os.Root this keeps every entry inside the target.
func cleanEntryName(name string) (string, error) {
	if name == "" || strings.ContainsRune(name, 0) || len(name) > maxPathLen {
		return "", fmt.Errorf("invalid archive entry name %q", name)
	}
	if strings.HasPrefix(name, "/") || strings.HasPrefix(name, `\`) {
		return "", fmt.Errorf("absolute archive entry %q", name)
	}
	for _, seg := range strings.Split(strings.TrimSuffix(name, "/"), "/") {
		if seg == ".." {
			return "", fmt.Errorf("archive entry %q leaves the target", name)
		}
	}
	c := path.Clean(name)
	if c == "." {
		return "", nil
	}
	return c, nil
}

// extractOptions configure extractTar.
type extractOptions struct {
	Overwrite bool
	// Chown restores owners (root agent; tests disable it).
	Chown bool
	// Sums, when set, receives the checksum of every extracted file.
	Sums map[string]FileSum
}

// extractTar extracts r below root. Hard links, devices and FIFOs are
// skipped (reported as warning).
func extractTar(ctx context.Context, r io.Reader, root *os.Root, o extractOptions) (archiveStats, error) {
	var st archiveStats
	tr := tar.NewReader(r)
	buf := make([]byte, 256<<10)
	for {
		if err := ctx.Err(); err != nil {
			return st, err
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return st, nil
		}
		if err != nil {
			return st, fmt.Errorf("read archive: %w", err)
		}
		name, err := cleanEntryName(hdr.Name)
		if err != nil {
			return st, err
		}
		mode := fs.FileMode(hdr.Mode).Perm()
		switch hdr.Typeflag {
		case tar.TypeDir:
			if name != "" {
				if err := root.MkdirAll(name, 0o700); err != nil {
					return st, fmt.Errorf("%s: %w", name, err)
				}
			}
			dn := name
			if dn == "" {
				dn = "."
			}
			_ = root.Chmod(dn, mode)
			if o.Chown {
				_ = root.Lchown(dn, hdr.Uid, hdr.Gid)
			}
			continue
		case tar.TypeReg:
			if err := prepareLeaf(root, name, o.Overwrite); err != nil {
				return st, err
			}
			f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
			if err != nil {
				return st, fmt.Errorf("%s: %w", name, err)
			}
			h := sha256.New()
			// The archive is authenticated (AES-GCM chunks written by this
			// agent) and extracted below an os.Root.
			n, cerr := io.CopyBuffer(io.MultiWriter(f, h), tr, buf) //nolint:gosec // G110: authenticated archive
			ferr := f.Close()
			if cerr != nil {
				return st, fmt.Errorf("%s: %w", name, cerr)
			}
			if ferr != nil {
				return st, fmt.Errorf("%s: %w", name, ferr)
			}
			_ = root.Chmod(name, mode)
			if o.Chown {
				_ = root.Lchown(name, hdr.Uid, hdr.Gid)
			}
			_ = root.Chtimes(name, hdr.ModTime, hdr.ModTime)
			st.Files++
			st.Bytes += uint64(n)
			if o.Sums != nil {
				o.Sums[name] = FileSum{Path: name, Size: n, SHA256: hex.EncodeToString(h.Sum(nil))}
			}
		case tar.TypeSymlink:
			if err := prepareLeaf(root, name, o.Overwrite); err != nil {
				return st, err
			}
			if err := root.Symlink(hdr.Linkname, name); err != nil {
				return st, fmt.Errorf("%s: %w", name, err)
			}
			if o.Chown {
				_ = root.Lchown(name, hdr.Uid, hdr.Gid)
			}
		default:
			st.Skipped++
			st.warn("%s: entry type %q skipped", name, string(hdr.Typeflag))
		}
	}
}

// prepareLeaf creates the parent directory of name and removes an existing
// non-directory leaf (only with overwrite), so a symlink planted at the leaf
// is replaced instead of being written through.
func prepareLeaf(root *os.Root, name string, overwrite bool) error {
	if name == "" {
		return errors.New("archive entry for the target itself is not a directory")
	}
	if dir := path.Dir(name); dir != "." {
		if err := root.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("%s: %w", dir, err)
		}
	}
	fi, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if !overwrite {
		return fmt.Errorf("%s: already exists", name)
	}
	if fi.IsDir() {
		return fmt.Errorf("%s: is a directory", name)
	}
	return root.Remove(name)
}

// prepareTarget checks a restore target: strictly inside the restore roots
// (symlinks resolved), not denied, missing (created with mode 0700) or an empty
// directory unless overwrite is set. It returns the opened root.
func prepareTarget(target string, roots []string, overwrite bool) (*os.Root, string, error) {
	return prepareTargetWithDenied(target, roots, DefaultDeniedPaths, overwrite)
}

func prepareTargetWithDenied(target string, roots, denied []string, overwrite bool) (*os.Root, string, error) {
	resolved, matchedRoot, err := resolveUnderEx(target, roots, denied, true)
	if err != nil {
		return nil, "", err
	}
	rel, err := filepath.Rel(matchedRoot, resolved)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, "", invalidf("restore target %q must be strictly below restore root %q", target, matchedRoot)
	}
	rrRoot, err := os.OpenRoot(matchedRoot)
	if err != nil {
		return nil, "", err
	}
	defer rrRoot.Close()

	relSlash := filepath.ToSlash(rel)
	fi, err := rrRoot.Lstat(relSlash)
	existed := false
	switch {
	case errors.Is(err, os.ErrNotExist):
		if parent := path.Dir(relSlash); parent != "." {
			pfi, perr := rrRoot.Lstat(parent)
			if perr != nil || !pfi.IsDir() || pfi.Mode()&os.ModeSymlink != 0 {
				return nil, "", invalidf("parent directory of the restore target does not exist")
			}
		}
		if err := rrRoot.Mkdir(relSlash, 0o700); err != nil {
			return nil, "", err
		}
	case err != nil:
		return nil, "", err
	case !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0:
		return nil, "", invalidf("restore target exists and is not a directory")
	default:
		existed = true
	}
	root, err := rrRoot.OpenRoot(relSlash)
	if err != nil {
		return nil, "", err
	}
	rfi, err := root.Stat(".")
	if err != nil || !rfi.IsDir() || (existed && !os.SameFile(fi, rfi)) {
		root.Close()
		return nil, "", invalidf("restore target changed while opening")
	}
	if existed && !overwrite {
		f, err := root.Open(".")
		if err != nil {
			root.Close()
			return nil, "", err
		}
		ents, err := f.ReadDir(1)
		f.Close()
		if err != nil && !errors.Is(err, io.EOF) {
			root.Close()
			return nil, "", err
		}
		if len(ents) > 0 {
			root.Close()
			return nil, "", invalidf("restore target is not empty; set overwrite to restore into it")
		}
	}
	return root, resolved, nil
}
