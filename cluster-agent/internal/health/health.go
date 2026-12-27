// Package health checks the local Kubernetes API server with the agent's own
// ServiceAccount (reachability, version, node count) for Hello and Heartbeat.
package health

import (
	"context"
	"sync"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/types/known/timestamppb"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	clusteragentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/clusteragent/v1"
)

// MaxErrorBytes bounds the error text in a health report.
const MaxErrorBytes = 256

// Checker runs health checks and caches the latest result.
type Checker struct {
	client  kubernetes.Interface
	timeout time.Duration
	now     func() time.Time

	mu   sync.RWMutex
	last *clusteragentv1.Health
}

// New returns a Checker. now may be nil (time.Now).
func New(client kubernetes.Interface, timeout time.Duration, now func() time.Time) *Checker {
	if now == nil {
		now = time.Now
	}
	return &Checker{client: client, timeout: timeout, now: now}
}

// Check runs one check, stores and returns the result.
func (c *Checker) Check(ctx context.Context) *clusteragentv1.Health {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	h := &clusteragentv1.Health{}
	v, err := c.client.Discovery().ServerVersionWithContext(ctx)
	if err != nil {
		h.Error = truncate("version: " + err.Error())
	} else {
		h.ApiServerReachable = true
		h.KubernetesVersion = truncate(v.GitVersion)
		// ResourceVersion "0" lets the API server answer from its watch cache.
		nodes, err := c.client.CoreV1().Nodes().List(ctx, metav1.ListOptions{ResourceVersion: "0"})
		if err != nil {
			h.Error = truncate("nodes: " + err.Error())
		} else {
			h.NodeCount = uint32(len(nodes.Items)) //nolint:gosec // bounded by cluster size
			for i := range nodes.Items {
				if nodeReady(&nodes.Items[i]) {
					h.ReadyNodeCount++
				}
			}
		}
	}
	h.CheckedAt = timestamppb.New(c.now())
	c.mu.Lock()
	c.last = h
	c.mu.Unlock()
	return h
}

// Last returns the latest result (nil before the first check).
func (c *Checker) Last() *clusteragentv1.Health {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.last
}

// Run checks every interval until ctx ends.
func (c *Checker) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		c.Check(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func nodeReady(n *corev1.Node) bool {
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

func truncate(s string) string {
	if len(s) <= MaxErrorBytes {
		return s
	}
	s = s[:MaxErrorBytes]
	for !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}
