package clustertools

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"regexp"
	"sort"
	"strconv"
	"strings"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

var (
	pveClusterNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,14}$`)
	pveNodeNameRe    = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)
	dnsLabelRe       = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)
	fingerprintRe    = regexp.MustCompile(`^[0-9A-Fa-f]{2}(:[0-9A-Fa-f]{2}){31}$`)
	patroniMemberRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	sentinelMasterRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
	cephClientIDRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
	unitNameRe       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9:_.@-]{0,250}\.(service|target|socket)$`)
	routerIDRe       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
	vrrpNameRe       = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,31}$`)
	ifNameRe         = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,14}$`)
)

// Limits of action parameters.
const (
	maxPasswordBytes = 256
	maxVIPs          = 20
	maxPeers         = 16
	maxTrackIfaces   = 8
	maxAuthPass      = 8
)

// ErrReadOnly is returned for state-changing operations when
// clustertools.read_only is set.
var ErrReadOnly = errors.New("cluster tools are read-only on this server (clustertools.read_only)")

// validHost reports whether s is an IP address or an RFC 1123 host name.
func validHost(s string) bool {
	if s == "" || len(s) > 253 {
		return false
	}
	if _, err := netip.ParseAddr(s); err == nil {
		return !strings.Contains(s, "%")
	}
	for _, l := range strings.Split(strings.TrimSuffix(s, "."), ".") {
		if !dnsLabelRe.MatchString(l) {
			return false
		}
	}
	// A purely numeric dotted name that is no valid IP is rejected.
	if _, err := strconv.Atoi(strings.ReplaceAll(s, ".", "")); err == nil {
		return false
	}
	return true
}

func isLoopbackHost(h string) bool {
	if h == "localhost" {
		return true
	}
	a, err := netip.ParseAddr(h)
	return err == nil && a.IsLoopback()
}

func validIP(s string) bool {
	a, err := netip.ParseAddr(s)
	return err == nil && a.Zone() == "" && !a.IsUnspecified()
}

// toolOf returns the tool an operation belongs to and whether it changes state.
func toolOf(a *agentv1.ClusterToolAction) (tool string, mutating bool, err error) {
	switch a.GetOp().(type) {
	case *agentv1.ClusterToolAction_PveStatus:
		return ToolPve, false, nil
	case *agentv1.ClusterToolAction_PveCreate, *agentv1.ClusterToolAction_PveJoin, *agentv1.ClusterToolAction_PveDelNode:
		return ToolPve, true, nil
	case *agentv1.ClusterToolAction_CephStatus, *agentv1.ClusterToolAction_CephOsdList, *agentv1.ClusterToolAction_CephOsdSafeToDestroy:
		return ToolCeph, false, nil
	case *agentv1.ClusterToolAction_CephOsdOut, *agentv1.ClusterToolAction_CephOsdIn, *agentv1.ClusterToolAction_CephOsdPurge:
		return ToolCeph, true, nil
	case *agentv1.ClusterToolAction_KeepalivedStatus:
		return ToolKeepalived, false, nil
	case *agentv1.ClusterToolAction_KeepalivedRender:
		// A dry run only renders and tests.
		return ToolKeepalived, !a.GetKeepalivedRender().GetDryRun(), nil
	case *agentv1.ClusterToolAction_PatroniStatus:
		return ToolPatroni, false, nil
	case *agentv1.ClusterToolAction_PatroniSwitchover, *agentv1.ClusterToolAction_PatroniFailover:
		return ToolPatroni, true, nil
	case *agentv1.ClusterToolAction_RedisSentinelStatus:
		return ToolRedisSentinel, false, nil
	case *agentv1.ClusterToolAction_RedisSentinelFailover:
		return ToolRedisSentinel, true, nil
	}
	return "", false, errors.New("cluster tool action without operation")
}

func (c *Config) toolEnabled(tool string) bool {
	switch tool {
	case ToolPve:
		return c.Pve.Enabled
	case ToolCeph:
		return c.Ceph.Enabled
	case ToolKeepalived:
		return c.Keepalived.Enabled
	case ToolPatroni:
		return c.Patroni.Enabled
	case ToolRedisSentinel:
		return c.RedisSentinel.Enabled
	}
	return false
}

// ValidateAction checks an action against the configuration without side
// effects. Error messages never contain secret values.
func (c *Config) ValidateAction(a *agentv1.ClusterToolAction) error {
	if a == nil {
		return errors.New("cluster tool action missing")
	}
	tool, mutating, err := toolOf(a)
	if err != nil {
		return err
	}
	if !c.toolEnabled(tool) {
		return fmt.Errorf("cluster tool %q is disabled in the agent configuration", tool)
	}
	if mutating && c.ReadOnly {
		return ErrReadOnly
	}
	switch op := a.GetOp().(type) {
	case *agentv1.ClusterToolAction_PveCreate:
		if !pveClusterNameRe.MatchString(op.PveCreate.GetClusterName()) {
			return errors.New("invalid cluster name (1-15 characters [A-Za-z0-9-])")
		}
		if l := op.PveCreate.GetLink0Address(); l != "" && !validIP(l) {
			return errors.New("invalid link0 address")
		}
	case *agentv1.ClusterToolAction_PveJoin:
		return validatePveJoin(op.PveJoin)
	case *agentv1.ClusterToolAction_PveDelNode:
		n := op.PveDelNode.GetNode()
		if !pveNodeNameRe.MatchString(n) {
			return errors.New("invalid node name")
		}
		if op.PveDelNode.GetConfirm() != n {
			return errors.New("confirmation does not match the node name")
		}
	case *agentv1.ClusterToolAction_CephOsdOut:
		return c.validOsd(op.CephOsdOut.GetId())
	case *agentv1.ClusterToolAction_CephOsdIn:
		return c.validOsd(op.CephOsdIn.GetId())
	case *agentv1.ClusterToolAction_CephOsdSafeToDestroy:
		return c.validOsd(op.CephOsdSafeToDestroy.GetId())
	case *agentv1.ClusterToolAction_CephOsdPurge:
		if err := c.validOsd(op.CephOsdPurge.GetId()); err != nil {
			return err
		}
		if op.CephOsdPurge.GetConfirm() != osdName(op.CephOsdPurge.GetId()) {
			return fmt.Errorf("confirmation does not match %q", osdName(op.CephOsdPurge.GetId()))
		}
	case *agentv1.ClusterToolAction_KeepalivedRender:
		return ValidateKeepalived(op.KeepalivedRender.GetConfig(), c.Keepalived.MaxInstances)
	case *agentv1.ClusterToolAction_PatroniStatus:
		_, err := c.patroniURL(op.PatroniStatus.GetRestUrl())
		return err
	case *agentv1.ClusterToolAction_PatroniSwitchover:
		s := op.PatroniSwitchover
		if _, err := c.patroniURL(s.GetRestUrl()); err != nil {
			return err
		}
		if !patroniMemberRe.MatchString(s.GetLeader()) {
			return errors.New("invalid leader name")
		}
		if s.GetCandidate() != "" {
			if !patroniMemberRe.MatchString(s.GetCandidate()) {
				return errors.New("invalid candidate name")
			}
			if s.GetCandidate() == s.GetLeader() {
				return errors.New("candidate must differ from the leader")
			}
		}
	case *agentv1.ClusterToolAction_PatroniFailover:
		if _, err := c.patroniURL(op.PatroniFailover.GetRestUrl()); err != nil {
			return err
		}
		if !patroniMemberRe.MatchString(op.PatroniFailover.GetCandidate()) {
			return errors.New("invalid candidate name")
		}
	case *agentv1.ClusterToolAction_RedisSentinelFailover:
		if !sentinelMasterRe.MatchString(op.RedisSentinelFailover.GetMasterName()) {
			return errors.New("invalid master name")
		}
	}
	return nil
}

func validatePveJoin(j *agentv1.PveJoin) error {
	if !validHost(j.GetPeerAddress()) {
		return errors.New("invalid peer address")
	}
	if l := j.GetLink0Address(); l != "" && !validIP(l) {
		return errors.New("invalid link0 address")
	}
	if j.GetUseSsh() {
		if j.GetPassword() != "" {
			return errors.New("password must be empty with use_ssh")
		}
		if fp := j.GetFingerprint(); fp != "" && !fingerprintRe.MatchString(fp) {
			return errors.New("invalid fingerprint (SHA-256, AA:BB:...)")
		}
		return nil
	}
	if !fingerprintRe.MatchString(j.GetFingerprint()) {
		return errors.New("fingerprint (SHA-256, AA:BB:...) is required for a password join")
	}
	pw := j.GetPassword()
	if pw == "" || len(pw) > maxPasswordBytes {
		return fmt.Errorf("password is required (at most %d bytes)", maxPasswordBytes)
	}
	// pvecm reads one line from stdin: no line breaks or NUL.
	if strings.ContainsAny(pw, "\r\n\x00") {
		return errors.New("password must not contain line breaks or NUL")
	}
	return nil
}

func (c *Config) validOsd(id uint32) error {
	if int64(id) > int64(c.Ceph.MaxOsdID) {
		return fmt.Errorf("osd id %d exceeds clustertools.ceph.max_osd_id", id)
	}
	return nil
}

func osdName(id uint32) string { return "osd." + strconv.FormatUint(uint64(id), 10) }

// ValidateKeepalived validates a structured keepalived configuration.
func ValidateKeepalived(k *agentv1.KeepalivedConfig, maxInstances int) error {
	if k == nil {
		return errors.New("keepalived config missing")
	}
	if r := k.GetRouterId(); r != "" && !routerIDRe.MatchString(r) {
		return errors.New("invalid router_id")
	}
	n := len(k.GetInstances())
	if n == 0 || n > maxInstances {
		return fmt.Errorf("1..%d vrrp instances required", maxInstances)
	}
	names := map[string]bool{}
	vrids := map[string]bool{}
	for i, in := range k.GetInstances() {
		if err := validateInstance(in); err != nil {
			return fmt.Errorf("instance %d: %w", i+1, err)
		}
		if names[in.GetName()] {
			return fmt.Errorf("instance %d: duplicate name %q", i+1, in.GetName())
		}
		names[in.GetName()] = true
		key := in.GetInterface() + "/" + strconv.Itoa(int(in.GetVirtualRouterId()))
		if vrids[key] {
			return fmt.Errorf("instance %d: virtual_router_id %d used twice on %s", i+1, in.GetVirtualRouterId(), in.GetInterface())
		}
		vrids[key] = true
	}
	return nil
}

func validateInstance(in *agentv1.VrrpInstance) error {
	if !vrrpNameRe.MatchString(in.GetName()) {
		return errors.New("invalid name ([A-Za-z][A-Za-z0-9_-]{0,31})")
	}
	if s := in.GetState(); s != "MASTER" && s != "BACKUP" {
		return errors.New("state must be MASTER or BACKUP")
	}
	if in.GetNopreempt() && in.GetState() != "BACKUP" {
		return errors.New("nopreempt requires state BACKUP")
	}
	if !ifNameRe.MatchString(in.GetInterface()) {
		return errors.New("invalid interface name")
	}
	if v := in.GetVirtualRouterId(); v < 1 || v > 255 {
		return errors.New("virtual_router_id must be 1..255")
	}
	if p := in.GetPriority(); p < 1 || p > 254 {
		return errors.New("priority must be 1..254")
	}
	if in.GetAdvertInt() > 255 {
		return errors.New("advert_int must be 0..255")
	}
	if p := in.GetAuthPass(); p != "" {
		if len(p) > maxAuthPass {
			return fmt.Errorf("auth_pass must be at most %d characters", maxAuthPass)
		}
		for _, r := range p {
			if r <= ' ' || r > '~' || strings.ContainsRune(`"'\#!{}`, r) {
				return errors.New("auth_pass contains a forbidden character")
			}
		}
	}
	vips := in.GetVirtualIpaddresses()
	if len(vips) == 0 || len(vips) > maxVIPs {
		return fmt.Errorf("1..%d virtual addresses required", maxVIPs)
	}
	var family int
	seen := map[string]bool{}
	for _, v := range vips {
		p, err := parseVIP(v)
		if err != nil {
			return err
		}
		f := 4
		if p.Addr().Is6() {
			f = 6
		}
		if family != 0 && f != family {
			return errors.New("virtual addresses must not mix IPv4 and IPv6")
		}
		family = f
		if seen[p.Addr().String()] {
			return fmt.Errorf("duplicate virtual address %s", v)
		}
		seen[p.Addr().String()] = true
	}
	if s := in.GetUnicastSrcIp(); s != "" && !validIP(s) {
		return errors.New("invalid unicast_src_ip")
	}
	if len(in.GetUnicastPeers()) > maxPeers {
		return fmt.Errorf("at most %d unicast peers", maxPeers)
	}
	for _, p := range in.GetUnicastPeers() {
		if !validIP(p) {
			return fmt.Errorf("invalid unicast peer %q", p)
		}
	}
	if len(in.GetTrackInterfaces()) > maxTrackIfaces {
		return fmt.Errorf("at most %d track interfaces", maxTrackIfaces)
	}
	for _, t := range in.GetTrackInterfaces() {
		if !ifNameRe.MatchString(t) {
			return fmt.Errorf("invalid track interface %q", t)
		}
	}
	return nil
}

// parseVIP accepts "addr" or "addr/bits" (host address, no zone).
func parseVIP(s string) (netip.Prefix, error) {
	if strings.Contains(s, "/") {
		p, err := netip.ParsePrefix(s)
		if err != nil || p.Addr().Zone() != "" || p.Addr().IsUnspecified() {
			return netip.Prefix{}, fmt.Errorf("invalid virtual address %q", s)
		}
		return p, nil
	}
	a, err := netip.ParseAddr(s)
	if err != nil || a.Zone() != "" || a.IsUnspecified() {
		return netip.Prefix{}, fmt.Errorf("invalid virtual address %q", s)
	}
	return netip.PrefixFrom(a, a.BitLen()), nil
}

// Secrets returns the secret values of an action (for Redact).
func Secrets(a *agentv1.ClusterToolAction) []string {
	var out []string
	if p := a.GetPveJoin().GetPassword(); p != "" {
		out = append(out, p)
	}
	for _, in := range a.GetKeepalivedRender().GetConfig().GetInstances() {
		if p := in.GetAuthPass(); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// Redact replaces every occurrence of a secret in s. Secrets are matched
// longest-first so shorter secrets do not leave suffixes of longer secrets
// unredacted.
func Redact(s string, secrets []string) string {
	if s == "" || len(secrets) == 0 {
		return s
	}
	ordered := make([]string, 0, len(secrets))
	for _, sec := range secrets {
		if sec != "" {
			ordered = append(ordered, sec)
		}
	}
	if len(ordered) == 0 {
		return s
	}
	if len(ordered) > 1 {
		sort.Slice(ordered, func(i, j int) bool { return len(ordered[i]) > len(ordered[j]) })
	}
	for _, sec := range ordered {
		s = strings.ReplaceAll(s, sec, "[redacted]")
	}
	return s
}

var (
	// authHeaderRe redacts HTTP Authorization header values without crossing newlines.
	authHeaderRe = regexp.MustCompile(`(?i)(\bauthorization[ \t]*:[ \t]*(?:basic|bearer|digest|token)[ \t]+)(\S+)`)
	// keepalivedAuthPassRe redacts auth_pass directives in keepalived configs and output.
	keepalivedAuthPassRe = regexp.MustCompile(`(?i)(\bauth_pass(?:[ \t]*[:=][ \t]*|[ \t]+))("[^"]*"|'[^']*'|[^\s;{}]+)`)
	// kvSecretRe redacts common key=value, key: value, and JSON secret pairs without crossing newlines.
	kvSecretRe = regexp.MustCompile(`(?i)(["']?(?:password|passwd|passphrase|access[_-]?token|auth[_-]?token|refresh[_-]?token|id[_-]?token|token|auth[_-]?key|api[_-]?key|private[_-]?key|client[_-]?secret|secret|rediscli_auth)["']?[ \t]*[:=][ \t]*)("[^"]*"|'[^']*'|(?:\[redacted\]|[^\s,;}\]])+)`)
)

// redactPatterns scrubs common secret key/value, auth_pass, and Authorization
// header formats even when the exact secret value is not known beforehand.
func redactPatterns(s string) string {
	if s == "" {
		return s
	}
	s = authHeaderRe.ReplaceAllString(s, "${1}[redacted]")
	s = keepalivedAuthPassRe.ReplaceAllStringFunc(s, replaceKeepalivedAuthPass)
	s = kvSecretRe.ReplaceAllStringFunc(s, replaceKVSecret)
	return s
}

// RedactText replaces exact secret values and common secret formats in s.
func RedactText(s string, secrets []string) string {
	if s == "" {
		return s
	}
	return redactPatterns(Redact(s, secrets))
}

func replaceKeepalivedAuthPass(m string) string {
	sm := keepalivedAuthPassRe.FindStringSubmatch(m)
	if len(sm) != 3 {
		return "[redacted]"
	}
	return sm[1] + redactValuePreservingQuotes(sm[2])
}

func replaceKVSecret(m string) string {
	sm := kvSecretRe.FindStringSubmatch(m)
	if len(sm) != 3 {
		return "[redacted]"
	}
	return sm[1] + redactValuePreservingQuotes(sm[2])
}

func redactValuePreservingQuotes(val string) string {
	if len(val) >= 2 {
		if val[0] == '"' && val[len(val)-1] == '"' {
			return `"[redacted]"`
		}
		if val[0] == '\'' && val[len(val)-1] == '\'' {
			return `'[redacted]'`
		}
	}
	return "[redacted]"
}

func extractKeepalivedAuthPasses(conf []byte) []string {
	var out []string
	for _, line := range strings.Split(string(conf), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "!") {
			continue
		}
		if sm := keepalivedAuthPassRe.FindStringSubmatch(trimmed); len(sm) == 3 {
			val := strings.Trim(sm[2], `"'`)
			if val != "" && val != MaskedSecret {
				out = append(out, val)
			}
		}
	}
	return out
}

// hostPort joins host and port for display.
func hostPort(h string, p int) string { return net.JoinHostPort(h, strconv.Itoa(p)) }
