package streams

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Config configures the data-stream broker. It is meant to be embedded into the
// panel configuration as "streams": {...}.
type Config struct {
	// OpenTimeout is how long Open waits for the agent to open the stream and
	// send StreamHello. It also bounds how long a newly opened agent stream may
	// take to send its first frame.
	OpenTimeout Duration `json:"open_timeout"`
	// IdleTimeout closes a stream without frames in either direction for this
	// long. Zero disables the idle check.
	IdleTimeout Duration `json:"idle_timeout"`
	// MaxDuration closes streams that have been open for this long
	// (SECURITY.md 4.8). Zero disables the limit.
	MaxDuration Duration `json:"max_duration"`
	// MaxFrameBytes is the largest frame (serialized size) accepted in either
	// direction. Larger frames from the agent end the stream.
	MaxFrameBytes int `json:"max_frame_bytes"`
	// MaxPerAgent bounds the concurrent (pending and open) streams per agent.
	MaxPerAgent int `json:"max_per_agent"`
	// MaxPerUser bounds the concurrent streams opened on behalf of one user.
	MaxPerUser int `json:"max_per_user"`
	// RecvBuffer is the number of agent frames buffered per stream before the
	// agent is back-pressured (gRPC flow control).
	RecvBuffer int `json:"recv_buffer"`
}

// DefaultConfig returns the defaults.
func DefaultConfig() Config {
	return Config{
		OpenTimeout:   Duration{15 * time.Second},
		IdleTimeout:   Duration{30 * time.Minute},
		MaxDuration:   Duration{12 * time.Hour},
		MaxFrameBytes: 1 << 20,
		MaxPerAgent:   32,
		MaxPerUser:    16,
		RecvBuffer:    64,
	}
}

// Validate checks the configuration.
func (c Config) Validate() error {
	var errs []error
	if c.OpenTimeout.Duration < time.Second || c.OpenTimeout.Duration > 5*time.Minute {
		errs = append(errs, errors.New("streams.open_timeout must be between 1s and 5m"))
	}
	if c.IdleTimeout.Duration < 0 {
		errs = append(errs, errors.New("streams.idle_timeout must not be negative"))
	}
	if c.MaxDuration.Duration < 0 {
		errs = append(errs, errors.New("streams.max_duration must not be negative"))
	}
	// The agent gateway's gRPC server accepts at most 8 MiB per message.
	if c.MaxFrameBytes < 4<<10 || c.MaxFrameBytes > 8<<20 {
		errs = append(errs, errors.New("streams.max_frame_bytes must be between 4096 and 8388608"))
	}
	if c.MaxPerAgent < 1 || c.MaxPerAgent > 10000 {
		errs = append(errs, errors.New("streams.max_per_agent must be between 1 and 10000"))
	}
	if c.MaxPerUser < 1 || c.MaxPerUser > 10000 {
		errs = append(errs, errors.New("streams.max_per_user must be between 1 and 10000"))
	}
	if c.RecvBuffer < 1 || c.RecvBuffer > 4096 {
		errs = append(errs, errors.New("streams.recv_buffer must be between 1 and 4096"))
	}
	return errors.Join(errs...)
}

// Duration is a time.Duration encoded as a Go duration string in JSON ("15s").
// The package defines its own type so that the panel configuration package can
// embed Config without an import cycle.
type Duration struct{ time.Duration }

// MarshalJSON implements json.Marshaler.
func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(d.String()) }

// UnmarshalJSON implements json.Unmarshaler.
func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("duration must be a string like \"15s\": %w", err)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	d.Duration = v
	return nil
}
