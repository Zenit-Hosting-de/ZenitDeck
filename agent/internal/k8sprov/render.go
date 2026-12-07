package k8sprov

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// ManagedHeader is the first line of every config.yaml written by the agent.
const ManagedHeader = "# Managed by ZenitDeck (agent k8sprov). Manual changes are overwritten."

// NodeParams are the (validated) inputs of a node configuration.
type NodeParams struct {
	ClusterInit bool
	ServerURL   string
	Token       string
	Config      *agentv1.KubernetesNodeConfig
}

// yamlQuote renders s as a double-quoted YAML scalar. Every string value is
// quoted (and escaped), so no input can change the document structure even
// if it slipped through validation.
func yamlQuote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"':
			b.WriteString(`\"`)
		case r == '\\':
			b.WriteString(`\\`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\x%02x`, r)
		case r == 0x85 || r == 0x2028 || r == 0x2029 || r == 0xfeff || (r >= 0x80 && r < 0xa0):
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

type yamlWriter struct{ b strings.Builder }

func (w *yamlWriter) str(key, v string) {
	if v != "" {
		fmt.Fprintf(&w.b, "%s: %s\n", key, yamlQuote(v))
	}
}

func (w *yamlWriter) boolean(key string, v bool) {
	if v {
		fmt.Fprintf(&w.b, "%s: true\n", key)
	}
}

func (w *yamlWriter) uint(key string, v uint32) {
	if v != 0 {
		fmt.Fprintf(&w.b, "%s: %s\n", key, strconv.FormatUint(uint64(v), 10))
	}
}

func (w *yamlWriter) list(key string, v []string) {
	if len(v) == 0 {
		return
	}
	fmt.Fprintf(&w.b, "%s:\n", key)
	for _, s := range v {
		fmt.Fprintf(&w.b, "  - %s\n", yamlQuote(s))
	}
}

// RenderConfig renders /etc/rancher/{k3s,rke2}/config.yaml. The keys are the
// long command line flags of the distribution; the order is fixed so that
// unchanged input yields an identical file. Inputs must have passed
// ValidateAction.
func RenderConfig(distro, role string, p NodeParams) []byte {
	c := p.Config
	if c == nil {
		c = &agentv1.KubernetesNodeConfig{}
	}
	var w yamlWriter
	w.b.WriteString(ManagedHeader + "\n")
	if role == RoleServer && distro == DistroK3s {
		w.boolean("cluster-init", p.ClusterInit)
	}
	w.str("server", p.ServerURL)
	w.str("token", p.Token)
	w.str("node-name", c.GetNodeName())
	w.list("node-ip", c.GetNodeIp())
	w.list("node-external-ip", c.GetNodeExternalIp())

	labels := make([]string, 0, len(c.GetNodeLabels()))
	for k, v := range c.GetNodeLabels() {
		labels = append(labels, k+"="+v)
	}
	sort.Strings(labels)
	w.list("node-label", labels)
	taints := make([]string, 0, len(c.GetNodeTaints()))
	for _, t := range c.GetNodeTaints() {
		s := t.GetKey()
		if t.GetValue() != "" {
			s += "=" + t.GetValue()
		}
		taints = append(taints, s+":"+taintEffect(t.GetEffect()))
	}
	w.list("node-taint", taints)

	if role == RoleServer {
		w.list("cluster-cidr", c.GetClusterCidr())
		w.list("service-cidr", c.GetServiceCidr())
		w.list("cluster-dns", c.GetClusterDns())
		switch distro {
		case DistroK3s:
			if c.GetCni() == "none" {
				w.str("flannel-backend", "none")
				w.boolean("disable-network-policy", true)
			} else {
				w.str("flannel-backend", c.GetFlannelBackend())
			}
			w.boolean("secrets-encryption", c.GetSecretsEncryption())
		case DistroRKE2:
			if c.GetCni() != "" {
				w.list("cni", []string{c.GetCni()})
			}
		}
		w.list("disable", c.GetDisable())
		w.list("tls-san", c.GetTlsSan())
		if e := c.GetEtcd(); e != nil {
			w.str("etcd-snapshot-schedule-cron", e.GetSnapshotScheduleCron())
			w.uint("etcd-snapshot-retention", e.GetSnapshotRetention())
			w.boolean("etcd-disable-snapshots", e.GetDisableSnapshots())
			if s := e.GetS3(); s != nil {
				w.boolean("etcd-s3", true)
				w.str("etcd-s3-endpoint", s.GetEndpoint())
				w.str("etcd-s3-bucket", s.GetBucket())
				w.str("etcd-s3-folder", s.GetFolder())
				w.str("etcd-s3-region", s.GetRegion())
				w.str("etcd-s3-access-key", s.GetAccessKey())
				w.str("etcd-s3-secret-key", s.GetSecretKey())
				w.boolean("etcd-s3-insecure", s.GetInsecureHttp())
			}
		}
		w.str("write-kubeconfig-mode", "0600")
	}
	return []byte(w.b.String())
}

// RenderUnit renders the systemd unit of distribution and role. Only the
// (configured, validated) binary path varies.
func RenderUnit(distro, role, binary string) []byte {
	desc := "Lightweight Kubernetes (k3s " + role + ")"
	docs := "https://docs.k3s.io"
	sub := role
	typ := "notify"
	if distro == DistroK3s && role == RoleAgent {
		typ = "exec"
	}
	conflicts := ""
	if distro == DistroRKE2 {
		desc = "Rancher Kubernetes Engine v2 (" + role + ")"
		docs = "https://docs.rke2.io"
		other := "rke2-agent.service"
		if role == RoleAgent {
			other = "rke2-server.service"
		}
		conflicts = "Conflicts=" + other + "\n"
	}
	return []byte(`# Managed by ZenitDeck (agent k8sprov). Manual changes are overwritten.
[Unit]
Description=` + desc + `
Documentation=` + docs + `
Wants=network-online.target
After=network-online.target
` + conflicts + `
[Install]
WantedBy=multi-user.target

[Service]
Type=` + typ + `
EnvironmentFile=-/etc/default/%N
EnvironmentFile=-/etc/sysconfig/%N
KillMode=process
Delegate=yes
LimitNOFILE=1048576
LimitNPROC=infinity
LimitCORE=infinity
TasksMax=infinity
TimeoutStartSec=0
Restart=always
RestartSec=5s
ExecStartPre=-/sbin/modprobe br_netfilter
ExecStartPre=-/sbin/modprobe overlay
ExecStart=` + binary + ` ` + sub + `
`)
}
