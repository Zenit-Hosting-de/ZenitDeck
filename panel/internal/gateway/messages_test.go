package gateway

import (
	"context"
	"crypto/x509"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/telemetry"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// countingStore counts the database writes of the message handlers.
type countingStore struct {
	mu          sync.Mutex
	inventories int
	certLookups int
}

func (s *countingStore) TouchServer(context.Context, uuid.UUID) error { return nil }

func (s *countingStore) SetServerInventory(context.Context, sqlc.SetServerInventoryParams) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.inventories++
	return nil
}

func (s *countingStore) LatestAgentCertIssuedAt(context.Context, uuid.UUID) (time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.certLookups++
	return time.Time{}, nil
}

// TestMessageRateLimits sends inventories and certificate requests faster
// than agent.inventory_min_interval / agent.cert_request_min_interval allow:
// only the first message per interval reaches the database, the others are
// counted in zenitdeck_agent_messages_dropped_total{kind}.
func TestMessageRateLimits(t *testing.T) {
	t0 := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	key := newKey(t)
	cert := &x509.Certificate{NotBefore: t0, NotAfter: t0.Add(90 * 24 * time.Hour), PublicKey: key.Public()}
	inventoryMsg := &agentv1.AgentMessage{Msg: &agentv1.AgentMessage_Inventory{Inventory: &agentv1.Inventory{Hostname: "h"}}}
	certMsg := &agentv1.AgentMessage{Msg: &agentv1.AgentMessage_CertificateRequest{CertificateRequest: &agentv1.CertificateRequest{CsrPem: csrPEM(t, key)}}}

	tests := []struct {
		name string
		msg  *agentv1.AgentMessage
		kind string
		// offsets of the messages from t0
		at          []time.Duration
		wantHandled int
		wantDropped int
		handled     func(s *countingStore) int
	}{
		{
			name: "100 inventories at once", msg: inventoryMsg, kind: telemetry.DropInventory,
			at: repeatOffsets(100, 0), wantHandled: 1, wantDropped: 99,
			handled: func(s *countingStore) int { return s.inventories },
		},
		{
			name: "inventory after the interval", msg: inventoryMsg, kind: telemetry.DropInventory,
			at: []time.Duration{0, time.Second, 30 * time.Second, 31 * time.Second}, wantHandled: 2, wantDropped: 2,
			handled: func(s *countingStore) int { return s.inventories },
		},
		{
			name: "certificate requests at once", msg: certMsg, kind: telemetry.DropCertificateRequest,
			at: repeatOffsets(10, 0), wantHandled: 1, wantDropped: 9,
			handled: func(s *countingStore) int { return s.certLookups },
		},
		{
			name: "renewal after the interval is processed", msg: certMsg, kind: telemetry.DropCertificateRequest,
			at: []time.Duration{0, 30 * time.Second, time.Minute}, wantHandled: 2, wantDropped: 1,
			handled: func(s *countingStore) int { return s.certLookups },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := New(nil, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), Options{
				Telemetry: telemetry.New(), CertValidity: 90 * 24 * time.Hour,
				InventoryMinInterval: 30 * time.Second, CertRequestMinInterval: time.Minute,
			})
			store := &countingStore{}
			g.store = store
			c, cancel := g.testConn(uuid.New(), cert)
			defer cancel(nil)
			for _, off := range tt.at {
				now := t0.Add(off)
				g.now = func() time.Time { return now }
				g.safeHandle(context.Background(), g.log, c, tt.msg)
			}
			if got := tt.handled(store); got != tt.wantHandled {
				t.Errorf("handled %d messages, want %d", got, tt.wantHandled)
			}
			if got := testutil.ToFloat64(g.tm.AgentMessagesDropped.WithLabelValues(tt.kind)); got != float64(tt.wantDropped) {
				t.Errorf("messages_dropped_total{kind=%s} = %v, want %d", tt.kind, got, tt.wantDropped)
			}
			if tt.kind == telemetry.DropCertificateRequest {
				// Every processed request was answered by the renewal
				// policy (not due yet for this certificate).
				if got := testutil.ToFloat64(g.tm.AgentCertRenewals.WithLabelValues(telemetry.RenewalNotDue)); got != float64(tt.wantHandled) {
					t.Errorf("renewals{not_due} = %v, want %d", got, tt.wantHandled)
				}
			}
		})
	}
}

func repeatOffsets(n int, d time.Duration) []time.Duration {
	out := make([]time.Duration, n)
	for i := range out {
		out[i] = d
	}
	return out
}
