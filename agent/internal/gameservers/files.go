package gameservers

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/fsutil"
	"github.com/zenit-hosting-de/zenitdeck/proto/gamecatalog"
)

// instanceFS writes inside an instance directory. The directory belongs to
// the unprivileged game user, who could plant symlinks; all access goes
// through os.Root, which never resolves a path outside the directory, and
// new files and directories are created by the agent and handed to the user
// with fd-based / no-follow chown.
type instanceFS struct {
	root     *os.Root
	uid, gid int
	// chown overrides (*os.File).Chown when non-nil (tests).
	chown func(*os.File, int, int) error
}

func (f *instanceFS) chownFile(fh *os.File) error {
	if f.chown != nil {
		return f.chown(fh, f.uid, f.gid)
	}
	return fh.Chown(f.uid, f.gid)
}

func openInstanceFS(dir string, uid, gid int) (*instanceFS, error) {
	st, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !st.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", dir)
	}
	r, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	return &instanceFS{root: r, uid: uid, gid: gid}, nil
}

func (f *instanceFS) Close() error { return f.root.Close() }

// mkdirAll creates rel (and parents) owned by the instance user.
func (f *instanceFS) mkdirAll(rel string) error {
	if rel == "." || rel == "" {
		return nil
	}
	if err := gamecatalog.ValidateRelPath(rel); err != nil {
		return err
	}
	cur := ""
	for _, seg := range strings.Split(rel, "/") {
		cur = path.Join(cur, seg)
		err := f.root.Mkdir(cur, 0o750)
		switch {
		case err == nil:
			if err := f.root.Lchown(cur, f.uid, f.gid); err != nil {
				return err
			}
		case errors.Is(err, fs.ErrExist):
			st, err := f.root.Lstat(cur)
			if err != nil {
				return err
			}
			if !st.IsDir() {
				return fmt.Errorf("%s exists and is not a directory", cur)
			}
		default:
			return err
		}
	}
	return nil
}

func randSuffix() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// writeFile atomically replaces rel with data (mode 0640, owned by the
// instance user). A symlink at rel is replaced, never followed.
func (f *instanceFS) writeFile(rel string, data []byte) error {
	return f.writeFrom(rel, func(w io.Writer) error {
		_, err := w.Write(data)
		return err
	})
}

// writeFrom is writeFile with a streaming producer; on error the temporary
// file is removed and rel is unchanged.
func (f *instanceFS) writeFrom(rel string, produce func(io.Writer) error) error {
	if err := gamecatalog.ValidateRelPath(rel); err != nil {
		return err
	}
	if err := f.mkdirAll(path.Dir(rel)); err != nil {
		return err
	}
	tmp := path.Join(path.Dir(rel), ".zd-tmp-"+randSuffix())
	fh, err := f.root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	ok := false
	defer func() {
		if !ok {
			_ = fh.Close()
			_ = f.root.Remove(tmp)
		}
	}()
	if err := produce(fh); err != nil {
		return err
	}
	if err := fh.Chmod(0o640); err != nil {
		return err
	}
	if err := f.chownFile(fh); err != nil {
		return err
	}
	if err := fh.Sync(); err != nil {
		return err
	}
	if err := fh.Close(); err != nil {
		return err
	}
	if err := f.root.Rename(tmp, rel); err != nil {
		return err
	}
	ok = true
	return nil
}

// readFile reads a regular file below the instance directory (bounded).
func (f *instanceFS) readFile(rel string, limit int64) ([]byte, error) {
	if err := gamecatalog.ValidateRelPath(rel); err != nil {
		return nil, err
	}
	// O_NONBLOCK: the instance user owns the directory and could put a FIFO
	// at rel; opening it for reading would otherwise block the agent until
	// a writer appears. Regular files are unaffected.
	fh, err := f.root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer fh.Close()
	st, err := fh.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", rel)
	}
	b, err := io.ReadAll(io.LimitReader(fh, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%s exceeds %d bytes", rel, limit)
	}
	return b, nil
}

// chownTree gives every entry below dir to uid/gid without following
// symlinks (used when an instance directory with kept data is adopted by a
// new user of the same name).
func chownTree(dir string, uid, gid int) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	// Walking and changing through the os.Root keeps every operation inside
	// dir even if entries are replaced by symlinks meanwhile.
	return fs.WalkDir(root.FS(), ".", func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return root.Lchown(p, uid, gid)
	})
}

// State is the agent-side record of an instance (<state_dir>/<id>.json,
// mode 0600). It holds the full settings including secrets.
type State struct {
	InstanceID       string `json:"instance_id"`
	TemplateID       string `json:"template_id"`
	TemplateRevision uint32 `json:"template_revision"`
	// Version is the requested version / branch ("" / "latest" follow the
	// newest release for Minecraft).
	Version string `json:"version"`
	// InstalledVersion is the resolved Minecraft version.
	InstalledVersion string            `json:"installed_version,omitempty"`
	Settings         map[string]string `json:"settings"`
	// Phase is "installing" until the first successful installation.
	Phase     string    `json:"phase"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Phases.
const (
	PhaseInstalling = "installing"
	PhaseInstalled  = "installed"
)

type stateStore struct{ dir string }

func (s stateStore) path(id string) string { return filepath.Join(s.dir, id+".json") }

func (s stateStore) ensure() error {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	return os.Chmod(s.dir, 0o700) //nolint:gosec // G302: directory, owner only
}

func (s stateStore) load(id string) (*State, error) {
	if err := gamecatalog.ValidateInstanceID(id); err != nil {
		return nil, err
	}
	b, err := os.ReadFile(s.path(id))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w: instance %s", ErrNotFound, id)
	}
	if err != nil {
		return nil, err
	}
	var st State
	if err := json.Unmarshal(b, &st); err != nil {
		return nil, fmt.Errorf("instance %s: corrupt state: %w", id, err)
	}
	if st.InstanceID != id {
		return nil, fmt.Errorf("instance %s: state belongs to %q", id, st.InstanceID)
	}
	return &st, nil
}

func (s stateStore) save(st *State) error {
	if err := s.ensure(); err != nil {
		return err
	}
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(s.path(st.InstanceID), append(b, '\n'), 0o600)
}

func (s stateStore) remove(id string) error {
	err := os.Remove(s.path(id))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

func (s stateStore) list() ([]string, error) {
	entries, err := os.ReadDir(s.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || !e.Type().IsRegular() || gamecatalog.ValidateInstanceID(id) != nil {
			continue
		}
		out = append(out, id)
	}
	return out, nil
}
