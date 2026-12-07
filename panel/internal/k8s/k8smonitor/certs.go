package k8smonitor

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// Distributions detected by DetectDistribution.
const (
	DistK3s     = "k3s"
	DistRKE2    = "rke2"
	DistKubeadm = "kubeadm"
)

const (
	maxPEMBytes      = 256 << 10
	maxCertsPerEntry = 20
)

// certSource is a place the certificate heuristics read.
type certSource struct {
	secret    bool
	namespace string
	name      string
	key       string
	// label shown as Certificate.Source.
	label string
	// dists limits the source to distributions (empty: all).
	dists []string
}

// The control-plane certificates readable through the API (the background
// identity cannot read files on the nodes):
//   - the cluster CA published in every namespace (kube-root-ca.crt),
//   - the client and request-header CAs of the API server
//     (extension-apiserver-authentication; kubeadm, k3s and RKE2),
//   - the API server serving certificate of k3s/RKE2 (secret
//     <dist>-serving in kube-system), only if the identity may read it.
var certSources = []certSource{
	{namespace: "kube-system", name: "kube-root-ca.crt", key: "ca.crt", label: "cluster-ca"},
	{namespace: "kube-system", name: "extension-apiserver-authentication", key: "client-ca-file", label: "client-ca"},
	{namespace: "kube-system", name: "extension-apiserver-authentication", key: "requestheader-client-ca-file", label: "requestheader-client-ca"},
	{secret: true, namespace: "kube-system", name: "k3s-serving", key: "tls.crt", label: "apiserver-serving", dists: []string{DistK3s}},
	{secret: true, namespace: "kube-system", name: "rke2-serving", key: "tls.crt", label: "apiserver-serving", dists: []string{DistRKE2}},
}

// ParseCertificates parses the PEM certificates of a bundle (bounded).
func ParseCertificates(source string, data []byte) []Certificate {
	if len(data) > maxPEMBytes {
		data = data[:maxPEMBytes]
	}
	var out []Certificate
	for len(out) < maxCertsPerEntry {
		var b *pem.Block
		b, data = pem.Decode(data)
		if b == nil {
			break
		}
		if b.Type != "CERTIFICATE" {
			continue
		}
		c, err := x509.ParseCertificate(b.Bytes)
		if err != nil {
			continue
		}
		subj := c.Subject.CommonName
		if subj == "" {
			subj = c.Subject.String()
		}
		out = append(out, Certificate{Source: source, Subject: clip(subj, 200), NotAfter: c.NotAfter.UTC(), IsCA: c.IsCA})
	}
	return out
}

// CollectCertificates reads the certificate sources the identity may read.
// Missing or forbidden sources are skipped; certificates found in several
// sources are reported once (first source). complete is false when a source
// failed for another reason (timeout, API server error): its certificates
// are unknown in this round.
func CollectCertificates(ctx context.Context, cs kubernetes.Interface, dist string) (certs []Certificate, complete bool) {
	seen := map[string]bool{}
	var out []Certificate
	complete = true
	skip := func(err error) {
		if !apierrors.IsNotFound(err) && !apierrors.IsForbidden(err) {
			complete = false
		}
	}
	for _, src := range certSources {
		if len(src.dists) > 0 && !containsStr(src.dists, dist) {
			continue
		}
		var data []byte
		if src.secret {
			s, err := cs.CoreV1().Secrets(src.namespace).Get(ctx, src.name, metav1.GetOptions{})
			if err != nil {
				skip(err) // forbidden or missing: heuristic only
				continue
			}
			data = s.Data[src.key]
		} else {
			cm, err := cs.CoreV1().ConfigMaps(src.namespace).Get(ctx, src.name, metav1.GetOptions{})
			if err != nil {
				skip(err)
				continue
			}
			data = []byte(cm.Data[src.key])
		}
		for _, c := range ParseCertificates(src.label, data) {
			k := c.Subject + "|" + c.NotAfter.String()
			if seen[k] {
				continue
			}
			seen[k] = true
			out = append(out, c)
		}
	}
	return out, complete
}

// DetectDistribution guesses the Kubernetes distribution: the configured
// one (cluster record) wins; otherwise the kubelet version suffix (+k3s,
// +rke2) and the kubeadm-config ConfigMap.
func DetectDistribution(ctx context.Context, cs kubernetes.Interface, configured string, nodes []corev1.Node) string {
	switch strings.ToLower(configured) {
	case DistK3s, DistRKE2, DistKubeadm:
		return strings.ToLower(configured)
	}
	for _, n := range nodes {
		v := n.Status.NodeInfo.KubeletVersion
		switch {
		case strings.Contains(v, "+k3s"):
			return DistK3s
		case strings.Contains(v, "+rke2"):
			return DistRKE2
		}
	}
	if _, err := cs.CoreV1().ConfigMaps("kube-system").Get(ctx, "kubeadm-config", metav1.GetOptions{}); err == nil {
		return DistKubeadm
	}
	return ""
}

func containsStr(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}
