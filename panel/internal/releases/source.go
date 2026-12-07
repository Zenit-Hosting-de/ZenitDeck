package releases

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// Archive limits.
const (
	maxArchiveEntries = 512
	maxArchiveTotal   = 4 << 30
	maxDownload       = 2 << 30
)

// ExtractArchive unpacks a gzip compressed tar archive (the release asset
// zenitdeck-agent-releases-<version>.tar.gz) into dir, which must exist.
// Only regular files and directories are accepted; absolute names, ".."
// segments, links and device files are rejected. Nothing outside dir is
// written (os.Root).
func ExtractArchive(r io.Reader, dir string) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return fmt.Errorf("archive: %w", err)
	}
	defer gz.Close()
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	tr := tar.NewReader(gz)
	var total int64
	for n := 0; ; n++ {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("archive: %w", err)
		}
		if n >= maxArchiveEntries {
			return fmt.Errorf("archive has more than %d entries", maxArchiveEntries)
		}
		name, ok := archiveName(hdr.Name)
		if !ok {
			return fmt.Errorf("archive entry %q: unsafe name", hdr.Name)
		}
		if name == "" {
			continue // "./"
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(name, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if hdr.Size < 0 || hdr.Size > maxArtifactSize {
				return fmt.Errorf("archive entry %q: size %d out of range", hdr.Name, hdr.Size)
			}
			total += hdr.Size
			if total > maxArchiveTotal {
				return fmt.Errorf("archive exceeds %d bytes", int64(maxArchiveTotal))
			}
			if d := path.Dir(name); d != "." {
				if err := root.MkdirAll(d, 0o755); err != nil {
					return err
				}
			}
			f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
			if err != nil {
				return fmt.Errorf("archive entry %q: %w", hdr.Name, err)
			}
			_, err = io.Copy(f, io.LimitReader(tr, hdr.Size))
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				return fmt.Errorf("archive entry %q: %w", hdr.Name, err)
			}
		default:
			return fmt.Errorf("archive entry %q: unsupported type %q (only files and directories)", hdr.Name, hdr.Typeflag)
		}
	}
}

// archiveName returns the cleaned relative name of a tar entry; "./" becomes "".
func archiveName(name string) (string, bool) {
	if name == "" || strings.HasPrefix(name, "/") || strings.Contains(name, "\\") || strings.ContainsRune(name, 0) {
		return "", false
	}
	for _, seg := range strings.Split(strings.TrimSuffix(name, "/"), "/") {
		if seg == ".." {
			return "", false
		}
	}
	clean := path.Clean(name)
	if clean == "." {
		return "", true
	}
	return clean, true
}

// FetchOptions controls Fetch.
type FetchOptions struct {
	// Client is used for the download (default: a client with a 10 minute
	// timeout). Redirects are only followed to https URLs.
	Client *http.Client
	// MaxBytes limits the download (default 2 GiB).
	MaxBytes int64
}

// Fetch downloads rawURL (https only) into a new file in dir and returns its
// path. The content is untrusted until Import verified it.
func Fetch(ctx context.Context, rawURL, dir string, opts FetchOptions) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return "", fmt.Errorf("release URL %q must be an absolute https URL", rawURL)
	}
	client := opts.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Minute}
	}
	c := *client
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" {
			return fmt.Errorf("refusing redirect to non-https URL %s", req.URL.Redacted())
		}
		if len(via) >= 10 {
			return errors.New("too many redirects")
		}
		return nil
	}
	limit := opts.MaxBytes
	if limit <= 0 {
		limit = maxDownload
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", err
	}
	resp, err := c.Do(req)
	if err != nil {
		return "", fmt.Errorf("download: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download %s: HTTP %d", u.Redacted(), resp.StatusCode)
	}
	f, err := os.CreateTemp(dir, "release-*.tar.gz")
	if err != nil {
		return "", err
	}
	n, err := io.Copy(f, io.LimitReader(resp.Body, limit+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && n > limit {
		err = fmt.Errorf("download exceeds %d bytes", limit)
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return "", fmt.Errorf("download: %w", err)
	}
	return f.Name(), nil
}

// PrepareSource turns a source argument into a directory with the release
// layout: a directory is used as is, a .tar.gz file or https URL is
// unpacked into a temporary directory below tmpDir. cleanup removes
// temporary data and is never nil.
func PrepareSource(ctx context.Context, source, tmpDir string, fo FetchOptions) (dir string, cleanup func(), err error) {
	cleanup = func() {}
	if strings.HasPrefix(source, "https://") || strings.HasPrefix(source, "http://") {
		work, err := os.MkdirTemp(tmpDir, "zenitdeck-release-")
		if err != nil {
			return "", cleanup, err
		}
		cleanup = func() { _ = os.RemoveAll(work) }
		archive, err := Fetch(ctx, source, work, fo)
		if err != nil {
			return "", cleanup, err
		}
		out := filepath.Join(work, "tree")
		if err := os.Mkdir(out, 0o700); err != nil {
			return "", cleanup, err
		}
		if err := extractFile(archive, out); err != nil {
			return "", cleanup, err
		}
		return out, cleanup, nil
	}
	st, err := os.Stat(source)
	if err != nil {
		return "", cleanup, err
	}
	if st.IsDir() {
		return source, cleanup, nil
	}
	work, err := os.MkdirTemp(tmpDir, "zenitdeck-release-")
	if err != nil {
		return "", cleanup, err
	}
	cleanup = func() { _ = os.RemoveAll(work) }
	if err := extractFile(source, work); err != nil {
		return "", cleanup, err
	}
	return work, cleanup, nil
}

func extractFile(archive, dir string) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	return ExtractArchive(f, dir)
}
