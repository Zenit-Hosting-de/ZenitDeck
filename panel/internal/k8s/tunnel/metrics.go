package tunnel

import "github.com/prometheus/client_golang/prometheus"

// Results of zenitdeck_k8s_tunnels_total.
const (
	resultOK           = "ok"
	resultNotConnected = "not_connected"
	resultLimit        = "limit"
	resultRejected     = "rejected"
	resultTimeout      = "timeout"
)

// Kinds of zenitdeck_cluster_agent_messages_dropped_total.
const (
	dropHeartbeat   = "heartbeat"
	dropCertRequest = "certificate_request"
)

type metrics struct {
	connected prometheus.Gauge
	rejected  prometheus.Counter
	tunnels   *prometheus.CounterVec
	open      prometheus.Gauge
	dropped   *prometheus.CounterVec
}

func newMetrics() *metrics {
	m := &metrics{
		connected: prometheus.NewGauge(prometheus.GaugeOpts{Name: "zenitdeck_cluster_agents_connected",
			Help: "Connected cluster agents."}),
		rejected: prometheus.NewCounter(prometheus.CounterOpts{Name: "zenitdeck_cluster_agent_connections_rejected_total",
			Help: "Cluster agent control streams refused (certificate, cluster id)."}),
		tunnels: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "zenitdeck_k8s_tunnels_total",
			Help: "Kubernetes tunnel open attempts by result."}, []string{"result"}),
		open: prometheus.NewGauge(prometheus.GaugeOpts{Name: "zenitdeck_k8s_tunnels_open",
			Help: "Open Kubernetes tunnels."}),
		dropped: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "zenitdeck_cluster_agent_messages_dropped_total",
			Help: "Cluster agent messages dropped because they were sent more often than allowed per connection."}, []string{"kind"}),
	}
	for _, r := range []string{resultOK, resultNotConnected, resultLimit, resultRejected, resultTimeout} {
		m.tunnels.WithLabelValues(r)
	}
	for _, k := range []string{dropHeartbeat, dropCertRequest} {
		m.dropped.WithLabelValues(k)
	}
	return m
}

func (m *metrics) collectors() []prometheus.Collector {
	return []prometheus.Collector{m.connected, m.rejected, m.tunnels, m.open, m.dropped}
}
