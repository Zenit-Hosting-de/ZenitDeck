package alerts

import (
	"log/slog"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
)

// SecurityNotifier sends security events to the channels of
// alerts.security_notifications (SECURITY.md 4.8). It implements
// auth.LockoutNotifier; delivery goes through the Notifier queue (rate
// limits, retries, metrics) and never blocks the login.
type SecurityNotifier struct {
	channels  []uuid.UUID
	notify    Dispatcher
	loc       *time.Location
	publicURL string
	log       *slog.Logger
}

var _ auth.LockoutNotifier = (*SecurityNotifier)(nil)

// NewSecurityNotifier returns the notifier, or nil when no channel is
// configured (the caller then sets no lockout notifier).
func NewSecurityNotifier(cfg Config, notify Dispatcher, publicURL string, log *slog.Logger) *SecurityNotifier {
	if len(cfg.SecurityNotifications.Channels) == 0 || notify == nil {
		return nil
	}
	return &SecurityNotifier{
		channels: slices.Clone(cfg.SecurityNotifications.Channels), notify: notify, loc: cfg.location(),
		publicURL: publicURL, log: log,
	}
}

var stageText = map[string]string{
	auth.LockoutStagePassword: "Passwort",
	auth.LockoutStageTOTP:     "zweiter Faktor",
}

// NotifyLockout implements auth.LockoutNotifier.
func (s *SecurityNotifier) NotifyLockout(ev auth.LockoutEvent) {
	stage := stageText[ev.Stage]
	if stage == "" {
		stage = ev.Stage
	}
	ip := ev.IP
	if ip == "" {
		ip = "unbekannt"
	}
	now := time.Now()
	data := TemplateData{
		Status: MsgSecurity, StatusText: "Sicherheit", Rule: "Kontosperre", Severity: SeverityCritical,
		SeverityText: severityText[SeverityCritical], StartedAt: formatTime(now, s.loc), Link: s.publicURL,
		Details: map[string]string{
			"username": ev.Username, "ip": ip, "stage": stage, "failed_logins": strconv.Itoa(ev.FailedLogins),
			"locked_until": formatTime(ev.LockedUntil, s.loc),
		},
	}
	if s.log != nil {
		s.log.Warn("account locked: notifying admins", "user", ev.Username, "ip", ev.IP, "stage", ev.Stage,
			"locked_until", ev.LockedUntil, "channels", len(s.channels))
	}
	s.notify.Dispatch(Notification{ChannelIDs: slices.Clone(s.channels), Data: data})
}
