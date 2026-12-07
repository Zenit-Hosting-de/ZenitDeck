package terminal

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"slices"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/crypto"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/streams"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

func testSealer(t *testing.T) *crypto.Sealer {
	t.Helper()
	raw := make([]byte, 32)
	_, _ = rand.Read(raw)
	kek, err := crypto.NewKEK(raw)
	if err != nil {
		t.Fatal(err)
	}
	return crypto.NewSealer(kek)
}

// memStore is an in-memory Store.
type memStore struct {
	mu       sync.Mutex
	sessions map[uuid.UUID]Session
	chunks   map[uuid.UUID]map[int32][]byte
	failWith error // WriteChunk error
}

func newMemStore() *memStore {
	return &memStore{sessions: map[uuid.UUID]Session{}, chunks: map[uuid.UUID]map[int32][]byte{}}
}

func (m *memStore) CreateSession(_ context.Context, s Session) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessions[s.ID] = s
	return nil
}

func (m *memStore) FinishSession(_ context.Context, e SessionEnd) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[e.ID]
	if !ok || s.EndedAt != nil {
		return nil
	}
	t := e.EndedAt
	s.EndedAt, s.ExitCode, s.EndReason = &t, e.ExitCode, e.EndReason
	s.InputBytes, s.OutputBytes, s.RecordingBytes, s.RecordingTruncated = e.InputBytes, e.OutputBytes, e.RecordingBytes, e.RecordingTruncated
	m.sessions[e.ID] = s
	return nil
}

func (m *memStore) GetSession(_ context.Context, id uuid.UUID) (Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[id]
	if !ok {
		return Session{}, ErrSessionNotFound
	}
	return s, nil
}

func (m *memStore) ListSessions(_ context.Context, f SessionFilter) ([]Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Session
	for _, s := range m.sessions {
		if (f.ServerID != uuid.Nil && s.ServerID != f.ServerID) || (f.UserID != uuid.Nil && s.UserID != f.UserID) ||
			(f.BeforeID != uuid.Nil && s.ID.String() >= f.BeforeID.String()) {
			continue
		}
		out = append(out, s)
	}
	slices.SortFunc(out, func(a, b Session) int { return -compareUUID(a.ID, b.ID) })
	if len(out) > f.Limit {
		out = out[:f.Limit]
	}
	return out, nil
}

func compareUUID(a, b uuid.UUID) int {
	switch as, bs := a.String(), b.String(); {
	case as < bs:
		return -1
	case as > bs:
		return 1
	}
	return 0
}

func (m *memStore) WriteChunk(_ context.Context, id uuid.UUID, seq int32, sealed []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failWith != nil {
		return m.failWith
	}
	if m.chunks[id] == nil {
		m.chunks[id] = map[int32][]byte{}
	}
	if _, dup := m.chunks[id][seq]; dup {
		return errors.New("duplicate chunk")
	}
	m.chunks[id][seq] = slices.Clone(sealed)
	return nil
}

func (m *memStore) ReadChunks(_ context.Context, id uuid.UUID, after int32, limit int) ([]Chunk, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var seqs []int32
	for s := range m.chunks[id] {
		if s > after {
			seqs = append(seqs, s)
		}
	}
	slices.Sort(seqs)
	var out []Chunk
	for _, s := range seqs {
		if len(out) == limit {
			break
		}
		out = append(out, Chunk{Seq: s, Data: m.chunks[id][s]})
	}
	return out, nil
}

func (m *memStore) chunkCount(id uuid.UUID) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.chunks[id])
}

// memAudit records audit entries.
type memAudit struct {
	mu      sync.Mutex
	entries []audit.Entry
	fail    bool
}

func (a *memAudit) Write(_ context.Context, e audit.Entry) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.fail {
		return errors.New("audit down")
	}
	a.entries = append(a.entries, e)
	return nil
}

func (a *memAudit) find(action string) []audit.Entry {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []audit.Entry
	for _, e := range a.entries {
		if e.Action == action {
			out = append(out, e)
		}
	}
	return out
}

// fakeStream is an agent TERMINAL stream driven by the test.
type fakeStream struct {
	toAgent   chan *agentv1.StreamFrame
	fromAgent chan *agentv1.StreamFrame
	closed    chan struct{}
	once      sync.Once
}

func newFakeStream() *fakeStream {
	return &fakeStream{
		toAgent: make(chan *agentv1.StreamFrame, 64), fromAgent: make(chan *agentv1.StreamFrame, 64),
		closed: make(chan struct{}),
	}
}

func (f *fakeStream) Send(fr *agentv1.StreamFrame) error {
	select {
	case <-f.closed:
		return streams.ErrClosed
	default:
	}
	select {
	case f.toAgent <- fr:
		return nil
	case <-f.closed:
		return streams.ErrClosed
	}
}

func (f *fakeStream) Recv() (*agentv1.StreamFrame, error) {
	select {
	case fr, ok := <-f.fromAgent:
		if !ok {
			return nil, io.EOF
		}
		return fr, nil
	case <-f.closed:
		return nil, streams.ErrClosed
	}
}

func (f *fakeStream) Close() { f.once.Do(func() { close(f.closed) }) }

// fakeOpener returns a prepared stream or an error.
type fakeOpener struct {
	mu     sync.Mutex
	stream *fakeStream
	err    error
	params []OpenParams
}

func (o *fakeOpener) Open(_ context.Context, p OpenParams) (AgentStream, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.params = append(o.params, p)
	if o.err != nil {
		return nil, o.err
	}
	return o.stream, nil
}
