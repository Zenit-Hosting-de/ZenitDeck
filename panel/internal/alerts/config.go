package alerts

import (
	"crypto/x509"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	_ "time/tzdata" // the panel image (distroless) has no zoneinfo; time_zone must still load

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
)

// Duration is the JSON duration type shared with the job engine ("15m").
type Duration = jobs.Duration

// Config configures alerting. It is meant to be embedded into the panel
// configuration as "alerts": {...}; missing fields keep DefaultConfig values.
type Config struct {
	// Enabled starts the evaluator and the notifier. The API is served either way.
	Enabled bool `json:"enabled"`
	// EvaluationInterval is the period of the rule evaluation loop.
	EvaluationInterval Duration `json:"evaluation_interval"`
	// MetricLookback bounds the age of the newest 1 minute aggregate (and disk
	// sample) a metric rule is evaluated on. Servers without newer data are
	// "unknown": pending alerts are cleared, firing alerts keep their state.
	MetricLookback Duration `json:"metric_lookback"`
	// StartupGrace: after a panel start servers count as offline since at
	// most the start of the evaluator, so that agents can reconnect before
	// server_offline rules fire for the time the panel itself was down.
	StartupGrace Duration `json:"startup_grace"`
	// EventAutoResolve is the default auto_resolve_seconds of event rules
	// (unit_failed, agent_event).
	EventAutoResolve Duration `json:"event_auto_resolve"`
	// EventBuffer is the queue length for agent events; events beyond it are
	// dropped (and logged).
	EventBuffer int `json:"event_buffer"`
	// WatchBuffer is the number of alert changes queued per WatchAlerts
	// subscriber; a slower subscriber is told to reload.
	WatchBuffer int `json:"watch_buffer"`
	// ResolvedRetention: resolved alerts and ended silences older than this are deleted.
	ResolvedRetention Duration `json:"resolved_retention"`
	// CleanupInterval is how often the retention cleanup runs.
	CleanupInterval Duration `json:"cleanup_interval"`
	// TimeZone is used for times in notifications (IANA name).
	TimeZone string `json:"time_zone"`

	// Limits of the API.
	MaxRules           int      `json:"max_rules"`
	MaxChannels        int      `json:"max_channels"`
	MaxChannelsPerRule int      `json:"max_channels_per_rule"`
	MaxScopeServers    int      `json:"max_scope_servers"`
	MaxUnitPatterns    int      `json:"max_unit_patterns"`
	MaxRecipients      int      `json:"max_recipients"`
	MaxForDuration     Duration `json:"max_for_duration"`
	MinRepeatInterval  Duration `json:"min_repeat_interval"`
	MaxRepeatInterval  Duration `json:"max_repeat_interval"`
	MaxAutoResolve     Duration `json:"max_auto_resolve"`
	MaxSilenceDuration Duration `json:"max_silence_duration"`

	Notify   NotifyConfig   `json:"notify"`
	SMTP     SMTPConfig     `json:"smtp"`
	Discord  DiscordConfig  `json:"discord"`
	Telegram TelegramConfig `json:"telegram"`
	// Templates override the German default message templates (text/template).
	Templates Templates `json:"templates"`
	// SecurityNotifications sends security events (account lockouts) to
	// alert channels.
	SecurityNotifications SecurityNotificationsConfig `json:"security_notifications"`
	// KubernetesRules are the alert rules of the Kubernetes monitoring
	// (evaluated per cluster by K8sEvaluator). Validated by the caller
	// (K8sRulesConfig.Validate normalizes the rules in place).
	KubernetesRules K8sRulesConfig `json:"kubernetes_rules"`
	// ContainerRestartLoop detects container restart loops from the agents'
	// container events (RestartLoopSource).
	ContainerRestartLoop RestartLoopConfig `json:"container_restart_loop"`
}

// SecurityNotificationsConfig configures the admin notification of security
// events (SECURITY.md 4.8). It needs alerts.enabled (the notifier delivers).
type SecurityNotificationsConfig struct {
	// Channels are alert channel ids (alert_channels) that receive a message
	// when an account is locked after too many failed logins; empty turns
	// the notification off.
	Channels []uuid.UUID `json:"channels"`
}

// NotifyConfig configures delivery.
type NotifyConfig struct {
	// Workers deliver notifications concurrently.
	Workers int `json:"workers"`
	// QueueSize bounds queued deliveries; beyond it notifications are dropped (logged).
	QueueSize int `json:"queue_size"`
	// MaxAttempts per delivery (1 = no retry).
	MaxAttempts int `json:"max_attempts"`
	// BackoffBase / BackoffMax: exponential backoff between attempts.
	BackoffBase Duration `json:"backoff_base"`
	BackoffMax  Duration `json:"backoff_max"`
	// MaxRetryAfter caps a Retry-After requested by Discord/Telegram (429).
	MaxRetryAfter Duration `json:"max_retry_after"`
	// RatePerMinute and RateBurst limit messages per channel (token bucket).
	RatePerMinute int `json:"rate_per_minute"`
	RateBurst     int `json:"rate_burst"`
	// RateWait is how long a delivery waits for a rate limit token before it
	// counts as a failed attempt.
	RateWait Duration `json:"rate_wait"`
	// HTTPTimeout bounds one Discord/Telegram request.
	HTTPTimeout Duration `json:"http_timeout"`
	// TestTimeout bounds TestChannel.
	TestTimeout Duration `json:"test_timeout"`
	// ShutdownGrace is how long the workers keep delivering queued
	// notifications after the panel began to shut down (one attempt each, no
	// backoff). What is still queued then is counted as dropped and logged.
	// 0 drops the queue at once.
	ShutdownGrace Duration `json:"shutdown_grace"`
	// CAFile is a PEM bundle trusted in addition to the system roots for
	// SMTP TLS and the Discord/Telegram HTTPS requests (e.g. a mail relay or
	// a local Telegram Bot API server with an internal CA). Empty uses the
	// system roots only.
	CAFile string `json:"ca_file"`
}

// RootCAs returns the system roots plus the certificates of CAFile, or nil
// (system roots) when CAFile is empty.
func (n NotifyConfig) RootCAs() (*x509.CertPool, error) {
	if n.CAFile == "" {
		return nil, nil
	}
	pem, err := os.ReadFile(n.CAFile)
	if err != nil {
		return nil, fmt.Errorf("alerts.notify.ca_file: %w", err)
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("alerts.notify.ca_file %s: no PEM certificates found", n.CAFile)
	}
	return pool, nil
}

// SMTPConfig configures the mail sender (per channel settings are in the channel).
type SMTPConfig struct {
	DialTimeout Duration `json:"dial_timeout"`
	// Timeout bounds the whole SMTP conversation.
	Timeout Duration `json:"timeout"`
	// HeloName is sent in EHLO; empty = "localhost".
	HeloName string `json:"helo_name"`
}

// DiscordConfig restricts webhook URLs.
type DiscordConfig struct {
	// AllowedHosts are the hosts webhook URLs may point to.
	AllowedHosts []string `json:"allowed_hosts"`
}

// TelegramConfig configures the Bot API endpoint.
type TelegramConfig struct {
	// APIBaseURL of the Bot API (https only), e.g. for a local Bot API server.
	APIBaseURL string `json:"api_base_url"`
}

// DefaultConfig returns the defaults.
func DefaultConfig() Config {
	return Config{
		Enabled:            true,
		EvaluationInterval: Duration{Duration: 30 * time.Second},
		MetricLookback:     Duration{Duration: 3 * time.Minute},
		StartupGrace:       Duration{Duration: 2 * time.Minute},
		EventAutoResolve:   Duration{Duration: time.Hour},
		EventBuffer:        1024,
		WatchBuffer:        64,
		ResolvedRetention:  Duration{Duration: 90 * 24 * time.Hour},
		CleanupInterval:    Duration{Duration: time.Hour},
		TimeZone:           "Europe/Berlin",
		MaxRules:           500,
		MaxChannels:        100,
		MaxChannelsPerRule: 10,
		MaxScopeServers:    1000,
		MaxUnitPatterns:    20,
		MaxRecipients:      20,
		MaxForDuration:     Duration{Duration: 24 * time.Hour},
		MinRepeatInterval:  Duration{Duration: 5 * time.Minute},
		MaxRepeatInterval:  Duration{Duration: 30 * 24 * time.Hour},
		MaxAutoResolve:     Duration{Duration: 30 * 24 * time.Hour},
		MaxSilenceDuration: Duration{Duration: 90 * 24 * time.Hour},
		Notify: NotifyConfig{
			Workers:       4,
			QueueSize:     1000,
			MaxAttempts:   5,
			BackoffBase:   Duration{Duration: 2 * time.Second},
			BackoffMax:    Duration{Duration: 2 * time.Minute},
			MaxRetryAfter: Duration{Duration: 5 * time.Minute},
			RatePerMinute: 20,
			RateBurst:     5,
			RateWait:      Duration{Duration: time.Minute},
			HTTPTimeout:   Duration{Duration: 15 * time.Second},
			TestTimeout:   Duration{Duration: 30 * time.Second},
			ShutdownGrace: Duration{Duration: 10 * time.Second},
		},
		SMTP: SMTPConfig{
			DialTimeout: Duration{Duration: 10 * time.Second},
			Timeout:     Duration{Duration: 30 * time.Second},
			HeloName:    "",
		},
		Discord:         DiscordConfig{AllowedHosts: []string{"discord.com", "discordapp.com"}},
		Telegram:        TelegramConfig{APIBaseURL: "https://api.telegram.org"},
		Templates:       Templates{},
		KubernetesRules: DefaultK8sRulesConfig(),

		ContainerRestartLoop: DefaultRestartLoopConfig(),
	}
}

// Validate checks the configuration.
func (c Config) Validate() error {
	var errs []error
	atLeast := func(name string, d Duration, minimum time.Duration) {
		if d.Duration < minimum {
			errs = append(errs, fmt.Errorf("alerts.%s must be at least %s", name, minimum))
		}
	}
	positive := func(name string, v int) {
		if v < 1 {
			errs = append(errs, fmt.Errorf("alerts.%s must be positive", name))
		}
	}
	atLeast("evaluation_interval", c.EvaluationInterval, time.Second)
	atLeast("metric_lookback", c.MetricLookback, time.Minute)
	if c.StartupGrace.Duration < 0 {
		errs = append(errs, errors.New("alerts.startup_grace must not be negative"))
	}
	atLeast("event_auto_resolve", c.EventAutoResolve, time.Minute)
	atLeast("resolved_retention", c.ResolvedRetention, time.Hour)
	atLeast("cleanup_interval", c.CleanupInterval, time.Minute)
	positive("event_buffer", c.EventBuffer)
	positive("watch_buffer", c.WatchBuffer)
	positive("max_rules", c.MaxRules)
	positive("max_channels", c.MaxChannels)
	positive("max_channels_per_rule", c.MaxChannelsPerRule)
	positive("max_scope_servers", c.MaxScopeServers)
	positive("max_unit_patterns", c.MaxUnitPatterns)
	positive("max_recipients", c.MaxRecipients)
	atLeast("max_for_duration", c.MaxForDuration, time.Minute)
	atLeast("min_repeat_interval", c.MinRepeatInterval, time.Minute)
	if c.MaxRepeatInterval.Duration < c.MinRepeatInterval.Duration {
		errs = append(errs, errors.New("alerts.max_repeat_interval must be at least min_repeat_interval"))
	}
	if c.MaxAutoResolve.Duration < c.EventAutoResolve.Duration {
		errs = append(errs, errors.New("alerts.max_auto_resolve must be at least event_auto_resolve"))
	}
	atLeast("max_silence_duration", c.MaxSilenceDuration, time.Minute)
	if _, err := time.LoadLocation(c.TimeZone); err != nil || c.TimeZone == "" {
		errs = append(errs, fmt.Errorf("alerts.time_zone %q is not a valid IANA time zone", c.TimeZone))
	}

	n := c.Notify
	if n.CAFile != "" && (!filepath.IsAbs(n.CAFile) || filepath.Clean(n.CAFile) != n.CAFile) {
		errs = append(errs, fmt.Errorf("alerts.notify.ca_file %q must be an absolute, clean path", n.CAFile))
	}
	positive("notify.workers", n.Workers)
	positive("notify.queue_size", n.QueueSize)
	if n.MaxAttempts < 1 || n.MaxAttempts > 20 {
		errs = append(errs, errors.New("alerts.notify.max_attempts must be between 1 and 20"))
	}
	atLeast("notify.backoff_base", n.BackoffBase, 10*time.Millisecond)
	if n.BackoffMax.Duration < n.BackoffBase.Duration {
		errs = append(errs, errors.New("alerts.notify.backoff_max must be at least backoff_base"))
	}
	if n.MaxRetryAfter.Duration < 0 {
		errs = append(errs, errors.New("alerts.notify.max_retry_after must not be negative"))
	}
	positive("notify.rate_per_minute", n.RatePerMinute)
	positive("notify.rate_burst", n.RateBurst)
	if n.RateWait.Duration < 0 {
		errs = append(errs, errors.New("alerts.notify.rate_wait must not be negative"))
	}
	atLeast("notify.http_timeout", n.HTTPTimeout, 100*time.Millisecond)
	atLeast("notify.test_timeout", n.TestTimeout, 100*time.Millisecond)
	if n.ShutdownGrace.Duration < 0 || n.ShutdownGrace.Duration > 5*time.Minute {
		errs = append(errs, errors.New("alerts.notify.shutdown_grace must be between 0 and 5m"))
	}

	atLeast("smtp.dial_timeout", c.SMTP.DialTimeout, 100*time.Millisecond)
	atLeast("smtp.timeout", c.SMTP.Timeout, 100*time.Millisecond)
	if c.SMTP.HeloName != "" && !validHostname(c.SMTP.HeloName) {
		errs = append(errs, fmt.Errorf("alerts.smtp.helo_name %q is not a valid hostname", c.SMTP.HeloName))
	}

	if len(c.Discord.AllowedHosts) == 0 {
		errs = append(errs, errors.New("alerts.discord.allowed_hosts must not be empty"))
	}
	for _, h := range c.Discord.AllowedHosts {
		if !validHostname(h) && !validIP(h) {
			errs = append(errs, fmt.Errorf("alerts.discord.allowed_hosts: %q is not a hostname", h))
		}
	}
	if u, err := url.Parse(c.Telegram.APIBaseURL); err != nil || u.Scheme != "https" || u.Host == "" ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		errs = append(errs, fmt.Errorf("alerts.telegram.api_base_url %q must be an absolute https URL", c.Telegram.APIBaseURL))
	}
	seen := map[uuid.UUID]bool{}
	if len(c.SecurityNotifications.Channels) > c.MaxChannelsPerRule {
		errs = append(errs, fmt.Errorf("alerts.security_notifications.channels must not list more than max_channels_per_rule (%d) channels", c.MaxChannelsPerRule))
	}
	for _, id := range c.SecurityNotifications.Channels {
		switch {
		case id == uuid.Nil:
			errs = append(errs, errors.New("alerts.security_notifications.channels must not contain the nil uuid"))
		case seen[id]:
			errs = append(errs, fmt.Errorf("alerts.security_notifications.channels lists %s twice", id))
		}
		seen[id] = true
	}
	if _, err := c.Templates.compile(); err != nil {
		errs = append(errs, fmt.Errorf("alerts.templates: %w", err))
	}
	if err := c.ContainerRestartLoop.Validate(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// location returns the configured time zone (UTC if invalid; Validate rejects that).
func (c Config) location() *time.Location {
	loc, err := time.LoadLocation(c.TimeZone)
	if err != nil {
		return time.UTC
	}
	return loc
}

func (c Config) discordHostAllowed(host string) bool {
	host = strings.ToLower(host)
	for _, h := range c.Discord.AllowedHosts {
		if strings.ToLower(h) == host {
			return true
		}
	}
	return false
}
