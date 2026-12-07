package terminal

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

type castEvent struct {
	t    float64
	code string
	data string
}

// parseCast parses an asciicast v2 file.
func parseCast(t *testing.T, data []byte) (CastHeader, []castEvent) {
	t.Helper()
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	if !sc.Scan() {
		t.Fatal("empty recording")
	}
	var h CastHeader
	if err := json.Unmarshal(sc.Bytes(), &h); err != nil {
		t.Fatalf("header %q: %v", sc.Text(), err)
	}
	var evs []castEvent
	for sc.Scan() {
		var raw []json.RawMessage
		if err := json.Unmarshal(sc.Bytes(), &raw); err != nil || len(raw) != 3 {
			t.Fatalf("event line %q: %v", sc.Text(), err)
		}
		var e castEvent
		if err := json.Unmarshal(raw[0], &e.t); err != nil {
			t.Fatal(err)
		}
		_ = json.Unmarshal(raw[1], &e.code)
		_ = json.Unmarshal(raw[2], &e.data)
		evs = append(evs, e)
	}
	return h, evs
}

func readAll(t *testing.T, st ChunkReader, rec RecorderOptions) []byte {
	t.Helper()
	var out bytes.Buffer
	if err := ReadRecording(context.Background(), st, rec.Sealer, rec.SessionID, 1000, func(b []byte) error {
		if len(b) > 1000 {
			t.Fatalf("piece of %d bytes", len(b))
		}
		out.Write(b)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// joinStream concatenates consecutive events of one code (frames may be
// split differently in the recording than they were written).
func joinStream(evs []castEvent, code string) string {
	var b strings.Builder
	for _, e := range evs {
		if e.code == code {
			b.WriteString(e.data)
		}
	}
	return b.String()
}

func TestRecorderRoundTrip(t *testing.T) {
	euro := []byte("€") // 3 bytes: split across frames below
	tests := []struct {
		name       string
		chunkBytes int
		write      func(r *Recorder)
		wantOut    string
		wantIn     string
		wantCodes  []string
		minChunks  int
	}{
		{
			name:       "single chunk",
			chunkBytes: 1 << 20,
			write: func(r *Recorder) {
				r.Output([]byte("$ "))
				r.Input([]byte("ls\r"))
				r.Output([]byte("a.txt  <b>&c\r\n"))
				r.Resize(120, 40)
			},
			wantOut:   "$ a.txt  <b>&c\r\n",
			wantIn:    "ls\r",
			wantCodes: []string{"o", "i", "o", "r"},
			minChunks: 1,
		},
		{
			name:       "split utf-8 and many chunks",
			chunkBytes: 64,
			write: func(r *Recorder) {
				for range 50 {
					r.Output([]byte("price: "))
					r.Output(euro[:1])
					r.Output(euro[1:])
					r.Output([]byte("\r\n"))
				}
				r.Input([]byte{0x1b, '[', 'A'})
			},
			wantOut:   strings.Repeat("price: €\r\n", 50),
			wantIn:    "\x1b[A",
			minChunks: 10,
		},
		{
			name:       "incomplete utf-8 at end is flushed",
			chunkBytes: 1 << 20,
			write: func(r *Recorder) {
				r.Output([]byte("x"))
				r.Output(euro[:2])
			},
			wantOut:   "x��",
			minChunks: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := newMemStore()
			start := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
			clock := start
			opts := RecorderOptions{
				SessionID: uuid.New(), Sealer: testSealer(t), Store: st,
				Header:     CastHeader{Width: 80, Height: 24, Title: "t", Env: map[string]string{"TERM": "xterm-256color"}},
				ChunkBytes: tt.chunkBytes, MaxBytes: 1 << 20, FlushInterval: time.Hour,
				Start: start, Now: func() time.Time { clock = clock.Add(10 * time.Millisecond); return clock },
			}
			r, err := NewRecorder(opts)
			if err != nil {
				t.Fatal(err)
			}
			tt.write(r)
			if err := r.Close(); err != nil {
				t.Fatal(err)
			}
			if n := st.chunkCount(opts.SessionID); n < tt.minChunks {
				t.Fatalf("chunks = %d, want >= %d", n, tt.minChunks)
			}
			// Stored chunks are neither plaintext nor plain gzip.
			chunks, _ := st.ReadChunks(context.Background(), opts.SessionID, -1, 1000)
			for _, c := range chunks {
				if bytes.Contains(c.Data, []byte("version")) || bytes.HasPrefix(c.Data, []byte{0x1f, 0x8b}) {
					t.Fatalf("chunk %d is not encrypted", c.Seq)
				}
			}

			data := readAll(t, st, opts)
			h, evs := parseCast(t, data)
			if h.Version != 2 || h.Width != 80 || h.Height != 24 || h.Timestamp != start.Unix() || h.Env["TERM"] != "xterm-256color" {
				t.Fatalf("header = %+v", h)
			}
			if got := joinStream(evs, EventOutput); got != tt.wantOut {
				t.Fatalf("output = %q, want %q", got, tt.wantOut)
			}
			if got := joinStream(evs, EventInput); got != tt.wantIn {
				t.Fatalf("input = %q, want %q", got, tt.wantIn)
			}
			if tt.wantCodes != nil {
				var codes []string
				for _, e := range evs {
					codes = append(codes, e.code)
				}
				if strings.Join(codes, ",") != strings.Join(tt.wantCodes, ",") {
					t.Fatalf("codes = %v", codes)
				}
				if evs[3].data != "120x40" {
					t.Fatalf("resize = %q", evs[3].data)
				}
			}
			last := -1.0
			for _, e := range evs {
				if e.t < last {
					t.Fatalf("time goes backwards: %v", evs)
				}
				last = e.t
			}
			size, trunc := r.Stats()
			if size != int64(len(data)) || trunc {
				t.Fatalf("stats = %d %v, data %d", size, trunc, len(data))
			}
		})
	}
}

func TestRecorderTruncation(t *testing.T) {
	st := newMemStore()
	notified := 0
	opts := RecorderOptions{
		SessionID: uuid.New(), Sealer: testSealer(t), Store: st, Header: CastHeader{Width: 80, Height: 24},
		ChunkBytes: 4096, MaxBytes: 8192, FlushInterval: time.Hour, OnTruncate: func() { notified++ },
	}
	r, err := NewRecorder(opts)
	if err != nil {
		t.Fatal(err)
	}
	line := []byte(strings.Repeat("x", 100))
	for range 200 {
		r.Output(line)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	size, trunc := r.Stats()
	if !trunc || size > opts.MaxBytes || notified != 1 {
		t.Fatalf("size %d truncated %v notified %d", size, trunc, notified)
	}
	_, evs := parseCast(t, readAll(t, st, opts))
	lastEv := evs[len(evs)-1]
	if lastEv.code != EventMarker || lastEv.data != TruncatedMarker {
		t.Fatalf("last event = %+v", lastEv)
	}
}

// TestRecorderLimitModes covers terminal.on_recording_limit: with an input
// reserve ("input_only") input keeps being recorded after the output cap
// until the reserve is used up; without one ("end_session") no input is
// recorded after the cap. Input that is not recorded is reported (false).
func TestRecorderLimitModes(t *testing.T) {
	tests := []struct {
		name          string
		reserve       int64
		wantMarker    string
		wantInputKept bool // input right after the cap is recorded
	}{
		{name: "input_only", reserve: 4096, wantMarker: InputOnlyMarker, wantInputKept: true},
		{name: "end_session", reserve: 0, wantMarker: TruncatedMarker},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := newMemStore()
			truncated, exhausted := 0, 0
			opts := RecorderOptions{
				SessionID: uuid.New(), Sealer: testSealer(t), Store: st, Header: CastHeader{Width: 80, Height: 24},
				ChunkBytes: 4096, MaxBytes: 8192, InputReserve: tt.reserve, FlushInterval: time.Hour,
				OnTruncate: func() { truncated++ }, OnExhausted: func() { exhausted++ },
			}
			r, err := NewRecorder(opts)
			if err != nil {
				t.Fatal(err)
			}
			for range 200 { // flood the output past the cap
				r.Output([]byte(strings.Repeat("x", 100)))
			}
			if truncated != 1 {
				t.Fatalf("OnTruncate called %d times", truncated)
			}
			if got := r.Input([]byte("whoami\r")); got != tt.wantInputKept {
				t.Fatalf("input after the cap recorded = %v, want %v", got, tt.wantInputKept)
			}
			r.Output([]byte("secret output after the cap"))
			if !r.Resize(100, 30) == tt.wantInputKept {
				t.Fatal("resize after the cap")
			}
			// Use up the reserve.
			accepted := 0
			for range 1000 {
				if !r.Input([]byte("typing")) {
					break
				}
				accepted++
			}
			if exhausted != 1 || !r.Exhausted() || r.Input([]byte("more")) {
				t.Fatalf("exhausted %d (%v), accepted %d", exhausted, r.Exhausted(), accepted)
			}
			if tt.wantInputKept != (accepted > 0) {
				t.Fatalf("accepted %d inputs after the cap", accepted)
			}
			r.Marker("session ended: " + ReasonRecordingLimit)
			if err := r.Close(); err != nil {
				t.Fatal(err)
			}
			size, trunc := r.Stats()
			if !trunc || size > opts.MaxBytes+opts.InputReserve {
				t.Fatalf("size %d truncated %v", size, trunc)
			}
			_, evs := parseCast(t, readAll(t, st, opts))
			markers := []string{}
			capIdx := -1
			for i, e := range evs {
				if e.code == EventMarker {
					markers = append(markers, e.data)
					if e.data == tt.wantMarker {
						capIdx = i
					}
				}
			}
			want := []string{tt.wantMarker, ExhaustedMarker, "session ended: " + ReasonRecordingLimit}
			if strings.Join(markers, "|") != strings.Join(want, "|") {
				t.Fatalf("markers = %q, want %q", markers, want)
			}
			after := evs[capIdx+1:]
			if out := joinStream(after, EventOutput); out != "" {
				t.Fatalf("output recorded after the cap: %q", out)
			}
			in := joinStream(after, EventInput)
			if strings.HasPrefix(in, "whoami\r") != tt.wantInputKept || strings.Count(in, "typing") != accepted {
				t.Fatalf("input after the cap = %q (accepted %d)", in, accepted)
			}
		})
	}
}

func TestRecorderTamperDetection(t *testing.T) {
	st := newMemStore()
	opts := RecorderOptions{SessionID: uuid.New(), Sealer: testSealer(t), Store: st, Header: CastHeader{Width: 80, Height: 24},
		ChunkBytes: 4096, FlushInterval: time.Hour}
	r, _ := NewRecorder(opts)
	for range 100 {
		r.Output([]byte(strings.Repeat("y", 100)))
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	// Swap two chunks: the associated data binds each chunk to its position.
	st.mu.Lock()
	m := st.chunks[opts.SessionID]
	m[0], m[1] = m[1], m[0]
	st.mu.Unlock()
	err := ReadRecording(context.Background(), st, opts.Sealer, opts.SessionID, 0, func([]byte) error { return nil })
	if err == nil {
		t.Fatal("swapped chunks were accepted")
	}
	// A chunk of another session cannot be decrypted either.
	err = ReadRecording(context.Background(), st, opts.Sealer, uuid.New(), 0, func([]byte) error { return nil })
	if err != nil {
		t.Fatalf("empty recording: %v", err)
	}
}

func TestRecorderStoreFailure(t *testing.T) {
	st := newMemStore()
	st.failWith = errors.New("db down")
	r, err := NewRecorder(RecorderOptions{SessionID: uuid.New(), Sealer: testSealer(t), Store: st,
		Header: CastHeader{Width: 80, Height: 24}, ChunkBytes: 4096, FlushInterval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	r.Output(bytes.Repeat([]byte("z"), 5000))
	select {
	case <-r.Failed():
	case <-time.After(5 * time.Second):
		t.Fatal("failure not signaled")
	}
	if err := r.Close(); err == nil || !strings.Contains(err.Error(), "db down") {
		t.Fatalf("close err = %v", err)
	}
}

func TestRecorderPeriodicFlush(t *testing.T) {
	st := newMemStore()
	opts := RecorderOptions{SessionID: uuid.New(), Sealer: testSealer(t), Store: st, Header: CastHeader{Width: 80, Height: 24},
		ChunkBytes: 1 << 20, FlushInterval: 20 * time.Millisecond}
	r, _ := NewRecorder(opts)
	defer func() { _ = r.Close() }()
	r.Output([]byte("hello"))
	deadline := time.Now().Add(5 * time.Second)
	for st.chunkCount(opts.SessionID) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("no chunk flushed")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
