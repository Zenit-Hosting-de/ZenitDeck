package clustertools

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Identifier patterns (same as the agent, proto/zenitdeck/agent/v1/clustertools.proto).
var (
	PveClusterNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,14}$`)
	PveNodeNameRe    = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)
	dnsLabelRe       = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)
	fingerprintRe    = regexp.MustCompile(`^[0-9A-Fa-f]{2}(:[0-9A-Fa-f]{2}){31}$`)
	PatroniNameRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	SentinelMasterRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
	routerIDRe       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
	VrrpNameRe       = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,31}$`)
	IfaceRe          = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,14}$`)
	unitRe           = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9@_.:-]{0,127}\.service$`)
)

// ValidHost reports whether s is an IP address or a DNS name (RFC 1123), no port.
func ValidHost(s string) bool {
	if _, err := netip.ParseAddr(s); err == nil {
		return !strings.Contains(s, "%")
	}
	if len(s) == 0 || len(s) > 253 {
		return false
	}
	for _, l := range strings.Split(strings.TrimSuffix(s, "."), ".") {
		if !dnsLabelRe.MatchString(l) {
			return false
		}
	}
	return true
}

// ValidIP reports whether s is a plain IP address (no zone).
func ValidIP(s string) bool {
	a, err := netip.ParseAddr(s)
	return err == nil && a.Zone() == ""
}

// ParseVIP parses "10.0.0.10/24" or "10.0.0.10" and returns the canonical form.
func ParseVIP(s string) (string, netip.Addr, error) {
	if strings.Contains(s, "/") {
		p, err := netip.ParsePrefix(s)
		if err != nil || p.Addr().Zone() != "" {
			return "", netip.Addr{}, fmt.Errorf("invalid virtual IP %q", truncate(s, 64))
		}
		return p.String(), p.Addr(), nil
	}
	a, err := netip.ParseAddr(s)
	if err != nil || a.Zone() != "" {
		return "", netip.Addr{}, fmt.Errorf("invalid virtual IP %q", truncate(s, 64))
	}
	return a.String(), a, nil
}

// ValidRestURL reports whether s is an http(s) base URL without credentials,
// query or fragment.
func ValidRestURL(s string) bool {
	if s == "" {
		return true
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Host == "" {
		return false
	}
	return ValidHost(u.Hostname()) && len(s) <= 256
}

var errNoOp = errors.New("cluster tool action without operation")

// ValidateAction checks the parameters of an action (the agent checks again).
func ValidateAction(a *agentv1.ClusterToolAction, cfg Config) error {
	if a == nil {
		return errNoOp
	}
	osd := func(id uint32) error {
		if int64(id) > int64(cfg.Ceph.MaxOSDID) {
			return fmt.Errorf("osd id %d out of range (max %d)", id, cfg.Ceph.MaxOSDID)
		}
		return nil
	}
	switch op := a.GetOp().(type) {
	case *agentv1.ClusterToolAction_PveStatus, *agentv1.ClusterToolAction_CephStatus, *agentv1.ClusterToolAction_CephOsdList,
		*agentv1.ClusterToolAction_KeepalivedStatus, *agentv1.ClusterToolAction_RedisSentinelStatus:
		return nil
	case *agentv1.ClusterToolAction_PveCreate:
		if !PveClusterNameRe.MatchString(op.PveCreate.GetClusterName()) {
			return errors.New("invalid Proxmox cluster name (letters, digits, '-', max 15)")
		}
		if l := op.PveCreate.GetLink0Address(); l != "" && !ValidIP(l) {
			return errors.New("invalid link0 address")
		}
	case *agentv1.ClusterToolAction_PveJoin:
		j := op.PveJoin
		if !ValidHost(j.GetPeerAddress()) {
			return errors.New("invalid peer address")
		}
		if l := j.GetLink0Address(); l != "" && !ValidIP(l) {
			return errors.New("invalid link0 address")
		}
		if !j.GetUseSsh() && !fingerprintRe.MatchString(j.GetFingerprint()) {
			return errors.New("password join needs the SHA-256 fingerprint of the peer certificate")
		}
		if j.GetUseSsh() && j.GetPassword() != "" {
			return errors.New("ssh join must not carry a password")
		}
	case *agentv1.ClusterToolAction_PveDelNode:
		if !PveNodeNameRe.MatchString(op.PveDelNode.GetNode()) || op.PveDelNode.GetConfirm() != op.PveDelNode.GetNode() {
			return errors.New("invalid node or confirmation")
		}
	case *agentv1.ClusterToolAction_CephOsdOut:
		return osd(op.CephOsdOut.GetId())
	case *agentv1.ClusterToolAction_CephOsdIn:
		return osd(op.CephOsdIn.GetId())
	case *agentv1.ClusterToolAction_CephOsdSafeToDestroy:
		return osd(op.CephOsdSafeToDestroy.GetId())
	case *agentv1.ClusterToolAction_CephOsdPurge:
		if err := osd(op.CephOsdPurge.GetId()); err != nil {
			return err
		}
		if op.CephOsdPurge.GetConfirm() != fmt.Sprintf("osd.%d", op.CephOsdPurge.GetId()) {
			return errors.New("purge confirmation must be osd.<id>")
		}
	case *agentv1.ClusterToolAction_KeepalivedRender:
		return ValidateKeepalived(op.KeepalivedRender.GetConfig(), cfg.Keepalived.MaxInstances)
	case *agentv1.ClusterToolAction_PatroniStatus:
		if !ValidRestURL(op.PatroniStatus.GetRestUrl()) {
			return errors.New("invalid Patroni REST URL")
		}
	case *agentv1.ClusterToolAction_PatroniSwitchover:
		s := op.PatroniSwitchover
		if !ValidRestURL(s.GetRestUrl()) || !PatroniNameRe.MatchString(s.GetLeader()) ||
			(s.GetCandidate() != "" && !PatroniNameRe.MatchString(s.GetCandidate())) {
			return errors.New("invalid switchover parameters")
		}
	case *agentv1.ClusterToolAction_PatroniFailover:
		f := op.PatroniFailover
		if !ValidRestURL(f.GetRestUrl()) || !PatroniNameRe.MatchString(f.GetCandidate()) {
			return errors.New("invalid failover parameters")
		}
	case *agentv1.ClusterToolAction_RedisSentinelFailover:
		if !SentinelMasterRe.MatchString(op.RedisSentinelFailover.GetMasterName()) {
			return errors.New("invalid sentinel master name")
		}
	default:
		return errNoOp
	}
	return nil
}

// ValidateKeepalived checks a rendered keepalived configuration.
func ValidateKeepalived(c *agentv1.KeepalivedConfig, maxInstances int) error {
	if c == nil || len(c.GetInstances()) == 0 || len(c.GetInstances()) > maxInstances {
		return fmt.Errorf("keepalived: 1 to %d VRRP instances required", maxInstances)
	}
	if r := c.GetRouterId(); r != "" && !routerIDRe.MatchString(r) {
		return errors.New("keepalived: invalid router_id")
	}
	names, vrids := map[string]bool{}, map[string]bool{}
	for _, in := range c.GetInstances() {
		if !VrrpNameRe.MatchString(in.GetName()) || names[in.GetName()] {
			return fmt.Errorf("keepalived: invalid or duplicate instance name %q", truncate(in.GetName(), 40))
		}
		names[in.GetName()] = true
		if !IfaceRe.MatchString(in.GetInterface()) {
			return errors.New("keepalived: invalid interface")
		}
		key := fmt.Sprintf("%s/%d", in.GetInterface(), in.GetVirtualRouterId())
		if in.GetVirtualRouterId() < 1 || in.GetVirtualRouterId() > 255 || vrids[key] {
			return errors.New("keepalived: virtual_router_id must be 1..255 and unique per interface")
		}
		vrids[key] = true
		if in.GetPriority() < 1 || in.GetPriority() > 254 || in.GetAdvertInt() > 255 {
			return errors.New("keepalived: priority 1..254, advert_int up to 255")
		}
		if in.GetState() != "MASTER" && in.GetState() != "BACKUP" {
			return errors.New("keepalived: state must be MASTER or BACKUP")
		}
		if n := len(in.GetVirtualIpaddresses()); n < 1 || n > 20 {
			return errors.New("keepalived: 1 to 20 virtual IPs per instance")
		}
		v6 := -1
		for _, v := range in.GetVirtualIpaddresses() {
			_, a, err := ParseVIP(v)
			if err != nil {
				return err
			}
			fam := 0
			if a.Is6() && !a.Is4In6() {
				fam = 1
			}
			if v6 >= 0 && v6 != fam {
				return errors.New("keepalived: virtual IPs of one instance must be of one address family")
			}
			v6 = fam
		}
		if s := in.GetUnicastSrcIp(); s != "" && !ValidIP(s) {
			return errors.New("keepalived: invalid unicast_src_ip")
		}
		for _, p := range in.GetUnicastPeers() {
			if !ValidIP(p) {
				return errors.New("keepalived: invalid unicast peer")
			}
		}
		for _, t := range in.GetTrackInterfaces() {
			if !IfaceRe.MatchString(t) {
				return errors.New("keepalived: invalid track interface")
			}
		}
		if in.GetAuthPass() != "" {
			return errors.New("keepalived: auth_pass is not supported by the panel (VRRPv3 has no authentication)")
		}
	}
	return nil
}

// Sanitize makes agent supplied text safe for display: valid UTF-8, no
// control characters, at most n bytes.
func Sanitize(s string, n int) string {
	s = strings.ToValidUTF8(s, "�")
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return ' '
		}
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
	return truncate(s, n)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}
