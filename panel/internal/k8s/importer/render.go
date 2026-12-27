package importer

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/yaml"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/k8sconfig"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/tunnel"
)

// Names of the objects in the import YAML (SECURITY.md 4.4).
const (
	Namespace             = "zenitdeck-system"
	ServiceAccount        = "zenitdeck-cluster-agent"
	SecretName            = "zenitdeck-cluster-agent" //nolint:gosec // G101: object name, not a credential
	DeploymentName        = "zenitdeck-cluster-agent"
	NetworkPolicyName     = "zenitdeck-cluster-agent"
	ClusterRoleReadonly   = "zenitdeck-cluster-agent-readonly"
	ClusterRoleImpersonte = "zenitdeck-cluster-agent-impersonate"
	ClusterRoleRBACMgr    = "zenitdeck-rbac-manager"
	RoleSecret            = "zenitdeck-cluster-agent-secret" //nolint:gosec // G101: object name, not a credential
	PartOfLabel           = "app.kubernetes.io/part-of"
	ComponentLabel        = "app.kubernetes.io/name"
	ComponentValue        = "zenitdeck-cluster-agent"
	ConfigKey             = "config.json"
	ConfigMountPath       = "/etc/zenitdeck-cluster-agent"
)

// Modes.
const (
	ModeFull     = "full"
	ModeReadonly = "readonly"
)

// readonlyCoreResources are the core ("") resources the agent may read in
// both modes: everything except secrets (RBAC has no "all except").
var readonlyCoreResources = []string{
	"bindings", "componentstatuses", "configmaps", "endpoints", "events", "limitranges", "namespaces",
	"namespaces/status", "nodes", "nodes/status", "persistentvolumeclaims", "persistentvolumeclaims/status",
	"persistentvolumes", "persistentvolumes/status", "pods", "pods/log", "pods/status", "podtemplates",
	"replicationcontrollers", "replicationcontrollers/scale", "replicationcontrollers/status",
	"resourcequotas", "resourcequotas/status", "serviceaccounts", "services", "services/status",
}

// readonlyAPIGroups are the built-in API groups the agent may read
// completely (none of them contains Secrets).
var readonlyAPIGroups = []string{
	"admissionregistration.k8s.io", "apiextensions.k8s.io", "apiregistration.k8s.io", "apps",
	"autoscaling", "batch", "certificates.k8s.io", "coordination.k8s.io", "discovery.k8s.io",
	"events.k8s.io", "flowcontrol.apiserver.k8s.io", "metrics.k8s.io", "networking.k8s.io", "node.k8s.io",
	"policy", "rbac.authorization.k8s.io", "resource.k8s.io", "scheduling.k8s.io", "snapshot.storage.k8s.io",
	"storage.k8s.io", "storagemigration.k8s.io", "helm.cattle.io", "k3s.cattle.io",
}

// Bootstrap is config.json of the cluster agent (cluster-agent/internal/config).
type Bootstrap struct {
	PanelURL      string `json:"panel_url"`
	AgentEndpoint string `json:"agent_endpoint,omitempty"`
	CAFingerprint string `json:"ca_fingerprint"`
	EnrollToken   string `json:"enroll_token,omitempty"`
	ClusterID     string `json:"cluster_id"`
	Mode          string `json:"mode"`
}

// ManifestParams are the inputs of Render.
type ManifestParams struct {
	ClusterID     string
	ClusterName   string
	Mode          string
	Token         string
	PanelURL      string
	AgentEndpoint string
	CAFingerprint string
	// ImpersonateUsers, when non-empty in readonly mode, restricts the users
	// impersonate rule to these resourceNames (each normalized to
	// tunnel.UserPrefix + username). Empty keeps the existing default output.
	ImpersonateUsers []string
	Config           k8sconfig.Config
}

// Render returns the import YAML (multi document) for one cluster: namespace,
// ServiceAccount, ClusterRoles/Bindings per mode, the Role for the agent's own
// Secret, the Secret with the bootstrap configuration, the Deployment (image
// pinned by digest) and the egress-only NetworkPolicy. The output is
// deterministic.
func Render(p ManifestParams) ([]byte, error) {
	if p.Mode != ModeFull && p.Mode != ModeReadonly {
		return nil, fmt.Errorf("invalid mode %q", p.Mode)
	}
	if !k8sconfig.ValidImage(p.Config.ClusterAgentImage) {
		return nil, ErrNoImage
	}
	impRules, err := impersonateRules(p.Mode, p.ImpersonateUsers)
	if err != nil {
		return nil, err
	}
	boot, err := json.MarshalIndent(Bootstrap{
		PanelURL: p.PanelURL, AgentEndpoint: p.AgentEndpoint, CAFingerprint: p.CAFingerprint,
		EnrollToken: p.Token, ClusterID: p.ClusterID, Mode: p.Mode,
	}, "", "  ")
	if err != nil {
		return nil, err
	}
	labels := func(extra map[string]string) map[string]string {
		// Not zenitdeck.io/managed: that label marks the RBAC objects the
		// panel reconciles (and deletes when unexpected).
		m := map[string]string{PartOfLabel: "zenitdeck", ComponentLabel: ComponentValue}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	meta := func(name, ns string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Name: name, Namespace: ns, Labels: labels(nil),
			Annotations: map[string]string{"zenitdeck.io/cluster-id": p.ClusterID}}
	}
	sa := rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: ServiceAccount, Namespace: Namespace}

	objs := []any{
		&corev1.Namespace{TypeMeta: tm("v1", "Namespace"), ObjectMeta: metav1.ObjectMeta{Name: Namespace,
			Labels: labels(map[string]string{
				"pod-security.kubernetes.io/enforce": "restricted",
				"pod-security.kubernetes.io/warn":    "restricted",
			})}},
		&corev1.ServiceAccount{TypeMeta: tm("v1", "ServiceAccount"), ObjectMeta: meta(ServiceAccount, Namespace)},
		&rbacv1.ClusterRole{TypeMeta: tm("rbac.authorization.k8s.io/v1", "ClusterRole"), ObjectMeta: meta(ClusterRoleReadonly, ""),
			Rules: readonlyRules(p.Config.ReadonlyExtraAPIGroups)},
		clusterRoleBinding(meta(ClusterRoleReadonly, ""), ClusterRoleReadonly, sa),
		&rbacv1.ClusterRole{TypeMeta: tm("rbac.authorization.k8s.io/v1", "ClusterRole"), ObjectMeta: meta(ClusterRoleImpersonte, ""),
			Rules: impRules},
		clusterRoleBinding(meta(ClusterRoleImpersonte, ""), ClusterRoleImpersonte, sa),
		// The cluster agent only reads its Secret and writes it back with a
		// full Update (optimistic concurrency, cluster-agent/internal/state):
		// no patch, list, watch, create or delete.
		&rbacv1.Role{TypeMeta: tm("rbac.authorization.k8s.io/v1", "Role"), ObjectMeta: meta(RoleSecret, Namespace),
			Rules: []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"secrets"},
				ResourceNames: []string{SecretName}, Verbs: []string{"get", "update"}}}},
		&rbacv1.RoleBinding{TypeMeta: tm("rbac.authorization.k8s.io/v1", "RoleBinding"), ObjectMeta: meta(RoleSecret, Namespace),
			RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: RoleSecret},
			Subjects: []rbacv1.Subject{sa}},
	}
	if p.Mode == ModeFull {
		// SECURITY.md 4.4 / ARCHITECTURE.md 13 #6: managing bindings to any
		// ClusterRole is cluster-admin equivalent. The rights are bound to
		// RBACManagerGroup, which only the agent may impersonate (and only
		// on a signed panel request): the ServiceAccount itself keeps
		// reading, all writes are made impersonated as the acting user plus
		// that group and show up as such in the Kubernetes audit log.
		objs = append(objs,
			&rbacv1.ClusterRole{TypeMeta: tm("rbac.authorization.k8s.io/v1", "ClusterRole"), ObjectMeta: meta(ClusterRoleRBACMgr, ""),
				Rules: rbacManagerRules()},
			clusterRoleBinding(meta(ClusterRoleRBACMgr, ""), ClusterRoleRBACMgr,
				rbacv1.Subject{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: tunnel.RBACManagerGroup}),
		)
	}
	objs = append(objs,
		&corev1.Secret{TypeMeta: tm("v1", "Secret"), ObjectMeta: meta(SecretName, Namespace), Type: corev1.SecretTypeOpaque,
			StringData: map[string]string{ConfigKey: string(boot) + "\n"}},
		deployment(p, meta(DeploymentName, Namespace)),
	)
	if p.Config.NetworkPolicy.Enabled {
		np, err := networkPolicy(p, meta(NetworkPolicyName, Namespace))
		if err != nil {
			return nil, err
		}
		objs = append(objs, np)
	}

	var out bytes.Buffer
	fmt.Fprintf(&out, "# ZenitDeck cluster agent for cluster %q (%s), mode %s.\n", p.ClusterName, p.ClusterID, p.Mode)
	out.WriteString("# Review before applying. The Secret contains a one-time import token.\n")
	for _, o := range objs {
		b, err := yaml.Marshal(o)
		if err != nil {
			return nil, err
		}
		out.WriteString("---\n")
		out.Write(stripCreationTimestamp(b))
	}
	return out.Bytes(), nil
}

// ErrNoImage is returned while kubernetes.cluster_agent_image is not set.
var ErrNoImage = errors.New("kubernetes.cluster_agent_image is not configured (image pinned by digest required)")

func tm(apiVersion, kind string) metav1.TypeMeta {
	return metav1.TypeMeta{APIVersion: apiVersion, Kind: kind}
}

func clusterRoleBinding(m metav1.ObjectMeta, role string, subjects ...rbacv1.Subject) *rbacv1.ClusterRoleBinding {
	return &rbacv1.ClusterRoleBinding{TypeMeta: tm("rbac.authorization.k8s.io/v1", "ClusterRoleBinding"), ObjectMeta: m,
		RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role},
		Subjects: subjects}
}

func readonlyRules(extra []string) []rbacv1.PolicyRule {
	groups := append(append([]string{}, readonlyAPIGroups...), extra...)
	slices.Sort(groups)
	groups = slices.Compact(groups)
	read := []string{"get", "list", "watch"}
	// No "create" on selfsubjectaccessreviews: the panel's access checks
	// run impersonated as the user (authorized by the user's RBAC), and the
	// agent never sends a POST as its own ServiceAccount (background
	// tunnels are read-only).
	return []rbacv1.PolicyRule{
		{APIGroups: []string{""}, Resources: readonlyCoreResources, Verbs: read},
		{APIGroups: groups, Resources: []string{"*"}, Verbs: read},
		{NonResourceURLs: []string{"/api", "/api/*", "/apis", "/apis/*", "/healthz", "/livez", "/readyz", "/openapi", "/openapi/*", "/version", "/version/"}, Verbs: []string{"get"}},
	}
}

// impersonateRules allows impersonating ZenitDeck users and exactly the
// ZenitDeck groups. When users is non-empty in readonly mode, user
// impersonation is restricted via resourceNames to those identities (each
// normalized to tunnel.UserPrefix + username); otherwise RBAC cannot restrict
// user names by prefix and the cluster agent only accepts "zenitdeck:user:*"
// from a signed header.
func impersonateRules(mode string, users []string) ([]rbacv1.PolicyRule, error) {
	userNames, err := normalizeImpersonateUsers(users)
	if err != nil {
		return nil, err
	}
	userRule := rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"users"}, Verbs: []string{"impersonate"}}
	if mode == ModeReadonly && len(userNames) > 0 {
		userRule.ResourceNames = userNames
	}
	groups := []string{}
	for _, r := range tunnel.Roles {
		groups = append(groups, tunnel.RolePrefix+r)
	}
	if mode == ModeFull {
		groups = append(groups, tunnel.RBACManagerGroup)
	}
	return []rbacv1.PolicyRule{
		userRule,
		{APIGroups: []string{""}, Resources: []string{"groups"}, ResourceNames: groups, Verbs: []string{"impersonate"}},
	}, nil
}

func normalizeImpersonateUsers(users []string) ([]string, error) {
	if len(users) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(users))
	for _, raw := range users {
		name := strings.TrimPrefix(raw, tunnel.UserPrefix)
		if err := tunnel.ValidateUsername(name); err != nil {
			return nil, fmt.Errorf("invalid impersonate user %q: %w", raw, err)
		}
		out = append(out, tunnel.UserPrefix+name)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

func rbacManagerRules() []rbacv1.PolicyRule {
	return []rbacv1.PolicyRule{
		{APIGroups: []string{rbacv1.GroupName}, Resources: []string{"clusterrolebindings", "rolebindings"},
			Verbs: []string{"get", "list", "watch", "create", "update", "patch", "delete"}},
		{APIGroups: []string{rbacv1.GroupName}, Resources: []string{"clusterroles"}, Verbs: []string{"get", "list", "watch", "bind", "escalate"}},
		{APIGroups: []string{rbacv1.GroupName}, Resources: []string{"clusterroles"}, Verbs: []string{"create"}},
		{APIGroups: []string{rbacv1.GroupName}, Resources: []string{"clusterroles"}, ResourceNames: []string{"zenitdeck-operator", "zenitdeck-operator-nodes"},
			Verbs: []string{"update", "patch", "delete"}},
		{APIGroups: []string{rbacv1.GroupName}, Resources: []string{"roles"}, Verbs: []string{"get", "list", "watch", "bind", "escalate"}},
	}
}

func deployment(p ManifestParams, m metav1.ObjectMeta) *appsv1.Deployment {
	one := int32(1)
	revisions := int32(3)
	no, yes := false, true
	uid := int64(65532)
	res := corev1.ResourceRequirements{Requests: corev1.ResourceList{}, Limits: corev1.ResourceList{}}
	set := func(l corev1.ResourceList, name corev1.ResourceName, q string) {
		if q != "" {
			l[name] = resource.MustParse(q)
		}
	}
	r := p.Config.AgentResources
	set(res.Requests, corev1.ResourceCPU, r.RequestsCPU)
	set(res.Requests, corev1.ResourceMemory, r.RequestsMemory)
	set(res.Limits, corev1.ResourceCPU, r.LimitsCPU)
	set(res.Limits, corev1.ResourceMemory, r.LimitsMemory)
	podLabels := map[string]string{ComponentLabel: ComponentValue}
	spec := corev1.PodSpec{
		ServiceAccountName:           ServiceAccount,
		AutomountServiceAccountToken: &yes,
		EnableServiceLinks:           &no,
		PriorityClassName:            "",
		SecurityContext: &corev1.PodSecurityContext{
			RunAsNonRoot: &yes, RunAsUser: &uid, RunAsGroup: &uid, FSGroup: &uid,
			SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
		Containers: []corev1.Container{{
			Name:            "agent",
			Image:           p.Config.ClusterAgentImage,
			ImagePullPolicy: corev1.PullIfNotPresent,
			Args:            []string{"run", "--config", ConfigMountPath + "/" + ConfigKey},
			Env: []corev1.EnvVar{
				{Name: "POD_NAME", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"}}},
				{Name: "POD_NAMESPACE", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.namespace"}}},
			},
			Resources: res,
			SecurityContext: &corev1.SecurityContext{
				AllowPrivilegeEscalation: &no, ReadOnlyRootFilesystem: &yes, RunAsNonRoot: &yes,
				Capabilities:   &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			},
			VolumeMounts: []corev1.VolumeMount{
				{Name: "config", MountPath: ConfigMountPath, ReadOnly: true},
				{Name: "tmp", MountPath: "/tmp"},
			},
		}},
		Volumes: []corev1.Volume{
			{Name: "config", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: SecretName}}},
			{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}}},
		},
	}
	if p.Config.ImagePullSecret != "" {
		spec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: p.Config.ImagePullSecret}}
	}
	return &appsv1.Deployment{TypeMeta: tm("apps/v1", "Deployment"), ObjectMeta: m,
		Spec: appsv1.DeploymentSpec{
			Replicas:             &one,
			RevisionHistoryLimit: &revisions,
			// Never two agents at once (one control stream per cluster).
			Strategy: appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType},
			Selector: &metav1.LabelSelector{MatchLabels: podLabels},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: podLabels}, Spec: spec},
		}}
}

// networkPolicy allows no ingress and egress only to DNS, the panel and the
// API server.
func networkPolicy(p ManifestParams, m metav1.ObjectMeta) (*networkingv1.NetworkPolicy, error) {
	np := p.Config.NetworkPolicy
	panelPorts := np.PanelPorts
	if len(panelPorts) == 0 {
		var err error
		if panelPorts, err = defaultPanelPorts(p.PanelURL, p.AgentEndpoint); err != nil {
			return nil, err
		}
	}
	tcp, udp := corev1.ProtocolTCP, corev1.ProtocolUDP
	ports := func(ps []int) []networkingv1.NetworkPolicyPort {
		ps = append([]int(nil), ps...)
		sort.Ints(ps)
		ps = slices.Compact(ps)
		out := make([]networkingv1.NetworkPolicyPort, 0, len(ps))
		for _, port := range ps {
			v := intstr.FromInt32(int32(port))
			out = append(out, networkingv1.NetworkPolicyPort{Protocol: &tcp, Port: &v})
		}
		return out
	}
	peers := func(cidrs []string) []networkingv1.NetworkPolicyPeer {
		if len(cidrs) == 0 {
			return []networkingv1.NetworkPolicyPeer{{IPBlock: &networkingv1.IPBlock{CIDR: "0.0.0.0/0"}}, {IPBlock: &networkingv1.IPBlock{CIDR: "::/0"}}}
		}
		out := make([]networkingv1.NetworkPolicyPeer, 0, len(cidrs))
		for _, c := range cidrs {
			out = append(out, networkingv1.NetworkPolicyPeer{IPBlock: &networkingv1.IPBlock{CIDR: c}})
		}
		return out
	}
	dns := intstr.FromInt32(53)
	return &networkingv1.NetworkPolicy{TypeMeta: tm("networking.k8s.io/v1", "NetworkPolicy"), ObjectMeta: m,
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{ComponentLabel: ComponentValue}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			Egress: []networkingv1.NetworkPolicyEgressRule{
				{
					To: []networkingv1.NetworkPolicyPeer{{
						NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": np.DNSNamespace}},
						PodSelector:       &metav1.LabelSelector{MatchLabels: np.DNSPodLabels},
					}},
					Ports: []networkingv1.NetworkPolicyPort{{Protocol: &udp, Port: &dns}, {Protocol: &tcp, Port: &dns}},
				},
				{To: peers(np.PanelCIDRs), Ports: ports(panelPorts)},
				{To: peers(np.APIServerCIDRs), Ports: ports(np.APIServerPorts)},
			},
		}}, nil
}

// defaultPanelPorts are the ports of the public URL (registration) and of
// the agent endpoint (gateway).
func defaultPanelPorts(panelURL, endpoint string) ([]int, error) {
	u, err := url.Parse(panelURL)
	if err != nil {
		return nil, err
	}
	port := 443
	if u.Port() != "" {
		if port, err = strconv.Atoi(u.Port()); err != nil {
			return nil, err
		}
	}
	out := []int{port}
	if endpoint != "" {
		_, ps, err := net.SplitHostPort(endpoint)
		if err != nil {
			return nil, fmt.Errorf("agent endpoint: %w", err)
		}
		p, err := strconv.Atoi(ps)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

// stripCreationTimestamp removes "creationTimestamp: null" lines that
// sigs.k8s.io/yaml emits for empty ObjectMeta timestamps.
func stripCreationTimestamp(b []byte) []byte {
	var out bytes.Buffer
	for _, line := range bytes.SplitAfter(b, []byte("\n")) {
		if bytes.Equal(bytes.TrimSpace(line), []byte("creationTimestamp: null")) {
			continue
		}
		out.Write(line)
	}
	return out.Bytes()
}
