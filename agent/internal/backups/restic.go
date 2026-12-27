package backups

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// The restic engine. One restic repository per job
// ("s3:<endpoint>/<bucket>/<prefix>/<job_id>"); one restic snapshot per
// source, tagged
//
//	zd-job:<job_id>  zd-snap:<snapshot_id>  zd-src:<label>  zd-path:<dir>
//
// so a ZenitDeck snapshot is the set of restic snapshots with the same
// zd-snap tag. Directory sources without include patterns are backed up as
// "restic backup <dir> --exclude <pattern>..."; with include patterns the
// agent walks the directory and passes the selected files with
// --files-from-raw. Database sources use --stdin-from-command (restic >=
// 0.17), so a failing dump never produces a snapshot. Retention is computed
// by the agent (ApplyRetention over ZenitDeck snapshots, same semantics as
// the builtin engine) and applied with "forget <ids>" + "prune".
//
// Secrets reach restic only through its environment: RESTIC_PASSWORD
// (derived from the job key), AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY; the
// repository URL holds no credentials.

type resticEngine struct {
	s     *Service
	bin   string
	env   []string
	opts  []string
	job   string
	red   *Redactor
	minor int
	major int
}

func (s *Service) restic(ctx context.Context, repo *agentv1.BackupRepository, bin string) (*resticEngine, error) {
	t := repo.GetS3()
	ep, err := ParseEndpoint(t.GetEndpoint(), s.cfg.AllowHTTPEndpoints)
	if err != nil {
		return nil, err
	}
	pw, err := ResticPassword(repo.GetEncryption().GetKey())
	if err != nil {
		return nil, err
	}
	region := t.GetRegion()
	if region == "" {
		region = "us-east-1"
	}
	url := "s3:" + ep.Scheme + "://" + ep.Host + "/" + t.GetBucket() + "/" + repoBase(repo)
	e := &resticEngine{
		s:   s,
		bin: bin,
		env: []string{
			"RESTIC_REPOSITORY=" + url,
			"RESTIC_PASSWORD=" + pw,
			"AWS_ACCESS_KEY_ID=" + t.GetAccessKeyId(),
			"AWS_SECRET_ACCESS_KEY=" + t.GetSecretAccessKey(),
			"AWS_DEFAULT_REGION=" + region,
			"RESTIC_CACHE_DIR=" + s.cfg.ResticCacheDir,
			"RESTIC_PROGRESS_FPS=0.2",
		},
		job: repo.GetJobId(),
		red: repoRedactor(repo, nil),
	}
	if t.GetPathStyle() {
		e.opts = []string{"-o", "s3.bucket-lookup=path"}
	}
	_, v := s.resticVersion(ctx, bin)
	e.major, e.minor = v[0], v[1]
	return e, nil
}

// cmd runs restic with args; extra env is appended (database credentials
// for --stdin-from-command).
func (e *resticEngine) cmd(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer, extraEnv ...string) error {
	ctx, cancel := context.WithTimeout(ctx, e.s.cfg.resticTimeout())
	defer cancel()
	if err := e.s.ensureStaging(); err != nil {
		return err
	}
	if stdout == nil {
		stdout = io.Discard
	}
	full := append(append([]string{}, e.opts...), args...)
	env := append(append([]string{}, e.env...), extraEnv...)
	return runCapture(ctx, e.s.run, Cmd{Path: e.bin, Args: full, Env: env, Stdin: stdin, Stdout: stdout, Dir: e.s.cfg.StagingDir}, e.red, DefaultMaxStderrBytes)
}

// ensureRepo initializes the repository on first use.
func (e *resticEngine) ensureRepo(ctx context.Context) error {
	err := e.cmd(ctx, []string{"cat", "config"}, nil, nil)
	if err == nil {
		return nil
	}
	var ee *ExitError
	if !errors.As(err, &ee) {
		return err
	}
	if ee.Code != 10 && !strings.Contains(ee.Stderr, "does not exist") && !strings.Contains(ee.Stderr, "Is there a repository") {
		return err
	}
	return e.cmd(ctx, []string{"init"}, nil, nil)
}

func (e *resticEngine) tags(snap, label, dir string) []string {
	t := []string{"--tag", "zd-job:" + e.job, "--tag", "zd-snap:" + snap, "--tag", "zd-src:" + label}
	if dir != "" {
		t = append(t, "--tag", "zd-path:"+dir)
	}
	return t
}

type resticSummary struct {
	MessageType string `json:"message_type"`
	SnapshotID  string `json:"snapshot_id"`
	Files       uint64 `json:"total_files_processed"`
	Bytes       uint64 `json:"total_bytes_processed"`
	DataAdded   uint64 `json:"data_added"`
}

// parseSummary returns the summary line of "restic backup --json".
func parseSummary(out []byte) (resticSummary, error) {
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	var sum resticSummary
	found := false
	for sc.Scan() {
		var m resticSummary
		if json.Unmarshal(sc.Bytes(), &m) == nil && m.MessageType == "summary" {
			sum, found = m, true
		}
	}
	if !found {
		return sum, errors.New("restic backup: no summary in output")
	}
	return sum, nil
}

const (
	maxSummaryLineBytes = 1 << 20
	maxSummaryKeepBytes = 1 << 20
)

// summaryWriter keeps only "summary" lines of the JSON progress output, with
// bounded line and retained buffers.
type summaryWriter struct {
	buf      bytes.Buffer
	keep     bytes.Buffer
	dropLine bool
}

func (w *summaryWriter) Write(p []byte) (int, error) {
	total := len(p)
	for len(p) > 0 {
		nl := bytes.IndexByte(p, '\n')
		if w.dropLine {
			if nl < 0 {
				return total, nil
			}
			w.dropLine = false
			p = p[nl+1:]
			continue
		}
		chunk := p
		hasNL := nl >= 0
		if hasNL {
			chunk = p[:nl+1]
			p = p[nl+1:]
		} else {
			p = nil
		}
		if w.buf.Len()+len(chunk) > maxSummaryLineBytes {
			w.buf.Reset()
			if !hasNL {
				w.dropLine = true
			}
			continue
		}
		w.buf.Write(chunk)
		if hasNL {
			line := w.buf.Bytes()
			if bytes.Contains(line, []byte(`"summary"`)) && len(line) <= maxSummaryKeepBytes {
				if w.keep.Len()+len(line) > maxSummaryKeepBytes {
					w.keep.Reset()
				}
				w.keep.Write(line)
			}
			w.buf.Reset()
		}
	}
	return total, nil
}

func (e *resticEngine) Run(ctx context.Context, r *agentv1.RunBackup, progress ProgressFunc) (*agentv1.BackupRunResult, error) {
	started := e.s.now()
	if err := e.ensureRepo(ctx); err != nil {
		return nil, err
	}
	res := &agentv1.BackupRunResult{SnapshotId: r.GetSnapshotId(), StartedAt: ts(started)}
	host := e.s.hostname()
	var created []string
	fail := func(err error) (*agentv1.BackupRunResult, error) {
		if len(created) > 0 {
			cctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			_ = e.cmd(cctx, append([]string{"forget", "--"}, created...), nil, nil)
		}
		return nil, err
	}
	n := len(r.GetSources())
	for i, src := range r.GetSources() {
		progress("backup "+src.GetLabel(), uint32(i*100/n))
		var args []string
		var extraEnv []string
		var cleanup func()
		switch v := src.GetSource().(type) {
		case *agentv1.BackupSource_Directory:
			d := v.Directory
			resolved, err := resolveUnderDenied(d.GetPath(), e.s.cfg.AllowedRoots, e.s.cfg.deniedPaths())
			if err != nil {
				return fail(fmt.Errorf("source %s: %w", src.GetLabel(), err))
			}
			args = append([]string{"backup", "--json", "--host", host}, e.tags(r.GetSnapshotId(), src.GetLabel(), d.GetPath())...)
			if len(d.GetInclude()) == 0 {
				for _, x := range deniedExcludePatterns(e.s.cfg.deniedPaths()) {
					args = append(args, "--exclude", x)
				}
				for _, x := range d.GetExclude() {
					args = append(args, "--exclude", x)
				}
				args = append(args, "--", resolved)
			} else {
				list, count, err := e.fileList(ctx, resolved, d.GetInclude(), d.GetExclude())
				if err != nil {
					return fail(fmt.Errorf("source %s: %w", src.GetLabel(), err))
				}
				cleanup = func() { os.Remove(list) }
				if count == 0 {
					cleanup()
					res.Warnings = append(res.Warnings, src.GetLabel()+": no files match the include patterns")
					continue
				}
				args = append(args, "--files-from-raw", list)
			}
		case *agentv1.BackupSource_Database:
			if e.major == 0 && e.minor < 17 {
				return fail(fmt.Errorf("source %s: database sources need restic >= 0.17 (--stdin-from-command); use the builtin engine", src.GetLabel()))
			}
			db := v.Database
			bin, err := e.s.tool(toolsFor(db.GetKind()).dump)
			if err != nil {
				return fail(err)
			}
			if err := e.s.ensureStaging(); err != nil {
				return fail(err)
			}
			conn, err := newDBConn(db, e.s.staging())
			if err != nil {
				return fail(err)
			}
			e.red.Add(db.GetPassword())
			cleanup = conn.cleanup
			extraEnv = conn.env
			args = append([]string{"backup", "--json", "--host", host, "--stdin-filename", dbLabelFile(src.GetLabel()) + ".sql"},
				e.tags(r.GetSnapshotId(), src.GetLabel(), "")...)
			args = append(append(args, "--stdin-from-command", "--", bin), dumpArgs(db, conn)...)
		}
		sw := &summaryWriter{}
		err := e.cmd(ctx, args, nil, sw, extraEnv...)
		if cleanup != nil {
			cleanup()
		}
		if err != nil {
			var ee *ExitError
			// Exit code 3: snapshot created, but some files could not be read.
			if !errors.As(err, &ee) || ee.Code != 3 {
				return fail(fmt.Errorf("source %s: %w", src.GetLabel(), err))
			}
			res.Warnings = append(res.Warnings, src.GetLabel()+": some files could not be read")
		}
		sum, err := parseSummary(sw.keep.Bytes())
		if err != nil {
			return fail(fmt.Errorf("source %s: %w", src.GetLabel(), err))
		}
		if resticIDRe.MatchString(sum.SnapshotID) {
			created = append(created, sum.SnapshotID)
		}
		res.Files += sum.Files
		res.Bytes += sum.Bytes
		res.StoredBytes += sum.DataAdded
		res.Sources = append(res.Sources, &agentv1.BackupSourceResult{Label: src.GetLabel(), Files: sum.Files, Bytes: sum.Bytes, Digest: sum.SnapshotID})
	}
	res.FinishedAt = ts(e.s.now())
	progress("done", 100)
	return res, nil
}

// fileList writes the NUL separated list of selected files (no directories,
// so excluded children are never pulled in) to a temporary file.
func (e *resticEngine) fileList(ctx context.Context, root string, include, exclude []string) (string, int, error) {
	if err := e.s.ensureStaging(); err != nil {
		return "", 0, err
	}
	f, err := os.CreateTemp(e.s.cfg.StagingDir, "zd-files-*")
	if err != nil {
		return "", 0, err
	}
	w := bufio.NewWriter(f)
	count := 0
	expandedDenied := expandDeniedPaths(e.s.cfg.deniedPaths())
	werr := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if isDeniedPath(p, expandedDenied) {
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if err != nil {
			if d != nil && d.IsDir() && p != root {
				return fs.SkipDir
			}
			return nil
		}
		if p == root {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		keep, descend := selected(include, exclude, filepath.ToSlash(rel), d.IsDir())
		if d.IsDir() {
			if !descend {
				return fs.SkipDir
			}
			return nil
		}
		if !keep {
			return nil
		}
		if count >= e.s.cfg.MaxFilesPerSource {
			return fmt.Errorf("more than %d files (backups.max_files_per_source)", e.s.cfg.MaxFilesPerSource)
		}
		count++
		if _, err := w.WriteString(p); err != nil {
			return err
		}
		return w.WriteByte(0)
	})
	if err := w.Flush(); err != nil && werr == nil {
		werr = err
	}
	if err := f.Close(); err != nil && werr == nil {
		werr = err
	}
	if werr != nil {
		os.Remove(f.Name())
		return "", 0, werr
	}
	return f.Name(), count, nil
}

type resticSnapshot struct {
	ID       string    `json:"id"`
	Time     time.Time `json:"time"`
	Hostname string    `json:"hostname"`
	Tags     []string  `json:"tags"`
	Paths    []string  `json:"paths"`
	Summary  *struct {
		Files     uint64 `json:"total_files_processed"`
		Bytes     uint64 `json:"total_bytes_processed"`
		DataAdded uint64 `json:"data_added"`
	} `json:"summary"`
}

func (s resticSnapshot) tag(prefix string) string {
	for _, t := range s.Tags {
		if strings.HasPrefix(t, prefix) {
			return strings.TrimPrefix(t, prefix)
		}
	}
	return ""
}

type zdSnapshot struct {
	ID     string
	Time   time.Time
	Host   string
	Parts  []resticSnapshot
	Labels []string
}

// snapshots returns the ZenitDeck snapshots of the job, newest first.
func (e *resticEngine) snapshots(ctx context.Context) ([]zdSnapshot, error) {
	var out bytes.Buffer
	lw := &capWriter{w: &out, max: 64 << 20}
	if err := e.cmd(ctx, []string{"snapshots", "--json", "--tag", "zd-job:" + e.job}, nil, lw); err != nil {
		var ee *ExitError
		if errors.As(err, &ee) && (ee.Code == 10 || strings.Contains(ee.Stderr, "does not exist")) {
			return nil, nil
		}
		return nil, err
	}
	if lw.over {
		return nil, errors.New("restic snapshots: output too large")
	}
	var list []resticSnapshot
	if err := json.Unmarshal(out.Bytes(), &list); err != nil {
		return nil, fmt.Errorf("restic snapshots: %w", err)
	}
	groups := map[string]*zdSnapshot{}
	for _, s := range list {
		if !resticIDRe.MatchString(s.ID) {
			continue
		}
		id := s.tag("zd-snap:")
		if !uuidRe.MatchString(id) {
			continue
		}
		g := groups[id]
		if g == nil {
			g = &zdSnapshot{ID: id, Time: s.Time, Host: s.Hostname}
			groups[id] = g
		}
		if s.Time.Before(g.Time) {
			g.Time = s.Time
		}
		g.Parts = append(g.Parts, s)
		g.Labels = append(g.Labels, s.tag("zd-src:"))
	}
	res := make([]zdSnapshot, 0, len(groups))
	for _, g := range groups {
		sort.Strings(g.Labels)
		res = append(res, *g)
	}
	sort.Slice(res, func(i, j int) bool { return res[i].Time.After(res[j].Time) })
	return res, nil
}

type capWriter struct {
	w    io.Writer
	max  int
	n    int
	over bool
}

func (c *capWriter) Write(p []byte) (int, error) {
	if c.n+len(p) > c.max {
		c.over = true
		return len(p), nil
	}
	c.n += len(p)
	return c.w.Write(p)
}

func (e *resticEngine) List(ctx context.Context, r *agentv1.ListBackupSnapshots) (*agentv1.BackupSnapshotList, error) {
	snaps, err := e.snapshots(ctx)
	if err != nil {
		return nil, err
	}
	limit := int(r.GetLimit())
	if limit <= 0 || limit > e.s.cfg.MaxSnapshotsList {
		limit = e.s.cfg.MaxSnapshotsList
	}
	out := &agentv1.BackupSnapshotList{}
	for _, s := range snaps {
		if len(out.Snapshots) >= limit {
			out.Truncated = true
			break
		}
		bs := &agentv1.BackupSnapshot{Id: s.ID, Time: ts(s.Time), Engine: agentv1.BackupEngine_BACKUP_ENGINE_RESTIC, Hostname: s.Host, SourceLabels: s.Labels}
		for _, p := range s.Parts {
			if p.Summary != nil {
				bs.Files += p.Summary.Files
				bs.Bytes += p.Summary.Bytes
				bs.StoredBytes += p.Summary.DataAdded
			}
		}
		out.Snapshots = append(out.Snapshots, bs)
	}
	return out, nil
}

func (e *resticEngine) find(ctx context.Context, id string) (zdSnapshot, error) {
	snaps, err := e.snapshots(ctx)
	if err != nil {
		return zdSnapshot{}, err
	}
	for _, s := range snaps {
		if s.ID == id {
			return s, nil
		}
	}
	return zdSnapshot{}, fmt.Errorf("snapshot %s not found", id)
}

func (e *resticEngine) Restore(ctx context.Context, r *agentv1.RestoreBackup, progress ProgressFunc) (*agentv1.BackupRestoreResult, error) {
	snap, err := e.find(ctx, r.GetSnapshotId())
	if err != nil {
		return nil, err
	}
	res := &agentv1.BackupRestoreResult{SnapshotId: r.GetSnapshotId()}
	if r.GetTargetPath() != "" {
		dirs, err := resticDirParts(snap, r.GetSourceLabels())
		if err != nil {
			return nil, err
		}
		root, resolved, err := prepareTargetWithDenied(r.GetTargetPath(), e.s.cfg.RestoreRoots, e.s.cfg.deniedPaths(), r.GetOverwrite())
		if err != nil {
			return nil, err
		}
		defer root.Close()
		for _, p := range dirs {
			label := p.tag("zd-src:")
			if !resticIDRe.MatchString(p.ID) {
				return nil, fmt.Errorf("restore %s: invalid snapshot id", label)
			}
			progress("restore "+label, 0)
			target := resolved
			useRoot := root
			if len(dirs) > 1 {
				name := safeLabel(label)
				sr, err := subRoot(root, label, true)
				if err != nil {
					return nil, err
				}
				target = filepath.Join(resolved, name)
				useRoot = sr
			}
			if err := verifyDirIdentity(target, useRoot); err != nil {
				if useRoot != root {
					useRoot.Close()
				}
				return nil, fmt.Errorf("restore %s: %w", label, err)
			}
			err := e.cmd(ctx, []string{"restore", "--target", target, "--", p.ID + ":" + p.tag("zd-path:")}, nil, nil)
			if err != nil {
				if useRoot != root {
					useRoot.Close()
				}
				return nil, fmt.Errorf("restore %s: %w", label, err)
			}
			files, bytes := countRootTree(useRoot)
			if useRoot != root {
				useRoot.Close()
			}
			res.Files += files
			res.Bytes += bytes
		}
	}
	for _, d := range r.GetDatabases() {
		p, err := resticDBPart(snap, d.GetSourceLabel())
		if err != nil {
			return nil, err
		}
		e.red.Add(d.GetTarget().GetPassword())
		progress("restore database "+d.GetTarget().GetName(), 0)
		if d.GetCreate() {
			if err := e.s.createDatabase(ctx, d.GetTarget(), d.GetTarget().GetName()); err != nil {
				return nil, err
			}
		}
		if err := e.loadDB(ctx, p, d.GetTarget(), d.GetTarget().GetName()); err != nil {
			return nil, fmt.Errorf("restore %s: %w", d.GetSourceLabel(), err)
		}
		res.Databases = append(res.Databases, d.GetTarget().GetName())
	}
	progress("done", 100)
	return res, nil
}

// loadDB pipes "restic dump" into the database client.
func (e *resticEngine) loadDB(ctx context.Context, p resticSnapshot, conn *agentv1.BackupDatabaseSource, name string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	pr, pw := io.Pipe()
	errc := make(chan error, 1)
	go func() {
		if !resticIDRe.MatchString(p.ID) {
			err := errors.New("invalid restic snapshot id")
			pw.CloseWithError(err)
			errc <- err
			return
		}
		err := e.cmd(ctx, []string{"dump", "--", p.ID, "/" + strings.TrimPrefix(firstPath(p), "/")}, nil, pw)
		pw.CloseWithError(err)
		errc <- err
	}()
	lerr := e.s.loadDatabase(ctx, conn, name, pr)
	_ = pr.CloseWithError(errors.New("load finished"))
	if lerr != nil {
		cancel()
		<-errc //nolint:errcheck // the dump fails because the load was canceled; lerr is the cause
		return lerr
	}
	return <-errc
}

func firstPath(p resticSnapshot) string {
	if len(p.Paths) > 0 {
		return p.Paths[0]
	}
	return ""
}

func resticDirParts(s zdSnapshot, labels []string) ([]resticSnapshot, error) {
	want := map[string]bool{}
	for _, l := range labels {
		want[l] = true
	}
	var out []resticSnapshot
	for _, p := range s.Parts {
		if p.tag("zd-path:") == "" {
			continue
		}
		l := p.tag("zd-src:")
		if len(labels) == 0 || want[l] {
			out = append(out, p)
			delete(want, l)
		}
	}
	for l := range want {
		return nil, fmt.Errorf("snapshot has no directory source %q", l)
	}
	return out, nil
}

func resticDBPart(s zdSnapshot, label string) (resticSnapshot, error) {
	for _, p := range s.Parts {
		if p.tag("zd-src:") == label && p.tag("zd-path:") == "" {
			return p, nil
		}
	}
	return resticSnapshot{}, fmt.Errorf("snapshot has no database source %q", label)
}

func verifyDirIdentity(path string, root *os.Root) error {
	lfi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !lfi.IsDir() || lfi.Mode()&os.ModeSymlink != 0 {
		return invalidf("restore target %q is not a directory", path)
	}
	rfi, err := root.Stat(".")
	if err != nil {
		return err
	}
	if !os.SameFile(lfi, rfi) {
		return invalidf("restore target %q changed before restore", path)
	}
	return nil
}

func countRootTree(root *os.Root) (files, bytes uint64) {
	_ = fs.WalkDir(root.FS(), ".", func(_ string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			files++
			if fi, err := d.Info(); err == nil {
				bytes += uint64(fi.Size())
			}
		}
		return nil
	})
	return
}

func countTree(dir string) (files, bytes uint64) {
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			files++
			if fi, err := d.Info(); err == nil {
				bytes += uint64(fi.Size())
			}
		}
		return nil
	})
	return
}

func (e *resticEngine) RestoreTest(ctx context.Context, r *agentv1.BackupRestoreTest, progress ProgressFunc) (*agentv1.BackupRestoreTestResult, error) {
	res := &agentv1.BackupRestoreTestResult{Ok: true}
	add := func(c *agentv1.BackupCheck) {
		res.Checks = append(res.Checks, c)
		if !c.Ok {
			res.Ok = false
		} else {
			res.FilesVerified += c.Files
			res.BytesVerified += c.Bytes
		}
	}
	snap, err := e.find(ctx, r.GetSnapshotId())
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		add(&agentv1.BackupCheck{Label: "snapshot", Message: err.Error()})
		return res, nil
	}
	progress("restic check", 0)
	if err := e.cmd(ctx, []string{"check"}, nil, nil); err != nil {
		add(&agentv1.BackupCheck{Label: "repository", Message: err.Error()})
	} else {
		add(&agentv1.BackupCheck{Label: "repository", Ok: true, Message: "restic check passed"})
	}
	tmp, err := e.s.tempDir("restore-test-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	conns := map[string]*agentv1.BackupDatabaseSource{}
	for _, d := range r.GetDatabases() {
		conns[d.GetSourceLabel()] = d.GetTarget()
		e.red.Add(d.GetTarget().GetPassword())
	}
	for i, p := range snap.Parts {
		label := p.tag("zd-src:")
		progress("verify "+label, uint32(i*100/len(snap.Parts)))
		c := &agentv1.BackupCheck{Label: label}
		if dir := p.tag("zd-path:"); dir != "" {
			if !resticIDRe.MatchString(p.ID) {
				c.Message = "invalid restic snapshot id"
				add(c)
				continue
			}
			target := filepath.Join(tmp, fmt.Sprint(i))
			if err := e.cmd(ctx, []string{"restore", "--target", target, "--verify", "--", p.ID + ":" + dir}, nil, nil); err != nil {
				c.Message = err.Error()
			} else {
				c.Files, c.Bytes = countTree(target)
				c.Ok, c.Message = true, fmt.Sprintf("%d files restored and verified", c.Files)
			}
			add(c)
			continue
		}
		conn := conns[label]
		c.Files = 1
		if conn == nil {
			if !resticIDRe.MatchString(p.ID) {
				c.Message = "invalid restic snapshot id"
				add(c)
				continue
			}
			cw := &countWriter{}
			if err := e.cmd(ctx, []string{"dump", "--", p.ID, firstPath(p)}, nil, cw); err != nil {
				c.Message = err.Error()
			} else {
				c.Ok, c.Bytes, c.Message = true, cw.n, "dump read and verified by restic (no test database configured)"
			}
			add(c)
			continue
		}
		name := randomIdent("zd_restore_test_")
		tconn := cloneDB(conn)
		tconn.Name = name
		err := e.s.createDatabase(ctx, tconn, name)
		if err == nil {
			err = e.loadDB(ctx, p, tconn, name)
		}
		dctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		derr := e.s.dropDatabase(dctx, tconn, name)
		cancel()
		switch {
		case err != nil:
			c.Message = err.Error()
		case derr != nil:
			c.Ok, c.Message = true, "restored, but dropping the temporary database failed: "+derr.Error()
		default:
			c.Ok, c.Message = true, "restored into a temporary database"
		}
		add(c)
	}
	return res, nil
}

type countWriter struct{ n uint64 }

func (c *countWriter) Write(p []byte) (int, error) { c.n += uint64(len(p)); return len(p), nil }

func (e *resticEngine) Prune(ctx context.Context, r *agentv1.PruneBackups) (*agentv1.BackupPruneResult, error) {
	snaps, err := e.snapshots(ctx)
	if err != nil {
		return nil, err
	}
	in := make([]SnapshotTime, 0, len(snaps))
	byID := map[string]zdSnapshot{}
	for _, s := range snaps {
		in = append(in, SnapshotTime{ID: s.ID, Time: s.Time})
		byID[s.ID] = s
	}
	keep, remove := ApplyRetention(in, r.GetRetention())
	res := &agentv1.BackupPruneResult{}
	for _, k := range keep {
		res.Kept = append(res.Kept, k.ID)
	}
	var ids []string
	for _, x := range remove {
		res.Removed = append(res.Removed, x.ID)
		for _, p := range byID[x.ID].Parts {
			ids = append(ids, p.ID)
		}
	}
	if r.GetDryRun() || len(ids) == 0 {
		return res, nil
	}
	for start := 0; start < len(ids); start += 100 {
		end := min(start+100, len(ids))
		if err := e.cmd(ctx, append([]string{"forget", "--"}, ids[start:end]...), nil, nil); err != nil {
			return nil, err
		}
	}
	if err := e.cmd(ctx, []string{"prune"}, nil, nil); err != nil {
		return nil, err
	}
	return res, nil
}
