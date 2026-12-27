package streams

import (
	"context"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/journal"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Follower follows the journal (*journal.Journal).
type Follower interface {
	Follow(ctx context.Context, f *agentv1.JournalFollow, emit journal.EmitFunc) error
}

// LogFollowHandler serves STREAM_PURPOSE_LOG_FOLLOW: it follows the journal
// with the parameters of the signed JournalFollow action and sends each batch
// as a JournalEntries frame.
type LogFollowHandler struct {
	Journal Follower
}

// Kind implements Handler.
func (LogFollowHandler) Kind() string { return "journal_follow" }

// ReadOnly reports that LogFollowHandler never reads Incoming frames.
func (LogFollowHandler) ReadOnly() bool { return true }

// Serve implements Handler.
func (h LogFollowHandler) Serve(ctx context.Context, env *agentv1.ActionEnvelope, s *Stream) (int32, error) {
	err := h.Journal.Follow(ctx, env.GetJournalFollow(), func(b *agentv1.JournalEntries) error {
		return s.Send(&agentv1.StreamFrame{Frame: &agentv1.StreamFrame_Journal{Journal: b}})
	})
	if ctx.Err() != nil {
		return 0, nil
	}
	return 1, err
}
