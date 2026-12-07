package alerts

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"
)

// Kubernetes rule sources (Phase 2 step 4). Unlike the server rules in
// alert_rules (bound to servers by the alerts table), Kubernetes rules are
// configured in panel.json (alerts.kubernetes_rules, K8sRulesConfig) and
// evaluated per cluster by K8sEvaluator over the findings of the Kubernetes
// monitoring (K8sSource, implemented by panel/internal/k8s/k8smonitor). Their
// alert instances live in k8s_alerts (migration 00015). Notifications use the
// alert channels of alert_channels (by id) and the same templates; the
// cluster name is shown as "Server".

// Kubernetes rule kinds.
const (
	K8sKindNodeNotReady       = "k8s_node_not_ready"
	K8sKindPodCrashLoop       = "k8s_pod_crashloop"
	K8sKindClusterUnreachable = "k8s_cluster_unreachable"
	K8sKindPVCPending         = "k8s_pvc_pending"
	K8sKindCertExpiry         = "k8s_cert_expiry"
)

// K8sKinds lists the rule kinds.
var K8sKinds = []string{K8sKindNodeNotReady, K8sKindPodCrashLoop, K8sKindClusterUnreachable, K8sKindPVCPending, K8sKindCertExpiry}

// Finding kinds delivered by a K8sSource (k8smonitor problem kinds).
const (
	FindingClusterUnreachable = "cluster_unreachable"
	FindingNodeNotReady       = "node_not_ready"
	FindingPodCrashLoop       = "pod_crashloop"
	FindingPodImagePull       = "pod_image_pull"
	FindingPodFailed          = "pod_failed"
	FindingPVCPending         = "pvc_pending"
	FindingCertExpiry         = "cert_expiry"
)

// K8sFinding is one problem of a cluster found by the monitoring.
type K8sFinding struct {
	// Kind is one of the Finding* constants (others are ignored).
	Kind      string
	Namespace string
	// Name of the object (node, pod, PVC, certificate source).
	Name    string
	Reason  string
	Message string
	// Since is when the condition started (zero: unknown = now).
	Since time.Time
	// Value: restarts (pods), days left (certificates).
	Value float64
}

// K8sClusterState is the latest monitoring result of a cluster.
type K8sClusterState struct {
	ClusterID   uuid.UUID
	ClusterName string
	// Known is false when there is no current data (not collected yet or
	// stale): open alerts are kept, nothing is resolved.
	Known bool
	// Incomplete lists the finding kinds (Finding*) that were not fully
	// evaluated in this round although Known is true: the cluster was
	// unreachable, or a list failed or was cut at its limit. Open alerts of
	// rules depending on these kinds are kept, not resolved.
	Incomplete []string
	Findings   []K8sFinding
}

// k8sRuleFindings are the finding kinds each rule kind is derived from.
var k8sRuleFindings = map[string][]string{
	K8sKindClusterUnreachable: {FindingClusterUnreachable},
	K8sKindNodeNotReady:       {FindingNodeNotReady},
	K8sKindPodCrashLoop:       {FindingPodCrashLoop, FindingPodImagePull, FindingPodFailed},
	K8sKindPVCPending:         {FindingPVCPending},
	K8sKindCertExpiry:         {FindingCertExpiry},
}

// Evaluated reports whether the findings a rule of kind depends on were
// fully collected in st (Known and none of them Incomplete).
func (st K8sClusterState) Evaluated(kind string) bool {
	if !st.Known {
		return false
	}
	for _, f := range k8sRuleFindings[kind] {
		if slices.Contains(st.Incomplete, f) {
			return false
		}
	}
	return true
}

// Pod reasons a k8s_pod_crashloop rule can match.
var k8sPodReasons = map[string]string{
	"CrashLoopBackOff":           FindingPodCrashLoop,
	"ImagePullBackOff":           FindingPodImagePull,
	"ErrImagePull":               FindingPodImagePull,
	"InvalidImageName":           FindingPodImagePull,
	"CreateContainerConfigError": FindingPodFailed,
	"CreateContainerError":       FindingPodFailed,
	"RunContainerError":          FindingPodFailed,
}

var k8sRuleNameRe = regexp.MustCompile(`^[\p{L}\p{N}][\p{L}\p{N} ._()-]{0,99}$`)
var k8sNamespaceRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// K8sRule is a configured Kubernetes alert rule.
type K8sRule struct {
	// Name identifies the rule (unique; stored with its alerts).
	Name     string `json:"name"`
	Kind     string `json:"kind"`
	Severity string `json:"severity"`
	Enabled  bool   `json:"enabled"`
	// ForSeconds the condition must hold before the alert fires.
	ForSeconds uint32 `json:"for_seconds"`
	// ClusterIDs limits the rule to clusters (empty: all).
	ClusterIDs []uuid.UUID `json:"cluster_ids,omitempty"`
	// Namespaces limits pod/PVC rules (empty: all); ExcludeNamespaces wins.
	Namespaces        []string `json:"namespaces,omitempty"`
	ExcludeNamespaces []string `json:"exclude_namespaces,omitempty"`
	// Reasons of k8s_pod_crashloop (default CrashLoopBackOff); also
	// ImagePullBackOff, ErrImagePull, InvalidImageName,
	// CreateContainerConfigError, CreateContainerError, RunContainerError.
	Reasons []string `json:"reasons,omitempty"`
	// DaysLeft of k8s_cert_expiry: fire when a certificate expires in fewer
	// days (default 14).
	DaysLeft int `json:"days_left,omitempty"`
	// ChannelIDs are alert_channels ids (empty: no notifications).
	ChannelIDs []uuid.UUID `json:"channel_ids,omitempty"`
	// RepeatIntervalSeconds repeats firing notifications (0: never).
	RepeatIntervalSeconds uint32 `json:"repeat_interval_seconds,omitempty"`
	SendResolved          bool   `json:"send_resolved"`
}

// K8sRulesConfig is "alerts.kubernetes_rules" in panel.json
// (Config.KubernetesRules).
type K8sRulesConfig struct {
	// Enabled starts the K8sEvaluator (alerts.enabled must be on as well).
	Enabled bool `json:"enabled"`
	// EvaluationInterval (default 1m).
	EvaluationInterval Duration `json:"evaluation_interval"`
	// ResolvedRetention: resolved k8s alerts older than this are deleted
	// (default 90 days).
	ResolvedRetention Duration  `json:"resolved_retention"`
	Rules             []K8sRule `json:"rules"`
}

// Defaults sets the default configuration: one enabled rule per kind
// without channels (alerts are recorded; add channel_ids to notify).
func (c *K8sRulesConfig) Defaults() {
	*c = K8sRulesConfig{
		Enabled:            true,
		EvaluationInterval: Duration{Duration: time.Minute},
		ResolvedRetention:  Duration{Duration: 90 * 24 * time.Hour},
		Rules:              DefaultK8sRules(),
	}
}

// DefaultK8sRulesConfig returns the default configuration (see Defaults).
func DefaultK8sRulesConfig() K8sRulesConfig {
	var c K8sRulesConfig
	c.Defaults()
	return c
}

// UnmarshalJSON decodes the section over the current values (the defaults)
// and rejects unknown fields. A "rules" list replaces the default rules as
// a whole: encoding/json would otherwise decode each configured rule into
// the default rule at the same index and keep its unset fields.
func (c *K8sRulesConfig) UnmarshalJSON(b []byte) error {
	type plain K8sRulesConfig
	var probe struct {
		Rules json.RawMessage `json:"rules"`
	}
	if err := json.Unmarshal(b, &probe); err != nil {
		return err
	}
	p := plain(*c)
	if probe.Rules != nil {
		p.Rules = nil
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return err
	}
	*c = K8sRulesConfig(p)
	return nil
}

// DefaultK8sRules returns the default rules.
func DefaultK8sRules() []K8sRule {
	return []K8sRule{
		{Name: "Kubernetes-Cluster nicht erreichbar", Kind: K8sKindClusterUnreachable, Severity: SeverityCritical, Enabled: true,
			ForSeconds: 180, SendResolved: true},
		{Name: "Kubernetes-Node nicht bereit", Kind: K8sKindNodeNotReady, Severity: SeverityCritical, Enabled: true,
			ForSeconds: 300, SendResolved: true},
		{Name: "Pod in CrashLoopBackOff", Kind: K8sKindPodCrashLoop, Severity: SeverityWarning, Enabled: true,
			ForSeconds: 600, Reasons: []string{"CrashLoopBackOff"}, SendResolved: true},
		{Name: "PersistentVolumeClaim ausstehend", Kind: K8sKindPVCPending, Severity: SeverityWarning, Enabled: true,
			ForSeconds: 900, SendResolved: true},
		{Name: "Zertifikat läuft bald ab", Kind: K8sKindCertExpiry, Severity: SeverityWarning, Enabled: true,
			DaysLeft: 14, SendResolved: true},
	}
}

// Validate checks the configuration and fills rule defaults.
func (c *K8sRulesConfig) Validate() error {
	if c.EvaluationInterval.Duration < 10*time.Second || c.EvaluationInterval.Duration > time.Hour {
		return errors.New("alerts.kubernetes_rules.evaluation_interval must be between 10s and 1h")
	}
	if c.ResolvedRetention.Duration < time.Hour {
		return errors.New("alerts.kubernetes_rules.resolved_retention must be at least 1h")
	}
	if len(c.Rules) > 200 {
		return errors.New("alerts.kubernetes_rules: at most 200 rules")
	}
	names := map[string]bool{}
	var errs []error
	for i := range c.Rules {
		r := &c.Rules[i]
		if err := r.normalize(); err != nil {
			errs = append(errs, fmt.Errorf("alerts.kubernetes_rules.rules[%d] (%s): %w", i, r.Name, err))
			continue
		}
		if names[r.Name] {
			errs = append(errs, fmt.Errorf("alerts.kubernetes_rules: duplicate rule name %q", r.Name))
		}
		names[r.Name] = true
	}
	return errors.Join(errs...)
}

func (r *K8sRule) normalize() error {
	if !k8sRuleNameRe.MatchString(r.Name) {
		return errors.New("name must be 1-100 letters, digits, spaces or ._()-")
	}
	if !slices.Contains(K8sKinds, r.Kind) {
		return fmt.Errorf("unknown kind %q", r.Kind)
	}
	switch r.Severity {
	case SeverityInfo, SeverityWarning, SeverityCritical:
	default:
		return errors.New("severity must be info, warning or critical")
	}
	if r.ForSeconds > 7*24*3600 || r.RepeatIntervalSeconds > 30*24*3600 {
		return errors.New("for_seconds / repeat_interval_seconds too large")
	}
	if r.RepeatIntervalSeconds > 0 && r.RepeatIntervalSeconds < 300 {
		return errors.New("repeat_interval_seconds must be 0 or at least 300")
	}
	for _, ns := range append(slices.Clone(r.Namespaces), r.ExcludeNamespaces...) {
		if !k8sNamespaceRe.MatchString(ns) {
			return fmt.Errorf("invalid namespace %q", ns)
		}
	}
	if (len(r.Namespaces) > 0 || len(r.ExcludeNamespaces) > 0) && r.Kind != K8sKindPodCrashLoop && r.Kind != K8sKindPVCPending {
		return errors.New("namespaces only apply to k8s_pod_crashloop and k8s_pvc_pending")
	}
	if r.Kind == K8sKindPodCrashLoop {
		if len(r.Reasons) == 0 {
			r.Reasons = []string{"CrashLoopBackOff"}
		}
		for _, x := range r.Reasons {
			if _, ok := k8sPodReasons[x]; !ok {
				return fmt.Errorf("unknown pod reason %q", x)
			}
		}
	} else if len(r.Reasons) > 0 {
		return errors.New("reasons only apply to k8s_pod_crashloop")
	}
	if r.Kind == K8sKindCertExpiry {
		if r.DaysLeft == 0 {
			r.DaysLeft = 14
		}
		if r.DaysLeft < 1 || r.DaysLeft > 365 {
			return errors.New("days_left must be between 1 and 365")
		}
	} else if r.DaysLeft != 0 {
		return errors.New("days_left only applies to k8s_cert_expiry")
	}
	if len(r.ClusterIDs) > 1000 || len(r.ChannelIDs) > 50 {
		return errors.New("too many cluster or channel ids")
	}
	return nil
}

// AppliesTo reports whether the rule covers a cluster.
func (r K8sRule) AppliesTo(clusterID uuid.UUID) bool {
	return len(r.ClusterIDs) == 0 || slices.Contains(r.ClusterIDs, clusterID)
}

func (r K8sRule) namespaceMatches(ns string) bool {
	if slices.Contains(r.ExcludeNamespaces, ns) {
		return false
	}
	return len(r.Namespaces) == 0 || slices.Contains(r.Namespaces, ns)
}

// K8sObservation is a breach of a rule in a cluster (one alert instance).
type K8sObservation struct {
	Fingerprint string
	// Object is the alert object ("" for the cluster, node name,
	// "<namespace>/<name>", certificate source).
	Object  string
	Value   float64
	Since   time.Time
	Details map[string]string
}

// K8sFingerprint identifies an alert instance of a rule.
func K8sFingerprint(rule string, clusterID uuid.UUID, object string) string {
	h := sha256.New()
	h.Write([]byte("k8s\x00" + rule + "\x00"))
	h.Write(clusterID[:])
	h.Write([]byte(object))
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// Observe is the rule source: it maps the findings of a cluster to the
// breaching instances of the rule. The caller only calls it for known
// states.
func (r K8sRule) Observe(st K8sClusterState) []K8sObservation {
	var out []K8sObservation
	add := func(f K8sFinding, object string, details map[string]string) {
		if details == nil {
			details = map[string]string{}
		}
		if f.Reason != "" {
			details["reason"] = f.Reason
		}
		if f.Message != "" {
			details["message"] = f.Message
		}
		out = append(out, K8sObservation{Fingerprint: K8sFingerprint(r.Name, st.ClusterID, object), Object: object,
			Value: f.Value, Since: f.Since, Details: details})
	}
	seen := map[string]bool{}
	for _, f := range st.Findings {
		var object string
		var details map[string]string
		switch r.Kind {
		case K8sKindClusterUnreachable:
			if f.Kind != FindingClusterUnreachable {
				continue
			}
			details = map[string]string{"cluster": st.ClusterName}
		case K8sKindNodeNotReady:
			if f.Kind != FindingNodeNotReady || f.Name == "" {
				continue
			}
			object, details = f.Name, map[string]string{"node": f.Name}
		case K8sKindPodCrashLoop:
			kind, ok := k8sPodReasons[f.Reason]
			if !ok || kind != f.Kind || !slices.Contains(r.Reasons, f.Reason) || !r.namespaceMatches(f.Namespace) {
				continue
			}
			object = f.Namespace + "/" + f.Name
			details = map[string]string{"namespace": f.Namespace, "pod": f.Name, "restarts": strconv.Itoa(int(f.Value))}
		case K8sKindPVCPending:
			if f.Kind != FindingPVCPending || !r.namespaceMatches(f.Namespace) {
				continue
			}
			object = f.Namespace + "/" + f.Name
			details = map[string]string{"namespace": f.Namespace, "pvc": f.Name}
		case K8sKindCertExpiry:
			if f.Kind != FindingCertExpiry || f.Value >= float64(r.DaysLeft) {
				continue
			}
			object = f.Name
			details = map[string]string{"certificate": f.Name, "days_left": strconv.Itoa(int(f.Value))}
		default:
			continue
		}
		if seen[object] {
			continue // one instance per object (e.g. several reasons of a pod)
		}
		seen[object] = true
		add(f, object, details)
	}
	return out
}

// describeK8sRule is the condition text of notifications (German).
func describeK8sRule(r K8sRule) string {
	switch r.Kind {
	case K8sKindClusterUnreachable:
		return "Kubernetes-Cluster nicht erreichbar"
	case K8sKindNodeNotReady:
		return "Kubernetes-Node nicht bereit (Ready ≠ True)"
	case K8sKindPodCrashLoop:
		return "Pod-Fehlerzustand: " + joinComma(r.Reasons)
	case K8sKindPVCPending:
		return "PersistentVolumeClaim ausstehend"
	case K8sKindCertExpiry:
		return fmt.Sprintf("Zertifikat läuft in weniger als %d Tagen ab", r.DaysLeft)
	}
	return r.Kind
}

func joinComma(s []string) string {
	out := ""
	for i, x := range s {
		if i > 0 {
			out += ", "
		}
		out += x
	}
	return out
}

// Location returns the configured time zone of the alerts section (for
// K8sEvaluatorDeps.Location).
func (c Config) Location() *time.Location { return c.location() }
