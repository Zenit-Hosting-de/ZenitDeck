// Package helm implements chart repositories, chart browsing and Helm
// release management for the panel (docs/ARCHITECTURE.md 5, 6.2; SECURITY.md
// 4.4) with the Helm SDK (helm.sh/helm/v3/pkg/action).
//
// # Identity
//
// Every Kubernetes request runs through the cluster tunnel impersonated as
// the acting ZenitDeck user (tunnel.Factory.UserConfig), also listing and
// reading releases, so Kubernetes RBAC decides what a user sees and changes;
// readonly clusters refuse writes in the cluster agent. Jobs keep the
// requesting user (payload) and act as that user.
//
// # Repositories
//
// helm_repositories holds https:// chart repositories (http:// only with
// helm.allow_http) and oci:// registries (helm.allow_oci). Credentials are
// envelope encrypted (panel/internal/crypto, associated data per row) and
// only sent to the repository's origin. The index of an HTTP repository is
// fetched by the job "helm.index_refresh" (on add, on demand and every
// helm.index_refresh_interval), trimmed and stored gzip compressed in
// helm_repository_indexes; decoded indexes are cached in memory by digest.
// Downloads are size limited (index, chart archive, decompressed chart),
// chart digests from the index are verified, local file charts and
// dependency downloads are never used (subcharts must be bundled).
//
// # Releases
//
// Install and upgrade are planned first: a server side dry run renders the
// chart and the plan returns the manifest diff (Secret data redacted) and a
// digest over the inputs (cluster, namespace, release, chart digest, values,
// base revision). The apply job ("helm.install"/"helm.upgrade") recomputes
// the digest and refuses to run if anything changed. Rollback and uninstall
// are jobs as well. User supplied values may contain secrets: they are kept
// envelope encrypted in helm_operation_values for the job only (deleted when
// it ends) and audit entries contain only their hash, size and key paths.
package helm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path"
	"sort"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"helm.sh/helm/v3/pkg/action"
	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/chart/loader"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
)

// Auditor writes audit entries (*audit.Logger).
type Auditor interface {
	Write(ctx context.Context, e audit.Entry) error
}

// Deps are the collaborators of the service.
type Deps struct {
	// DB is the pool (*pgxpool.Pool).
	DB     sqlc.DBTX
	Sealer Sealer
	// Configs builds impersonated Helm configurations (TunnelConfigs).
	Configs ActionConfigs
	Audit   Auditor
	Config  Config
	// HTTPClient optionally supplies the transport for repository downloads.
	HTTPClient *http.Client
	// Users optionally overrides DB-backed actor re-resolution for async jobs.
	Users UserResolver
	Log   *slog.Logger
}

// Service is the Helm service.
type Service struct {
	cfg      Config
	db       sqlc.DBTX
	sealer   Sealer
	audit    Auditor
	users    UserResolver
	log      *slog.Logger
	fetch    *Fetcher
	indexes  *indexCache
	charts   *chartCache
	Releases *Releases
}

var loaderLimitsOnce sync.Once

// New returns the service.
func New(d Deps) (*Service, error) {
	if d.DB == nil || d.Sealer == nil || d.Configs == nil || d.Audit == nil {
		return nil, errors.New("helm: DB, Sealer, Configs and Audit are required")
	}
	if err := d.Config.Validate(); err != nil {
		return nil, err
	}
	if d.Log == nil {
		d.Log = slog.Default()
	}
	// The Helm loader limits are process wide; the panel is their only user.
	loaderLimitsOnce.Do(func() { loader.MaxDecompressedChartSize = d.Config.MaxChartDecompressedBytes })
	users := d.Users
	if users == nil {
		users = dbUserResolver{db: d.DB}
	}
	return &Service{
		cfg: d.Config, db: d.DB, sealer: d.Sealer, audit: d.Audit, users: users, log: d.Log,
		fetch:    NewFetcher(d.Config, d.HTTPClient),
		indexes:  newIndexCache(),
		charts:   newChartCache(d.Config.ChartCacheEntries, d.Config.ChartCacheTTL.Duration),
		Releases: &Releases{Configs: d.Configs, Config: d.Config},
	}, nil
}

// Config returns the configuration.
func (s *Service) Config() Config { return s.cfg }

func (s *Service) q() *sqlc.Queries { return sqlc.New(s.db) }

func isUniqueViolation(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "23505"
}

// credentials decrypts the credentials of a repository.
func (s *Service) credentials(r Repository) (*Credentials, error) {
	return OpenCredentials(s.sealer, r.Row)
}

// --- index ---------------------------------------------------------------------

// maxDecodedIndexFactor bounds the decoded cached index relative to
// max_index_bytes (the trimmed JSON is smaller than the YAML).
const maxDecodedIndexFactor = 2

// Index returns the cached index of an HTTP repository.
func (s *Service) Index(ctx context.Context, repoID uuid.UUID) (*Index, error) {
	q := s.q()
	digest, err := q.GetHelmRepositoryIndexDigest(ctx, repoID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && digest == "") {
		return nil, ErrNoIndex
	} else if err != nil {
		return nil, err
	}
	if ix, ok := s.indexes.get(repoID, digest); ok {
		return ix, nil
	}
	row, err := q.GetHelmRepositoryIndex(ctx, repoID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && len(row.Content) == 0) {
		return nil, ErrNoIndex
	} else if err != nil {
		return nil, err
	}
	ix, err := decodeIndex(row.Content, s.cfg.MaxIndexBytes*maxDecodedIndexFactor)
	if err != nil {
		return nil, fmt.Errorf("decode cached index: %w", err)
	}
	s.indexes.put(repoID, row.Digest, ix)
	return ix, nil
}

// RefreshIndex downloads the index of an HTTP repository and stores it. A
// failure is recorded (the previous index stays usable).
func (s *Service) RefreshIndex(ctx context.Context, repoID uuid.UUID) (charts, versions int, err error) {
	r, err := s.GetRepository(ctx, repoID)
	if err != nil {
		return 0, 0, err
	}
	if r.OCI {
		return 0, 0, invalidf("OCI registries have no index")
	}
	cred, err := s.credentials(r)
	if err != nil {
		return 0, 0, err
	}
	ix, err := s.fetch.FetchIndex(ctx, r.URL, cred)
	if err != nil {
		s.log.Error("refresh helm index failed", "repository", r.Name, "err", err)
		msg := sanitizeIndexError(err)
		if serr := s.q().SetHelmRepositoryIndexError(context.WithoutCancel(ctx), sqlc.SetHelmRepositoryIndexErrorParams{
			RepositoryID: repoID, LastError: msg}); serr != nil {
			s.log.Error("store helm index error", "repository", r.Name, "err", serr)
		}
		return 0, 0, err
	}
	content, digest, err := encodeIndex(ix)
	if err != nil {
		return 0, 0, err
	}
	charts, versions = ix.Counts()
	if err := s.q().SaveHelmRepositoryIndex(ctx, sqlc.SaveHelmRepositoryIndexParams{
		RepositoryID: repoID, Content: content, Digest: digest,
		ChartCount: int32(min(charts, 1<<30)), VersionCount: int32(min(versions, 1<<30)), //nolint:gosec // bounded
	}); err != nil {
		return 0, 0, err
	}
	s.indexes.put(repoID, digest, ix)
	return charts, versions, nil
}

// RefreshAll refreshes the indexes of all HTTP repositories (errors of single
// repositories are collected; the others are still refreshed).
func (s *Service) RefreshAll(ctx context.Context) error {
	rows, err := s.q().ListHelmRepositories(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, r := range rows {
		if r.Oci {
			continue
		}
		if _, _, err := s.RefreshIndex(ctx, r.ID); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			errs = append(errs, fmt.Errorf("%s: %w", r.Name, err))
		}
	}
	return errors.Join(errs...)
}

// Search searches the cached indexes (repoID uuid.Nil: all repositories).
func (s *Service) Search(ctx context.Context, query string, repoID uuid.UUID, includeDeprecated bool, limit int) ([]SearchResult, bool, error) {
	rows, err := s.q().ListHelmRepositories(ctx)
	if err != nil {
		return nil, false, err
	}
	var out []SearchResult
	for _, r := range rows {
		if r.Oci || (repoID != uuid.Nil && r.ID != repoID) {
			continue
		}
		ix, err := s.Index(ctx, r.ID)
		if errors.Is(err, ErrNoIndex) {
			continue
		} else if err != nil {
			return nil, false, err
		}
		for _, cv := range ix.search(query, includeDeprecated) {
			out = append(out, SearchResult{RepositoryID: r.ID, RepositoryName: r.Name, Latest: cv})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Latest.Name != out[j].Latest.Name {
			return out[i].Latest.Name < out[j].Latest.Name
		}
		return out[i].RepositoryName < out[j].RepositoryName
	})
	if len(out) > limit {
		return out[:limit], true, nil
	}
	return out, false, nil
}

// --- charts --------------------------------------------------------------------

// ChartRef selects a chart of a repository ("" version: latest stable).
type ChartRef struct {
	RepositoryID uuid.UUID `json:"repository_id"`
	Chart        string    `json:"chart"`
	Version      string    `json:"version,omitempty"`
}

// Validate checks the reference.
func (r ChartRef) Validate() error {
	if r.RepositoryID == uuid.Nil {
		return invalidf("repository_id is required")
	}
	if err := ValidateChartName(r.Chart); err != nil {
		return err
	}
	if r.Version != "" {
		return ValidateVersion(r.Version)
	}
	return nil
}

// LoadedChart is a downloaded, parsed chart.
type LoadedChart struct {
	Chart        *chart.Chart
	RepositoryID uuid.UUID
	Repository   string
	Name         string
	Version      string
	// Digest of the archive ("sha256:<hex>").
	Digest     string
	Deprecated bool
	// Versions known for the chart, newest first (GetChart).
	Versions []ChartVersion
}

// LoadChart resolves and downloads a chart (cached for a while).
func (s *Service) LoadChart(ctx context.Context, ref ChartRef) (*LoadedChart, error) {
	if err := ref.Validate(); err != nil {
		return nil, err
	}
	r, err := s.GetRepository(ctx, ref.RepositoryID)
	if err != nil {
		return nil, err
	}
	cred, err := s.credentials(r)
	if err != nil {
		return nil, err
	}
	lc := &LoadedChart{RepositoryID: r.ID, Repository: r.Name, Name: ref.Chart}
	var entry ChartVersion
	if r.OCI {
		tags, err := s.fetch.OCIVersions(ctx, r.URL, ref.Chart, cred, s.cfg.MaxVersions)
		if err != nil {
			return nil, err
		}
		for _, t := range tags {
			lc.Versions = append(lc.Versions, ChartVersion{Name: ref.Chart, Version: t})
		}
		ix := &Index{Charts: map[string][]ChartVersion{ref.Chart: lc.Versions}}
		var ok bool
		if entry, ok = ix.Find(ref.Chart, ref.Version); !ok {
			return nil, fmt.Errorf("%w: chart %s version %q", ErrNotFound, ref.Chart, ref.Version)
		}
	} else {
		ix, err := s.Index(ctx, r.ID)
		if err != nil {
			return nil, err
		}
		var ok bool
		if entry, ok = ix.Find(ref.Chart, ref.Version); !ok {
			return nil, fmt.Errorf("%w: chart %s version %q", ErrNotFound, ref.Chart, ref.Version)
		}
		vs := ix.Charts[ref.Chart]
		lc.Versions = vs[:min(len(vs), s.cfg.MaxVersions)]
		lc.Deprecated = entry.Deprecated
	}
	lc.Version = entry.Version

	key := r.ID.String() + "/" + r.URL + "/" + ref.Chart + "/" + entry.Version
	data, digest, ok := s.charts.get(key)
	if !ok {
		if r.OCI {
			data, digest, err = s.fetch.PullOCIChart(ctx, r.URL, ref.Chart, entry.Version, cred)
		} else {
			data, digest, err = s.fetch.DownloadHTTPChart(ctx, r.URL, entry, cred)
		}
		if err != nil {
			return nil, err
		}
		s.charts.put(key, data, digest)
	}
	ch, err := LoadArchive(data)
	if err != nil {
		return nil, err
	}
	if ch.Metadata.Name != ref.Chart {
		return nil, fmt.Errorf("downloaded chart is %q, not %q", clip(ch.Metadata.Name, 100), ref.Chart)
	}
	lc.Chart, lc.Digest = ch, digest
	if ch.Metadata.Deprecated {
		lc.Deprecated = true
	}
	return lc, nil
}

// LoadArchive parses a chart archive (no local files, no dependency
// downloads: declared dependencies must be bundled).
func LoadArchive(data []byte) (*chart.Chart, error) {
	ch, err := loader.LoadArchive(bytes.NewReader(data))
	if err != nil {
		return nil, invalidf("chart archive cannot be loaded: %s", shortErr(err))
	}
	if ch.Metadata == nil {
		return nil, invalidf("chart has no metadata")
	}
	if len(ch.Metadata.Dependencies) > 0 {
		if err := action.CheckDependencies(ch, ch.Metadata.Dependencies); err != nil {
			return nil, invalidf("chart dependencies are not bundled: %s", shortErr(err))
		}
	}
	return ch, nil
}

// ChartDetails are shown by GetChart.
type ChartDetails struct {
	*LoadedChart
	ValuesYAML      string
	ValuesTruncated bool
	Readme          string
	ReadmeTruncated bool
}

// ChartDetails loads a chart version with its default values and README.
func (s *Service) ChartDetails(ctx context.Context, ref ChartRef) (*ChartDetails, error) {
	lc, err := s.LoadChart(ctx, ref)
	if err != nil {
		return nil, err
	}
	d := &ChartDetails{LoadedChart: lc}
	for _, f := range lc.Chart.Raw {
		if f.Name == "values.yaml" {
			d.ValuesYAML, d.ValuesTruncated = clipText(string(f.Data), s.cfg.MaxTextBytes)
		}
	}
	best := ""
	for _, f := range lc.Chart.Files {
		n := strings.ToLower(f.Name)
		if path.Dir(n) != "." {
			continue
		}
		if n == "readme.md" || (best == "" && (n == "readme" || n == "readme.txt" || n == "readme.rst")) {
			best = f.Name
			d.Readme, d.ReadmeTruncated = clipText(string(f.Data), s.cfg.MaxTextBytes)
		}
	}
	return d, nil
}

// ClipText bounds a text for the API (valid UTF-8); it reports truncation.
func ClipText(s string, n int) (string, bool) { return clipText(s, n) }

// clipText bounds a text for the API.
func clipText(s string, n int) (string, bool) {
	if len(s) <= n {
		return s, false
	}
	return clip(s, n), true
}
