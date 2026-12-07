package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// TokenEnv is the environment variable that carries the API token. It takes
// precedence over the token in the configuration file.
const TokenEnv = "ZENITDECK_TOKEN" //nolint:gosec // G101: variable name, not a credential

// ConfigEnv overrides the configuration file path.
const ConfigEnv = "ZENITDECK_CONFIG"

// Config is the CLI configuration file (JSON).
//
//	{
//	  "panel_url": "https://deck.example.org",
//	  "token": "zdp_...",
//	  "ca_file": "/etc/zenitdeck/panel-ca.pem",
//	  "ca_fingerprint": "sha256:3f1c...",
//	  "timeout": "30s"
//	}
//
// ca_file replaces the system trust store; ca_fingerprint pins the CA (or
// the panel certificate itself): the panel's certificate chain must contain a
// certificate with this SHA-256 fingerprint and the leaf must verify against
// it (the system trust store is not used then).
type Config struct {
	PanelURL      string `json:"panel_url"`
	Token         string `json:"token,omitempty"`
	CAFile        string `json:"ca_file,omitempty"`
	CAFingerprint string `json:"ca_fingerprint,omitempty"`
	Timeout       string `json:"timeout,omitempty"`
}

var (
	fingerprintRE = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	tokenRE       = regexp.MustCompile(`^zdp_[A-Za-z0-9_-]{43}$`)
)

// ValidToken reports whether s looks like an API token.
func ValidToken(s string) bool { return tokenRE.MatchString(s) }

// Validate checks the configuration. Only the panel URL is mandatory.
func (c *Config) Validate() error {
	var errs []error
	if c.PanelURL == "" {
		errs = append(errs, errors.New("panel_url is not set (run \"zenitdeck login --panel https://...\")"))
	} else if err := validatePanelURL(c.PanelURL); err != nil {
		errs = append(errs, err)
	}
	if c.Token != "" && !ValidToken(c.Token) {
		errs = append(errs, errors.New("token must be a ZenitDeck API token (zdp_...)"))
	}
	if c.CAFingerprint != "" && !fingerprintRE.MatchString(strings.ToLower(c.CAFingerprint)) {
		errs = append(errs, errors.New("ca_fingerprint must be \"sha256:<64 hex digits>\""))
	}
	if c.CAFile != "" && !filepath.IsAbs(c.CAFile) {
		errs = append(errs, errors.New("ca_file must be an absolute path"))
	}
	if c.Timeout != "" {
		if d, err := time.ParseDuration(c.Timeout); err != nil || d <= 0 || d > time.Hour {
			errs = append(errs, errors.New("timeout must be a duration between 1ns and 1h, e.g. \"30s\""))
		}
	}
	return errors.Join(errs...)
}

// TimeoutDuration returns the request timeout (default 30s).
func (c *Config) TimeoutDuration() time.Duration {
	if d, err := time.ParseDuration(c.Timeout); err == nil && d > 0 {
		return d
	}
	return 30 * time.Second
}

func validatePanelURL(s string) error {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		(u.Path != "" && u.Path != "/") {
		return errors.New("panel_url must be an https URL without path, query or credentials, e.g. https://deck.example.org")
	}
	return nil
}

// configPath returns the configuration file path.
func (e *Env) configPath(flagPath string) (string, error) {
	if flagPath != "" {
		return flagPath, nil
	}
	if p := e.Getenv(ConfigEnv); p != "" {
		return p, nil
	}
	dir, err := e.ConfigDir()
	if err != nil {
		return "", fmt.Errorf("cannot determine configuration directory: %w", err)
	}
	return filepath.Join(dir, "zenitdeck", "config.json"), nil
}

// LoadConfig reads the configuration file. A missing file yields an empty
// configuration. A file readable by group or others is refused because it
// may hold a token.
func LoadConfig(path string) (Config, error) {
	var c Config
	st, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	if st.Mode().Perm()&0o077 != 0 {
		return c, fmt.Errorf("%s has mode %04o: it may contain a token and must not be accessible by group or others (chmod 600 %s)",
			path, st.Mode().Perm(), path)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return c, err
	}
	if len(b) > 64<<10 {
		return c, fmt.Errorf("%s is too large", path)
	}
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

// SaveConfig writes the configuration atomically with mode 0600 (directory 0700).
func SaveConfig(path string, c Config) error {
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return writeFileAtomic(path, append(b, '\n'), 0o600)
}

// writeFileAtomic writes data to a temporary file with mode perm and renames it.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp) // no-op after a successful rename
	if err := f.Chmod(perm); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
