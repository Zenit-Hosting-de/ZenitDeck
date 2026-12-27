package backups

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Object layout of the builtin engine below "<prefix>/<job_id>/snapshots/
// <snapshot_id>/":
//
//	manifest.enc        encrypted JSON manifest (written last: a snapshot
//	                    without manifest is incomplete and ignored)
//	<n>.tar.gz.enc      directory source n (tar, gzip, encrypted)
//	<n>.sums.gz.enc     JSON lines with path, size, SHA-256 of every file
//	<n>.sql.gz.enc      database source n (plain SQL dump)
//
// Snapshot ids are UUIDs chosen by the panel (UUIDv7, so they sort by time).

const manifestFormat = 1

type manifest struct {
	Format     int              `json:"format"`
	SnapshotID string           `json:"snapshot_id"`
	JobID      string           `json:"job_id"`
	Hostname   string           `json:"hostname"`
	Started    time.Time        `json:"started"`
	Finished   time.Time        `json:"finished"`
	Sources    []manifestSource `json:"sources"`
}

type manifestSource struct {
	Label        string `json:"label"`
	Kind         string `json:"kind"` // directory | database
	Path         string `json:"path,omitempty"`
	DBKind       string `json:"db_kind,omitempty"`
	DBName       string `json:"db_name,omitempty"`
	Object       string `json:"object"`
	SumsObject   string `json:"sums_object,omitempty"`
	Files        uint64 `json:"files"`
	Bytes        uint64 `json:"bytes"`
	StoredBytes  uint64 `json:"stored_bytes"`
	StreamSHA256 string `json:"stream_sha256"`
}

func (m manifest) totals() (files, bytes, stored uint64) {
	for _, s := range m.Sources {
		files += s.Files
		bytes += s.Bytes
		stored += s.StoredBytes
	}
	return
}

type builtinEngine struct {
	s    *Service
	s3   *S3Client
	key  []byte
	base string
	job  string
}

func (s *Service) builtin(repo *agentv1.BackupRepository) (*builtinEngine, error) {
	t := repo.GetS3()
	ep, err := ParseEndpoint(t.GetEndpoint(), s.cfg.AllowHTTPEndpoints)
	if err != nil {
		return nil, err
	}
	c := NewS3Client(ep, t.GetBucket(), t.GetRegion(), t.GetAccessKeyId(), t.GetSecretAccessKey(), t.GetPathStyle(), s.hc)
	c.RequestTimeout = s.cfg.requestTimeout()
	c.Now = s.now
	return &builtinEngine{s: s, s3: c, key: repo.GetEncryption().GetKey(), base: repoBase(repo), job: repo.GetJobId()}, nil
}

func (b *builtinEngine) snapPrefix(id string) string { return b.base + "/snapshots/" + id + "/" }

// objectWriter: plaintext → (hash, count) → gzip → encrypt → multipart upload.
type objectWriter struct {
	up    *MultipartUpload
	enc   *EncryptWriter
	gz    *gzip.Writer
	hash  hash.Hash
	count uint64
}

func (b *builtinEngine) newObject(ctx context.Context, key string) (*objectWriter, error) {
	up, err := b.s3.NewMultipartUpload(ctx, key, b.s.cfg.PartSize)
	if err != nil {
		return nil, err
	}
	enc, err := NewEncryptWriter(up, b.key)
	if err != nil {
		up.Abort()
		return nil, err
	}
	gz, _ := gzip.NewWriterLevel(enc, gzip.DefaultCompression)
	return &objectWriter{up: up, enc: enc, gz: gz, hash: sha256.New()}, nil
}

func (o *objectWriter) Write(p []byte) (int, error) {
	o.hash.Write(p)
	o.count += uint64(len(p))
	return o.gz.Write(p)
}

func (o *objectWriter) Close() error {
	if err := o.gz.Close(); err != nil {
		o.up.Abort()
		return err
	}
	if err := o.enc.Close(); err != nil {
		o.up.Abort()
		return err
	}
	return o.up.Close()
}

func (o *objectWriter) Abort() { o.up.Abort() }

func (o *objectWriter) digest() string { return hex.EncodeToString(o.hash.Sum(nil)) }

// objectReader: download → decrypt → gunzip → hash.
type objectReader struct {
	body io.ReadCloser
	gz   *gzip.Reader
	hash hash.Hash
	n    uint64
}

func (b *builtinEngine) openObject(ctx context.Context, key string) (*objectReader, error) {
	body, err := b.s3.GetObject(ctx, key)
	if err != nil {
		return nil, err
	}
	dec, err := NewDecryptReader(body, b.key)
	if err != nil {
		body.Close()
		return nil, err
	}
	gz, err := gzip.NewReader(dec)
	if err != nil {
		body.Close()
		if errors.Is(err, ErrDecrypt) {
			return nil, err
		}
		return nil, fmt.Errorf("%s: %w", key, err)
	}
	gz.Multistream(false)
	return &objectReader{body: body, gz: gz, hash: sha256.New()}, nil
}

func (o *objectReader) Read(p []byte) (int, error) {
	n, err := o.gz.Read(p)
	o.hash.Write(p[:n])
	o.n += uint64(n)
	return n, err
}

func (o *objectReader) Close() error { return o.body.Close() }

func (o *objectReader) digest() string { return hex.EncodeToString(o.hash.Sum(nil)) }

// drain reads the rest of the stream (so the digest covers everything and
// the final authenticated chunk is checked).
func (o *objectReader) drain() error {
	_, err := io.Copy(io.Discard, o)
	return err
}

func (b *builtinEngine) Run(ctx context.Context, r *agentv1.RunBackup, progress ProgressFunc) (*agentv1.BackupRunResult, error) {
	started := b.s.now()
	snap := r.GetSnapshotId()
	prefix := b.snapPrefix(snap)
	m := manifest{Format: manifestFormat, SnapshotID: snap, JobID: b.job, Hostname: b.s.hostname(), Started: started.UTC()}
	res := &agentv1.BackupRunResult{SnapshotId: snap, StartedAt: ts(started)}
	var written []string
	fail := func(err error) (*agentv1.BackupRunResult, error) {
		// Remove what was uploaded; the snapshot never became visible
		// (no manifest), so this is cleanup only.
		cctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		for _, k := range written {
			_ = b.s3.DeleteObject(cctx, k)
		}
		return nil, err
	}
	n := len(r.GetSources())
	for i, src := range r.GetSources() {
		if err := ctx.Err(); err != nil {
			return fail(err)
		}
		pct := uint32(i * 100 / n)
		progress(fmt.Sprintf("backup %s", src.GetLabel()), pct)
		ms := manifestSource{Label: src.GetLabel()}
		switch v := src.GetSource().(type) {
		case *agentv1.BackupSource_Directory:
			ms.Kind, ms.Path = "directory", v.Directory.GetPath()
			ms.Object = strconv.Itoa(i) + ".tar.gz.enc"
			ms.SumsObject = strconv.Itoa(i) + ".sums.gz.enc"
			resolved, err := resolveUnderDenied(v.Directory.GetPath(), b.s.cfg.AllowedRoots, b.s.cfg.deniedPaths())
			if err != nil {
				return fail(fmt.Errorf("source %s: %w", src.GetLabel(), err))
			}
			if fi, err := os.Stat(resolved); err != nil || !fi.IsDir() {
				return fail(fmt.Errorf("source %s: %s is not a directory", src.GetLabel(), v.Directory.GetPath()))
			}
			ow, err := b.newObject(ctx, prefix+ms.Object)
			if err != nil {
				return fail(fmt.Errorf("source %s: %w", src.GetLabel(), err))
			}
			written = append(written, prefix+ms.Object)
			st, sums, err := writeTarWithDenied(ctx, ow, resolved, v.Directory.GetInclude(), v.Directory.GetExclude(), b.s.cfg.deniedPaths(), b.s.cfg.MaxFilesPerSource,
				func(files, bytes uint64) { progress(fmt.Sprintf("backup %s: %d files", src.GetLabel(), files), pct) })
			if err != nil {
				ow.Abort()
				return fail(fmt.Errorf("source %s: %w", src.GetLabel(), err))
			}
			if err := ow.Close(); err != nil {
				return fail(fmt.Errorf("source %s: upload: %w", src.GetLabel(), err))
			}
			ms.Files, ms.Bytes, ms.StoredBytes, ms.StreamSHA256 = st.Files, st.Bytes, uint64(ow.up.Written()), ow.digest()
			for _, w := range st.Warnings {
				res.Warnings = append(res.Warnings, src.GetLabel()+": "+w)
			}
			sw, err := b.newObject(ctx, prefix+ms.SumsObject)
			if err != nil {
				return fail(err)
			}
			written = append(written, prefix+ms.SumsObject)
			bw := bufio.NewWriter(sw)
			enc := json.NewEncoder(bw)
			for _, s := range sums {
				if err := enc.Encode(s); err != nil {
					sw.Abort()
					return fail(err)
				}
			}
			if err := bw.Flush(); err != nil {
				sw.Abort()
				return fail(err)
			}
			if err := sw.Close(); err != nil {
				return fail(err)
			}
			ms.StoredBytes += uint64(sw.up.Written())
		case *agentv1.BackupSource_Database:
			d := v.Database
			ms.Kind, ms.DBKind, ms.DBName = "database", d.GetKind().String(), d.GetName()
			ms.Object = strconv.Itoa(i) + ".sql.gz.enc"
			ow, err := b.newObject(ctx, prefix+ms.Object)
			if err != nil {
				return fail(fmt.Errorf("source %s: %w", src.GetLabel(), err))
			}
			written = append(written, prefix+ms.Object)
			if err := b.s.dumpDatabase(ctx, d, ow); err != nil {
				ow.Abort()
				return fail(fmt.Errorf("source %s: %w", src.GetLabel(), err))
			}
			if err := ow.Close(); err != nil {
				return fail(fmt.Errorf("source %s: upload: %w", src.GetLabel(), err))
			}
			ms.Files, ms.Bytes, ms.StoredBytes, ms.StreamSHA256 = 1, ow.count, uint64(ow.up.Written()), ow.digest()
		}
		m.Sources = append(m.Sources, ms)
		res.Sources = append(res.Sources, &agentv1.BackupSourceResult{Label: ms.Label, Files: ms.Files, Bytes: ms.Bytes, Digest: ms.StreamSHA256})
	}
	m.Finished = b.s.now().UTC()
	if err := b.putManifest(ctx, prefix, m); err != nil {
		return fail(fmt.Errorf("write manifest: %w", err))
	}
	res.Files, res.Bytes, res.StoredBytes = m.totals()
	res.FinishedAt = ts(b.s.now())
	progress("done", 100)
	return res, nil
}

func (b *builtinEngine) putManifest(ctx context.Context, prefix string, m manifest) error {
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	ew, err := NewEncryptWriter(&buf, b.key)
	if err != nil {
		return err
	}
	if _, err := ew.Write(data); err != nil {
		return err
	}
	if err := ew.Close(); err != nil {
		return err
	}
	return b.s3.PutObject(ctx, prefix+"manifest.enc", buf.Bytes())
}

func (b *builtinEngine) getManifest(ctx context.Context, snap string) (manifest, error) {
	data, err := b.s3.GetSmall(ctx, b.snapPrefix(snap)+"manifest.enc", b.s.cfg.MaxManifestBytes)
	if err != nil {
		if IsNotFound(err) {
			return manifest{}, fmt.Errorf("snapshot %s not found or incomplete", snap)
		}
		return manifest{}, err
	}
	dr, err := NewDecryptReader(bytes.NewReader(data), b.key)
	if err != nil {
		return manifest{}, err
	}
	plain, err := io.ReadAll(dr)
	if err != nil {
		return manifest{}, err
	}
	var m manifest
	if err := json.Unmarshal(plain, &m); err != nil {
		return manifest{}, fmt.Errorf("manifest: %w", err)
	}
	if m.Format != manifestFormat || m.SnapshotID != snap || m.JobID != b.job {
		return manifest{}, errors.New("manifest does not belong to this snapshot")
	}
	for _, s := range m.Sources {
		if strings.Contains(s.Object, "/") || strings.Contains(s.SumsObject, "/") {
			return manifest{}, errors.New("manifest: invalid object name")
		}
	}
	return m, nil
}

// snapshotIDs lists the snapshot ids below the job (newest first for
// UUIDv7 ids).
func (b *builtinEngine) snapshotIDs(ctx context.Context, limit int) ([]string, error) {
	lr, err := b.s3.List(ctx, b.base+"/snapshots/", "/", limit)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, p := range lr.Prefixes {
		id := strings.TrimSuffix(strings.TrimPrefix(p, b.base+"/snapshots/"), "/")
		if uuidRe.MatchString(id) {
			ids = append(ids, id)
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(ids)))
	return ids, nil
}

func (b *builtinEngine) List(ctx context.Context, r *agentv1.ListBackupSnapshots) (*agentv1.BackupSnapshotList, error) {
	limit := int(r.GetLimit())
	if limit <= 0 || limit > b.s.cfg.MaxSnapshotsList {
		limit = b.s.cfg.MaxSnapshotsList
	}
	ids, err := b.snapshotIDs(ctx, 100000)
	if err != nil {
		return nil, err
	}
	out := &agentv1.BackupSnapshotList{}
	for _, id := range ids {
		if len(out.Snapshots) >= limit {
			out.Truncated = true
			break
		}
		m, err := b.getManifest(ctx, id)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			continue // incomplete or foreign
		}
		files, by, stored := m.totals()
		snap := &agentv1.BackupSnapshot{Id: id, Time: ts(m.Started), Engine: agentv1.BackupEngine_BACKUP_ENGINE_BUILTIN,
			Hostname: m.Hostname, Files: files, Bytes: by, StoredBytes: stored}
		for _, s := range m.Sources {
			snap.SourceLabels = append(snap.SourceLabels, s.Label)
		}
		out.Snapshots = append(out.Snapshots, snap)
	}
	return out, nil
}

func safeLabel(l string) string {
	var b strings.Builder
	for _, r := range l {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	s := strings.Trim(b.String(), ".")
	if s == "" {
		s = "source"
	}
	if len(s) > 120 {
		s = s[:120]
	}
	sum := sha256.Sum256([]byte(l))
	return s + "-" + hex.EncodeToString(sum[:8])
}

// selectDirSources returns the directory sources to restore.
func selectDirSources(m manifest, labels []string) ([]manifestSource, error) {
	var out []manifestSource
	want := map[string]bool{}
	for _, l := range labels {
		want[l] = true
	}
	for _, s := range m.Sources {
		if s.Kind == "directory" && (len(labels) == 0 || want[s.Label]) {
			out = append(out, s)
			delete(want, s.Label)
		}
	}
	for l := range want {
		return nil, fmt.Errorf("snapshot has no directory source %q", l)
	}
	return out, nil
}

// subRoot opens the extraction root of a source: the target itself for a
// single source, else a subdirectory named after the label.
func subRoot(root *os.Root, label string, multi bool) (*os.Root, error) {
	if !multi {
		return root, nil
	}
	name := safeLabel(label)
	if err := root.Mkdir(name, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	return root.OpenRoot(name)
}

func (b *builtinEngine) Restore(ctx context.Context, r *agentv1.RestoreBackup, progress ProgressFunc) (*agentv1.BackupRestoreResult, error) {
	snap := r.GetSnapshotId()
	m, err := b.getManifest(ctx, snap)
	if err != nil {
		return nil, err
	}
	res := &agentv1.BackupRestoreResult{SnapshotId: r.GetSnapshotId()}
	if r.GetTargetPath() != "" {
		dirs, err := selectDirSources(m, r.GetSourceLabels())
		if err != nil {
			return nil, err
		}
		root, _, err := prepareTargetWithDenied(r.GetTargetPath(), b.s.cfg.RestoreRoots, b.s.cfg.deniedPaths(), r.GetOverwrite())
		if err != nil {
			return nil, err
		}
		defer root.Close()
		for _, src := range dirs {
			progress("restore "+src.Label, 0)
			sr, err := subRoot(root, src.Label, len(dirs) > 1)
			if err != nil {
				return nil, err
			}
			st, err := b.extract(ctx, snap, src, sr, extractOptions{Overwrite: r.GetOverwrite(), Chown: os.Geteuid() == 0})
			if sr != root {
				sr.Close()
			}
			if err != nil {
				return nil, fmt.Errorf("restore %s: %w", src.Label, err)
			}
			res.Files += st.Files
			res.Bytes += st.Bytes
			for _, w := range st.Warnings {
				res.Warnings = append(res.Warnings, src.Label+": "+w)
			}
		}
	}
	for _, d := range r.GetDatabases() {
		src, err := findDBSource(m, d.GetSourceLabel())
		if err != nil {
			return nil, err
		}
		progress("restore database "+d.GetTarget().GetName(), 0)
		if err := b.restoreDB(ctx, snap, src, d.GetTarget(), d.GetTarget().GetName(), d.GetCreate()); err != nil {
			return nil, fmt.Errorf("restore %s: %w", src.Label, err)
		}
		res.Databases = append(res.Databases, d.GetTarget().GetName())
	}
	progress("done", 100)
	return res, nil
}

func findDBSource(m manifest, label string) (manifestSource, error) {
	for _, s := range m.Sources {
		if s.Label == label {
			if s.Kind != "database" {
				return manifestSource{}, fmt.Errorf("source %q is not a database", label)
			}
			return s, nil
		}
	}
	return manifestSource{}, fmt.Errorf("snapshot has no source %q", label)
}

// extract restores one directory source and verifies the stream digest.
func (b *builtinEngine) extract(ctx context.Context, snap string, src manifestSource, root *os.Root, o extractOptions) (archiveStats, error) {
	or, err := b.openObject(ctx, b.snapPrefix(snap)+src.Object)
	if err != nil {
		return archiveStats{}, err
	}
	defer or.Close()
	st, err := extractTar(ctx, or, root, o)
	if err != nil {
		return st, err
	}
	if err := or.drain(); err != nil {
		return st, err
	}
	if or.digest() != src.StreamSHA256 {
		return st, errors.New("archive checksum mismatch")
	}
	return st, nil
}

func (b *builtinEngine) restoreDB(ctx context.Context, snap string, src manifestSource, conn *agentv1.BackupDatabaseSource, name string, create bool) error {
	if src.DBKind != conn.GetKind().String() {
		return fmt.Errorf("database kind mismatch: snapshot has %s", src.DBKind)
	}
	if create {
		if err := b.s.createDatabase(ctx, conn, name); err != nil {
			return err
		}
	}
	or, err := b.openObject(ctx, b.snapPrefix(snap)+src.Object)
	if err != nil {
		return err
	}
	defer or.Close()
	if err := b.s.loadDatabase(ctx, conn, name, or); err != nil {
		return err
	}
	if err := or.drain(); err != nil {
		return err
	}
	if or.digest() != src.StreamSHA256 {
		return errors.New("dump checksum mismatch")
	}
	return nil
}

func (b *builtinEngine) loadSums(ctx context.Context, snap string, src manifestSource) (map[string]FileSum, error) {
	or, err := b.openObject(ctx, b.snapPrefix(snap)+src.SumsObject)
	if err != nil {
		return nil, err
	}
	defer or.Close()
	out := map[string]FileSum{}
	dec := json.NewDecoder(or)
	for {
		var s FileSum
		err := dec.Decode(&s)
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		if len(out) >= b.s.cfg.MaxFilesPerSource {
			return nil, errors.New("checksum list too long")
		}
		out[s.Path] = s
	}
}

func randomIdent(prefix string) string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return prefix + hex.EncodeToString(b[:])
}

func (b *builtinEngine) RestoreTest(ctx context.Context, r *agentv1.BackupRestoreTest, progress ProgressFunc) (*agentv1.BackupRestoreTestResult, error) {
	snap := r.GetSnapshotId()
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
	m, err := b.getManifest(ctx, r.GetSnapshotId())
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		add(&agentv1.BackupCheck{Label: "manifest", Message: err.Error()})
		return res, nil
	}
	add(&agentv1.BackupCheck{Label: "manifest", Ok: true, Message: fmt.Sprintf("%d sources", len(m.Sources))})
	tmp, err := b.s.tempDir("restore-test-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	conns := map[string]*agentv1.BackupDatabaseSource{}
	for _, d := range r.GetDatabases() {
		conns[d.GetSourceLabel()] = d.GetTarget()
	}
	for i, src := range m.Sources {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		progress("verify "+src.Label, uint32(i*100/len(m.Sources)))
		switch src.Kind {
		case "directory":
			add(b.testDirectory(ctx, snap, src, filepath.Join(tmp, strconv.Itoa(i))))
		case "database":
			add(b.testDatabase(ctx, snap, src, conns[src.Label]))
		default:
			add(&agentv1.BackupCheck{Label: src.Label, Message: "unknown source kind"})
		}
	}
	return res, nil
}

func (b *builtinEngine) testDirectory(ctx context.Context, snap string, src manifestSource, dir string) *agentv1.BackupCheck {
	c := &agentv1.BackupCheck{Label: src.Label}
	if err := os.Mkdir(dir, 0o700); err != nil {
		c.Message = err.Error()
		return c
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		c.Message = err.Error()
		return c
	}
	defer root.Close()
	got := map[string]FileSum{}
	st, err := b.extract(ctx, snap, src, root, extractOptions{Sums: got})
	if err != nil {
		c.Message = err.Error()
		return c
	}
	want, err := b.loadSums(ctx, snap, src)
	if err != nil {
		c.Message = "checksum list: " + err.Error()
		return c
	}
	var bad []string
	for p, w := range want {
		g, ok := got[p]
		if !ok {
			bad = append(bad, p+" missing")
		} else if g.SHA256 != w.SHA256 || g.Size != w.Size {
			bad = append(bad, p+" differs")
		}
	}
	if len(got) != len(want) {
		bad = append(bad, fmt.Sprintf("%d files restored, %d expected", len(got), len(want)))
	}
	c.Files, c.Bytes = st.Files, st.Bytes
	if len(bad) > 0 {
		sort.Strings(bad)
		if len(bad) > 10 {
			bad = append(bad[:10], fmt.Sprintf("… %d more", len(bad)-10))
		}
		c.Message = "checksum mismatch: " + strings.Join(bad, ", ")
		return c
	}
	c.Ok = true
	c.Message = fmt.Sprintf("%d files verified", st.Files)
	return c
}

func (b *builtinEngine) testDatabase(ctx context.Context, snap string, src manifestSource, conn *agentv1.BackupDatabaseSource) *agentv1.BackupCheck {
	c := &agentv1.BackupCheck{Label: src.Label, Files: 1}
	if conn == nil {
		or, err := b.openObject(ctx, b.snapPrefix(snap)+src.Object)
		if err != nil {
			c.Message = err.Error()
			return c
		}
		defer or.Close()
		if err := or.drain(); err != nil {
			c.Message = err.Error()
			return c
		}
		if or.digest() != src.StreamSHA256 {
			c.Message = "dump checksum mismatch"
			return c
		}
		c.Ok, c.Bytes, c.Message = true, or.n, "dump checksum verified (no test database configured)"
		return c
	}
	name := randomIdent("zd_restore_test_")
	tconn := cloneDB(conn)
	tconn.Name = name
	err := b.restoreDB(ctx, snap, src, tconn, name, true)
	// Always drop the temporary database (independent of ctx).
	dctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if derr := b.s.dropDatabase(dctx, tconn, name); derr != nil && err == nil {
		c.Message = "restored, but dropping the temporary database failed: " + derr.Error()
	}
	if err != nil {
		c.Message = err.Error()
		return c
	}
	c.Ok, c.Bytes = true, src.Bytes
	if c.Message == "" {
		c.Message = "restored into a temporary database and verified"
	}
	return c
}

// uuidTime returns the timestamp of a UUIDv7.
func uuidTime(id string) (time.Time, bool) {
	if !uuidRe.MatchString(id) || id[14] != '7' {
		return time.Time{}, false
	}
	h := strings.ReplaceAll(id, "-", "")[:12]
	ms, err := strconv.ParseInt(h, 16, 64)
	if err != nil {
		return time.Time{}, false
	}
	return time.UnixMilli(ms).UTC(), true
}

func (b *builtinEngine) Prune(ctx context.Context, r *agentv1.PruneBackups) (*agentv1.BackupPruneResult, error) {
	ids, err := b.snapshotIDs(ctx, 100000)
	if err != nil {
		return nil, err
	}
	var snaps []SnapshotTime
	for _, id := range ids {
		t, ok := uuidTime(id)
		if !ok {
			m, err := b.getManifest(ctx, id)
			if err != nil {
				continue
			}
			t = m.Started
		}
		snaps = append(snaps, SnapshotTime{ID: id, Time: t})
	}
	keep, remove := ApplyRetention(snaps, r.GetRetention())
	res := &agentv1.BackupPruneResult{}
	for _, k := range keep {
		res.Kept = append(res.Kept, k.ID)
	}
	for _, x := range remove {
		if !r.GetDryRun() {
			if err := b.deleteSnapshot(ctx, x.ID); err != nil {
				return nil, fmt.Errorf("delete snapshot %s: %w", x.ID, err)
			}
		}
		res.Removed = append(res.Removed, x.ID)
	}
	return res, nil
}

// deleteSnapshot removes the manifest first (the snapshot disappears
// atomically from listings), then the data objects.
func (b *builtinEngine) deleteSnapshot(ctx context.Context, id string) error {
	p := b.snapPrefix(id)
	if err := b.s3.DeleteObject(ctx, p+"manifest.enc"); err != nil {
		return err
	}
	lr, err := b.s3.List(ctx, p, "", 100000)
	if err != nil {
		return err
	}
	for _, o := range lr.Keys {
		if err := b.s3.DeleteObject(ctx, o.Key); err != nil {
			return err
		}
	}
	return nil
}

func ts(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t)
}
