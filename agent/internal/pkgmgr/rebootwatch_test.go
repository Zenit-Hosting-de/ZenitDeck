package pkgmgr

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRebootTracker(t *testing.T) {
	type step struct {
		required  bool
		statusErr bool
		deliver   bool
		want      string // expected event kind, "" = none
	}
	tests := []struct {
		name  string
		steps []step
	}{
		{"first not required is reported", []step{
			{required: false, deliver: true, want: EventRebootNotRequired},
			{required: false, deliver: true, want: ""},
		}},
		{"change to required and back", []step{
			{required: false, deliver: true, want: EventRebootNotRequired},
			{required: true, deliver: true, want: EventRebootRequired},
			{required: true, deliver: true, want: ""},
			{required: false, deliver: true, want: EventRebootNotRequired},
			{required: false, deliver: true, want: ""},
		}},
		{"undelivered is resent", []step{
			{required: true, deliver: false, want: EventRebootRequired},
			{required: true, deliver: false, want: EventRebootRequired},
			{required: true, deliver: true, want: EventRebootRequired},
			{required: true, deliver: true, want: ""},
		}},
		{"undelivered change reverted is not sent", []step{
			{required: false, deliver: true, want: EventRebootNotRequired},
			{required: true, deliver: false, want: EventRebootRequired},
			{required: false, deliver: true, want: ""},
		}},
		{"status error keeps state", []step{
			{required: true, deliver: true, want: EventRebootRequired},
			{statusErr: true, want: ""},
			{required: true, deliver: true, want: ""},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var tr rebootTracker
			for i, s := range tt.steps {
				status := func(context.Context) (*RebootInfo, error) {
					if s.statusErr {
						return nil, errors.New("boom")
					}
					return &RebootInfo{Required: s.required, Reasons: []string{"kernel"}}, nil
				}
				got := ""
				report := func(_ context.Context, ev RebootEvent) bool {
					got = ev.Kind
					return s.deliver
				}
				err := tr.check(context.Background(), status, report, time.Unix(0, 0))
				if (err != nil) != s.statusErr {
					t.Fatalf("step %d: err = %v", i, err)
				}
				if got != s.want {
					t.Fatalf("step %d: event %q, want %q", i, got, s.want)
				}
			}
		})
	}
}

func TestLimitReasons(t *testing.T) {
	long := strings.Repeat("x", MaxRebootEventReasonLen+5)
	many := make([]string, MaxRebootEventReasons+3)
	for i := range many {
		many[i] = "r"
	}
	tests := []struct {
		name      string
		in        []string
		wantLen   int
		truncated bool
	}{
		{"none", nil, 0, false},
		{"few", []string{"kernel", "libc"}, 2, false},
		{"too many", many, MaxRebootEventReasons, true},
		{"too long", []string{long}, 1, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, tr := limitReasons(tt.in)
			if len(out) != tt.wantLen || tr != tt.truncated {
				t.Fatalf("got %d reasons truncated=%v", len(out), tr)
			}
			if slices.ContainsFunc(out, func(r string) bool { return len(r) > MaxRebootEventReasonLen }) {
				t.Fatal("reason not shortened")
			}
		})
	}
}

func TestWatchRebootStopsAndReports(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var got []RebootEvent
	done := make(chan struct{})
	go func() {
		WatchReboot(ctx, time.Hour, func(context.Context) (*RebootInfo, error) {
			return &RebootInfo{Required: true, Reasons: []string{"kernel"}}, nil
		}, func(_ context.Context, ev RebootEvent) bool {
			got = append(got, ev)
			cancel()
			return true
		})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("watcher did not stop")
	}
	if len(got) != 1 || got[0].Kind != EventRebootRequired || !slices.Equal(got[0].Reasons, []string{"kernel"}) {
		t.Fatalf("events = %+v", got)
	}
}
