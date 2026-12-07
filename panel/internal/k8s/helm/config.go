package helm

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Config is the "helm" section of panel.json. panel/internal/config embeds it
// as
//
//	Helm helm.Config `json:"helm"`
//
// and calls DefaultConfig (before decoding) and Validate (after decoding).
type Config struct {
	// AllowHTTP permits plain http:// chart repositories (and chart
	// downloads over http). Off by default: index and chart archives would
	// be open to tampering on the way.
	AllowHTTP bool `json:"allow_http"`
	// AllowOCI permits oci:// registries.
	AllowOCI bool `json:"allow_oci"`

	// HTTPTimeout bounds one index or chart download.
	HTTPTimeout Duration `json:"http_timeout"`
	// MaxIndexBytes bounds a downloaded index.yaml.
	MaxIndexBytes int64 `json:"max_index_bytes"`
	// MaxIndexEntries bounds the chart versions of one index.
	MaxIndexEntries int `json:"max_index_entries"`
	// MaxChartBytes bounds a downloaded (compressed) chart archive.
	MaxChartBytes int64 `json:"max_chart_bytes"`
	// MaxChartDecompressedBytes bounds the decompressed size of a chart
	// including its subcharts (Helm loader budget, process wide).
	MaxChartDecompressedBytes int64 `json:"max_chart_decompressed_bytes"`
	// MaxValuesBytes bounds user supplied values YAML.
	MaxValuesBytes int `json:"max_values_bytes"`
	// MaxTextBytes bounds values.yaml/README/notes returned by the API.
	MaxTextBytes int `json:"max_text_bytes"`
	// MaxManifestBytes bounds manifests returned by the API (plans,
	// release details); longer manifests are truncated in the response.
	MaxManifestBytes int `json:"max_manifest_bytes"`
	// MaxDiffBytes bounds the diff of one resource in a plan.
	MaxDiffBytes int `json:"max_diff_bytes"`

	// IndexRefreshInterval: how often the indexes of all HTTP repositories
	// are refreshed (0 disables the periodic refresh).
	IndexRefreshInterval Duration `json:"index_refresh_interval"`

	// DefaultTimeout and MaxTimeout of hooks and --wait.
	DefaultTimeout Duration `json:"default_timeout"`
	MaxTimeout     Duration `json:"max_timeout"`
	// PlanTimeout bounds a dry run (chart download and rendering).
	PlanTimeout Duration `json:"plan_timeout"`

	// MaxReleases bounds ListReleases, MaxHistory the revisions returned by
	// GetRelease, MaxVersions the versions returned by GetChart.
	MaxReleases int `json:"max_releases"`
	MaxHistory  int `json:"max_history"`
	MaxVersions int `json:"max_versions"`
	// HistoryLimit is helm --history-max of upgrades (0: unlimited).
	HistoryLimit int `json:"history_limit"`

	// ChartCacheEntries / ChartCacheTTL: downloaded charts kept in memory
	// (plan, then install of the same chart).
	ChartCacheEntries int      `json:"chart_cache_entries"`
	ChartCacheTTL     Duration `json:"chart_cache_ttl"`
}

// DefaultConfig returns the defaults.
func DefaultConfig() Config {
	return Config{
		AllowHTTP:                 false,
		AllowOCI:                  true,
		HTTPTimeout:               D(60 * time.Second),
		MaxIndexBytes:             64 << 20,
		MaxIndexEntries:           200000,
		MaxChartBytes:             20 << 20,
		MaxChartDecompressedBytes: 100 << 20,
		MaxValuesBytes:            512 << 10,
		MaxTextBytes:              512 << 10,
		MaxManifestBytes:          4 << 20,
		MaxDiffBytes:              256 << 10,
		IndexRefreshInterval:      D(6 * time.Hour),
		DefaultTimeout:            D(5 * time.Minute),
		MaxTimeout:                D(30 * time.Minute),
		PlanTimeout:               D(2 * time.Minute),
		MaxReleases:               2000,
		MaxHistory:                20,
		MaxVersions:               200,
		HistoryLimit:              10,
		ChartCacheEntries:         16,
		ChartCacheTTL:             D(15 * time.Minute),
	}
}

// Validate checks the configuration.
func (c Config) Validate() error {
	var errs []error
	check := func(ok bool, msg string) {
		if !ok {
			errs = append(errs, errors.New("helm."+msg))
		}
	}
	check(c.HTTPTimeout.Duration >= time.Second && c.HTTPTimeout.Duration <= time.Hour, "http_timeout must be between 1s and 1h")
	check(c.MaxIndexBytes >= 1<<10 && c.MaxIndexBytes <= 1<<30, "max_index_bytes must be between 1 KiB and 1 GiB")
	check(c.MaxIndexEntries >= 1 && c.MaxIndexEntries <= 5_000_000, "max_index_entries must be between 1 and 5000000")
	check(c.MaxChartBytes >= 1<<10 && c.MaxChartBytes <= 1<<30, "max_chart_bytes must be between 1 KiB and 1 GiB")
	check(c.MaxChartDecompressedBytes >= c.MaxChartBytes && c.MaxChartDecompressedBytes <= 4<<30,
		"max_chart_decompressed_bytes must be at least max_chart_bytes and at most 4 GiB")
	check(c.MaxValuesBytes >= 1<<10 && c.MaxValuesBytes <= 16<<20, "max_values_bytes must be between 1 KiB and 16 MiB")
	check(c.MaxTextBytes >= 1<<10 && c.MaxTextBytes <= 16<<20, "max_text_bytes must be between 1 KiB and 16 MiB")
	check(c.MaxManifestBytes >= 1<<10 && c.MaxManifestBytes <= 64<<20, "max_manifest_bytes must be between 1 KiB and 64 MiB")
	check(c.MaxDiffBytes >= 1<<10 && c.MaxDiffBytes <= 16<<20, "max_diff_bytes must be between 1 KiB and 16 MiB")
	check(c.IndexRefreshInterval.Duration == 0 || c.IndexRefreshInterval.Duration >= 5*time.Minute,
		"index_refresh_interval must be 0 (off) or at least 5m")
	check(c.DefaultTimeout.Duration >= 10*time.Second, "default_timeout must be at least 10s")
	check(c.MaxTimeout.Duration >= c.DefaultTimeout.Duration && c.MaxTimeout.Duration <= 24*time.Hour,
		"max_timeout must be at least default_timeout and at most 24h")
	check(c.PlanTimeout.Duration >= 10*time.Second && c.PlanTimeout.Duration <= time.Hour, "plan_timeout must be between 10s and 1h")
	check(c.MaxReleases >= 1 && c.MaxReleases <= 100000, "max_releases must be between 1 and 100000")
	check(c.MaxHistory >= 1 && c.MaxHistory <= 1000, "max_history must be between 1 and 1000")
	check(c.MaxVersions >= 1 && c.MaxVersions <= 10000, "max_versions must be between 1 and 10000")
	check(c.HistoryLimit >= 0 && c.HistoryLimit <= 1000, "history_limit must be between 0 and 1000")
	check(c.ChartCacheEntries >= 0 && c.ChartCacheEntries <= 1000, "chart_cache_entries must be between 0 and 1000")
	check(c.ChartCacheTTL.Duration >= 0, "chart_cache_ttl must not be negative")
	return errors.Join(errs...)
}

// Duration is a time.Duration encoded as a Go duration string ("15m").
type Duration struct{ time.Duration }

// D is a shorthand for Duration{d}.
func D(d time.Duration) Duration { return Duration{d} }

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
