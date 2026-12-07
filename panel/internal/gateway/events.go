package gateway

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// EventDetails is the details document of a stored agent event.
type EventDetails struct {
	Attributes map[string]string `json:"attributes,omitempty"`
	// AttributesTruncated is set when attributes beyond maxEventAttributes were dropped.
	AttributesTruncated bool `json:"attributes_truncated,omitempty"`
	// AgentTime is the time reported by the agent (RFC 3339), if any.
	AgentTime string `json:"agent_time,omitempty"`
}

// EventStore keeps the newest events of every server (agent_events). The
// gateway only stores events within the per-connection event budget
// (agent.event_log_per_minute); every string is cleaned and length-bounded.
type EventStore struct {
	pool *pgxpool.Pool
	keep int
}

// NewEventStore keeps the newest keep events per server.
func NewEventStore(pool *pgxpool.Pool, keep int) *EventStore {
	return &EventStore{pool: pool, keep: max(keep, 1)}
}

// StoredEvent is the bounded form of an agent event.
type StoredEvent struct {
	Kind    string
	Message string
	Details EventDetails
}

// BoundEvent cleans and bounds the agent controlled strings of ev.
func BoundEvent(ev *agentv1.Event) StoredEvent {
	out := StoredEvent{
		Kind:    textutil.Clean(ev.GetKind(), maxEventKindLen),
		Message: textutil.Clean(ev.GetMessage(), maxEventMessageLen),
	}
	if attrs := ev.GetAttributes(); len(attrs) > 0 {
		out.Details.Attributes = make(map[string]string, min(len(attrs), maxEventAttributes))
		for k, v := range attrs {
			if len(out.Details.Attributes) == maxEventAttributes {
				out.Details.AttributesTruncated = true
				break
			}
			out.Details.Attributes[textutil.Clean(k, maxEventKindLen)] = textutil.Clean(v, maxEventAttrLen)
		}
	}
	if t := ev.GetTime(); t != nil && t.IsValid() {
		out.Details.AgentTime = t.AsTime().UTC().Format(time.RFC3339Nano)
	}
	return out
}

// Store inserts an event of server and prunes the events beyond the limit,
// in one transaction.
func (s *EventStore) Store(ctx context.Context, server uuid.UUID, received time.Time, ev *agentv1.Event) error {
	b := BoundEvent(ev)
	details, err := json.Marshal(b.Details)
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := sqlc.New(tx)
		if err := q.InsertAgentEvent(ctx, sqlc.InsertAgentEventParams{
			ServerID: server, Time: received, Kind: b.Kind, Message: b.Message, Details: details,
		}); err != nil {
			return err
		}
		_, err := q.PruneAgentEvents(ctx, sqlc.PruneAgentEventsParams{ServerID: server, Keep: int32(min(s.keep, 1<<30))}) // #nosec G115 -- clamped
		return err
	})
}
