// Package velero reads and creates Velero (velero.io/v1) backups, schedules
// and restores on managed Kubernetes clusters through the agent tunnel.
//
// Detection uses the panel's background identity (tunnel.Factory
// BackgroundConfig, discovery of velero.io/v1); every list and create is
// done impersonating the acting ZenitDeck user (tunnel.Factory UserConfig),
// so Kubernetes RBAC applies. Restores are destructive: the API layer
// (backupsapi.VeleroHandler) requires confirm_name == backup name and a
// fresh second factor.
package velero

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/tunnel"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
)

// GroupVersion is the Velero API.
const GroupVersion = "velero.io/v1"

// Resources.
var (
	BackupsGVR   = schema.GroupVersionResource{Group: "velero.io", Version: "v1", Resource: "backups"}
	SchedulesGVR = schema.GroupVersionResource{Group: "velero.io", Version: "v1", Resource: "schedules"}
	RestoresGVR  = schema.GroupVersionResource{Group: "velero.io", Version: "v1", Resource: "restores"}
)

// Errors.
var (
	ErrInvalid      = errors.New("invalid")
	ErrNotInstalled = errors.New("velero is not installed in the cluster")
	ErrNotFound     = errors.New("not found")
	ErrForbidden    = errors.New("forbidden")
	ErrConflict     = errors.New("already exists")
)

// Config is the "velero" configuration (JSON).
type Config struct {
	// Namespace Velero runs in (its custom resources live there).
	Namespace string `json:"namespace"`
	// MaxItems bounds list results.
	MaxItems int `json:"max_items"`
	// RequestTimeout bounds one Kubernetes call (seconds).
	RequestTimeoutSeconds int `json:"request_timeout_seconds"`
}

// DefaultConfig returns the defaults.
func DefaultConfig() Config {
	return Config{Namespace: "velero", MaxItems: 500, RequestTimeoutSeconds: 30}
}

// ApplyDefaults fills zero values.
func (c *Config) ApplyDefaults() {
	d := DefaultConfig()
	if c.Namespace == "" {
		c.Namespace = d.Namespace
	}
	if c.MaxItems == 0 {
		c.MaxItems = d.MaxItems
	}
	if c.RequestTimeoutSeconds == 0 {
		c.RequestTimeoutSeconds = d.RequestTimeoutSeconds
	}
}

// Validate checks the configuration.
func (c Config) Validate() error {
	var errs []error
	if !dns1123Label.MatchString(c.Namespace) {
		errs = append(errs, errors.New("velero.namespace must be a DNS-1123 label"))
	}
	if c.MaxItems < 1 || c.MaxItems > 10000 {
		errs = append(errs, errors.New("velero.max_items must be between 1 and 10000"))
	}
	if c.RequestTimeoutSeconds < 1 || c.RequestTimeoutSeconds > 600 {
		errs = append(errs, errors.New("velero.request_timeout_seconds must be between 1 and 600"))
	}
	return errors.Join(errs...)
}

// Actor is the ZenitDeck user requests are impersonated as.
type Actor struct {
	Username string
	// Role is the ZenitDeck role (admin, operator, readonly).
	Role string
}

// Clients builds clients for a cluster.
type Clients interface {
	// Discovery uses the background identity (detection only).
	Discovery(clusterID uuid.UUID) (discovery.DiscoveryInterface, error)
	// ForUser impersonates the acting user.
	ForUser(clusterID uuid.UUID, a Actor) (dynamic.Interface, error)
}

// TunnelClients implements Clients with a tunnel factory.
type TunnelClients struct{ Factory *tunnel.Factory }

// Discovery implements Clients.
func (t TunnelClients) Discovery(clusterID uuid.UUID) (discovery.DiscoveryInterface, error) {
	if t.Factory == nil {
		return nil, errors.New("tunnel factory unavailable")
	}
	return discovery.NewDiscoveryClientForConfig(t.Factory.BackgroundConfig(clusterID))
}

// ForUser implements Clients.
func (t TunnelClients) ForUser(clusterID uuid.UUID, a Actor) (dynamic.Interface, error) {
	if t.Factory == nil {
		return nil, errors.New("tunnel factory unavailable")
	}
	cfg, err := t.Factory.UserConfig(clusterID, a.Username, []string{a.Role})
	if err != nil {
		return nil, fmt.Errorf("impersonation: %w", err)
	}
	return dynamic.NewForConfig(cfg)
}

// Backup is a velero.io/v1 Backup.
type Backup struct {
	Name               string
	Phase              string
	IncludedNamespaces []string
	ExcludedNamespaces []string
	StorageLocation    string
	TTL                string
	ScheduleName       string
	Errors             int32
	Warnings           int32
	CreatedAt          time.Time
	StartedAt          time.Time
	CompletedAt        time.Time
	ExpiresAt          time.Time
}

// Schedule is a velero.io/v1 Schedule.
type Schedule struct {
	Name               string
	Schedule           string
	Paused             bool
	Phase              string
	IncludedNamespaces []string
	TTL                string
	LastBackupAt       time.Time
}

// Restore is a velero.io/v1 Restore.
type Restore struct {
	Name       string
	BackupName string
	Phase      string
}

// Service implements the Velero operations.
type Service struct {
	cfg     Config
	clients Clients
	now     func() time.Time
}

// New creates the service; cfg must be validated.
func New(cfg Config, c Clients) *Service { return &Service{cfg: cfg, clients: c, now: time.Now} }

// Namespace returns the Velero namespace.
func (s *Service) Namespace() string { return s.cfg.Namespace }

func (s *Service) ctx(ctx context.Context) (context.Context, context.CancelFunc) {
	if s.cfg.RequestTimeoutSeconds <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, time.Duration(s.cfg.RequestTimeoutSeconds)*time.Second)
}

// Installed reports whether the cluster serves velero.io/v1 backups.
func (s *Service) Installed(ctx context.Context, clusterID uuid.UUID) (bool, error) {
	dc, err := s.clients.Discovery(clusterID)
	if err != nil {
		return false, err
	}
	res, err := dc.ServerResourcesForGroupVersion(GroupVersion)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("discover %s: %w", GroupVersion, err)
	}
	if res == nil {
		return false, nil
	}
	for _, r := range res.APIResources {
		if r.Name == BackupsGVR.Resource {
			return true, nil
		}
	}
	return false, nil
}

func mapErr(err error, what string) error {
	switch {
	case err == nil:
		return nil
	case apierrors.IsNotFound(err):
		return fmt.Errorf("%w: %s", ErrNotFound, what)
	case apierrors.IsForbidden(err):
		return fmt.Errorf("%w: %s", ErrForbidden, textutil.Clean(err.Error(), 512))
	case apierrors.IsAlreadyExists(err):
		return fmt.Errorf("%w: %s", ErrConflict, what)
	case apierrors.IsInvalid(err):
		return fmt.Errorf("%w: %s", ErrInvalid, textutil.Clean(err.Error(), 512))
	}
	return err
}

func (s *Service) list(ctx context.Context, clusterID uuid.UUID, a Actor, gvr schema.GroupVersionResource) ([]unstructured.Unstructured, bool, error) {
	ok, err := s.Installed(ctx, clusterID)
	if err != nil || !ok {
		return nil, false, err
	}
	dc, err := s.clients.ForUser(clusterID, a)
	if err != nil {
		return nil, true, err
	}
	cctx, cancel := s.ctx(ctx)
	defer cancel()
	l, err := dc.Resource(gvr).Namespace(s.cfg.Namespace).List(cctx, metav1.ListOptions{Limit: int64(s.cfg.MaxItems)})
	if err != nil {
		return nil, true, mapErr(err, gvr.Resource)
	}
	return l.Items, true, nil
}

// ListBackups lists backups, newest first. installed is false when Velero
// is not installed (no error).
func (s *Service) ListBackups(ctx context.Context, clusterID uuid.UUID, a Actor) ([]Backup, bool, error) {
	items, installed, err := s.list(ctx, clusterID, a, BackupsGVR)
	if err != nil || !installed {
		return nil, installed, err
	}
	out := make([]Backup, 0, len(items))
	for i := range items {
		out = append(out, backupFrom(&items[i]))
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, true, nil
}

// ListSchedules lists schedules by name.
func (s *Service) ListSchedules(ctx context.Context, clusterID uuid.UUID, a Actor) ([]Schedule, bool, error) {
	items, installed, err := s.list(ctx, clusterID, a, SchedulesGVR)
	if err != nil || !installed {
		return nil, installed, err
	}
	out := make([]Schedule, 0, len(items))
	for i := range items {
		u := &items[i]
		sc := Schedule{Name: textutil.Clean(u.GetName(), 253), Schedule: str(u, "spec", "schedule"), Phase: str(u, "status", "phase"),
			IncludedNamespaces: strs(u, "spec", "template", "includedNamespaces"), TTL: str(u, "spec", "template", "ttl"),
			LastBackupAt: ts(u, "status", "lastBackup")}
		sc.Paused, _, _ = unstructured.NestedBool(u.Object, "spec", "paused")
		out = append(out, sc)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, true, nil
}

// BackupInput creates a backup.
type BackupInput struct {
	Name               string
	IncludedNamespaces []string
	ExcludedNamespaces []string
	TTLHours           uint32
	StorageLocation    string
	SnapshotVolumes    bool
}

var (
	dns1123Label     = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
	dns1123Subdomain = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$`)
)

func validNamespaces(ns []string, allowStar bool) error {
	if len(ns) > 100 {
		return fmt.Errorf("%w: at most 100 namespaces", ErrInvalid)
	}
	for _, n := range ns {
		if n == "*" && allowStar {
			continue
		}
		if !dns1123Label.MatchString(n) {
			return fmt.Errorf("%w: invalid namespace %q", ErrInvalid, n)
		}
	}
	return nil
}

// Validate checks the input.
func (in BackupInput) Validate() error {
	if in.Name != "" && (len(in.Name) > 63 || !dns1123Subdomain.MatchString(in.Name)) {
		return fmt.Errorf("%w: name must be a DNS-1123 name of at most 63 characters", ErrInvalid)
	}
	if err := validNamespaces(in.IncludedNamespaces, true); err != nil {
		return err
	}
	if err := validNamespaces(in.ExcludedNamespaces, false); err != nil {
		return err
	}
	if in.TTLHours > 24*3650 {
		return fmt.Errorf("%w: ttl too long", ErrInvalid)
	}
	if in.StorageLocation != "" && !dns1123Subdomain.MatchString(in.StorageLocation) {
		return fmt.Errorf("%w: invalid storage location", ErrInvalid)
	}
	return nil
}

func (s *Service) stamp() string { return s.now().UTC().Format("20060102150405") }

func anySlice(v []string) []any {
	out := make([]any, len(v))
	for i, s := range v {
		out[i] = s
	}
	return out
}

func managedLabels() map[string]any {
	return map[string]any{"app.kubernetes.io/managed-by": "zenitdeck"}
}

func (s *Service) requireInstalled(ctx context.Context, clusterID uuid.UUID) error {
	ok, err := s.Installed(ctx, clusterID)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotInstalled
	}
	return nil
}

// CreateBackup creates a velero.io/v1 Backup as the acting user.
func (s *Service) CreateBackup(ctx context.Context, clusterID uuid.UUID, a Actor, in BackupInput) (Backup, error) {
	if err := in.Validate(); err != nil {
		return Backup{}, err
	}
	if err := s.requireInstalled(ctx, clusterID); err != nil {
		return Backup{}, err
	}
	if in.Name == "" {
		in.Name = "zenitdeck-" + s.stamp()
	}
	spec := map[string]any{}
	if len(in.IncludedNamespaces) > 0 {
		spec["includedNamespaces"] = anySlice(in.IncludedNamespaces)
	}
	if len(in.ExcludedNamespaces) > 0 {
		spec["excludedNamespaces"] = anySlice(in.ExcludedNamespaces)
	}
	if in.TTLHours > 0 {
		spec["ttl"] = fmt.Sprintf("%dh0m0s", in.TTLHours)
	}
	if in.StorageLocation != "" {
		spec["storageLocation"] = in.StorageLocation
	}
	spec["snapshotVolumes"] = in.SnapshotVolumes
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": GroupVersion, "kind": "Backup",
		"metadata": map[string]any{"name": in.Name, "namespace": s.cfg.Namespace, "labels": managedLabels(),
			"annotations": map[string]any{"zenitdeck.io/created-by": a.Username}},
		"spec": spec,
	}}
	dc, err := s.clients.ForUser(clusterID, a)
	if err != nil {
		return Backup{}, err
	}
	cctx, cancel := s.ctx(ctx)
	defer cancel()
	created, err := dc.Resource(BackupsGVR).Namespace(s.cfg.Namespace).Create(cctx, obj, metav1.CreateOptions{})
	if err != nil {
		return Backup{}, mapErr(err, "backup "+in.Name)
	}
	return backupFrom(created), nil
}

// RestoreInput creates a restore.
type RestoreInput struct {
	BackupName         string
	RestoreName        string
	IncludedNamespaces []string
	NamespaceMapping   map[string]string
}

// Validate checks the input.
func (in RestoreInput) Validate() error {
	if len(in.BackupName) > 253 || !dns1123Subdomain.MatchString(in.BackupName) {
		return fmt.Errorf("%w: invalid backup name", ErrInvalid)
	}
	if in.RestoreName != "" && (len(in.RestoreName) > 63 || !dns1123Subdomain.MatchString(in.RestoreName)) {
		return fmt.Errorf("%w: restore name must be a DNS-1123 name of at most 63 characters", ErrInvalid)
	}
	if err := validNamespaces(in.IncludedNamespaces, true); err != nil {
		return err
	}
	if len(in.NamespaceMapping) > 100 {
		return fmt.Errorf("%w: at most 100 namespace mappings", ErrInvalid)
	}
	for k, v := range in.NamespaceMapping {
		if !dns1123Label.MatchString(k) || !dns1123Label.MatchString(v) {
			return fmt.Errorf("%w: invalid namespace mapping %q -> %q", ErrInvalid, k, v)
		}
	}
	return nil
}

// Restore creates a velero.io/v1 Restore of an existing backup as the acting
// user. The caller enforces confirmation and fresh MFA.
func (s *Service) Restore(ctx context.Context, clusterID uuid.UUID, a Actor, in RestoreInput) (Restore, error) {
	if err := in.Validate(); err != nil {
		return Restore{}, err
	}
	if err := s.requireInstalled(ctx, clusterID); err != nil {
		return Restore{}, err
	}
	dc, err := s.clients.ForUser(clusterID, a)
	if err != nil {
		return Restore{}, err
	}
	cctx, cancel := s.ctx(ctx)
	defer cancel()
	if _, err := dc.Resource(BackupsGVR).Namespace(s.cfg.Namespace).Get(cctx, in.BackupName, metav1.GetOptions{}); err != nil {
		return Restore{}, mapErr(err, "backup "+in.BackupName)
	}
	if in.RestoreName == "" {
		base := in.BackupName
		if len(base) > 40 {
			base = strings.TrimRight(base[:40], "-.")
		}
		in.RestoreName = base + "-restore-" + s.stamp()
	}
	spec := map[string]any{"backupName": in.BackupName}
	if len(in.IncludedNamespaces) > 0 {
		spec["includedNamespaces"] = anySlice(in.IncludedNamespaces)
	}
	if len(in.NamespaceMapping) > 0 {
		m := map[string]any{}
		for k, v := range in.NamespaceMapping {
			m[k] = v
		}
		spec["namespaceMapping"] = m
	}
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": GroupVersion, "kind": "Restore",
		"metadata": map[string]any{"name": in.RestoreName, "namespace": s.cfg.Namespace, "labels": managedLabels(),
			"annotations": map[string]any{"zenitdeck.io/created-by": a.Username}},
		"spec": spec,
	}}
	created, err := dc.Resource(RestoresGVR).Namespace(s.cfg.Namespace).Create(cctx, obj, metav1.CreateOptions{})
	if err != nil {
		return Restore{}, mapErr(err, "restore "+in.RestoreName)
	}
	return Restore{Name: textutil.Clean(created.GetName(), 253), BackupName: str(created, "spec", "backupName"), Phase: str(created, "status", "phase")}, nil
}

func str(u *unstructured.Unstructured, path ...string) string {
	v, _, _ := unstructured.NestedString(u.Object, path...)
	return textutil.Clean(v, 512)
}

func strs(u *unstructured.Unstructured, path ...string) []string {
	v, _, _ := unstructured.NestedStringSlice(u.Object, path...)
	if v == nil {
		return nil
	}
	out := make([]string, len(v))
	for i, s := range v {
		out[i] = textutil.Clean(s, 253)
	}
	return out
}

func ts(u *unstructured.Unstructured, path ...string) time.Time {
	v := str(u, path...)
	if v == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return time.Time{}
	}
	return t
}

func num(u *unstructured.Unstructured, path ...string) int32 {
	v, ok, _ := unstructured.NestedFieldNoCopy(u.Object, path...)
	if !ok {
		return 0
	}
	switch n := v.(type) {
	case int64:
		if n < 0 {
			return 0
		}
		if n > math.MaxInt32 {
			return math.MaxInt32
		}
		return int32(n)
	case float64:
		if math.IsNaN(n) || n < 0 {
			return 0
		}
		if math.IsInf(n, 1) || n >= math.MaxInt32 {
			return math.MaxInt32
		}
		return int32(n)
	case int:
		if n < 0 {
			return 0
		}
		if int64(n) > math.MaxInt32 {
			return math.MaxInt32
		}
		return int32(n)
	}
	return 0
}

func backupFrom(u *unstructured.Unstructured) Backup {
	return Backup{
		Name: textutil.Clean(u.GetName(), 253), Phase: str(u, "status", "phase"),
		IncludedNamespaces: strs(u, "spec", "includedNamespaces"), ExcludedNamespaces: strs(u, "spec", "excludedNamespaces"),
		StorageLocation: str(u, "spec", "storageLocation"), TTL: str(u, "spec", "ttl"),
		ScheduleName: textutil.Clean(u.GetLabels()["velero.io/schedule-name"], 253),
		Errors:       num(u, "status", "errors"), Warnings: num(u, "status", "warnings"),
		CreatedAt: u.GetCreationTimestamp().Time, StartedAt: ts(u, "status", "startTimestamp"),
		CompletedAt: ts(u, "status", "completionTimestamp"), ExpiresAt: ts(u, "status", "expiration"),
	}
}
