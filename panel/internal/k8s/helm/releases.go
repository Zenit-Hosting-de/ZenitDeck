package helm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"helm.sh/helm/v3/pkg/action"
	"helm.sh/helm/v3/pkg/release"
	"helm.sh/helm/v3/pkg/storage/driver"
	"sigs.k8s.io/yaml"
)

// RepositoryLabel is the release label naming the ZenitDeck repository a
// release was installed from.
const RepositoryLabel = "zenitdeck.io/helm-repository"

// Releases runs Helm actions with impersonated configurations.
type Releases struct {
	Configs ActionConfigs
	Config  Config
}

func discardLog(string, ...any) {}

// Target names a release.
type Target struct {
	ClusterID uuid.UUID `json:"cluster_id"`
	Namespace string    `json:"namespace"`
	Release   string    `json:"release"`
}

// Validate checks the target.
func (t Target) Validate() error {
	if t.ClusterID == uuid.Nil {
		return invalidf("cluster_id is required")
	}
	if err := ValidateNamespace(t.Namespace); err != nil {
		return err
	}
	return ValidateReleaseName(t.Release)
}

func (r *Releases) config(ctx context.Context, clusterID uuid.UUID, namespace string, user User, log action.DebugLog) (*action.Configuration, error) {
	if log == nil {
		log = discardLog
	}
	return r.Configs.For(ctx, clusterID, namespace, user, log)
}

// IsNotFound reports whether err means that a release (revision) does not
// exist.
func IsNotFound(err error) bool {
	return errors.Is(err, driver.ErrReleaseNotFound) || errors.Is(err, ErrNotFound) ||
		(err != nil && strings.Contains(err.Error(), "release: not found"))
}

// List returns the releases of a cluster (namespace "": all namespaces) the
// user can see, sorted by namespace and name, at most Config.MaxReleases.
func (r *Releases) List(ctx context.Context, clusterID uuid.UUID, namespace string, user User, allStates bool) ([]*release.Release, bool, error) {
	if namespace != "" {
		if err := ValidateNamespace(namespace); err != nil {
			return nil, false, err
		}
	}
	cfg, err := r.config(ctx, clusterID, namespace, user, nil)
	if err != nil {
		return nil, false, err
	}
	l := action.NewList(cfg)
	l.AllNamespaces = namespace == ""
	l.All = allStates
	if !allStates {
		l.Deployed, l.Failed, l.Pending, l.Uninstalling = true, true, true, true
	}
	l.SetStateMask()
	l.Limit = r.Config.MaxReleases + 1
	rels, err := l.Run()
	if err != nil {
		return nil, false, err
	}
	sort.SliceStable(rels, func(i, j int) bool {
		if rels[i].Namespace != rels[j].Namespace {
			return rels[i].Namespace < rels[j].Namespace
		}
		return rels[i].Name < rels[j].Name
	})
	if len(rels) > r.Config.MaxReleases {
		return rels[:r.Config.MaxReleases], true, nil
	}
	return rels, false, nil
}

// Get returns a revision (0: latest) and the history (newest first, at most
// Config.MaxHistory).
func (r *Releases) Get(ctx context.Context, t Target, revision int, user User) (*release.Release, []*release.Release, error) {
	if err := t.Validate(); err != nil {
		return nil, nil, err
	}
	cfg, err := r.config(ctx, t.ClusterID, t.Namespace, user, nil)
	if err != nil {
		return nil, nil, err
	}
	g := action.NewGet(cfg)
	g.Version = revision
	rel, err := g.Run(t.Release)
	if err != nil {
		return nil, nil, err
	}
	h := action.NewHistory(cfg)
	h.Max = r.Config.MaxHistory
	hist, err := h.Run(t.Release)
	if err != nil {
		return nil, nil, err
	}
	sort.SliceStable(hist, func(i, j int) bool { return hist[i].Version > hist[j].Version })
	if len(hist) > r.Config.MaxHistory {
		hist = hist[:r.Config.MaxHistory]
	}
	return rel, hist, nil
}

// ValuesYAML returns the user supplied values of a release as YAML.
func ValuesYAML(rel *release.Release) (string, error) {
	if rel == nil || len(rel.Config) == 0 {
		return "", nil
	}
	b, err := yaml.Marshal(rel.Config)
	return string(b), err
}

// --- plans ---------------------------------------------------------------------

// Op is a release operation.
type Op string

// Operations.
const (
	OpInstall   Op = "install"
	OpUpgrade   Op = "upgrade"
	OpRollback  Op = "rollback"
	OpUninstall Op = "uninstall"
)

// PlanInput is everything an install/upgrade depends on; its digest binds an
// apply job to the reviewed plan.
type PlanInput struct {
	Op              Op
	Target          Target
	RepositoryID    uuid.UUID
	Chart           string
	Version         string
	ChartDigest     string
	ValuesSHA256    string
	CurrentRevision int
	CreateNamespace bool
}

// Digest returns the hex SHA-256 of the canonical JSON form.
func (p PlanInput) Digest() string {
	b, _ := json.Marshal(struct {
		V  int       `json:"v"`
		Op Op        `json:"op"`
		C  string    `json:"cluster"`
		N  string    `json:"namespace"`
		R  string    `json:"release"`
		RP uuid.UUID `json:"repository"`
		CH string    `json:"chart"`
		VE string    `json:"version"`
		CD string    `json:"chart_digest"`
		VS string    `json:"values"`
		CR int       `json:"revision"`
		CN bool      `json:"create_namespace"`
	}{1, p.Op, p.Target.ClusterID.String(), p.Target.Namespace, p.Target.Release, p.RepositoryID,
		p.Chart, p.Version, p.ChartDigest, p.ValuesSHA256, p.CurrentRevision, p.CreateNamespace})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Plan is the result of a dry run.
type Plan struct {
	Input             PlanInput
	Digest            string
	Changes           []ResourceChange
	Unchanged         int
	Manifest          string
	ManifestTruncated bool
	Notes             string
	Warnings          []string
}

// InstallRequest are the parameters of an install plan/apply.
type InstallRequest struct {
	Target          Target
	CreateNamespace bool
}

func (r *Releases) labels(lc *LoadedChart) map[string]string {
	return map[string]string{RepositoryLabel: lc.RepositoryID.String()}
}

func (r *Releases) warnings(lc *LoadedChart, upgrade bool, rel *release.Release) []string {
	var w []string
	if lc.Deprecated {
		w = append(w, fmt.Sprintf("chart %s %s is deprecated", lc.Name, lc.Version))
	}
	if crds := lc.Chart.CRDObjects(); len(crds) > 0 {
		if upgrade {
			w = append(w, fmt.Sprintf("the chart contains %d CRD file(s); Helm does not upgrade CRDs", len(crds)))
		} else {
			w = append(w, fmt.Sprintf("the chart installs %d CRD file(s) (cluster wide)", len(crds)))
		}
	}
	if rel != nil && len(rel.Hooks) > 0 {
		w = append(w, fmt.Sprintf("the chart runs %d hook(s)", len(rel.Hooks)))
	}
	return w
}

func checkInstallable(lc *LoadedChart) error {
	if lc == nil || lc.Chart == nil || lc.Chart.Metadata == nil {
		return invalidf("no chart")
	}
	if lc.Chart.Metadata.Type == "library" {
		return invalidf("library charts cannot be installed")
	}
	return nil
}

func (r *Releases) newPlan(in PlanInput, oldManifest string, rel *release.Release, w []string) *Plan {
	p := &Plan{Input: in, Digest: in.Digest(), Warnings: w}
	newManifest := fullManifest(rel)
	p.Changes, p.Unchanged = DiffManifests(oldManifest, newManifest, r.Config.MaxDiffBytes)
	p.Manifest, p.ManifestTruncated = clipText(RedactManifest(newManifest), r.Config.MaxManifestBytes)
	p.Notes, _ = clipText(rel.Info.Notes, r.Config.MaxTextBytes)
	return p
}

// PlanInstall renders a new release with a server side dry run.
func (r *Releases) PlanInstall(ctx context.Context, req InstallRequest, lc *LoadedChart, vals Values, user User) (*Plan, error) {
	if err := req.Target.Validate(); err != nil {
		return nil, err
	}
	if err := checkInstallable(lc); err != nil {
		return nil, err
	}
	cfg, err := r.config(ctx, req.Target.ClusterID, req.Target.Namespace, user, nil)
	if err != nil {
		return nil, err
	}
	// Helm skips the name check on dry runs.
	if err := nameAvailable(cfg, req.Target.Release); err != nil {
		return nil, err
	}
	in := action.NewInstall(cfg)
	r.setupInstall(in, req, lc, true)
	in.Timeout = r.Config.PlanTimeout.Duration
	rel, err := in.RunWithContext(ctx, lc.Chart, vals.Map)
	if err != nil {
		return nil, err
	}
	pi := PlanInput{Op: OpInstall, Target: req.Target, RepositoryID: lc.RepositoryID, Chart: lc.Name, Version: lc.Version,
		ChartDigest: lc.Digest, ValuesSHA256: vals.SHA256, CreateNamespace: req.CreateNamespace}
	return r.newPlan(pi, "", rel, r.warnings(lc, false, rel)), nil
}

// nameAvailable is Helm's install name check (a release name can be reused
// only after an uninstall that kept history or a failed install).
func nameAvailable(cfg *action.Configuration, name string) error {
	h, err := cfg.Releases.History(name)
	if err != nil || len(h) == 0 {
		return nil //nolint:nilerr // no history: the name is free
	}
	sort.Slice(h, func(i, j int) bool { return h[i].Version > h[j].Version })
	if st := h[0].Info.Status; st == release.StatusUninstalled || st == release.StatusFailed {
		return nil
	}
	return errors.New("cannot re-use a name that is still in use")
}

func (r *Releases) setupInstall(in *action.Install, req InstallRequest, lc *LoadedChart, dryRun bool) {
	in.ReleaseName = req.Target.Release
	in.Namespace = req.Target.Namespace
	in.CreateNamespace = req.CreateNamespace
	in.Labels = r.labels(lc)
	in.DisableOpenAPIValidation = false
	in.DependencyUpdate = false
	if dryRun {
		in.DryRun, in.DryRunOption = true, "server"
	}
}

// UpgradeRequest are the parameters of an upgrade plan/apply.
type UpgradeRequest struct {
	Target Target
}

// current returns the latest and the deployed revision of a release.
func current(cfg *action.Configuration, name string) (last, deployed *release.Release, err error) {
	last, err = cfg.Releases.Last(name)
	if err != nil {
		return nil, nil, err
	}
	deployed, err = cfg.Releases.Deployed(name)
	if err != nil && !errors.Is(err, driver.ErrNoDeployedReleases) {
		return nil, nil, err
	}
	return last, deployed, nil
}

// PlanUpgrade renders an upgrade with a server side dry run and diffs it
// against the deployed revision.
func (r *Releases) PlanUpgrade(ctx context.Context, req UpgradeRequest, lc *LoadedChart, vals Values, user User) (*Plan, error) {
	if err := req.Target.Validate(); err != nil {
		return nil, err
	}
	if err := checkInstallable(lc); err != nil {
		return nil, err
	}
	cfg, err := r.config(ctx, req.Target.ClusterID, req.Target.Namespace, user, nil)
	if err != nil {
		return nil, err
	}
	last, deployed, err := current(cfg, req.Target.Release)
	if err != nil {
		return nil, err
	}
	up := action.NewUpgrade(cfg)
	r.setupUpgrade(up, req, lc)
	up.DryRun, up.DryRunOption = true, "server"
	up.Timeout = r.Config.PlanTimeout.Duration
	rel, err := up.RunWithContext(ctx, req.Target.Release, lc.Chart, vals.Map)
	if err != nil {
		return nil, err
	}
	pi := PlanInput{Op: OpUpgrade, Target: req.Target, RepositoryID: lc.RepositoryID, Chart: lc.Name, Version: lc.Version,
		ChartDigest: lc.Digest, ValuesSHA256: vals.SHA256, CurrentRevision: last.Version}
	w := r.warnings(lc, true, rel)
	if deployed == nil {
		w = append(w, "the release has no deployed revision")
	} else if deployed.Chart != nil && deployed.Chart.Metadata != nil && deployed.Chart.Metadata.Name != lc.Name {
		w = append(w, fmt.Sprintf("the release was installed from chart %q", deployed.Chart.Metadata.Name))
	}
	return r.newPlan(pi, fullManifest(deployed), rel, w), nil
}

func (r *Releases) setupUpgrade(up *action.Upgrade, req UpgradeRequest, lc *LoadedChart) {
	up.Namespace = req.Target.Namespace
	// The given values are the complete user supplied values.
	up.ResetValues, up.ReuseValues, up.ResetThenReuseValues = true, false, false
	up.MaxHistory = r.Config.HistoryLimit
	up.Labels = r.labels(lc)
	up.DependencyUpdate = false
	up.Install = false
}

// --- apply -----------------------------------------------------------------------

// ApplyOptions are the options of apply operations.
type ApplyOptions struct {
	Wait    bool          `json:"wait,omitempty"`
	Atomic  bool          `json:"atomic,omitempty"`
	Timeout time.Duration `json:"timeout,omitempty"`
}

// Normalize applies defaults and limits.
func (o ApplyOptions) Normalize(c Config) (ApplyOptions, error) {
	if o.Timeout == 0 {
		o.Timeout = c.DefaultTimeout.Duration
	}
	if o.Timeout < 0 || o.Timeout > c.MaxTimeout.Duration {
		return o, invalidf("timeout must be at most %s", c.MaxTimeout.Duration)
	}
	if o.Atomic {
		o.Wait = true
	}
	return o, nil
}

// ErrDigestMismatch wraps ErrPlanChanged.
func digestMismatch() error { return ErrPlanChanged }

// Install installs a release after verifying the plan digest.
func (r *Releases) Install(ctx context.Context, req InstallRequest, lc *LoadedChart, vals Values, user User, planDigest string,
	opts ApplyOptions, log action.DebugLog) (*release.Release, error) {
	if err := req.Target.Validate(); err != nil {
		return nil, err
	}
	if err := checkInstallable(lc); err != nil {
		return nil, err
	}
	pi := PlanInput{Op: OpInstall, Target: req.Target, RepositoryID: lc.RepositoryID, Chart: lc.Name, Version: lc.Version,
		ChartDigest: lc.Digest, ValuesSHA256: vals.SHA256, CreateNamespace: req.CreateNamespace}
	if pi.Digest() != planDigest {
		return nil, digestMismatch()
	}
	cfg, err := r.config(ctx, req.Target.ClusterID, req.Target.Namespace, user, log)
	if err != nil {
		return nil, err
	}
	in := action.NewInstall(cfg)
	r.setupInstall(in, req, lc, false)
	in.Wait, in.Atomic, in.Timeout = opts.Wait, opts.Atomic, opts.Timeout
	in.Description = "Installed by ZenitDeck user " + user.Name
	return in.RunWithContext(ctx, lc.Chart, vals.Map)
}

// Upgrade upgrades a release after verifying the plan digest (including the
// revision the plan was based on).
func (r *Releases) Upgrade(ctx context.Context, req UpgradeRequest, lc *LoadedChart, vals Values, user User, planDigest string,
	opts ApplyOptions, log action.DebugLog) (*release.Release, error) {
	if err := req.Target.Validate(); err != nil {
		return nil, err
	}
	if err := checkInstallable(lc); err != nil {
		return nil, err
	}
	cfg, err := r.config(ctx, req.Target.ClusterID, req.Target.Namespace, user, log)
	if err != nil {
		return nil, err
	}
	last, _, err := current(cfg, req.Target.Release)
	if err != nil {
		return nil, err
	}
	pi := PlanInput{Op: OpUpgrade, Target: req.Target, RepositoryID: lc.RepositoryID, Chart: lc.Name, Version: lc.Version,
		ChartDigest: lc.Digest, ValuesSHA256: vals.SHA256, CurrentRevision: last.Version}
	if pi.Digest() != planDigest {
		return nil, digestMismatch()
	}
	up := action.NewUpgrade(cfg)
	r.setupUpgrade(up, req, lc)
	up.Wait, up.Atomic, up.CleanupOnFail, up.Timeout = opts.Wait, opts.Atomic, opts.Atomic, opts.Timeout
	up.Description = "Upgraded by ZenitDeck user " + user.Name
	return up.RunWithContext(ctx, req.Target.Release, lc.Chart, vals.Map)
}

// Rollback rolls a release back to revision. It returns the new revision.
func (r *Releases) Rollback(ctx context.Context, t Target, revision int, user User, opts ApplyOptions, log action.DebugLog) (*release.Release, error) {
	if err := t.Validate(); err != nil {
		return nil, err
	}
	if revision < 1 {
		return nil, invalidf("revision must be at least 1")
	}
	cfg, err := r.config(ctx, t.ClusterID, t.Namespace, user, log)
	if err != nil {
		return nil, err
	}
	if _, err := cfg.Releases.Get(t.Release, revision); err != nil {
		return nil, fmt.Errorf("revision %d of %s: %w", revision, t.Release, err)
	}
	rb := action.NewRollback(cfg)
	rb.Version = revision
	rb.Wait, rb.Timeout, rb.CleanupOnFail = opts.Wait, opts.Timeout, opts.Atomic
	rb.MaxHistory = r.Config.HistoryLimit
	if err := rb.Run(t.Release); err != nil {
		return nil, err
	}
	return cfg.Releases.Last(t.Release)
}

// Uninstall removes a release.
func (r *Releases) Uninstall(ctx context.Context, t Target, keepHistory bool, timeout time.Duration, user User, log action.DebugLog) (*release.UninstallReleaseResponse, error) {
	if err := t.Validate(); err != nil {
		return nil, err
	}
	cfg, err := r.config(ctx, t.ClusterID, t.Namespace, user, log)
	if err != nil {
		return nil, err
	}
	un := action.NewUninstall(cfg)
	un.KeepHistory = keepHistory
	un.Timeout = timeout
	un.Description = "Uninstalled by ZenitDeck user " + user.Name
	return un.Run(t.Release)
}
