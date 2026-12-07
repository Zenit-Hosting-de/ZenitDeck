package gameservers

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/journal"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

type fakeConn struct {
	mu  sync.Mutex
	out strings.Builder
	in  chan *agentv1.StreamFrame
}

func (c *fakeConn) Send(f *agentv1.StreamFrame) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.out.Write(f.GetData().GetData())
	return nil
}

func (c *fakeConn) Incoming() <-chan *agentv1.StreamFrame { return c.in }

func (c *fakeConn) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.out.String()
}

type fakeFollower struct {
	got *agentv1.JournalFollow
}

func (f *fakeFollower) Follow(ctx context.Context, jf *agentv1.JournalFollow, emit journal.EmitFunc) error {
	f.got = jf
	if err := emit(&agentv1.JournalEntries{Entries: []*agentv1.JournalEntry{{Message: "Server started"}}}); err != nil {
		return err
	}
	<-ctx.Done()
	return ctx.Err()
}

func data(s string) *agentv1.StreamFrame {
	return &agentv1.StreamFrame{Frame: &agentv1.StreamFrame_Data{Data: &agentv1.StreamData{Data: []byte(s)}}}
}

func waitFor(t *testing.T, c *fakeConn, want string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(c.String(), want) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("output %q does not contain %q", c.String(), want)
}

func TestConsoleStream(t *testing.T) {
	tests := []struct {
		name     string
		template string
		settings map[string]string
		input    []string
		want     []string
		rcon     int
	}{
		{name: "rcon", template: "minecraft-java", settings: map[string]string{"eula": "true"},
			input: []string{"say ", "hi\nlist\n", "\n"}, want: []string{"Server started\n", "> say hi\n", "> list\n", "There are 3"}, rcon: 2},
		{name: "invalid line", template: "minecraft-java", settings: map[string]string{"eula": "true"},
			input: []string{"bad\x07line\n"}, want: []string{"[zenitdeck]"}, rcon: 0},
		{name: "no console", template: "valheim", settings: map[string]string{"server_password": "abcdef"},
			input: []string{"save\n"}, want: []string{"no remote console"}, rcon: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t, nil)
			if _, err := e.svc.Install(context.Background(), &agentv1.GameserverInstall{InstanceId: "c1", TemplateId: tt.template,
				Version: "1.21.4", Settings: tt.settings, Start: true}, noProgress); err != nil {
				t.Fatal(err)
			}
			conn := &fakeConn{in: make(chan *agentv1.StreamFrame, 8)}
			fol := &fakeFollower{}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() {
				defer close(done)
				code, err := e.svc.Console(ctx, &agentv1.GameserverConsoleAttach{InstanceId: "c1", TailLines: 50}, conn, fol)
				if code != 0 || err != nil {
					t.Errorf("Console = %d, %v", code, err)
				}
			}()
			for _, in := range tt.input {
				conn.in <- data(in)
			}
			for _, w := range tt.want {
				waitFor(t, conn, w)
			}
			cancel()
			<-done
			if fol.got.GetUnit() != "zd-gs-c1.service" || fol.got.GetBacklog() != 50 {
				t.Fatalf("follow = %v", fol.got)
			}
			if len(e.rcon.calls) != tt.rcon {
				t.Fatalf("rcon calls = %v", e.rcon.calls)
			}
		})
	}
}

func TestConsoleUnknownInstance(t *testing.T) {
	e := newEnv(t, nil)
	conn := &fakeConn{in: make(chan *agentv1.StreamFrame)}
	if code, err := e.svc.Console(context.Background(), &agentv1.GameserverConsoleAttach{InstanceId: "nope"}, conn, &fakeFollower{}); code == 0 || err == nil {
		t.Fatal("console for unknown instance opened")
	}
}
