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

// truncationReserve keeps room for the truncation marker below the cap.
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
	// OnTruncate is called once when the size cap is reached. It runs while
	// the recorder is locked and must not call the recorder.
	OnTruncate func()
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

// Input records keyboard input.
func (r *Recorder) Input(data []byte) { r.stream(EventInput, data) }

// Resize records a window size change.
func (r *Recorder) Resize(cols, rows uint32) {
	r.event(EventResize, fmt.Sprintf("%dx%d", cols, rows))
}

// Marker records a marker event (e.g. why the session ended).
func (r *Recorder) Marker(text string) { r.event(EventMarker, text) }

func (r *Recorder) stream(code string, data []byte) {
	if len(data) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	s := r.carry[code].next(data)
	if s != "" {
		r.appendLocked(code, s)
	}
}

func (r *Recorder) event(code, data string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.closed {
		r.appendLocked(code, data)
	}
}

func (r *Recorder) appendLocked(code, data string) {
	if r.truncated {
		return
	}
	line := encodeEvent(r.opts.Now().Sub(r.opts.Start), code, data)
	if r.total+int64(len(line)) > r.opts.MaxBytes-truncationReserve {
		r.truncated = true
		line = encodeEvent(r.opts.Now().Sub(r.opts.Start), EventMarker, TruncatedMarker)
		if cb := r.opts.OnTruncate; cb != nil {
			defer cb()
		}
	}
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
