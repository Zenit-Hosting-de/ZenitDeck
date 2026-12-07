// Package clusters is the Kubernetes cluster registry: cluster status from
// the cluster agent's Hello and heartbeats (tunnel.StatusSink), listing and
// deletion, and the linking of Kubernetes nodes to ZenitDeck servers
// (docs/ARCHITECTURE.md 6.4: machine-id first, then InternalIP + hostname;
// suggestions must be confirmed and then become k8s_memberships rows).
package clusters

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/tunnel"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"

	clusteragentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/clusteragent/v1"
)

// Cluster status values (k8s_clusters.status).
const (
	StatusPending  = "pending"
	StatusOnline   = "online"
	StatusDegraded = "degraded"
	StatusOffline  = "offline"
)

// APIHealth is stored in k8s_clusters.api_health.
type APIHealth struct {
	APIServerReachable bool      `json:"api_server_reachable"`
	KubernetesVersion  string    `json:"kubernetes_version,omitempty"`
	NodeCount          uint32    `json:"node_count"`
	ReadyNodeCount     uint32    `json:"ready_node_count"`
	Error              string    `json:"error,omitempty"`
	CheckedAt          time.Time `json:"checked_at,omitzero"`
}

// HealthFrom converts (untrusted) agent health.
func HealthFrom(h *clusteragentv1.Health) APIHealth {
	if h == nil {
		return APIHealth{Error: "no health reported"}
	}
	a := APIHealth{
		APIServerReachable: h.GetApiServerReachable(),
		KubernetesVersion:  textutil.Clean(h.GetKubernetesVersion(), 64),
		NodeCount:          h.GetNodeCount(),
		ReadyNodeCount:     min(h.GetReadyNodeCount(), h.GetNodeCount()),
		Error:              textutil.Clean(h.GetError(), 512),
	}
	if t := h.GetCheckedAt(); t.IsValid() {
		a.CheckedAt = t.AsTime().UTC()
	}
	return a
}

// StatusOf derives the cluster status: online when the API server is
// reachable and all nodes are ready, degraded otherwise.
func StatusOf(h APIHealth) string {
	if h.APIServerReachable && h.Error == "" && h.ReadyNodeCount == h.NodeCount {
		return StatusOnline
	}
	return StatusDegraded
}

// Sink writes cluster status changes (implements tunnel.StatusSink). Status
// changes are written at once; unchanged heartbeats at most every
// WriteInterval (last_seen_at).
type Sink struct {
	pool *pgxpool.Pool
	log  *slog.Logger
	// WriteInterval throttles unchanged heartbeats (default 1 min).
	WriteInterval time.Duration
	// DBTimeout bounds every write (default 5 s).
	DBTimeout time.Duration
	now       func() time.Time

	mu   sync.Mutex
	last map[uuid.UUID]written
}

type written struct {
	status  string
	version string
	nodes   uint32
	ready   uint32
	at      time.Time
}

// NewSink returns the sink.
func NewSink(pool *pgxpool.Pool, log *slog.Logger) *Sink {
	if log == nil {
		log = slog.Default()
	}
	return &Sink{pool: pool, log: log, WriteInterval: time.Minute, DBTimeout: 5 * time.Second, now: time.Now,
		last: map[uuid.UUID]written{}}
}

var _ tunnel.StatusSink = (*Sink)(nil)

// AgentConnected implements tunnel.StatusSink.
func (s *Sink) AgentConnected(ctx context.Context, a tunnel.AgentInfo, h *clusteragentv1.Hello) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.DBTimeout)
	defer cancel()
	q := sqlc.New(s.pool)
	if err := q.TouchClusterAgent(ctx, sqlc.TouchClusterAgentParams{ID: a.AgentID,
		AgentVersion: textutil.Clean(h.GetAgentVersion(), 64)}); err != nil {
		s.log.Warn("cluster agent touch failed", "cluster", a.ClusterID, "err", err)
	}
	health := HealthFrom(h.GetHealth())
	if health.KubernetesVersion == "" {
		health.KubernetesVersion = textutil.Clean(h.GetKubernetesVersion(), 64)
	}
	s.write(ctx, a.ClusterID, health, true)
}

// AgentHeartbeat implements tunnel.StatusSink.
func (s *Sink) AgentHeartbeat(ctx context.Context, a tunnel.AgentInfo, h *clusteragentv1.Health) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.DBTimeout)
	defer cancel()
	s.write(ctx, a.ClusterID, HealthFrom(h), false)
}

// AgentDisconnected implements tunnel.StatusSink.
func (s *Sink) AgentDisconnected(ctx context.Context, a tunnel.AgentInfo) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.DBTimeout)
	defer cancel()
	s.mu.Lock()
	delete(s.last, a.ClusterID)
	s.mu.Unlock()
	if err := sqlc.New(s.pool).SetK8sClusterOffline(ctx, a.ClusterID); err != nil {
		s.log.Warn("cluster offline write failed", "cluster", a.ClusterID, "err", err)
	}
}

func (s *Sink) write(ctx context.Context, clusterID uuid.UUID, h APIHealth, force bool) {
	now := s.now()
	w := written{status: StatusOf(h), version: h.KubernetesVersion, nodes: h.NodeCount, ready: h.ReadyNodeCount, at: now}
	s.mu.Lock()
	prev, ok := s.last[clusterID]
	if !force && ok && prev.status == w.status && prev.version == w.version && prev.nodes == w.nodes &&
		prev.ready == w.ready && now.Sub(prev.at) < s.WriteInterval {
		s.mu.Unlock()
		return
	}
	s.last[clusterID] = w
	s.mu.Unlock()

	raw, _ := json.Marshal(h)
	ts := now.UTC()
	err := sqlc.New(s.pool).SetK8sClusterStatus(ctx, sqlc.SetK8sClusterStatusParams{
		ID: clusterID, Status: w.status, ApiHealth: raw, Version: h.KubernetesVersion,
		NodeCount: int32(min(h.NodeCount, 1<<20)), LastSeenAt: &ts,
	})
	if err != nil {
		s.log.Warn("cluster status write failed", "cluster", clusterID, "err", err)
		s.mu.Lock()
		delete(s.last, clusterID) // retry with the next heartbeat
		s.mu.Unlock()
	}
}
