package alerts

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

func TestEventHubPublish(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	srv := uuid.New()
	tests := []struct {
		name   string
		server uuid.UUID
		ev     *agentv1.Event
		ok     bool
		check  func(t *testing.T, e AgentEvent)
	}{
		{name: "unit failed", server: srv, ok: true,
			ev: &agentv1.Event{Kind: "unit_failed", Message: "nginx failed", Attributes: map[string]string{"unit": "nginx.service"}, Time: timestamppb.New(now.Add(-time.Minute))},
			check: func(t *testing.T, e AgentEvent) {
				if e.ServerID != srv || e.Attributes["unit"] != "nginx.service" || !e.Time.Equal(now.Add(-time.Minute)) {
					t.Errorf("event = %+v", e)
				}
			}},
		{name: "future time replaced", server: srv, ok: true, ev: &agentv1.Event{Kind: "x", Time: timestamppb.New(now.Add(time.Hour))},
			check: func(t *testing.T, e AgentEvent) {
				if !e.Time.Equal(now) {
					t.Errorf("time = %v", e.Time)
				}
			}},
		{name: "untrusted content sanitized", server: srv, ok: true,
			ev: &agentv1.Event{Kind: "x", Message: "a\x1b\nb" + strings.Repeat("y", 1000), Attributes: map[string]string{"k": "v\x00"}},
			check: func(t *testing.T, e AgentEvent) {
				if strings.ContainsAny(e.Message, "\x1b\n") || len([]rune(e.Message)) != maxEventMessage || e.Attributes["k"] != "v" {
					t.Errorf("event = %+v", e)
				}
			}},
		{name: "invalid kind", server: srv, ev: &agentv1.Event{Kind: "Bad Kind"}},
		{name: "nil server", server: uuid.Nil, ev: &agentv1.Event{Kind: "x"}},
		{name: "nil event", server: srv},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := NewEventHub(4)
			h.now = func() time.Time { return now }
			if got := h.Publish(tc.server, tc.ev); got != tc.ok {
				t.Fatalf("Publish = %v", got)
			}
			if !tc.ok {
				return
			}
			e := <-h.Events()
			if tc.check != nil {
				tc.check(t, e)
			}
		})
	}
}

func TestEventHubDropsWhenFull(t *testing.T) {
	h := NewEventHub(1)
	if !h.Publish(uuid.New(), &agentv1.Event{Kind: "a"}) || h.Publish(uuid.New(), &agentv1.Event{Kind: "b"}) {
		t.Fatal("unexpected publish result")
	}
	if h.Dropped() != 1 {
		t.Fatalf("dropped = %d", h.Dropped())
	}
}

func TestWatchHubSlowSubscriberIsClosed(t *testing.T) {
	h := NewHub(1)
	fast, slow := h.Subscribe(), h.Subscribe()
	defer fast.Close()
	defer slow.Close()
	h.Publish(&apiv1.AlertEvent{Type: apiv1.AlertEventType_ALERT_EVENT_TYPE_FIRING})
	<-fast.C
	h.Publish(&apiv1.AlertEvent{Type: apiv1.AlertEventType_ALERT_EVENT_TYPE_RESOLVED})
	if fast.Lost() || !slow.Lost() {
		t.Fatalf("lost: fast=%v slow=%v", fast.Lost(), slow.Lost())
	}
	<-slow.C
	if _, ok := <-slow.C; ok {
		t.Fatal("slow subscription not closed")
	}
	if ev := <-fast.C; ev.GetType() != apiv1.AlertEventType_ALERT_EVENT_TYPE_RESOLVED {
		t.Fatalf("event = %v", ev)
	}
}

func TestValidUnitName(t *testing.T) {
	tests := []struct {
		in   string
		want bool
	}{
		{"nginx.service", true}, {"php-fpm@site.service", true}, {"", false}, {"a b", false}, {"x*", false}, {"../x", false},
		{strings.Repeat("a", 300), false},
	}
	for _, tc := range tests {
		if got := validUnitName(tc.in); got != tc.want {
			t.Errorf("validUnitName(%q) = %v", tc.in, got)
		}
	}
}
