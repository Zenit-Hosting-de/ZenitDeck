package terminal

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/crypto"
)

// ChunkWriter stores sealed recording chunks.
type ChunkWriter interface {
	WriteChunk(ctx context.Context, sessionID uuid.UUID, seq int32, sealed []byte) error
}

// ChunkReader pages through the sealed chunks of a recording in order.
type ChunkReader interface {
	// ReadChunks returns up to limit chunks with seq > afterSeq, ordered by seq.
	ReadChunks(ctx context.Context, sessionID uuid.UUID, afterSeq int32, limit int) ([]Chunk, error)
}

// Chunk is a stored, sealed recording chunk.
type Chunk struct {
	Seq  int32
	Data []byte
}

// TruncatedMarker is the marker event written when the size cap is reached.
const TruncatedMarker = "recording truncated: size limit reached"

// InputOnlyMarker is the marker event written when the output size cap is
// reached and the recording continues with input and resize events only.
const InputOnlyMarker = "recording truncated: output size limit reached, recording input only"

// ExhaustedMarker is the marker event written when the input reserve is
// exhausted as well; no further input can be recorded.
const ExhaustedMarker = "recording limit reached: input reserve exhausted"

// truncationReserve keeps room for the truncation and end markers below
// each cap.
const truncationReserve = 256

// chunkAAD binds a sealed chunk to its session and position.
func chunkAAD(sessionID uuid.UUID, seq int32) []byte {
	return []byte("terminal_recording:" + sessionID.String() + ":" + strconv.Itoa(int(seq)))
}

// RecorderOptions configures a Recorder.
type RecorderOptions struct {
	SessionID uuid.UUID
	Sealer    *crypto.Sealer
	Store     ChunkWriter
	Header    CastHeader
	// MaxBytes caps the uncompressed recording; ChunkBytes is the
	// uncompressed chunk size; FlushInterval bounds how long data stays in
	// memory.
	MaxBytes      int64
	ChunkBytes    int
	FlushInterval time.Duration
	// WriteTimeout bounds one chunk insert (default 15s).
	WriteTimeout time.Duration
	// InputReserve: once MaxBytes is reached, output is no longer recorded
	// but input and resize events are, up to InputReserve further bytes
	// (terminal.max_recording_input_bytes with on_recording_limit
	// "input_only"). Zero records nothing after MaxBytes.
	InputReserve int64
	// OnTruncate is called once when the size cap is reached. It runs while
	// the recorder is locked and must not call the recorder.
	OnTruncate func()
	// OnExhausted is called once when input can no longer be recorded (the
	// input reserve is used up, or there is none). Same rules as OnTruncate.
	OnExhausted func()
	// Start is the session start (time base of the events); default now.
	Start time.Time
	Now   func() time.Time
}

// Recorder writes an asciicast v2 recording as gzip-compressed, encrypted
// chunks. Events are encoded synchronously; full chunks are compressed,
// sealed and stored by a background writer. A slow store back-pressures the
// terminal (bounded queue) instead of dropping events.
//
// If storing fails, Failed is closed and Err reports the error: the session
// must then be ended, because every session has to be recorded.
type Recorder struct {
	opts RecorderOptions

	mu        sync.Mutex
	buf       bytes.Buffer
	total     int64
	truncated bool
	exhausted bool
	inputUsed int64
	closed    bool
	seq       int32
	carry     map[string]*utf8Carry

	queue    chan queued
	stop     chan struct{}
	wg       sync.WaitGroup
	failOnce sync.Once
	failed   chan struct{}
	errMu    sync.Mutex // not mu: the writer must never wait for mu
	err      error
}

type queued struct {
	seq  int32
	data []byte
}

// NewRecorder writes the header and starts the background writer.
func NewRecorder(o RecorderOptions) (*Recorder, error) {
	if o.SessionID == uuid.Nil || o.Sealer == nil || o.Store == nil {
		return nil, errors.New("terminal: incomplete recorder options")
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Start.IsZero() {
		o.Start = o.Now()
	}
	if o.ChunkBytes <= 0 {
		o.ChunkBytes = 256 << 10
	}
	if o.MaxBytes <= 0 {
		o.MaxBytes = 64 << 20
	}
	if o.FlushInterval <= 0 {
		o.FlushInterval = 10 * time.Second
	}
	if o.WriteTimeout <= 0 {
		o.WriteTimeout = 15 * time.Second
	}
	if o.Header.Timestamp == 0 {
		o.Header.Timestamp = o.Start.Unix()
	}
	r := &Recorder{
		opts:   o,
		carry:  map[string]*utf8Carry{EventOutput: {}, EventInput: {}},
		queue:  make(chan queued, 4),
		stop:   make(chan struct{}),
		failed: make(chan struct{}),
	}
	h := encodeHeader(o.Header)
	r.buf.Write(h)
	r.total = int64(len(h))
	r.wg.Add(2)
	go r.writer()
	go r.flusher()
	return r, nil
}

// Output records terminal output.
func (r *Recorder) Output(data []byte) { r.stream(EventOutput, data) }

// Input records keyboard input. It reports false when the input could not be
// recorded (recording limit reached, recorder closed): the caller must not
// forward it, every input of a session has to be recorded.
func (r *Recorder) Input(data []byte) bool { return r.stream(EventInput, data) }

// Resize records a window size change; false like Input.
func (r *Recorder) Resize(cols, rows uint32) bool {
	return r.event(EventResize, fmt.Sprintf("%dx%d", cols, rows))
}

// Marker records a marker event (e.g. why the session ended).
func (r *Recorder) Marker(text string) { r.event(EventMarker, text) }

func (r *Recorder) stream(code string, data []byte) bool {
	if len(data) == 0 {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return false
	}
	s := r.carry[code].next(data)
	if s == "" {
		// Held back (incomplete UTF-8 sequence); recorded with the next
		// write or at Close, unless the limit is reached first.
		return !r.exhausted
	}
	return r.appendLocked(code, s)
}

func (r *Recorder) event(code, data string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return false
	}
	return r.appendLocked(code, data)
}

// appendLocked writes one event and reports whether it was recorded. Up to
// MaxBytes every event is recorded. Beyond it output is dropped (a marker
// notes the truncation) while input and resize events are recorded until
// InputReserve is used up; then a second marker is written and nothing but
// markers is recorded any more. Markers are bounded (the recorder and the
// session end write a few) and use the space kept by truncationReserve.
func (r *Recorder) appendLocked(code, data string) bool {
	line := encodeEvent(r.opts.Now().Sub(r.opts.Start), code, data)
	size := int64(len(line))
	switch {
	case !r.truncated && r.total+size <= r.opts.MaxBytes-truncationReserve:
		r.writeLocked(line)
		return true
	case !r.truncated:
		r.truncated = true
		marker := TruncatedMarker
		if r.opts.InputReserve > truncationReserve {
			marker = InputOnlyMarker
		}
		r.writeLocked(encodeEvent(r.opts.Now().Sub(r.opts.Start), EventMarker, marker))
		if cb := r.opts.OnTruncate; cb != nil {
			defer cb()
		}
	}
	switch {
	case code == EventMarker:
		if r.total+size <= r.opts.MaxBytes+r.opts.InputReserve {
			r.writeLocked(line)
		}
		return true
	case code == EventOutput:
		return true // output beyond the cap is not recorded (noted by the marker)
	case r.exhausted:
		return false
	case r.inputUsed+size <= r.opts.InputReserve-truncationReserve:
		r.inputUsed += size
		r.writeLocked(line)
		return true
	}
	r.exhausted = true
	r.writeLocked(encodeEvent(r.opts.Now().Sub(r.opts.Start), EventMarker, ExhaustedMarker))
	if cb := r.opts.OnExhausted; cb != nil {
		defer cb()
	}
	return false
}

func (r *Recorder) writeLocked(line []byte) {
	r.buf.Write(line)
	r.total += int64(len(line))
	if r.buf.Len() >= r.opts.ChunkBytes {
		r.enqueueLocked()
	}
}

// enqueueLocked hands the buffered data to the writer. It blocks while the
// queue is full (back-pressure).
func (r *Recorder) enqueueLocked() {
	if r.buf.Len() == 0 {
		return
	}
	q := queued{seq: r.seq, data: bytes.Clone(r.buf.Bytes())}
	r.seq++
	r.buf.Reset()
	r.queue <- q
}

func (r *Recorder) flusher() {
	defer r.wg.Done()
	t := time.NewTicker(r.opts.FlushInterval)
	defer t.Stop()
	for {
		select {
		case <-r.stop:
			return
		case <-t.C:
			r.mu.Lock()
			if !r.closed {
				r.enqueueLocked()
			}
			r.mu.Unlock()
		}
	}
}

func (r *Recorder) writer() {
	defer r.wg.Done()
	for q := range r.queue {
		select {
		case <-r.failed:
			continue // drain; the session is being ended
		default:
		}
		if err := r.store(q); err != nil {
			r.fail(err)
		}
	}
}

func (r *Recorder) store(q queued) error {
	var z bytes.Buffer
	zw := gzip.NewWriter(&z)
	if _, err := zw.Write(q.data); err != nil {
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}
	sealed, err := r.opts.Sealer.Seal(z.Bytes(), chunkAAD(r.opts.SessionID, q.seq))
	if err != nil {
		return fmt.Errorf("seal recording chunk: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), r.opts.WriteTimeout)
	defer cancel()
	if err := r.opts.Store.WriteChunk(ctx, r.opts.SessionID, q.seq, sealed); err != nil {
		return fmt.Errorf("store recording chunk %d: %w", q.seq, err)
	}
	return nil
}

func (r *Recorder) fail(err error) {
	r.failOnce.Do(func() {
		r.errMu.Lock()
		r.err = err
		r.errMu.Unlock()
		close(r.failed)
	})
}

// Failed is closed when storing the recording failed.
func (r *Recorder) Failed() <-chan struct{} { return r.failed }

// Err returns the storage error, if any.
func (r *Recorder) Err() error {
	r.errMu.Lock()
	defer r.errMu.Unlock()
	return r.err
}

// Stats returns the uncompressed size and whether the recording was truncated.
func (r *Recorder) Stats() (bytes int64, truncated bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.total, r.truncated
}

// Exhausted reports whether input can no longer be recorded.
func (r *Recorder) Exhausted() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.exhausted
}

// Close writes held-back bytes, stores the last chunk and waits for the
// writer. It returns the first storage error. Close is idempotent.
func (r *Recorder) Close() error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		r.wg.Wait()
		return r.Err()
	}
	for _, code := range []string{EventOutput, EventInput} {
		if s := r.carry[code].flush(); s != "" {
			r.appendLocked(code, s)
		}
	}
	r.closed = true
	close(r.stop)
	r.enqueueLocked()
	close(r.queue)
	r.mu.Unlock()
	r.wg.Wait()
	return r.Err()
}

// ReadRecording decrypts and decompresses all chunks of a recording in order
// and passes the asciicast bytes to fn (in pieces of at most maxPiece bytes).
func ReadRecording(ctx context.Context, src ChunkReader, sealer *crypto.Sealer, sessionID uuid.UUID, maxPiece int, fn func([]byte) error) error {
	if maxPiece <= 0 {
		maxPiece = 256 << 10
	}
	const page = 16
	after := int32(-1)
	expect := int32(0)
	piece := make([]byte, maxPiece)
	for {
		chunks, err := src.ReadChunks(ctx, sessionID, after, page)
		if err != nil {
			return err
		}
		for _, c := range chunks {
			if c.Seq != expect {
				return fmt.Errorf("recording chunk %d missing", expect)
			}
			expect++
			after = c.Seq
			plain, err := sealer.Open(c.Data, chunkAAD(sessionID, c.Seq))
			if err != nil {
				return fmt.Errorf("recording chunk %d: %w", c.Seq, err)
			}
			zr, err := gzip.NewReader(bytes.NewReader(plain))
			if err != nil {
				return fmt.Errorf("recording chunk %d: %w", c.Seq, err)
			}
			for {
				n, rerr := zr.Read(piece)
				if n > 0 {
					if err := fn(bytes.Clone(piece[:n])); err != nil {
						return err
					}
				}
				if errors.Is(rerr, io.EOF) {
					break
				}
				if rerr != nil {
					return fmt.Errorf("recording chunk %d: %w", c.Seq, rerr)
				}
			}
		}
		if len(chunks) < page {
			return nil
		}
	}
}
