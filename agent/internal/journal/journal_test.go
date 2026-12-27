package journal

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Fixture lines in the forms journalctl -o json produces.
const (
	lineNginx   = `{"__CURSOR":"s=abc;i=1","__REALTIME_TIMESTAMP":"1700000000000000","PRIORITY":"6","_SYSTEMD_UNIT":"nginx.service","SYSLOG_IDENTIFIER":"nginx","_PID":"42","MESSAGE":"GET /index.html 200"}`
	lineBinary  = `{"__CURSOR":"s=abc;i=2","__REALTIME_TIMESTAMP":"1700000001000000","PRIORITY":"3","_SYSTEMD_UNIT":"app.service","_COMM":"app","_PID":"7","MESSAGE":[69,82,82,255,10,79,75]}`
	lineMulti   = `{"__CURSOR":"s=abc;i=3","__REALTIME_TIMESTAMP":"1700000002000000","UNIT":"cron.service","SYSLOG_IDENTIFIER":["systemd","x"],"MESSAGE":["first","second"]}`
	lineNull    = `{"__CURSOR":"s=abc;i=4","__REALTIME_TIMESTAMP":"1700000003000000","PRIORITY":"9","MESSAGE":null}`
	lineInvalid = `not json`
)

func TestParseEntry(t *testing.T) {
	big := strings.Repeat("ä", MaxMessageBytes) // 2 bytes per rune
	tests := []struct {
		name string
		line string
		want *agentv1.JournalEntry
		err  bool
	}{
		{"plain", lineNginx, &agentv1.JournalEntry{
			Time: timestamppb.New(time.UnixMicro(1700000000000000)), Priority: 6, Unit: "nginx.service",
			Identifier: "nginx", Message: "GET /index.html 200", Pid: 42, Cursor: "s=abc;i=1",
		}, false},
		{"byte array message", lineBinary, &agentv1.JournalEntry{
			Time: timestamppb.New(time.UnixMicro(1700000001000000)), Priority: 3, Unit: "app.service",
			Identifier: "app", Message: "ERR�\nOK", Pid: 7, Cursor: "s=abc;i=2",
		}, false},
		{"repeated fields", lineMulti, &agentv1.JournalEntry{
			Time: timestamppb.New(time.UnixMicro(1700000002000000)), Priority: 6, Unit: "cron.service",
			Identifier: "systemd", Message: "first", Cursor: "s=abc;i=3",
		}, false},
		{"null message, bad priority", lineNull, &agentv1.JournalEntry{
			Time: timestamppb.New(time.UnixMicro(1700000003000000)), Priority: 6, Cursor: "s=abc;i=4",
		}, false},
		{"invalid", lineInvalid, nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseEntry([]byte(tt.line))
			if (err != nil) != tt.err {
				t.Fatalf("err = %v", err)
			}
			if tt.want != nil && !proto.Equal(got, tt.want) {
				t.Fatalf("got %v\nwant %v", got, tt.want)
			}
		})
	}
	t.Run("message cap", func(t *testing.T) {
		got, err := ParseEntry([]byte(`{"MESSAGE":"` + big + `"}`))
		if err != nil {
			t.Fatal(err)
		}
		if len(got.GetMessage()) > MaxMessageBytes || len(got.GetMessage()) < MaxMessageBytes-1 || !strings.HasPrefix(big, got.GetMessage()) {
			t.Fatalf("len %d", len(got.GetMessage()))
		}
	})
}

// fakeRunner serves canned output and records the arguments.
type fakeRunner struct {
	mu      sync.Mutex
	path    string
	args    []string
	output  string
	exitErr error
	// pipe mode (follow): the test writes to w.
	pipe bool
	r    *io.PipeReader
	w    *io.PipeWriter
}

func (f *fakeRunner) Start(ctx context.Context, path string, args []string) (io.Reader, func() error, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.path, f.args = path, args
	if f.pipe {
		go func() {
			<-ctx.Done()
			f.w.CloseWithError(io.EOF)
		}()
		return f.r, func() error {
			if ctx.Err() != nil {
				return errors.New("signal: killed")
			}
			return f.exitErr
		}, nil
	}
	return strings.NewReader(f.output), func() error { return f.exitErr }, nil
}

func (f *fakeRunner) argString() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.args, " ")
}

func lines(n int, grepEvery int) string {
	var b strings.Builder
	for i := 1; i <= n; i++ {
		msg := fmt.Sprintf("line %d", i)
		if grepEvery > 0 && i%grepEvery == 0 {
			msg += " NEEDLE"
		}
		fmt.Fprintf(&b, `{"__CURSOR":"c%d","__REALTIME_TIMESTAMP":"%d","PRIORITY":"6","MESSAGE":%q}`+"\n", i, 1700000000000000+i, msg)
	}
	return b.String()
}

func prio(p uint32) *uint32 { return &p }

func TestQuery(t *testing.T) {
	since := timestamppb.New(time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC))
	until := timestamppb.New(time.Date(2026, 12, 7, 11, 0, 0, 500, time.UTC))
	tests := []struct {
		name          string
		q             *agentv1.JournalQuery
		output        string
		exitErr       error
		wantArgs      string
		wantMsgs      []string
		wantTruncated bool
		wantCursor    string
		wantErr       bool
	}{
		{
			name:     "all filters",
			q:        &agentv1.JournalQuery{Unit: "nginx.service", Since: since, Until: until, Limit: 10, MaxPriority: prio(4), BootCurrent: true},
			output:   lineNginx + "\n" + lineInvalid + "\n\n" + lineBinary + "\n",
			wantArgs: "--output=json --all --no-pager --quiet --unit=nginx.service --priority=4 --since=@1796637600 --until=@1796641201 --boot --lines=10",
			wantMsgs: []string{"GET /index.html 200", "ERR�\nOK"}, wantCursor: "s=abc;i=2",
		},
		{
			name:     "default limit",
			q:        &agentv1.JournalQuery{},
			output:   "",
			wantArgs: "--output=json --all --no-pager --quiet --lines=500",
		},
		{
			name:          "tail limit reached means truncated",
			q:             &agentv1.JournalQuery{Limit: 3},
			output:        lines(3, 0),
			wantArgs:      "--output=json --all --no-pager --quiet --lines=3",
			wantMsgs:      []string{"line 1", "line 2", "line 3"},
			wantTruncated: true, wantCursor: "c3",
		},
		{
			name:     "grep keeps newest matches",
			q:        &agentv1.JournalQuery{Limit: 2, Grep: "needle"},
			output:   lines(20, 5),
			wantArgs: "--output=json --all --no-pager --quiet --lines=50000",
			wantMsgs: []string{"line 15 NEEDLE", "line 20 NEEDLE"}, wantTruncated: true, wantCursor: "c20",
		},
		{
			name:     "cursor forward stops at limit",
			q:        &agentv1.JournalQuery{Limit: 2, Cursor: "s=abc;i=1"},
			output:   lines(5, 0),
			wantArgs: "--output=json --all --no-pager --quiet --after-cursor=s=abc;i=1",
			wantMsgs: []string{"line 1", "line 2"}, wantTruncated: true, wantCursor: "c2",
		},
		{
			name:       "cursor forward no new entries keeps cursor",
			q:          &agentv1.JournalQuery{Limit: 2, Cursor: "s=abc;i=1"},
			wantArgs:   "--output=json --all --no-pager --quiet --after-cursor=s=abc;i=1",
			wantCursor: "s=abc;i=1",
		},
		{
			name:    "journalctl failure",
			q:       &agentv1.JournalQuery{},
			exitErr: errors.New("exit status 1: Failed to seek to cursor"),
			wantErr: true,
		},
		{name: "limit too high", q: &agentv1.JournalQuery{Limit: 5001}, wantErr: true},
		{name: "bad priority", q: &agentv1.JournalQuery{MaxPriority: prio(8)}, wantErr: true},
		{name: "bad unit", q: &agentv1.JournalQuery{Unit: "--merge"}, wantErr: true},
		{name: "option cursor", q: &agentv1.JournalQuery{Cursor: "--foo"}, wantErr: true},
		{name: "grep too long", q: &agentv1.JournalQuery{Grep: strings.Repeat("a", 257)}, wantErr: true},
		{name: "grep control", q: &agentv1.JournalQuery{Grep: "a\x00"}, wantErr: true},
		{name: "until before since", q: &agentv1.JournalQuery{Since: until, Until: since}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &fakeRunner{output: tt.output, exitErr: tt.exitErr}
			j, err := New(Config{}, r)
			if err != nil {
				t.Fatal(err)
			}
			res, err := j.Query(context.Background(), tt.q)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if r.path != DefaultJournalctlPath {
				t.Fatalf("path %q", r.path)
			}
			if got := r.argString(); got != tt.wantArgs {
				t.Fatalf("args\n got %s\nwant %s", got, tt.wantArgs)
			}
			var msgs []string
			for _, e := range res.GetEntries() {
				msgs = append(msgs, e.GetMessage())
			}
			if strings.Join(msgs, "|") != strings.Join(tt.wantMsgs, "|") {
				t.Fatalf("messages %q, want %q", msgs, tt.wantMsgs)
			}
			if res.GetTruncated() != tt.wantTruncated || res.GetNextCursor() != tt.wantCursor {
				t.Fatalf("truncated=%v cursor=%q", res.GetTruncated(), res.GetNextCursor())
			}
		})
	}
}

func TestLineReaderSkipsHugeLines(t *testing.T) {
	huge := `{"MESSAGE":"` + strings.Repeat("x", maxLineBytes) + `"}`
	lr := newLineReader(strings.NewReader(huge + "\n" + lineNginx + "\n"))
	line, err := lr.next()
	if err != nil || string(line) != lineNginx {
		t.Fatalf("line %.40q err %v", line, err)
	}
	if _, err := lr.next(); !errors.Is(err, io.EOF) {
		t.Fatalf("err %v", err)
	}
}

func TestFollow(t *testing.T) {
	tests := []struct {
		name        string
		cfg         Config
		f           *agentv1.JournalFollow
		write       string
		wantArgs    string
		wantEntries int
		wantDropped uint64
		maxBatch    int
	}{
		{
			name:        "batches by size",
			cfg:         Config{FollowBatchMaxEntries: 10, FollowBatchIntervalMs: 50, FollowMaxLinesPerSecond: 1000},
			f:           &agentv1.JournalFollow{Unit: "nginx.service", Backlog: 5, MaxPriority: prio(6)},
			write:       lines(25, 0),
			wantArgs:    "--output=json --all --no-pager --quiet --unit=nginx.service --priority=6 --follow --lines=5",
			wantEntries: 25, maxBatch: 10,
		},
		{
			name:        "grep",
			cfg:         Config{FollowBatchIntervalMs: 20},
			f:           &agentv1.JournalFollow{Grep: "Needle"},
			write:       lines(20, 4),
			wantArgs:    "--output=json --all --no-pager --quiet --follow --lines=0",
			wantEntries: 5, maxBatch: 100,
		},
		{
			name:        "rate limit drops",
			cfg:         Config{FollowMaxLinesPerSecond: 3, FollowBatchIntervalMs: 20},
			f:           &agentv1.JournalFollow{},
			write:       lines(10, 0),
			wantArgs:    "--output=json --all --no-pager --quiet --follow --lines=0",
			wantEntries: 3, wantDropped: 7, maxBatch: 100,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pr, pw := io.Pipe()
			r := &fakeRunner{pipe: true, r: pr, w: pw}
			j, err := New(tt.cfg, r)
			if err != nil {
				t.Fatal(err)
			}
			fixed := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
			j.now = func() time.Time { return fixed }

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var mu sync.Mutex
			var entries int
			var dropped uint64
			var batches []int
			done := make(chan error, 1)
			go func() {
				done <- j.Follow(ctx, tt.f, func(b *agentv1.JournalEntries) error {
					mu.Lock()
					defer mu.Unlock()
					entries += len(b.GetEntries())
					dropped += b.GetDropped()
					batches = append(batches, len(b.GetEntries()))
					return nil
				})
			}()
			go func() { _, _ = io.WriteString(pw, tt.write) }()
			deadline := time.After(3 * time.Second)
			for {
				mu.Lock()
				ok := entries >= tt.wantEntries && dropped >= tt.wantDropped
				mu.Unlock()
				if ok {
					break
				}
				select {
				case <-deadline:
					mu.Lock()
					t.Fatalf("entries=%d dropped=%d batches=%v", entries, dropped, batches)
				case <-time.After(5 * time.Millisecond):
				}
			}
			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatalf("Follow returned %v", err)
			}
			mu.Lock()
			defer mu.Unlock()
			if entries != tt.wantEntries || dropped != tt.wantDropped {
				t.Fatalf("entries=%d dropped=%d", entries, dropped)
			}
			for _, b := range batches {
				if b > tt.maxBatch {
					t.Fatalf("batch of %d > %d", b, tt.maxBatch)
				}
			}
			if got := r.argString(); got != tt.wantArgs {
				t.Fatalf("args\n got %s\nwant %s", got, tt.wantArgs)
			}
		})
	}
}

func TestFollowEndsWhenJournalctlExits(t *testing.T) {
	r := &fakeRunner{output: lineNginx + "\n"}
	j, _ := New(Config{FollowBatchIntervalMs: 10}, r)
	var got int
	err := j.Follow(context.Background(), &agentv1.JournalFollow{}, func(b *agentv1.JournalEntries) error {
		got += len(b.GetEntries())
		return nil
	})
	if err == nil || got != 1 {
		t.Fatalf("err=%v got=%d", err, got)
	}
}

func TestFollowEmitError(t *testing.T) {
	pr, pw := io.Pipe()
	r := &fakeRunner{pipe: true, r: pr, w: pw}
	j, _ := New(Config{FollowBatchMaxEntries: 1}, r)
	go func() { _, _ = io.WriteString(pw, lines(50, 0)) }()
	boom := errors.New("stream closed")
	err := j.Follow(context.Background(), &agentv1.JournalFollow{}, func(*agentv1.JournalEntries) error { return boom })
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
}

func TestValidateFollow(t *testing.T) {
	j, _ := New(Config{}, &fakeRunner{})
	tests := []struct {
		name string
		f    *agentv1.JournalFollow
		ok   bool
	}{
		{"ok", &agentv1.JournalFollow{Unit: "a.service", Backlog: 1000}, true},
		{"nil", nil, false},
		{"backlog", &agentv1.JournalFollow{Backlog: 1001}, false},
		{"unit", &agentv1.JournalFollow{Unit: "a"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := j.ValidateFollow(tt.f); (err == nil) != tt.ok {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestConfigValidate(t *testing.T) {
	tests := []struct {
		name string
		cfg  Config
		ok   bool
	}{
		{"defaults", Config{}, true},
		{"relative path", Config{JournalctlPath: "journalctl"}, false},
		{"limit", Config{MaxLimit: 6000}, false},
		{"default > max", Config{MaxLimit: 10, DefaultLimit: 20}, false},
		{"interval", Config{FollowBatchIntervalMs: 1}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.cfg.WithDefaults().Validate(); (err == nil) != tt.ok {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func waitGoroutines(t *testing.T, before int) {
	t.Helper()
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if runtime.NumGoroutine() <= before {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	if after := runtime.NumGoroutine(); after > before {
		t.Fatalf("goroutine leak: before=%d after=%d", before, after)
	}
}

// unmanagedPipeRunner returns an io.PipeReader whose writer is NOT closed when
// ctx is canceled, verifying that Query/Follow close stdout themselves.
type unmanagedPipeRunner struct {
	mu      sync.Mutex
	started atomic.Int32
	waited  atomic.Int32
	r       *io.PipeReader
	w       *io.PipeWriter
	waitErr error
}

func (u *unmanagedPipeRunner) Start(_ context.Context, _ string, _ []string) (io.Reader, func() error, error) {
	u.started.Add(1)
	u.mu.Lock()
	r := u.r
	u.mu.Unlock()
	return r, func() error {
		u.waited.Add(1)
		return u.waitErr
	}, nil
}

type failingReader struct {
	data []byte
	sent bool
	err  error
}

func (f *failingReader) Read(p []byte) (int, error) {
	if !f.sent && len(f.data) > 0 {
		f.sent = true
		n := copy(p, f.data)
		f.data = f.data[n:]
		if len(f.data) > 0 {
			f.sent = false
		}
		return n, nil
	}
	return 0, f.err
}

type staticRunner struct {
	r       io.Reader
	started atomic.Int32
	waited  atomic.Int32
	waitErr error
}

func (s *staticRunner) Start(_ context.Context, _ string, _ []string) (io.Reader, func() error, error) {
	s.started.Add(1)
	return s.r, func() error {
		s.waited.Add(1)
		return s.waitErr
	}, nil
}

func TestSanitizeNULAndInvalidUTF8(t *testing.T) {
	t.Run("fields and byte array", func(t *testing.T) {
		raw := `{"__CURSOR":"c\u00001","_SYSTEMD_UNIT":"u\u0000.service","SYSLOG_IDENTIFIER":"id\u0000x","MESSAGE":[72,0,255,255,105]}`
		got, err := ParseEntry([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		if got.GetMessage() != "H\uFFFD\uFFFDi" {
			t.Fatalf("message = %q", got.GetMessage())
		}
		if got.GetCursor() != "c\uFFFD1" || got.GetUnit() != "u\uFFFD.service" || got.GetIdentifier() != "id\uFFFDx" {
			t.Fatalf("fields = cursor:%q unit:%q ident:%q", got.GetCursor(), got.GetUnit(), got.GetIdentifier())
		}
		for name, v := range map[string]string{
			"message": got.GetMessage(),
			"cursor":  got.GetCursor(),
			"unit":    got.GetUnit(),
			"ident":   got.GetIdentifier(),
		} {
			if strings.ContainsRune(v, 0) {
				t.Fatalf("%s still contains NUL: %q", name, v)
			}
		}
	})
	t.Run("nul flood capped cleanly", func(t *testing.T) {
		raw := `{"MESSAGE":"` + strings.Repeat(`\u0000`, 20000) + `"}`
		got, err := ParseEntry([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		msg := got.GetMessage()
		wantLen := (MaxMessageBytes / len("\uFFFD")) * len("\uFFFD")
		if len(msg) != wantLen || strings.ContainsRune(msg, 0) {
			t.Fatalf("len=%d want=%d hasNUL=%v", len(msg), wantLen, strings.ContainsRune(msg, 0))
		}
	})
	t.Run("nested multi array capped to one level", func(t *testing.T) {
		got, err := ParseEntry([]byte(`{"MESSAGE":[[["x"]]]}`))
		if err != nil {
			t.Fatal(err)
		}
		if got.GetMessage() != "" {
			t.Fatalf("message = %q, want empty", got.GetMessage())
		}
	})
	t.Run("non-positive limit", func(t *testing.T) {
		if got := sanitize("abc", 0); got != "" {
			t.Fatalf("got %q", got)
		}
		if got := sanitize("abc", -5); got != "" {
			t.Fatalf("got %q", got)
		}
	})
}

func TestLineReaderBoundsAndLargeLines(t *testing.T) {
	t.Run("over 64KiB line preserved", func(t *testing.T) {
		large := `{"__CURSOR":"big","MESSAGE":"` + strings.Repeat("a", 128<<10) + `"}`
		lr := newLineReader(strings.NewReader("\n   \n" + large + "\n" + lineNginx))
		got, err := lr.next()
		if err != nil || string(got) != large {
			t.Fatalf("len=%d err=%v", len(got), err)
		}
		got, err = lr.next()
		if err != nil || string(got) != lineNginx {
			t.Fatalf("got=%q err=%v", got, err)
		}
		if _, err := lr.next(); !errors.Is(err, io.EOF) {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("exact max accepted and max+1 skipped", func(t *testing.T) {
		exact := strings.Repeat("a", 64)
		tooLong := strings.Repeat("b", 65)
		lr := newLineReaderWithMax(strings.NewReader(exact+"\n"+tooLong+"\n"+strings.Repeat("c", 65)), 64)
		got, err := lr.next()
		if err != nil || string(got) != exact {
			t.Fatalf("got=%q err=%v", got, err)
		}
		if _, err := lr.next(); !errors.Is(err, io.EOF) {
			t.Fatalf("err=%v, want EOF", err)
		}
	})
}

func TestQueryHandlesLinesOver64KiBAndMax(t *testing.T) {
	over64k := `{"__CURSOR":"c1","MESSAGE":"` + strings.Repeat("x", 100<<10) + `"}`
	overMax := `{"__CURSOR":"c2","MESSAGE":"` + strings.Repeat("y", maxLineBytes) + `"}`
	r := &fakeRunner{output: over64k + "\n" + overMax + "\n" + lineNginx + "\n"}
	j, err := New(Config{}, r)
	if err != nil {
		t.Fatal(err)
	}
	res, err := j.Query(context.Background(), &agentv1.JournalQuery{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.GetEntries()) != 2 {
		t.Fatalf("entries=%d, want 2", len(res.GetEntries()))
	}
	if len(res.Entries[0].GetMessage()) != MaxMessageBytes {
		t.Fatalf("first message len=%d, want %d", len(res.Entries[0].GetMessage()), MaxMessageBytes)
	}
	if res.Entries[1].GetMessage() != "GET /index.html 200" || res.GetNextCursor() != "s=abc;i=1" {
		t.Fatalf("second=%v cursor=%q", res.Entries[1], res.GetNextCursor())
	}
}

func TestFollowHandlesLinesOver64KiBAndMax(t *testing.T) {
	over64k := `{"__CURSOR":"c1","MESSAGE":"` + strings.Repeat("x", 100<<10) + `"}`
	overMax := `{"__CURSOR":"c2","MESSAGE":"` + strings.Repeat("y", maxLineBytes) + `"}`
	pr, pw := io.Pipe()
	r := &unmanagedPipeRunner{r: pr, w: pw}
	j, err := New(Config{FollowBatchMaxEntries: 1, FollowBatchIntervalMs: 20}, r)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	var got []*agentv1.JournalEntry
	done := make(chan error, 1)
	go func() {
		done <- j.Follow(ctx, &agentv1.JournalFollow{}, func(b *agentv1.JournalEntries) error {
			mu.Lock()
			got = append(got, b.GetEntries()...)
			n := len(got)
			mu.Unlock()
			if n >= 2 {
				cancel()
			}
			return nil
		})
	}()
	go func() {
		_, _ = io.WriteString(pw, over64k+"\n"+overMax+"\n"+lineNginx+"\n")
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Follow err=%v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Follow timed out")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 || len(got[0].GetMessage()) != MaxMessageBytes || got[1].GetMessage() != "GET /index.html 200" {
		t.Fatalf("unexpected entries: count=%d len0=%d", len(got), len(got[0].GetMessage()))
	}
}

func TestQueryRingBufferOrderAndCap(t *testing.T) {
	for _, total := range []int{50, 51} {
		t.Run(fmt.Sprintf("total_%d", total), func(t *testing.T) {
			r := &fakeRunner{output: lines(total, 1)}
			j, err := New(Config{}, r)
			if err != nil {
				t.Fatal(err)
			}
			res, err := j.Query(context.Background(), &agentv1.JournalQuery{Limit: 3, Grep: "NEEDLE"})
			if err != nil {
				t.Fatal(err)
			}
			if len(res.Entries) != 3 || cap(res.Entries) > 3 {
				t.Fatalf("len=%d cap=%d", len(res.Entries), cap(res.Entries))
			}
			for i, want := range []int{total - 2, total - 1, total} {
				wantMsg := fmt.Sprintf("line %d NEEDLE", want)
				if res.Entries[i].GetMessage() != wantMsg {
					t.Fatalf("entry[%d]=%q want=%q", i, res.Entries[i].GetMessage(), wantMsg)
				}
			}
			if !res.GetTruncated() || res.GetNextCursor() != fmt.Sprintf("c%d", total) {
				t.Fatalf("truncated=%v cursor=%q", res.GetTruncated(), res.GetNextCursor())
			}
		})
	}
}

func TestQueryTimeoutCancelAndErrors(t *testing.T) {
	t.Run("parent timeout unblocks unmanaged pipe", func(t *testing.T) {
		before := runtime.NumGoroutine()
		pr, pw := io.Pipe()
		defer pw.Close()
		r := &unmanagedPipeRunner{r: pr, w: pw}
		j, err := New(Config{}, r)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		_, err = j.Query(ctx, &agentv1.JournalQuery{})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err=%v, want DeadlineExceeded", err)
		}
		if r.waited.Load() != 1 {
			t.Fatalf("wait called %d times", r.waited.Load())
		}
		waitGoroutines(t, before)
	})
	t.Run("config timeout wraps DeadlineExceeded", func(t *testing.T) {
		before := runtime.NumGoroutine()
		pr, pw := io.Pipe()
		defer pw.Close()
		r := &unmanagedPipeRunner{r: pr, w: pw}
		j, err := New(Config{QueryTimeoutSeconds: 1}, r)
		if err != nil {
			t.Fatal(err)
		}
		_, err = j.Query(context.Background(), &agentv1.JournalQuery{})
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "journal query timed out after 1s") {
			t.Fatalf("err=%v", err)
		}
		waitGoroutines(t, before)
	})
	t.Run("already canceled does not start runner", func(t *testing.T) {
		r := &staticRunner{r: strings.NewReader(lineNginx + "\n")}
		j, _ := New(Config{}, r)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := j.Query(ctx, &agentv1.JournalQuery{}); !errors.Is(err, context.Canceled) {
			t.Fatalf("err=%v", err)
		}
		if r.started.Load() != 0 {
			t.Fatalf("runner started %d times", r.started.Load())
		}
	})
	t.Run("already expired does not start runner", func(t *testing.T) {
		r := &staticRunner{r: strings.NewReader(lineNginx + "\n")}
		j, _ := New(Config{}, r)
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		if _, err := j.Query(ctx, &agentv1.JournalQuery{}); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err=%v", err)
		}
		if r.started.Load() != 0 {
			t.Fatalf("runner started %d times", r.started.Load())
		}
	})
	t.Run("canceled mid-stream unblocks unmanaged pipe", func(t *testing.T) {
		before := runtime.NumGoroutine()
		pr, pw := io.Pipe()
		defer pw.Close()
		r := &unmanagedPipeRunner{r: pr, w: pw}
		j, _ := New(Config{}, r)
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(40 * time.Millisecond)
			cancel()
		}()
		_, err := j.Query(ctx, &agentv1.JournalQuery{})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err=%v", err)
		}
		if r.waited.Load() != 1 {
			t.Fatalf("wait called %d times", r.waited.Load())
		}
		waitGoroutines(t, before)
	})
	t.Run("read error returned cleanly", func(t *testing.T) {
		r := &staticRunner{r: &failingReader{data: []byte(lineNginx + "\n"), err: io.ErrUnexpectedEOF}}
		j, _ := New(Config{}, r)
		_, err := j.Query(context.Background(), &agentv1.JournalQuery{})
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("err=%v", err)
		}
		if r.waited.Load() != 1 {
			t.Fatalf("wait called %d times", r.waited.Load())
		}
	})
	t.Run("forward stoppedEarly closes unmanaged pipe", func(t *testing.T) {
		before := runtime.NumGoroutine()
		pr, pw := io.Pipe()
		defer pw.Close()
		r := &unmanagedPipeRunner{r: pr, w: pw}
		j, _ := New(Config{}, r)
		go func() {
			_, _ = io.WriteString(pw, lines(3, 0))
		}()
		res, err := j.Query(context.Background(), &agentv1.JournalQuery{Limit: 2, Cursor: "c0"})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.GetEntries()) != 2 || !res.GetTruncated() || res.GetNextCursor() != "c2" {
			t.Fatalf("res=%v", res)
		}
		waitGoroutines(t, before)
	})
}

func TestFollowCancelTimeoutAndErrors(t *testing.T) {
	t.Run("already canceled does not start runner", func(t *testing.T) {
		r := &staticRunner{r: strings.NewReader(lineNginx + "\n")}
		j, _ := New(Config{}, r)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := j.Follow(ctx, &agentv1.JournalFollow{}, func(*agentv1.JournalEntries) error { return nil })
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err=%v", err)
		}
		if r.started.Load() != 0 {
			t.Fatalf("runner started %d times", r.started.Load())
		}
	})
	t.Run("canceled unblocks unmanaged pipe", func(t *testing.T) {
		before := runtime.NumGoroutine()
		pr, pw := io.Pipe()
		defer pw.Close()
		r := &unmanagedPipeRunner{r: pr, w: pw}
		j, _ := New(Config{FollowBatchIntervalMs: 20}, r)
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(40 * time.Millisecond)
			cancel()
		}()
		err := j.Follow(ctx, &agentv1.JournalFollow{}, func(*agentv1.JournalEntries) error { return nil })
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err=%v", err)
		}
		if r.waited.Load() != 1 {
			t.Fatalf("wait called %d times", r.waited.Load())
		}
		waitGoroutines(t, before)
	})
	t.Run("timeout unblocks unmanaged pipe", func(t *testing.T) {
		before := runtime.NumGoroutine()
		pr, pw := io.Pipe()
		defer pw.Close()
		r := &unmanagedPipeRunner{r: pr, w: pw}
		j, _ := New(Config{FollowBatchIntervalMs: 20}, r)
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		err := j.Follow(ctx, &agentv1.JournalFollow{}, func(*agentv1.JournalEntries) error { return nil })
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err=%v", err)
		}
		waitGoroutines(t, before)
	})
	t.Run("canceled while entries channel is full", func(t *testing.T) {
		before := runtime.NumGoroutine()
		pr, pw := io.Pipe()
		defer pw.Close()
		r := &unmanagedPipeRunner{r: pr, w: pw}
		j, _ := New(Config{FollowBatchMaxEntries: 1, FollowBatchIntervalMs: 10, FollowMaxLinesPerSecond: 1000}, r)
		ctx, cancel := context.WithCancel(context.Background())
		firstEmit := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			done <- j.Follow(ctx, &agentv1.JournalFollow{}, func(*agentv1.JournalEntries) error {
				select {
				case <-firstEmit:
				default:
					close(firstEmit)
				}
				<-ctx.Done()
				return nil
			})
		}()
		go func() {
			_, _ = io.WriteString(pw, lines(10, 0))
		}()
		select {
		case <-firstEmit:
		case <-time.After(3 * time.Second):
			t.Fatal("emit not called")
		}
		time.Sleep(30 * time.Millisecond)
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("err=%v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("Follow deadlocked")
		}
		waitGoroutines(t, before)
	})
	t.Run("emit error unblocks unmanaged pipe", func(t *testing.T) {
		before := runtime.NumGoroutine()
		pr, pw := io.Pipe()
		defer pw.Close()
		r := &unmanagedPipeRunner{r: pr, w: pw}
		j, _ := New(Config{FollowBatchMaxEntries: 1, FollowBatchIntervalMs: 20}, r)
		go func() {
			_, _ = io.WriteString(pw, lineNginx+"\n")
		}()
		boom := errors.New("consumer stopped")
		err := j.Follow(context.Background(), &agentv1.JournalFollow{}, func(*agentv1.JournalEntries) error { return boom })
		if !errors.Is(err, boom) {
			t.Fatalf("err=%v", err)
		}
		if r.waited.Load() != 1 {
			t.Fatalf("wait called %d times", r.waited.Load())
		}
		waitGoroutines(t, before)
	})
	t.Run("emit error on final flush after EOF does not deadlock", func(t *testing.T) {
		r := &staticRunner{r: strings.NewReader(lineNginx + "\n")}
		j, _ := New(Config{FollowBatchMaxEntries: 10, FollowBatchIntervalMs: 5000}, r)
		boom := errors.New("flush failed")
		err := j.Follow(context.Background(), &agentv1.JournalFollow{}, func(*agentv1.JournalEntries) error { return boom })
		if !errors.Is(err, boom) {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("read error wrapped cleanly", func(t *testing.T) {
		r := &staticRunner{r: &failingReader{err: io.ErrUnexpectedEOF}}
		j, _ := New(Config{FollowBatchIntervalMs: 20}, r)
		err := j.Follow(context.Background(), &agentv1.JournalFollow{}, func(*agentv1.JournalEntries) error { return nil })
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("err=%v", err)
		}
	})
}

func TestExecRunner(t *testing.T) {
	sh, err := exec.LookPath("/bin/sh")
	if err != nil {
		t.Skip("/bin/sh not available")
	}

	t.Run("already canceled does not spawn", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, _, err := (ExecRunner{}).Start(ctx, sh, []string{"-c", "echo hi"})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err=%v", err)
		}
	})

	t.Run("stderr sanitized on exit error", func(t *testing.T) {
		out, wait, err := (ExecRunner{}).Start(context.Background(), sh, []string{"-c", `printf 'bad\000\377err\n' >&2; exit 2`})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(out)
		err = wait()
		if err == nil {
			t.Fatal("expected error")
		}
		if strings.ContainsRune(err.Error(), 0) || !strings.Contains(err.Error(), "bad\uFFFD\uFFFDerr") {
			t.Fatalf("unsanitized stderr error: %q", err.Error())
		}
		// Calling wait a second time is idempotent.
		if err2 := wait(); err2 == nil || err2.Error() != err.Error() {
			t.Fatalf("second wait=%v first=%v", err2, err)
		}
	})

	t.Run("cancel kills child and grandchild promptly", func(t *testing.T) {
		before := runtime.NumGoroutine()
		ctx, cancel := context.WithCancel(context.Background())
		out, wait, err := (ExecRunner{}).Start(ctx, sh, []string{"-c", "sleep 30 & echo ready; wait"})
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		lr := newLineReader(out)
		line, err := lr.next()
		if err != nil || string(line) != "ready" {
			cancel()
			_ = wait()
			t.Fatalf("line=%q err=%v", line, err)
		}
		start := time.Now()
		cancel()
		if c, ok := out.(io.Closer); ok {
			_ = c.Close()
		}
		_ = wait()
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("cancel took %s, expected prompt process group kill", elapsed)
		}
		// Canceling again after wait must be safe.
		cancel()
		waitGoroutines(t, before)
	})

	t.Run("cancel after normal exit does not error", func(t *testing.T) {
		before := runtime.NumGoroutine()
		ctx, cancel := context.WithCancel(context.Background())
		out, wait, err := (ExecRunner{}).Start(ctx, sh, []string{"-c", "echo done"})
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		b, err := io.ReadAll(out)
		if err != nil || strings.TrimSpace(string(b)) != "done" {
			cancel()
			_ = wait()
			t.Fatalf("out=%q err=%v", b, err)
		}
		if err := wait(); err != nil {
			cancel()
			t.Fatalf("wait=%v", err)
		}
		// Canceling after wait has returned must be a safe no-op.
		cancel()
		waitGoroutines(t, before)
	})

	t.Run("query timeout and follow cancel with hanging ExecRunner script", func(t *testing.T) {
		before := runtime.NumGoroutine()
		sleepRunner := runnerFunc(func(ctx context.Context, _ string, _ []string) (io.Reader, func() error, error) {
			return (ExecRunner{}).Start(ctx, sh, []string{"-c", "sleep 30 & printf '%s\\n' '" + lineNginx + "'; wait"})
		})
		j, err := New(Config{}, sleepRunner)
		if err != nil {
			t.Fatal(err)
		}

		qctx, qcancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
		defer qcancel()
		start := time.Now()
		if _, err := j.Query(qctx, &agentv1.JournalQuery{}); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Query err=%v", err)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("Query timeout took %s", elapsed)
		}

		fctx, fcancel := context.WithCancel(context.Background())
		defer fcancel()
		start = time.Now()
		err = j.Follow(fctx, &agentv1.JournalFollow{}, func(b *agentv1.JournalEntries) error {
			if len(b.GetEntries()) > 0 {
				fcancel()
			}
			return nil
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Follow err=%v", err)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("Follow cancel took %s", elapsed)
		}
		waitGoroutines(t, before)
	})
}

type runnerFunc func(ctx context.Context, path string, args []string) (io.Reader, func() error, error)

func (f runnerFunc) Start(ctx context.Context, path string, args []string) (io.Reader, func() error, error) {
	return f(ctx, path, args)
}
