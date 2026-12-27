package selfupdate

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
)

// Defaults and limits of the self_update section of agent.json.
const (
	DefaultUnit                   = "zenitdeck-agent.service"
	DefaultConfirmTimeoutSeconds  = 300
	MinConfirmTimeoutSeconds      = 60
	MaxConfirmTimeoutSeconds      = 3600
	DefaultDownloadTimeoutSeconds = 600
	DefaultMaxBinaryBytes         = 128 << 20
	MaxMaxBinaryBytes             = 1 << 30
)

var unitRe = regexp.MustCompile(`^[A-Za-z0-9:_.@-]{1,200}\.service$`)

func validUnit(unit string) bool {
	return unitRe.MatchString(unit) && !strings.Contains(unit, "..") && !strings.HasPrefix(unit, "-")
}

// Config is the self_update section of agent.json. The capability itself is
// switched with policy.self_update; this section only tunes it.
type Config struct {
	// BinaryPath is the agent binary that is replaced. Empty uses the path of
	// the running executable (symlinks resolved).
	BinaryPath string `json:"binary_path"`
	// Unit is the systemd unit of the agent; the rollback restarts it.
	Unit string `json:"unit"`
	// ConfirmTimeoutSeconds is how long a new binary has to reconnect to the
	// panel before the rollback timer restores the previous binary. An
	// action may ask for another value within 60..3600.
	ConfirmTimeoutSeconds int `json:"confirm_timeout_seconds"`
	// DownloadTimeoutSeconds bounds the download of binary and signature.
	DownloadTimeoutSeconds int `json:"download_timeout_seconds"`
	// MaxBinaryBytes bounds the size of a downloaded binary.
	MaxBinaryBytes int64 `json:"max_binary_bytes"`
	// AllowDowngrade permits installing an older version than the running
	// one when the (signed) action asks for it. Off by default: a panel
	// must not be able to push a known-vulnerable old release, even a
	// signed one (SECURITY.md 4.10).
	AllowDowngrade bool `json:"allow_downgrade"`
}

// DefaultConfig returns the defaults.
func DefaultConfig() Config {
	return Config{
		Unit:                   DefaultUnit,
		ConfirmTimeoutSeconds:  DefaultConfirmTimeoutSeconds,
		DownloadTimeoutSeconds: DefaultDownloadTimeoutSeconds,
		MaxBinaryBytes:         DefaultMaxBinaryBytes,
	}
}

// WithDefaults fills zero values with the defaults.
func (c Config) WithDefaults() Config {
	d := DefaultConfig()
	if c.Unit == "" {
		c.Unit = d.Unit
	}
	if c.ConfirmTimeoutSeconds == 0 {
		c.ConfirmTimeoutSeconds = d.ConfirmTimeoutSeconds
	}
	if c.DownloadTimeoutSeconds == 0 {
		c.DownloadTimeoutSeconds = d.DownloadTimeoutSeconds
	}
	if c.MaxBinaryBytes == 0 {
		c.MaxBinaryBytes = d.MaxBinaryBytes
	}
	return c
}

// Validate checks the section (after WithDefaults). Errors carry the
// "self_update." prefix.
func (c Config) Validate() error {
	var errs []error
	if c.BinaryPath != "" && (!filepath.IsAbs(c.BinaryPath) || filepath.Clean(c.BinaryPath) != c.BinaryPath ||
		strings.ContainsAny(c.BinaryPath, "\n\x00")) {
		errs = append(errs, fmt.Errorf("self_update.binary_path: %q must be an absolute, clean path", c.BinaryPath))
	}
	if !validUnit(c.Unit) {
		errs = append(errs, fmt.Errorf("self_update.unit: %q is not a valid service unit name", c.Unit))
	}
	if c.ConfirmTimeoutSeconds < MinConfirmTimeoutSeconds || c.ConfirmTimeoutSeconds > MaxConfirmTimeoutSeconds {
		errs = append(errs, fmt.Errorf("self_update.confirm_timeout_seconds: must be between %d and %d",
			MinConfirmTimeoutSeconds, MaxConfirmTimeoutSeconds))
	}
	if c.DownloadTimeoutSeconds < 10 || c.DownloadTimeoutSeconds > 3600 {
		errs = append(errs, errors.New("self_update.download_timeout_seconds: must be between 10 and 3600"))
	}
	if c.MaxBinaryBytes < 1<<20 || c.MaxBinaryBytes > MaxMaxBinaryBytes {
		errs = append(errs, fmt.Errorf("self_update.max_binary_bytes: must be between %d and %d", 1<<20, MaxMaxBinaryBytes))
	}
	return errors.Join(errs...)
}
