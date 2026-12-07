package alerts

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
)

func TestNewSecurityNotifierDisabled(t *testing.T) {
	if n := NewSecurityNotifier(DefaultConfig(), &fakeDispatcher{}, "", nil); n != nil {
		t.Fatal("notifier without channels")
	}
}

func TestSecurityNotifierLockout(t *testing.T) {
	ch1, ch2 := uuid.New(), uuid.New()
	until := time.Date(2026, 12, 7, 13, 30, 0, 0, time.UTC)
	tests := []struct {
		name      string
		templates Templates
		ev        auth.LockoutEvent
		wantTitle string
		wantBody  []string
	}{
		{name: "password, default template",
			ev:        auth.LockoutEvent{Username: "alice", IP: "203.0.113.5", Stage: auth.LockoutStagePassword, FailedLogins: 5, LockedUntil: until},
			wantTitle: "[Sicherheit] Konto „alice“ gesperrt",
			wantBody:  []string{"nach 5 fehlgeschlagenen", "von 203.0.113.5 (Passwort)", "Gesperrt bis: 07.12.2026 14:30:00 CET", "https://deck.example"}},
		{name: "second factor without ip",
			ev:        auth.LockoutEvent{Username: "bob", Stage: auth.LockoutStageTOTP, FailedLogins: 7, LockedUntil: until},
			wantTitle: "[Sicherheit] Konto „bob“ gesperrt",
			wantBody:  []string{"von unbekannt (zweiter Faktor)"}},
		{name: "custom template",
			templates: Templates{SecurityTitle: `LOCK {{index .Details "username"}}`, SecurityBody: `{{.Rule}}: {{index .Details "ip"}}`},
			ev:        auth.LockoutEvent{Username: "carol", IP: "198.51.100.1", Stage: auth.LockoutStagePassword, LockedUntil: until},
			wantTitle: "LOCK carol", wantBody: []string{"Kontosperre: 198.51.100.1"}},
		{name: "control characters in the username are removed",
			ev:        auth.LockoutEvent{Username: "ev\x1bil", IP: "203.0.113.5", Stage: auth.LockoutStagePassword, LockedUntil: until},
			wantTitle: "[Sicherheit] Konto „evil“ gesperrt"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.TimeZone = "Europe/Berlin"
			cfg.Templates = tt.templates
			cfg.SecurityNotifications.Channels = []uuid.UUID{ch1, ch2}
			if err := cfg.Validate(); err != nil {
				t.Fatal(err)
			}
			d := &fakeDispatcher{}
			n := NewSecurityNotifier(cfg, d, "https://deck.example", nil)
			n.NotifyLockout(tt.ev)
			if len(d.notes) != 1 {
				t.Fatalf("%d notifications", len(d.notes))
			}
			note := d.last()
			if len(note.ChannelIDs) != 2 || note.ChannelIDs[0] != ch1 || note.ChannelIDs[1] != ch2 || note.AlertID != uuid.Nil {
				t.Fatalf("notification = %+v", note)
			}
			tmpl, err := cfg.Templates.compile()
			if err != nil {
				t.Fatal(err)
			}
			msg, err := tmpl.render(note.Data)
			if err != nil {
				t.Fatal(err)
			}
			if msg.Kind != MsgSecurity || msg.Severity != SeverityCritical || msg.Title != tt.wantTitle {
				t.Fatalf("message = %+v", msg)
			}
			for _, w := range tt.wantBody {
				if !strings.Contains(msg.Body, w) {
					t.Errorf("body misses %q:\n%s", w, msg.Body)
				}
			}
		})
	}
}
