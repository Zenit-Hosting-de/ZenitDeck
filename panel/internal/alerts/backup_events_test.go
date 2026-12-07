package alerts

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestBackupEventSourcePublish(t *testing.T) {
	srv := uuid.New()
	tests := []struct {
		name   string
		server uuid.UUID
		kind   string
		msg    string
		attrs  map[string]string
		want   bool
	}{
		{"backup failed", srv, KindBackupFailed, "backup of web failed", map[string]string{"job_name": "web"}, true},
		{"restore test failed", srv, KindBackupRestoreTestFailed, "x", nil, true},
		{"no server", uuid.Nil, KindBackupFailed, "x", nil, false},
		{"invalid kind", srv, "Backup Failed", "x", nil, false},
		{"long values truncated", srv, KindBackupRestoreFailed, strings.Repeat("m", 10000), map[string]string{"error": strings.Repeat("e", 5000)}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := NewBackupEventSource(nil, 4)
			s.Publish(tt.server, tt.kind, tt.msg, tt.attrs)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go s.Run(ctx)
			select {
			case ev := <-s.Events():
				if !tt.want {
					t.Fatalf("unexpected event %+v", ev)
				}
				if ev.ServerID != tt.server || ev.Kind != tt.kind || len([]rune(ev.Message)) > maxEventMessage+1 {
					t.Fatalf("event = %+v", ev)
				}
				for k, v := range ev.Attributes {
					if len([]rune(v)) > maxBackupAttrValue+1 || tt.attrs[k] == "" {
						t.Fatalf("attribute %s = %d runes", k, len(v))
					}
				}
			case <-time.After(200 * time.Millisecond):
				if tt.want {
					t.Fatal("no event")
				}
			}
		})
	}
}

func TestBackupEventSourceForwardsAndDrops(t *testing.T) {
	up := chanSource{ch: make(chan AgentEvent, 1)}
	s := NewBackupEventSource(up, 1)
	srv := uuid.New()
	s.Publish(srv, KindBackupFailed, "a", nil)
	s.Publish(srv, KindBackupFailed, "b", nil) // queue full: dropped, never blocks
	if s.Dropped() != 1 {
		t.Fatalf("dropped = %d", s.Dropped())
	}
	if v := testutil.ToFloat64(s.DroppedCollector()); v != 1 {
		t.Fatalf("zenitdeck_backup_events_dropped_total = %v", v)
	}
	up.ch <- AgentEvent{ServerID: srv, Kind: "container_restart"}
	close(up.ch)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Run(ctx)
	kinds := map[string]bool{}
	for i := 0; i < 2; i++ {
		select {
		case ev := <-s.Events():
			kinds[ev.Kind] = true
		case <-time.After(time.Second):
			t.Fatalf("got %v", kinds)
		}
	}
	if !kinds[KindBackupFailed] || !kinds["container_restart"] {
		t.Fatalf("kinds = %v", kinds)
	}
	// Published events still flow after the upstream channel closed.
	s.Publish(srv, KindBackupRestoreTestFailed, "c", nil)
	select {
	case ev := <-s.Events():
		if ev.Kind != KindBackupRestoreTestFailed {
			t.Fatalf("event = %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("no event after upstream closed")
	}
}
