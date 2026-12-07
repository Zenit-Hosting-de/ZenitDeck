package terminal

import (
	"errors"
	"fmt"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/streams"
)

// Duration is the JSON duration type shared with the streams configuration
// ("30s", "8h").
type Duration = streams.Duration

// Config configures the web terminal. It is meant to be embedded into the
// panel configuration as "terminal": {...}.
type Config struct {
	// Enabled switches the web terminal on. When false, CreateTerminalTicket
	// fails and the WebSocket endpoint rejects every request.
	Enabled bool `json:"enabled"`
	// MinRole is the minimum role allowed to open a terminal: "admin"
	// (default) or "operator" (SECURITY.md 4.3).
	MinRole string `json:"min_role"`
	// TicketTTL is the validity of a WebSocket ticket (at most 60s).
	TicketTTL Duration `json:"ticket_ttl"`
	// MaxTickets bounds the number of outstanding tickets (all users) and
	// MaxTicketsPerUser the number per user.
	MaxTickets        int `json:"max_tickets"`
	MaxTicketsPerUser int `json:"max_tickets_per_user"`
	// IdleTimeout closes a session without input or output for this long.
	// Zero disables the idle check.
	IdleTimeout Duration `json:"idle_timeout"`
	// MaxDuration closes sessions that have been open for this long.
	MaxDuration Duration `json:"max_duration"`
	// PingInterval is the WebSocket keepalive interval; a client that does
	// not answer a ping within the interval is disconnected. Zero disables it.
	PingInterval Duration `json:"ping_interval"`
	// MaxMessageBytes is the largest WebSocket message accepted from the
	// browser (input or control).
	MaxMessageBytes int `json:"max_message_bytes"`
	// MaxRecordingBytes caps the uncompressed asciicast size per session.
	// Beyond it, output still flows but is no longer recorded (the recording
	// notes the truncation); what happens to input is OnRecordingLimit.
	MaxRecordingBytes int64 `json:"max_recording_bytes"`
	// OnRecordingLimit decides what happens once MaxRecordingBytes is
	// reached: "input_only" (default) keeps recording input and resize
	// events up to MaxRecordingInputBytes more and ends the session when that
	// reserve is used up too; "end_session" ends the session at once. Input
	// is never forwarded to the server without being recorded.
	OnRecordingLimit string `json:"on_recording_limit"`
	// MaxRecordingInputBytes is the reserve for input and resize events
	// after MaxRecordingBytes (on_recording_limit "input_only").
	MaxRecordingInputBytes int64 `json:"max_recording_input_bytes"`
	// RecordingRetention is how long ended sessions and their recordings are
	// kept (SECURITY.md 4.3); zero keeps them forever. CleanupInterval is how
	// often expired recordings are deleted, CleanupBatchSize bounds the
	// sessions deleted per statement.
	RecordingRetention Duration `json:"recording_retention"`
	CleanupInterval    Duration `json:"cleanup_interval"`
	CleanupBatchSize   int      `json:"cleanup_batch_size"`
	// RecordingChunkBytes is the uncompressed size after which a recording
	// chunk is compressed, encrypted and stored.
	RecordingChunkBytes int `json:"recording_chunk_bytes"`
	// RecordingFlushInterval stores a partial chunk at least this often, so
	// that a crash loses at most this much of a recording.
	RecordingFlushInterval Duration `json:"recording_flush_interval"`
	// RecordingFreshMFA requires a fresh second factor for GetRecording.
	RecordingFreshMFA bool `json:"recording_fresh_mfa"`
	// Term is the TERM value requested from the agent and stored in the
	// recording header.
	Term string `json:"term"`
}

// Values of Config.OnRecordingLimit.
const (
	RecordingLimitInputOnly  = "input_only"
	RecordingLimitEndSession = "end_session"
)

// recordingInputReserve returns the recorder's InputReserve.
func (c Config) recordingInputReserve() int64 {
	if c.OnRecordingLimit == RecordingLimitEndSession {
		return 0
	}
	return c.MaxRecordingInputBytes
}

// DefaultConfig returns the defaults.
func DefaultConfig() Config {
	return Config{
		Enabled:                true,
		MinRole:                "admin",
		TicketTTL:              Duration{Duration: 30 * time.Second},
		MaxTickets:             1024,
		MaxTicketsPerUser:      8,
		IdleTimeout:            Duration{Duration: 30 * time.Minute},
		MaxDuration:            Duration{Duration: 8 * time.Hour},
		PingInterval:           Duration{Duration: 30 * time.Second},
		MaxMessageBytes:        64 << 10,
		MaxRecordingBytes:      64 << 20,
		OnRecordingLimit:       RecordingLimitInputOnly,
		MaxRecordingInputBytes: 4 << 20,
		RecordingRetention:     Duration{Duration: 365 * 24 * time.Hour},
		CleanupInterval:        Duration{Duration: time.Hour},
		CleanupBatchSize:       100,
		RecordingChunkBytes:    256 << 10,
		RecordingFlushInterval: Duration{Duration: 10 * time.Second},
		RecordingFreshMFA:      true,
		Term:                   "xterm-256color",
	}
}

// Validate checks the configuration.
func (c Config) Validate() error {
	var errs []error
	if _, err := c.Role(); err != nil {
		errs = append(errs, err)
	}
	if c.TicketTTL.Duration < 5*time.Second || c.TicketTTL.Duration > 60*time.Second {
		errs = append(errs, errors.New("terminal.ticket_ttl must be between 5s and 60s"))
	}
	if c.MaxTickets < 1 || c.MaxTickets > 100000 {
		errs = append(errs, errors.New("terminal.max_tickets must be between 1 and 100000"))
	}
	if c.MaxTicketsPerUser < 1 || c.MaxTicketsPerUser > c.MaxTickets {
		errs = append(errs, errors.New("terminal.max_tickets_per_user must be between 1 and max_tickets"))
	}
	if c.IdleTimeout.Duration < 0 {
		errs = append(errs, errors.New("terminal.idle_timeout must not be negative"))
	}
	if c.MaxDuration.Duration < time.Minute || c.MaxDuration.Duration > 7*24*time.Hour {
		errs = append(errs, errors.New("terminal.max_duration must be between 1m and 168h"))
	}
	if c.PingInterval.Duration < 0 || (c.PingInterval.Duration > 0 && c.PingInterval.Duration < time.Second) {
		errs = append(errs, errors.New("terminal.ping_interval must be 0 or at least 1s"))
	}
	if c.MaxMessageBytes < 1<<10 || c.MaxMessageBytes > 1<<20 {
		errs = append(errs, errors.New("terminal.max_message_bytes must be between 1024 and 1048576"))
	}
	if c.MaxRecordingBytes < 1<<20 || c.MaxRecordingBytes > 4<<30 {
		errs = append(errs, errors.New("terminal.max_recording_bytes must be between 1 MiB and 4 GiB"))
	}
	if c.OnRecordingLimit != RecordingLimitInputOnly && c.OnRecordingLimit != RecordingLimitEndSession {
		errs = append(errs, fmt.Errorf("terminal.on_recording_limit must be %q or %q, got %q",
			RecordingLimitInputOnly, RecordingLimitEndSession, c.OnRecordingLimit))
	}
	if c.MaxRecordingInputBytes < 64<<10 || c.MaxRecordingInputBytes > 1<<30 {
		errs = append(errs, errors.New("terminal.max_recording_input_bytes must be between 64 KiB and 1 GiB"))
	}
	if c.RecordingRetention.Duration != 0 && c.RecordingRetention.Duration < 24*time.Hour {
		errs = append(errs, errors.New("terminal.recording_retention must be 0 (keep forever) or at least 24h"))
	}
	if c.CleanupInterval.Duration < time.Minute || c.CleanupInterval.Duration > 24*time.Hour {
		errs = append(errs, errors.New("terminal.cleanup_interval must be between 1m and 24h"))
	}
	if c.CleanupBatchSize < 1 || c.CleanupBatchSize > 10000 {
		errs = append(errs, errors.New("terminal.cleanup_batch_size must be between 1 and 10000"))
	}
	if c.RecordingChunkBytes < 4<<10 || c.RecordingChunkBytes > 8<<20 {
		errs = append(errs, errors.New("terminal.recording_chunk_bytes must be between 4096 and 8388608"))
	}
	if c.RecordingFlushInterval.Duration < time.Second || c.RecordingFlushInterval.Duration > 10*time.Minute {
		errs = append(errs, errors.New("terminal.recording_flush_interval must be between 1s and 10m"))
	}
	if !envValueRE.MatchString(c.Term) {
		errs = append(errs, fmt.Errorf("terminal.term %q is not a valid TERM value", c.Term))
	}
	return errors.Join(errs...)
}

// Role returns MinRole as auth.Role. Only "admin" and "operator" are allowed.
func (c Config) Role() (auth.Role, error) {
	switch c.MinRole {
	case "admin":
		return auth.RoleAdmin, nil
	case "operator":
		return auth.RoleOperator, nil
	}
	return auth.RoleNone, fmt.Errorf("terminal.min_role must be \"admin\" or \"operator\", got %q", c.MinRole)
}
