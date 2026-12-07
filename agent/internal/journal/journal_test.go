package journal

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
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
