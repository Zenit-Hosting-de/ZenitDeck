package k8sprov

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Limits of the action parameters.
const (
	MaxPreflightPorts = 32
	MaxPortRange      = 64
	MaxTLSSANs        = 16
	MaxLabels         = 32
	MaxTaints         = 16
	MaxDisable        = 16
	MaxTokenLen       = 512
	MaxRetention      = 1000
)

var (
	// RFC 1123 label / subdomain (lowercase).
	dnsLabelRe     = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	dnsSubdomainRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*$`)
	// Kubernetes qualified name part and label value.
	labelNameRe  = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9_.-]{0,61}[A-Za-z0-9])?$`)
	labelValueRe = regexp.MustCompile(`^([A-Za-z0-9]([A-Za-z0-9_.-]{0,61}[A-Za-z0-9])?)?$`)
	// Join tokens: k3s/RKE2 format K10<hex>::server:<secret> or a user-chosen
	// token. No whitespace, quotes or control characters.
	tokenRe        = regexp.MustCompile(`^[A-Za-z0-9._:+/=@-]{1,512}$`)
	cronFieldRe    = regexp.MustCompile(`^[0-9*/,-]{1,32}$`)
	snapshotNameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,62})$`)
	snapshotFileRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,254}$`)
	s3BucketRe     = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	s3FolderRe     = regexp.MustCompile(`^[A-Za-z0-9._/-]{0,255}$`)
	s3RegionRe     = regexp.MustCompile(`^[a-z0-9-]{0,32}$`)
	s3AccessKeyRe  = regexp.MustCompile(`^[A-Za-z0-9+/=._-]{1,256}$`)
)

// kubeletAllowedLabelPrefixes may be set by the kubelet itself
// (NodeRestriction); other kubernetes.io / k8s.io labels make the kubelet
// fail to start.
var kubeletAllowedLabels = map[string]bool{
	"kubernetes.io/hostname": true, "kubernetes.io/arch": true, "kubernetes.io/os": true,
	"beta.kubernetes.io/instance-type": true, "node.kubernetes.io/instance-type": true,
	"failure-domain.beta.kubernetes.io/region": true, "failure-domain.beta.kubernetes.io/zone": true,
	"topology.kubernetes.io/region": true, "topology.kubernetes.io/zone": true,
}

// ValidateLabelKey checks a Kubernetes label / taint key ([prefix/]name).
func ValidateLabelKey(k string) error {
	if k == "" || len(k) > 317 {
		return errors.New("invalid key length")
	}
	prefix, name, hasPrefix := strings.Cut(k, "/")
	if !hasPrefix {
		name, prefix = prefix, ""
	}
	if hasPrefix && (prefix == "" || len(prefix) > 253 || !dnsSubdomainRe.MatchString(prefix)) {
		return fmt.Errorf("invalid key prefix in %q", truncate(k, 64))
	}
	if !labelNameRe.MatchString(name) {
		return fmt.Errorf("invalid key %q", truncate(k, 64))
	}
	return nil
}

// ValidateNodeLabel checks a node label set through the kubelet.
func ValidateNodeLabel(k, v string) error {
	if err := ValidateLabelKey(k); err != nil {
		return err
	}
	if !labelValueRe.MatchString(v) {
		return fmt.Errorf("invalid value for label %q", truncate(k, 64))
	}
	if prefix, _, ok := strings.Cut(k, "/"); ok && !kubeletAllowedLabels[k] {
		for _, ns := range []string{"kubernetes.io", "k8s.io"} {
			if prefix == ns || strings.HasSuffix(prefix, "."+ns) {
				if prefix == "kubelet.kubernetes.io" || prefix == "node.kubernetes.io" ||
					strings.HasSuffix(prefix, ".kubelet.kubernetes.io") || strings.HasSuffix(prefix, ".node.kubernetes.io") {
					continue
				}
				return fmt.Errorf("label %q is in a namespace the kubelet may not set", truncate(k, 64))
			}
		}
	}
	return nil
}

// ValidateTaint checks a node taint.
func ValidateTaint(t *agentv1.KubernetesTaint) error {
	if err := ValidateLabelKey(t.GetKey()); err != nil {
		return fmt.Errorf("taint: %w", err)
	}
	if !labelValueRe.MatchString(t.GetValue()) {
		return fmt.Errorf("taint %q: invalid value", truncate(t.GetKey(), 64))
	}
	if taintEffect(t.GetEffect()) == "" {
		return fmt.Errorf("taint %q: effect missing", truncate(t.GetKey(), 64))
	}
	return nil
}

func taintEffect(e agentv1.KubernetesTaintEffect) string {
	switch e {
	case agentv1.KubernetesTaintEffect_KUBERNETES_TAINT_EFFECT_NO_SCHEDULE:
		return "NoSchedule"
	case agentv1.KubernetesTaintEffect_KUBERNETES_TAINT_EFFECT_PREFER_NO_SCHEDULE:
		return "PreferNoSchedule"
	case agentv1.KubernetesTaintEffect_KUBERNETES_TAINT_EFFECT_NO_EXECUTE:
		return "NoExecute"
	}
	return ""
}

// ValidateSAN checks a TLS SAN (DNS name or IP address, no wildcards).
func ValidateSAN(s string) error {
	if _, err := netip.ParseAddr(s); err == nil {
		if strings.Contains(s, "%") {
			return fmt.Errorf("tls_san %q: zone not allowed", truncate(s, 64))
		}
		return nil
	}
	if len(s) > 253 || !dnsSubdomainRe.MatchString(s) {
		return fmt.Errorf("invalid tls_san %q", truncate(s, 64))
	}
	return nil
}

// ValidateToken checks a join token.
func ValidateToken(t string) error {
	if !tokenRe.MatchString(t) {
		return errors.New("invalid join token (1-512 characters of [A-Za-z0-9._:+/=@-])")
	}
	return nil
}

// ValidateServerURL checks the URL of an existing server (https://host:port).
func ValidateServerURL(s string) error {
	if len(s) > 512 {
		return errors.New("server_url too long")
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.Opaque != "" {
		return errors.New("server_url must be https://host:port")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") || u.ForceQuery {
		return errors.New("server_url must not contain credentials, path, query or fragment")
	}
	host, port, err := net.SplitHostPort(u.Host)
	if err != nil {
		return errors.New("server_url must contain an explicit port")
	}
	if p, err := strconv.Atoi(port); err != nil || p < 1 || p > 65535 {
		return errors.New("server_url: invalid port")
	}
	if a, err := netip.ParseAddr(host); err == nil {
		if a.Zone() != "" {
			return errors.New("server_url: zone not allowed")
		}
		return nil
	}
	if len(host) > 253 || !dnsSubdomainRe.MatchString(host) {
		return errors.New("server_url: invalid host")
	}
	return nil
}

func validateAddrs(field string, list []string, limit int, prefixes bool) error {
	if len(list) > limit {
		return fmt.Errorf("%s: at most %d entries", field, limit)
	}
	fam := map[bool]bool{}
	for _, s := range list {
		var a netip.Addr
		if prefixes {
			p, err := netip.ParsePrefix(s)
			if err != nil || p.Masked() != p {
				return fmt.Errorf("%s: invalid CIDR %q", field, truncate(s, 64))
			}
			a = p.Addr()
		} else {
			var err error
			a, err = netip.ParseAddr(s)
			if err != nil || a.Zone() != "" {
				return fmt.Errorf("%s: invalid IP address %q", field, truncate(s, 64))
			}
		}
		if fam[a.Is4()] {
			return fmt.Errorf("%s: at most one entry per address family", field)
		}
		fam[a.Is4()] = true
	}
	return nil
}

// ValidateCron checks a five-field cron expression.
func ValidateCron(s string) error {
	f := strings.Fields(s)
	if len(f) != 5 || strings.Join(f, " ") != s {
		return errors.New("snapshot_schedule_cron: want five space-separated fields")
	}
	for _, x := range f {
		if !cronFieldRe.MatchString(x) {
			return fmt.Errorf("snapshot_schedule_cron: invalid field %q", truncate(x, 32))
		}
	}
	return nil
}

// ValidateS3 checks an S3 target.
func ValidateS3(s *agentv1.KubernetesS3Config) error {
	host, port, err := net.SplitHostPort(s.GetEndpoint())
	if err != nil {
		host, port = s.GetEndpoint(), ""
	}
	if port != "" {
		if p, err := strconv.Atoi(port); err != nil || p < 1 || p > 65535 {
			return errors.New("s3.endpoint: invalid port")
		}
	}
	if a, aerr := netip.ParseAddr(host); aerr == nil {
		if a.Zone() != "" || strings.Contains(host, "%") {
			return errors.New("s3.endpoint: IPv6 zone identifier not allowed")
		}
	} else if len(host) > 253 || !dnsSubdomainRe.MatchString(host) {
		return errors.New("s3.endpoint: want host or host:port without scheme")
	}
	if !s3BucketRe.MatchString(s.GetBucket()) || strings.Contains(s.GetBucket(), "..") {
		return errors.New("s3.bucket: invalid bucket name")
	}
	if !s3FolderRe.MatchString(s.GetFolder()) || strings.Contains(s.GetFolder(), "..") || strings.HasPrefix(s.GetFolder(), "/") {
		return errors.New("s3.folder: invalid folder")
	}
	if !s3RegionRe.MatchString(s.GetRegion()) {
		return errors.New("s3.region: invalid region")
	}
	if (s.GetAccessKey() == "") != (s.GetSecretKey() == "") {
		return errors.New("s3: access_key and secret_key must be set together")
	}
	if s.GetAccessKey() != "" && !s3AccessKeyRe.MatchString(s.GetAccessKey()) {
		return errors.New("s3.access_key: invalid")
	}
	if sk := s.GetSecretKey(); sk != "" && (len(sk) > 256 || !printableNoSpace(sk)) {
		return errors.New("s3.secret_key: invalid (1-256 printable ASCII characters without spaces)")
	}
	return nil
}

func printableNoSpace(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] <= ' ' || s[i] >= 0x7f {
			return false
		}
	}
	return true
}

// validateNodeConfig checks the node configuration for distribution and role.
func validateNodeConfig(d *DistroConfig, name, role string, c *agentv1.KubernetesNodeConfig) error {
	if c == nil {
		return nil
	}
	if n := c.GetNodeName(); n != "" && !dnsLabelRe.MatchString(n) {
		return fmt.Errorf("invalid node_name %q", truncate(n, 64))
	}
	if err := validateAddrs("node_ip", c.GetNodeIp(), 2, false); err != nil {
		return err
	}
	if err := validateAddrs("node_external_ip", c.GetNodeExternalIp(), 2, false); err != nil {
		return err
	}
	if len(c.GetNodeLabels()) > MaxLabels {
		return fmt.Errorf("node_labels: at most %d labels", MaxLabels)
	}
	for k, v := range c.GetNodeLabels() {
		if err := ValidateNodeLabel(k, v); err != nil {
			return fmt.Errorf("node_labels: %w", err)
		}
	}
	if len(c.GetNodeTaints()) > MaxTaints {
		return fmt.Errorf("node_taints: at most %d taints", MaxTaints)
	}
	for _, t := range c.GetNodeTaints() {
		if err := ValidateTaint(t); err != nil {
			return fmt.Errorf("node_taints: %w", err)
		}
	}
	serverOnly := len(c.GetClusterCidr()) > 0 || len(c.GetServiceCidr()) > 0 || len(c.GetClusterDns()) > 0 ||
		c.GetCni() != "" || c.GetFlannelBackend() != "" || len(c.GetDisable()) > 0 || len(c.GetTlsSan()) > 0 ||
		c.GetEtcd() != nil || c.GetSecretsEncryption()
	if role == RoleAgent {
		if serverOnly {
			return errors.New("cluster_cidr, service_cidr, cluster_dns, cni, flannel_backend, disable, tls_san, etcd and secrets_encryption are server-only settings")
		}
		return nil
	}
	if err := validateAddrs("cluster_cidr", c.GetClusterCidr(), 2, true); err != nil {
		return err
	}
	if err := validateAddrs("service_cidr", c.GetServiceCidr(), 2, true); err != nil {
		return err
	}
	if err := validateAddrs("cluster_dns", c.GetClusterDns(), 2, false); err != nil {
		return err
	}
	if cni := c.GetCni(); cni != "" && !contains(d.CNI, cni) {
		return fmt.Errorf("cni %q is not allowed (allowed: %v)", truncate(cni, 32), d.CNI)
	}
	if fb := c.GetFlannelBackend(); fb != "" {
		if name != DistroK3s {
			return errors.New("flannel_backend is a k3s setting")
		}
		if c.GetCni() == "none" {
			return errors.New("flannel_backend requires cni flannel")
		}
		if !contains(d.FlannelBackends, fb) {
			return fmt.Errorf("flannel_backend %q is not allowed (allowed: %v)", truncate(fb, 32), d.FlannelBackends)
		}
	}
	if len(c.GetDisable()) > MaxDisable {
		return fmt.Errorf("disable: at most %d entries", MaxDisable)
	}
	seen := map[string]bool{}
	for _, x := range c.GetDisable() {
		if !contains(d.Disable, x) {
			return fmt.Errorf("disable: %q is not allowed (allowed: %v)", truncate(x, 32), d.Disable)
		}
		if seen[x] {
			return fmt.Errorf("disable: duplicate %q", x)
		}
		seen[x] = true
	}
	if len(c.GetTlsSan()) > MaxTLSSANs {
		return fmt.Errorf("tls_san: at most %d entries", MaxTLSSANs)
	}
	for _, s := range c.GetTlsSan() {
		if err := ValidateSAN(s); err != nil {
			return err
		}
	}
	if e := c.GetEtcd(); e != nil {
		if cr := e.GetSnapshotScheduleCron(); cr != "" {
			if err := ValidateCron(cr); err != nil {
				return err
			}
		}
		if e.GetSnapshotRetention() > MaxRetention {
			return fmt.Errorf("etcd.snapshot_retention: at most %d", MaxRetention)
		}
		if e.GetS3() != nil {
			if err := ValidateS3(e.GetS3()); err != nil {
				return fmt.Errorf("etcd.%w", err)
			}
		}
	}
	return nil
}

// validateVersion checks a version against the syntax and the allowlist.
func validateVersion(d *DistroConfig, name, v string) error {
	if _, err := ParseVersion(name, v); err != nil {
		return err
	}
	if !d.versionAllowed(v) {
		return fmt.Errorf("%s version %s is not allowed by the local configuration", name, v)
	}
	return nil
}

func distroOf(cfg *Config, d agentv1.KubernetesDistribution) (string, *DistroConfig, error) {
	name, ok := distroName(d)
	if !ok {
		return "", nil, errors.New("distribution missing or unknown")
	}
	dc, _ := cfg.Distro(name)
	return name, dc, nil
}

// ValidateAction checks a KubernetesAction against cfg. It has no side effects.
func ValidateAction(cfg *Config, a *agentv1.KubernetesAction) error {
	if a == nil {
		return errors.New("kubernetes action missing")
	}
	switch op := a.GetOp().(type) {
	case *agentv1.KubernetesAction_Preflight:
		if _, _, err := distroOf(cfg, op.Preflight.GetDistribution()); err != nil {
			return err
		}
		if _, ok := roleName(op.Preflight.GetRole()); !ok {
			return errors.New("role missing")
		}
		if len(op.Preflight.GetPorts()) > MaxPreflightPorts {
			return fmt.Errorf("ports: at most %d entries", MaxPreflightPorts)
		}
		for _, p := range op.Preflight.GetPorts() {
			if p.GetPort() < 1 || p.GetPort() > 65535 || (p.GetTo() != 0 && (p.GetTo() < p.GetPort() || p.GetTo() > 65535 || p.GetTo()-p.GetPort() > MaxPortRange)) {
				return fmt.Errorf("invalid port %d-%d", p.GetPort(), p.GetTo())
			}
			if p.GetProtocol() == agentv1.KubernetesPortProtocol_KUBERNETES_PORT_PROTOCOL_UNSPECIFIED {
				return errors.New("port protocol missing")
			}
		}
		return nil
	case *agentv1.KubernetesAction_InstallServer:
		in := op.InstallServer
		name, dc, err := distroOf(cfg, in.GetDistribution())
		if err != nil {
			return err
		}
		if err := validateVersion(dc, name, in.GetVersion()); err != nil {
			return err
		}
		if in.GetClusterInit() {
			if in.GetServerUrl() != "" {
				return errors.New("server_url must be empty with cluster_init")
			}
			if in.GetToken() != "" {
				if err := ValidateToken(in.GetToken()); err != nil {
					return err
				}
			}
		} else {
			if err := ValidateServerURL(in.GetServerUrl()); err != nil {
				return err
			}
			if err := ValidateToken(in.GetToken()); err != nil {
				return err
			}
		}
		return validateNodeConfig(dc, name, RoleServer, in.GetConfig())
	case *agentv1.KubernetesAction_InstallAgent:
		in := op.InstallAgent
		name, dc, err := distroOf(cfg, in.GetDistribution())
		if err != nil {
			return err
		}
		if err := validateVersion(dc, name, in.GetVersion()); err != nil {
			return err
		}
		if err := ValidateServerURL(in.GetServerUrl()); err != nil {
			return err
		}
		if err := ValidateToken(in.GetToken()); err != nil {
			return err
		}
		return validateNodeConfig(dc, name, RoleAgent, in.GetConfig())
	case *agentv1.KubernetesAction_ReadJoinToken:
		_, _, err := distroOf(cfg, op.ReadJoinToken.GetDistribution())
		return err
	case *agentv1.KubernetesAction_Uninstall:
		_, _, err := distroOf(cfg, op.Uninstall.GetDistribution())
		return err
	case *agentv1.KubernetesAction_Upgrade:
		name, dc, err := distroOf(cfg, op.Upgrade.GetDistribution())
		if err != nil {
			return err
		}
		return validateVersion(dc, name, op.Upgrade.GetVersion())
	case *agentv1.KubernetesAction_NodeStatus:
		return nil
	case *agentv1.KubernetesAction_EtcdSnapshot:
		if _, _, err := distroOf(cfg, op.EtcdSnapshot.GetDistribution()); err != nil {
			return err
		}
		if !snapshotNameRe.MatchString(op.EtcdSnapshot.GetName()) {
			return errors.New("snapshot name must match [a-z0-9][a-z0-9-]{0,62}")
		}
		if s := op.EtcdSnapshot.GetS3(); s != nil {
			return ValidateS3(s)
		}
		return nil
	case *agentv1.KubernetesAction_EtcdSnapshotList:
		if _, _, err := distroOf(cfg, op.EtcdSnapshotList.GetDistribution()); err != nil {
			return err
		}
		if s := op.EtcdSnapshotList.GetS3(); s != nil {
			return ValidateS3(s)
		}
		return nil
	case *agentv1.KubernetesAction_EtcdRestore:
		r := op.EtcdRestore
		if _, _, err := distroOf(cfg, r.GetDistribution()); err != nil {
			return err
		}
		switch r.GetMode() {
		case agentv1.KubernetesRestoreMode_KUBERNETES_RESTORE_MODE_RESTORE:
			if !snapshotFileRe.MatchString(r.GetSnapshot()) || strings.Contains(r.GetSnapshot(), "..") {
				return errors.New("invalid snapshot file name")
			}
			if s := r.GetS3(); s != nil {
				return ValidateS3(s)
			}
			return nil
		case agentv1.KubernetesRestoreMode_KUBERNETES_RESTORE_MODE_REJOIN:
			if r.GetSnapshot() != "" || r.GetS3() != nil {
				return errors.New("snapshot and s3 must be empty for mode REJOIN")
			}
			return nil
		}
		return errors.New("restore mode missing")
	case *agentv1.KubernetesAction_ApplyBootstrapManifest:
		m := op.ApplyBootstrapManifest
		if _, _, err := distroOf(cfg, m.GetDistribution()); err != nil {
			return err
		}
		y := m.GetYaml()
		if len(y) == 0 {
			return errors.New("manifest empty")
		}
		if len(y) > cfg.MaxManifestBytes {
			return fmt.Errorf("manifest too large (%d > %d bytes)", len(y), cfg.MaxManifestBytes)
		}
		if !utf8.Valid(y) || strings.ContainsRune(string(y), 0) {
			return errors.New("manifest must be UTF-8 text")
		}
		return nil
	case *agentv1.KubernetesAction_ServiceControl:
		if _, _, err := distroOf(cfg, op.ServiceControl.GetDistribution()); err != nil {
			return err
		}
		if serviceVerb(op.ServiceControl.GetOperation()) == "" {
			return errors.New("service operation missing")
		}
		return nil
	}
	return errors.New("kubernetes action without operation")
}

func serviceVerb(o agentv1.KubernetesServiceOperation) string {
	switch o {
	case agentv1.KubernetesServiceOperation_KUBERNETES_SERVICE_OPERATION_START:
		return "start"
	case agentv1.KubernetesServiceOperation_KUBERNETES_SERVICE_OPERATION_STOP:
		return "stop"
	case agentv1.KubernetesServiceOperation_KUBERNETES_SERVICE_OPERATION_RESTART:
		return "restart"
	}
	return ""
}

// Secrets returns the secret values of a (validated) action, for redaction.
func Secrets(a *agentv1.KubernetesAction) []string {
	var out []string
	addS3 := func(s *agentv1.KubernetesS3Config) {
		if s != nil {
			out = append(out, s.GetSecretKey())
		}
	}
	switch op := a.GetOp().(type) {
	case *agentv1.KubernetesAction_InstallServer:
		out = append(out, op.InstallServer.GetToken())
		addS3(op.InstallServer.GetConfig().GetEtcd().GetS3())
	case *agentv1.KubernetesAction_InstallAgent:
		out = append(out, op.InstallAgent.GetToken())
	case *agentv1.KubernetesAction_EtcdSnapshot:
		addS3(op.EtcdSnapshot.GetS3())
	case *agentv1.KubernetesAction_EtcdSnapshotList:
		addS3(op.EtcdSnapshotList.GetS3())
	case *agentv1.KubernetesAction_EtcdRestore:
		addS3(op.EtcdRestore.GetS3())
	}
	res := out[:0]
	for _, s := range out {
		if s != "" {
			res = append(res, s)
		}
	}
	return res
}

// Redact replaces every occurrence of a secret in s.
func Redact(s string, secrets []string) string {
	for _, sec := range secrets {
		if sec != "" {
			s = strings.ReplaceAll(s, sec, "[REDACTED]")
		}
	}
	return s
}
