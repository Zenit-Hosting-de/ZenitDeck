package metrics

import (
	"sync"
	"time"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Buffer is a bounded FIFO ring of samples used to keep metrics while the
// agent is disconnected. When full, the oldest sample is dropped and counted.
// A Buffer is safe for concurrent use.
type Buffer struct {
	mu      sync.Mutex
	items   []*agentv1.MetricSample
	head    int // index of the oldest element
	n       int
	dropped uint64
}

// CapacityFor returns the number of samples needed to hold maxMinutes of data
// at the given interval (rounded up). It is at least 1 so that the most recent
// sample can always be handed over, even with buffering disabled (maxMinutes 0).
func CapacityFor(interval time.Duration, maxMinutes int) int {
	if interval <= 0 || maxMinutes <= 0 {
		return 1
	}
	window := time.Duration(maxMinutes) * time.Minute
	n := int((window + interval - 1) / interval)
	return max(n, 1)
}

// NewBuffer returns a buffer holding at most capacity samples (minimum 1).
func NewBuffer(capacity int) *Buffer {
	return &Buffer{items: make([]*agentv1.MetricSample, max(capacity, 1))}
}

// Push appends a sample, dropping the oldest one when the buffer is full.
func (b *Buffer) Push(s *agentv1.MetricSample) {
	if s == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pushLocked(s)
}

func (b *Buffer) pushLocked(s *agentv1.MetricSample) {
	c := len(b.items)
	if b.n == c {
		b.items[b.head] = s
		b.head = (b.head + 1) % c
		b.dropped++
		return
	}
	b.items[(b.head+b.n)%c] = s
	b.n++
}

// Drain removes and returns up to limit samples, oldest first. limit <= 0
// drains everything.
func (b *Buffer) Drain(limit int) []*agentv1.MetricSample {
	b.mu.Lock()
	defer b.mu.Unlock()
	k := b.n
	if limit > 0 && limit < k {
		k = limit
	}
	if k == 0 {
		return nil
	}
	c := len(b.items)
	out := make([]*agentv1.MetricSample, k)
	for i := range k {
		idx := (b.head + i) % c
		out[i] = b.items[idx]
		b.items[idx] = nil
	}
	b.head = (b.head + k) % c
	b.n -= k
	return out
}

// Requeue puts samples that could not be sent back in front of the buffer,
// preserving order. Newer, already buffered samples take precedence: if the
// combined count exceeds the capacity the oldest requeued samples are dropped.
func (b *Buffer) Requeue(samples []*agentv1.MetricSample) {
	if len(samples) == 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	c := len(b.items)
	existing := make([]*agentv1.MetricSample, 0, b.n)
	for i := range b.n {
		existing = append(existing, b.items[(b.head+i)%c])
	}
	clear(b.items)
	b.head, b.n = 0, 0
	for _, s := range samples {
		if s != nil {
			b.pushLocked(s)
		}
	}
	for _, s := range existing {
		b.pushLocked(s)
	}
}

// Len returns the number of buffered samples.
func (b *Buffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.n
}

// Cap returns the capacity.
func (b *Buffer) Cap() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.items)
}

// Dropped returns the total number of samples dropped because the buffer was full.
func (b *Buffer) Dropped() uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.dropped
}

// NewBatchMessage wraps samples into a control-stream message.
func NewBatchMessage(samples []*agentv1.MetricSample) *agentv1.AgentMessage {
	return &agentv1.AgentMessage{Msg: &agentv1.AgentMessage_Metrics{Metrics: &agentv1.MetricsBatch{Samples: samples}}}
}
