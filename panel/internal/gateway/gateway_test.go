package gateway

import (
	"context"
	"errors"
	"strings"
	"testing"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

func newTestConn() (*conn, context.CancelCauseFunc) {
	ctx, cancel := context.WithCancelCause(context.Background())
	return &conn{send: make(chan *agentv1.PanelMessage, 4), pending: map[string]chan outcome{}, cancel: cancel, done: ctx.Done()}, cancel
}

// TestConnTeardown covers an action racing with the teardown of its conn: it
// must fail at once with ErrDisconnected instead of waiting for its timeout.
func TestConnTeardown(t *testing.T) {
	tests := []struct {
		name         string
		teardown     func(c *conn, cancel context.CancelCauseFunc)
		wantRegister bool
		wantEnqueue  bool
	}{
		{"open conn", func(*conn, context.CancelCauseFunc) {}, true, true},
		{"failPending ran before register", func(c *conn, cancel context.CancelCauseFunc) {
			cancel(errors.New("gone"))
			c.failPending(ErrDisconnected)
		}, false, false},
		{"closed but not yet cleaned up", func(_ *conn, cancel context.CancelCauseFunc) { cancel(errors.New("gone")) }, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The enqueue result must not depend on select's random choice.
			for range 200 {
				c, cancel := newTestConn()
				tt.teardown(c, cancel)
				ch, ok := c.register("a1")
				if ok != tt.wantRegister {
					t.Fatalf("register ok = %v, want %v", ok, tt.wantRegister)
				}
				if got := c.enqueue(&agentv1.PanelMessage{}); got != tt.wantEnqueue {
					t.Fatalf("enqueue = %v, want %v", got, tt.wantEnqueue)
				}
				if ok {
					c.failPending(ErrDisconnected)
					if o := <-ch; !errors.Is(o.err, ErrDisconnected) {
						t.Fatalf("pending outcome %v", o.err)
					}
				}
				cancel(nil)
			}
		})
	}
}

func TestHelloJSON(t *testing.T) {
	big := strings.Repeat("x", MaxInventoryBytes)
	tests := []struct {
		name    string
		hello   *agentv1.Hello
		wantErr string
	}{
		{"empty hello", &agentv1.Hello{}, ""},
		{"normal hello", &agentv1.Hello{
			Inventory:    &agentv1.Inventory{Hostname: "web01", OsId: "debian"},
			Capabilities: &agentv1.Capabilities{Terminal: true, FileRoots: []string{"/etc", "/srv"}},
		}, ""},
		{"oversized inventory", &agentv1.Hello{Inventory: &agentv1.Inventory{Hostname: big}}, "too large"},
		{"too many file roots", &agentv1.Hello{Capabilities: &agentv1.Capabilities{FileRoots: make([]string, MaxFileRoots+1)}}, "too many file roots"},
		{"file root too long", &agentv1.Hello{Capabilities: &agentv1.Capabilities{FileRoots: []string{"/" + strings.Repeat("a", MaxFileRootLen)}}}, "too long"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inv, caps, err := helloJSON(tt.hello)
			if tt.wantErr == "" {
				if err != nil || inv == nil || caps == nil {
					t.Fatalf("helloJSON = %s, %s, %v", inv, caps, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
		})
	}
}
