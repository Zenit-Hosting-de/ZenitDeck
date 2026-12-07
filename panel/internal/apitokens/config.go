package apitokens

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Duration is a JSON duration string like "15m" (same format as
// Duration; kept local so this package does not depend on the panel
// configuration package).
type Duration struct{ time.Duration }

// MarshalJSON implements json.Marshaler.
func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(d.String()) }

// UnmarshalJSON implements json.Unmarshaler.
func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("duration must be a string like \"15m\": %w", err)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	d.Duration = v
	return nil
}

// Config is the "api_tokens" section of the panel configuration (JSON).
//
//	"api_tokens": {
//	  "default_ttl": "720h",
//	  "max_ttl": "8760h",
//	  "dangerous_max_ttl": "24h",
//	  "touch_interval": "1m",
//	  "rate_limit": {"every": "100ms", "burst": 100, "max_keys": 10000},
//	  "failed_auth_rate_limit": {"every": "6s", "burst": 20, "max_keys": 100000},
//	  "retention": "720h",
//	  "cleanup_interval": "1h"
//	}
type Config struct {
	// DefaultTTL applies when CreateToken has no expires_at.
	DefaultTTL Duration `json:"default_ttl"`
	// MaxTTL bounds the lifetime of a token (SECURITY.md 4.5: expiry is mandatory).
	MaxTTL Duration `json:"max_ttl"`
	// DangerousMaxTTL bounds the lifetime of tokens with the dangerous flag.
	DangerousMaxTTL Duration `json:"dangerous_max_ttl"`
	// TouchInterval: last_used_at/ip are written at most this often per token
	// (always when the client IP changes).
	TouchInterval Duration `json:"touch_interval"`
	// RateLimit is a token bucket per token.
	RateLimit RateLimit `json:"rate_limit"`
	// FailedAuthRateLimit is a token bucket per client IP (IPv6 per /64)
	// consumed by failed token authentications only. While it is
	// exhausted, token requests from that address are rejected with
	// ResourceExhausted before the database lookup (SECURITY.md 4.8).
	FailedAuthRateLimit RateLimit `json:"failed_auth_rate_limit"`
	// Retention: revoked and expired tokens are deleted after this time.
	Retention Duration `json:"retention"`
	// CleanupInterval of the background cleanup (RunCleanup).
	CleanupInterval Duration `json:"cleanup_interval"`
}

// RateLimit configures a token bucket limiter.
type RateLimit struct {
	// Every: one request per this interval on average.
	Every Duration `json:"every"`
	// Burst requests are allowed at once.
	Burst int `json:"burst"`
	// MaxKeys bounds the tracked keys (LRU).
	MaxKeys int `json:"max_keys"`
}

// Defaults returns the default configuration.
func Defaults() Config {
	return Config{
		DefaultTTL:      Duration{Duration: 30 * 24 * time.Hour},
		MaxTTL:          Duration{Duration: 365 * 24 * time.Hour},
		DangerousMaxTTL: Duration{Duration: 24 * time.Hour},
		TouchInterval:   Duration{Duration: time.Minute},
		RateLimit: RateLimit{
			Every:   Duration{Duration: 100 * time.Millisecond},
			Burst:   100,
			MaxKeys: 10000,
		},
		FailedAuthRateLimit: RateLimit{
			Every:   Duration{Duration: 6 * time.Second},
			Burst:   20,
			MaxKeys: 100000,
		},
		Retention:       Duration{Duration: 30 * 24 * time.Hour},
		CleanupInterval: Duration{Duration: time.Hour},
	}
}

// WithDefaults fills zero values with the defaults.
func (c Config) WithDefaults() Config {
	d := Defaults()
	set := func(v *Duration, def Duration) {
		if v.Duration == 0 {
			*v = def
		}
	}
	set(&c.DefaultTTL, d.DefaultTTL)
	set(&c.MaxTTL, d.MaxTTL)
	set(&c.DangerousMaxTTL, d.DangerousMaxTTL)
	set(&c.TouchInterval, d.TouchInterval)
	set(&c.RateLimit.Every, d.RateLimit.Every)
	set(&c.Retention, d.Retention)
	set(&c.CleanupInterval, d.CleanupInterval)
	if c.RateLimit.Burst == 0 {
		c.RateLimit.Burst = d.RateLimit.Burst
	}
	if c.RateLimit.MaxKeys == 0 {
		c.RateLimit.MaxKeys = d.RateLimit.MaxKeys
	}
	set(&c.FailedAuthRateLimit.Every, d.FailedAuthRateLimit.Every)
	if c.FailedAuthRateLimit.Burst == 0 {
		c.FailedAuthRateLimit.Burst = d.FailedAuthRateLimit.Burst
	}
	if c.FailedAuthRateLimit.MaxKeys == 0 {
		c.FailedAuthRateLimit.MaxKeys = d.FailedAuthRateLimit.MaxKeys
	}
	return c
}

// Validate checks a configuration after WithDefaults.
func (c Config) Validate() error {
	var errs []error
	pos := func(name string, d time.Duration) {
		if d <= 0 {
			errs = append(errs, fmt.Errorf("api_tokens.%s must be positive", name))
		}
	}
	pos("default_ttl", c.DefaultTTL.Duration)
	pos("max_ttl", c.MaxTTL.Duration)
	pos("dangerous_max_ttl", c.DangerousMaxTTL.Duration)
	pos("touch_interval", c.TouchInterval.Duration)
	pos("rate_limit.every", c.RateLimit.Every.Duration)
	pos("failed_auth_rate_limit.every", c.FailedAuthRateLimit.Every.Duration)
	pos("retention", c.Retention.Duration)
	pos("cleanup_interval", c.CleanupInterval.Duration)
	if c.DefaultTTL.Duration > c.MaxTTL.Duration {
		errs = append(errs, errors.New("api_tokens.default_ttl must not exceed max_ttl"))
	}
	if c.DangerousMaxTTL.Duration > c.MaxTTL.Duration {
		errs = append(errs, errors.New("api_tokens.dangerous_max_ttl must not exceed max_ttl"))
	}
	if c.MaxTTL.Duration > 5*365*24*time.Hour {
		errs = append(errs, errors.New("api_tokens.max_ttl must be at most 5 years"))
	}
	if c.RateLimit.Burst < 1 || c.RateLimit.Burst > 100000 {
		errs = append(errs, errors.New("api_tokens.rate_limit.burst must be 1..100000"))
	}
	if c.RateLimit.MaxKeys < 1 || c.RateLimit.MaxKeys > 10000000 {
		errs = append(errs, errors.New("api_tokens.rate_limit.max_keys must be 1..10000000"))
	}
	if c.FailedAuthRateLimit.Burst < 1 || c.FailedAuthRateLimit.Burst > 100000 {
		errs = append(errs, errors.New("api_tokens.failed_auth_rate_limit.burst must be 1..100000"))
	}
	if c.FailedAuthRateLimit.MaxKeys < 1 || c.FailedAuthRateLimit.MaxKeys > 10000000 {
		errs = append(errs, errors.New("api_tokens.failed_auth_rate_limit.max_keys must be 1..10000000"))
	}
	return errors.Join(errs...)
}
