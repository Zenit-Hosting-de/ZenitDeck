package containers

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"time"
)

type recordedEvent struct {
	kind  string
	attrs map[string]string
}

func TestWatchEvents(t *testing.T) {
	stream := `{"Type":"container","Action":"die","Actor":{"ID":"abc123","Attributes":{"name":"web","image":"nginx:1","exitCode":"137","com.docker.compose.project":"shop"}}}
{"Type":"container","Action":"start","Actor":{"ID":"abc123","Attributes":{"name":"web"}}}
{"Type":"network","Action":"connect","Actor":{"ID":"n1","Attributes":{"name":"bridge"}}}
{"Type":"container","Action":"restart","Actor":{"ID":"def456","Attributes":{"name":"/db"}}}
{"Type":"container","Action":"oom","Actor":{"ID":"def456","Attributes":{"name":"db"}}}
`
	tests := []struct {
		name  string
		cfg   EventsConfig
		want  []recordedEvent
		calls int
	}{
		{
			name: "default actions",
			want: []recordedEvent{
				{"container_die", map[string]string{"container_id": "abc123", "container_name": "web", "image": "nginx:1", "exit_code": "137", "compose_project": "shop"}},
				{"container_restart", map[string]string{"container_id": "def456", "container_name": "db"}},
				{"container_oom", map[string]string{"container_id": "def456", "container_name": "db"}},
			},
			calls: 1,
		},
		{
			name: "only restart",
			cfg:  EventsConfig{Actions: []string{"restart"}},
			want: []recordedEvent{
				{"container_restart", map[string]string{"container_id": "def456", "container_name": "db"}},
			},
			calls: 1,
		},
		{
			name: "rate limited",
			cfg:  EventsConfig{MaxPerMinute: 1},
			want: []recordedEvent{
				{"container_die", map[string]string{"container_id": "abc123", "container_name": "web", "image": "nginx:1", "exit_code": "137", "compose_project": "shop"}},
			},
			calls: 1,
		},
		{name: "disabled", cfg: EventsConfig{Disabled: true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeEngine(t)
			var mu sync.Mutex
			calls := 0
			var filters map[string][]string
			f.handle("GET /events", func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				calls++
				_ = json.Unmarshal([]byte(r.URL.Query().Get("filters")), &filters)
				mu.Unlock()
				_, _ = w.Write([]byte(stream))
			})
			s, err := New(Config{SocketPath: f.socket, ComposeDir: t.TempDir(), Events: tt.cfg}, &fakeRunner{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()
			var got []recordedEvent
			s.WatchEvents(ctx, func(kind, _ string, attrs map[string]string) {
				got = append(got, recordedEvent{kind, attrs})
			})
			mu.Lock()
			defer mu.Unlock()
			if calls != tt.calls {
				t.Fatalf("engine calls = %d, want %d", calls, tt.calls)
			}
			if tt.calls > 0 && filters["type"][0] != "container" {
				t.Fatalf("filters = %v", filters)
			}
			if len(got) != len(tt.want) {
				t.Fatalf("events = %v, want %v", got, tt.want)
			}
			for i := range got {
				if got[i].kind != tt.want[i].kind || len(got[i].attrs) != len(tt.want[i].attrs) {
					t.Fatalf("event %d = %v, want %v", i, got[i], tt.want[i])
				}
				for k, v := range tt.want[i].attrs {
					if got[i].attrs[k] != v {
						t.Fatalf("event %d attr %s = %q, want %q", i, k, got[i].attrs[k], v)
					}
				}
			}
		})
	}
}

func TestEventLimiter(t *testing.T) {
	now := time.Unix(0, 0)
	l := &eventLimiter{max: 2, now: func() time.Time { return now }}
	steps := []struct {
		advance     time.Duration
		wantOK      bool
		wantDropped int
	}{
		{0, true, 0},
		{time.Second, true, 0},
		{time.Second, false, 0},
		{time.Second, false, 0},
		{time.Minute, true, 2},
		{0, true, 0},
	}
	for i, s := range steps {
		now = now.Add(s.advance)
		d, ok := l.allow()
		if ok != s.wantOK || d != s.wantDropped {
			t.Fatalf("step %d: allow = %d, %v; want %d, %v", i, d, ok, s.wantDropped, s.wantOK)
		}
	}
}
