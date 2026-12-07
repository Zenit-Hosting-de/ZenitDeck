package containers

import (
	"errors"
	"fmt"
	"path"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
)

// Config is the "containers" section of the panel configuration (JSON).
// Missing fields get the defaults of DefaultConfig (merge with ApplyDefaults).
type Config struct {
	// Enabled switches the container API on.
	Enabled bool `json:"enabled"`
	// ActionTimeout bounds a single agent action (list, inspect, start ...).
	ActionTimeout jobs.Duration `json:"action_timeout"`
	// PullTimeout bounds an image pull.
	PullTimeout jobs.Duration `json:"pull_timeout"`
	// ComposeTimeout bounds "compose up"/"compose down" on one server (also
	// the timeout of the containers.compose_deploy job kind).
	ComposeTimeout jobs.Duration `json:"compose_timeout"`
	// MaxComposeBytes is the maximum size of a compose file (<= 262144, the
	// database limit).
	MaxComposeBytes int `json:"max_compose_bytes"`
	// MaxEnvVars / MaxEnvValueBytes limit the environment of a stack.
	MaxEnvVars       int `json:"max_env_vars"`
	MaxEnvValueBytes int `json:"max_env_value_bytes"`
	// MaxTargetServers limits the target servers of a stack and a deploy.
	MaxTargetServers int `json:"max_target_servers"`
	// SensitiveHostPaths are host paths whose bind mount (the path itself or
	// a parent/child of it) makes a stack privileged.
	SensitiveHostPaths []string `json:"sensitive_host_paths"`
	// StopTimeoutMax is the largest accepted stop/restart timeout (seconds).
	StopTimeoutMax uint32 `json:"stop_timeout_max"`

	ImageUpdateCheck ImageUpdateCheckConfig `json:"image_update_check"`
	Streams          StreamsConfig          `json:"streams"`
}

// ImageUpdateCheckConfig configures the containers.image_update_check job.
type ImageUpdateCheckConfig struct {
	// Enabled: when false StartImageUpdateCheck is rejected.
	Enabled bool `json:"enabled"`
	// MaxImagesPerServer bounds the registry lookups per server and run.
	MaxImagesPerServer int `json:"max_images_per_server"`
	// Timeout bounds one job run.
	Timeout jobs.Duration `json:"timeout"`
}

// StreamsConfig configures the logs and exec WebSocket endpoints.
type StreamsConfig struct {
	// TicketTTL is the validity of a stream ticket.
	TicketTTL jobs.Duration `json:"ticket_ttl"`
	// MaxTickets / MaxTicketsPerUser bound outstanding tickets.
	MaxTickets        int `json:"max_tickets"`
	MaxTicketsPerUser int `json:"max_tickets_per_user"`
	// LogTailDefault / LogTailMax: lines sent before following.
	LogTailDefault uint32 `json:"log_tail_default"`
	LogTailMax     uint32 `json:"log_tail_max"`
	// ExecMinRole is the minimum role for exec ("operator" or "admin").
	ExecMinRole string `json:"exec_min_role"`
	// ExecRequireFreshMFA requires a fresh second factor for exec.
	ExecRequireFreshMFA bool `json:"exec_require_fresh_mfa"`
	// IdleTimeout / MaxDuration end a stream.
	IdleTimeout jobs.Duration `json:"idle_timeout"`
	MaxDuration jobs.Duration `json:"max_duration"`
	// MaxMessageBytes is the read limit of client WebSocket messages.
	MaxMessageBytes int `json:"max_message_bytes"`
}

// DefaultSensitiveHostPaths are the default Config.SensitiveHostPaths.
var DefaultSensitiveHostPaths = []string{
	"/", "/etc", "/root", "/home", "/boot", "/proc", "/sys", "/dev",
	"/var/run/docker.sock", "/run/docker.sock", "/run/podman", "/var/run/podman",
	"/run/containerd", "/var/lib/docker", "/var/lib/containers", "/etc/zenitdeck", "/var/lib/zenitdeck",
}

// DefaultConfig returns the defaults.
func DefaultConfig() Config {
	return Config{
		Enabled:            true,
		ActionTimeout:      jobs.Duration{Duration: time.Minute},
		PullTimeout:        jobs.Duration{Duration: 15 * time.Minute},
		ComposeTimeout:     jobs.Duration{Duration: 20 * time.Minute},
		MaxComposeBytes:    256 * 1024,
		MaxEnvVars:         200,
		MaxEnvValueBytes:   4096,
		MaxTargetServers:   100,
		SensitiveHostPaths: append([]string(nil), DefaultSensitiveHostPaths...),
		StopTimeoutMax:     600,
		ImageUpdateCheck: ImageUpdateCheckConfig{
			Enabled:            true,
			MaxImagesPerServer: 100,
			Timeout:            jobs.Duration{Duration: 30 * time.Minute},
		},
		Streams: StreamsConfig{
			TicketTTL:           jobs.Duration{Duration: 30 * time.Second},
			MaxTickets:          1000,
			MaxTicketsPerUser:   10,
			LogTailDefault:      200,
			LogTailMax:          5000,
			ExecMinRole:         "admin",
			ExecRequireFreshMFA: true,
			IdleTimeout:         jobs.Duration{Duration: 30 * time.Minute},
			MaxDuration:         jobs.Duration{Duration: 8 * time.Hour},
			MaxMessageBytes:     64 * 1024,
		},
	}
}

// ApplyDefaults fills zero values with the defaults.
func (c *Config) ApplyDefaults() {
	d := DefaultConfig()
	setDur(&c.ActionTimeout, d.ActionTimeout)
	setDur(&c.PullTimeout, d.PullTimeout)
	setDur(&c.ComposeTimeout, d.ComposeTimeout)
	setInt(&c.MaxComposeBytes, d.MaxComposeBytes)
	setInt(&c.MaxEnvVars, d.MaxEnvVars)
	setInt(&c.MaxEnvValueBytes, d.MaxEnvValueBytes)
	setInt(&c.MaxTargetServers, d.MaxTargetServers)
	if c.SensitiveHostPaths == nil {
		c.SensitiveHostPaths = d.SensitiveHostPaths
	}
	if c.StopTimeoutMax == 0 {
		c.StopTimeoutMax = d.StopTimeoutMax
	}
	setInt(&c.ImageUpdateCheck.MaxImagesPerServer, d.ImageUpdateCheck.MaxImagesPerServer)
	setDur(&c.ImageUpdateCheck.Timeout, d.ImageUpdateCheck.Timeout)
	s, ds := &c.Streams, d.Streams
	setDur(&s.TicketTTL, ds.TicketTTL)
	setInt(&s.MaxTickets, ds.MaxTickets)
	setInt(&s.MaxTicketsPerUser, ds.MaxTicketsPerUser)
	if s.LogTailDefault == 0 {
		s.LogTailDefault = ds.LogTailDefault
	}
	if s.LogTailMax == 0 {
		s.LogTailMax = ds.LogTailMax
	}
	if s.ExecMinRole == "" {
		s.ExecMinRole = ds.ExecMinRole
	}
	setDur(&s.IdleTimeout, ds.IdleTimeout)
	setDur(&s.MaxDuration, ds.MaxDuration)
	setInt(&s.MaxMessageBytes, ds.MaxMessageBytes)
}

func setDur(d *jobs.Duration, def jobs.Duration) {
	if d.Duration == 0 {
		*d = def
	}
}

func setInt(v *int, def int) {
	if *v == 0 {
		*v = def
	}
}

// Validate checks the configuration (after ApplyDefaults).
func (c Config) Validate() error {
	var errs []error
	pos := func(name string, d jobs.Duration, maxD time.Duration) {
		if d.Duration <= 0 || d.Duration > maxD {
			errs = append(errs, fmt.Errorf("containers.%s must be between 0 and %s", name, maxD))
		}
	}
	pos("action_timeout", c.ActionTimeout, 10*time.Minute)
	pos("pull_timeout", c.PullTimeout, 2*time.Hour)
	pos("compose_timeout", c.ComposeTimeout, 2*time.Hour)
	pos("image_update_check.timeout", c.ImageUpdateCheck.Timeout, 6*time.Hour)
	pos("streams.ticket_ttl", c.Streams.TicketTTL, 5*time.Minute)
	pos("streams.idle_timeout", c.Streams.IdleTimeout, 24*time.Hour)
	pos("streams.max_duration", c.Streams.MaxDuration, 48*time.Hour)
	rng := func(name string, v, lo, hi int) {
		if v < lo || v > hi {
			errs = append(errs, fmt.Errorf("containers.%s must be between %d and %d", name, lo, hi))
		}
	}
	rng("max_compose_bytes", c.MaxComposeBytes, 1024, 262144)
	rng("max_env_vars", c.MaxEnvVars, 1, 1000)
	rng("max_env_value_bytes", c.MaxEnvValueBytes, 64, 4096) // agent limit
	rng("max_target_servers", c.MaxTargetServers, 1, 1000)
	rng("stop_timeout_max", int(c.StopTimeoutMax), 1, 3600)
	rng("image_update_check.max_images_per_server", c.ImageUpdateCheck.MaxImagesPerServer, 1, 1000)
	rng("streams.max_tickets", c.Streams.MaxTickets, 1, 100000)
	rng("streams.max_tickets_per_user", c.Streams.MaxTicketsPerUser, 1, 1000)
	rng("streams.log_tail_max", int(c.Streams.LogTailMax), 1, 100000)
	rng("streams.log_tail_default", int(c.Streams.LogTailDefault), 1, int(c.Streams.LogTailMax))
	rng("streams.max_message_bytes", c.Streams.MaxMessageBytes, 1024, 1<<20)
	if _, err := c.ExecMinRole(); err != nil {
		errs = append(errs, err)
	}
	for _, p := range c.SensitiveHostPaths {
		if p == "" || p[0] != '/' || path.Clean(p) != p {
			errs = append(errs, fmt.Errorf("containers.sensitive_host_paths: %q must be a clean absolute path", p))
		}
	}
	return errors.Join(errs...)
}

// ExecMinRole returns streams.exec_min_role as auth.Role (operator or admin).
func (c Config) ExecMinRole() (auth.Role, error) {
	switch c.Streams.ExecMinRole {
	case "operator":
		return auth.RoleOperator, nil
	case "admin":
		return auth.RoleAdmin, nil
	}
	return auth.RoleNone, fmt.Errorf("containers.streams.exec_min_role must be \"operator\" or \"admin\", got %q", c.Streams.ExecMinRole)
}
