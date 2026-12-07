package k8sresourcesapi

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/k8sconfig"
)

// Duration is the JSON duration type of the Kubernetes configuration.
type Duration = k8sconfig.Duration

// ExecConfig configures exec into pods (WebSocket, terminal infrastructure).
type ExecConfig struct {
	// Enabled switches CreateExecTicket on.
	Enabled bool `json:"enabled"`
	// MinRole is "operator" (default) or "admin".
	MinRole string `json:"min_role"`
	// FreshMFA requires a recent second factor (default true, like the web
	// terminal).
	FreshMFA bool `json:"fresh_mfa"`
	// DefaultCommand runs when the request names none (default ["/bin/sh"]).
	DefaultCommand []string `json:"default_command"`
	// MaxCommandArgs and MaxArgBytes bound the command.
	MaxCommandArgs int `json:"max_command_args"`
	MaxArgBytes    int `json:"max_arg_bytes"`
	// WebSocketPath is where the exec WebSocket handler is mounted.
	WebSocketPath string `json:"websocket_path"`
	// MaxPendingTargets bounds tickets issued but not yet opened.
	MaxPendingTargets int `json:"max_pending_targets"`
	// TargetTTL is how long an issued exec target stays redeemable (at
	// least the ticket TTL of the exec WebSocket handler).
	TargetTTL Duration `json:"target_ttl"`
}

// Config is the "kubernetes_resources" section of panel.json.
type Config struct {
	// DefaultListLimit applies to ListResources without limit;
	// MaxListLimit caps it.
	DefaultListLimit int `json:"default_list_limit"`
	MaxListLimit     int `json:"max_list_limit"`
	// MaxResponseBytes bounds a list response read from the API server.
	MaxResponseBytes int64 `json:"max_response_bytes"`
	// RequestTimeout bounds unary Kubernetes requests.
	RequestTimeout Duration `json:"request_timeout"`
	// MaxApplyBytes and MaxApplyDocuments bound ApplyResource.
	MaxApplyBytes     int `json:"max_apply_bytes"`
	MaxApplyDocuments int `json:"max_apply_documents"`
	// FieldManager of server-side apply and patches.
	FieldManager string `json:"field_manager"`
	// MaxScaleReplicas bounds ScaleResource.
	MaxScaleReplicas int32 `json:"max_scale_replicas"`
	// WatchAccessRecheck re-checks the permission of open watches (the
	// stream ends once Kubernetes RBAC no longer allows it).
	WatchAccessRecheck Duration `json:"watch_access_recheck"`
	// Pod logs: default/maximum tail lines, byte limit per stream and size
	// of a chunk sent to the client.
	DefaultTailLines int   `json:"default_tail_lines"`
	MaxTailLines     int   `json:"max_tail_lines"`
	MaxLogBytes      int64 `json:"max_log_bytes"`
	LogChunkBytes    int   `json:"log_chunk_bytes"`
	// MaxEvents bounds ListEvents.
	MaxEvents int `json:"max_events"`
	// RevealFreshMFA requires a recent second factor for RevealSecret
	// (default true, SECURITY.md 4.5).
	RevealFreshMFA bool `json:"reveal_fresh_mfa"`
	// StripManagedFields removes metadata.managedFields from listed objects
	// (GetResource keeps them on request).
	StripManagedFields bool `json:"strip_managed_fields"`

	Exec ExecConfig `json:"exec"`
}

// DefaultConfig returns the defaults.
func DefaultConfig() Config {
	return Config{
		DefaultListLimit: 200, MaxListLimit: 1000, MaxResponseBytes: 64 << 20,
		RequestTimeout: k8sconfig.D(30 * time.Second), MaxApplyBytes: 1 << 20, MaxApplyDocuments: 50,
		FieldManager: "zenitdeck", MaxScaleReplicas: 1000, WatchAccessRecheck: k8sconfig.D(time.Minute),
		DefaultTailLines: 500, MaxTailLines: 10000, MaxLogBytes: 16 << 20, LogChunkBytes: 32 << 10,
		MaxEvents: 500, RevealFreshMFA: true, StripManagedFields: true,
		Exec: ExecConfig{
			Enabled: true, MinRole: "operator", FreshMFA: true, DefaultCommand: []string{"/bin/sh"},
			MaxCommandArgs: 32, MaxArgBytes: 1024, WebSocketPath: "/ws/k8s-exec", MaxPendingTargets: 1024,
			TargetTTL: k8sconfig.D(90 * time.Second),
		},
	}
}

// ExecMinRole returns Exec.MinRole as auth.Role.
func (c Config) ExecMinRole() (auth.Role, error) {
	switch c.Exec.MinRole {
	case "operator":
		return auth.RoleOperator, nil
	case "admin":
		return auth.RoleAdmin, nil
	}
	return auth.RoleNone, fmt.Errorf("kubernetes_resources.exec.min_role must be operator or admin, not %q", c.Exec.MinRole)
}

// Validate checks the configuration.
func (c Config) Validate() error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf("kubernetes_resources."+format, a...)) }
	if c.MaxListLimit < 1 || c.MaxListLimit > 10000 {
		add("max_list_limit must be between 1 and 10000")
	}
	if c.DefaultListLimit < 1 || c.DefaultListLimit > c.MaxListLimit {
		add("default_list_limit must be between 1 and max_list_limit")
	}
	if c.MaxResponseBytes < 1<<20 || c.MaxResponseBytes > 1<<30 {
		add("max_response_bytes must be between 1 MiB and 1 GiB")
	}
	if c.RequestTimeout.Duration < time.Second || c.RequestTimeout.Duration > 10*time.Minute {
		add("request_timeout must be between 1s and 10m")
	}
	if c.MaxApplyBytes < 1<<10 || c.MaxApplyBytes > 16<<20 {
		add("max_apply_bytes must be between 1 KiB and 16 MiB")
	}
	if c.MaxApplyDocuments < 1 || c.MaxApplyDocuments > 1000 {
		add("max_apply_documents must be between 1 and 1000")
	}
	if c.FieldManager == "" || len(c.FieldManager) > 128 || strings.ContainsAny(c.FieldManager, " \t\r\n/") {
		add("field_manager must be a non-empty name without spaces or slashes (at most 128 bytes)")
	}
	if c.MaxScaleReplicas < 1 || c.MaxScaleReplicas > 100000 {
		add("max_scale_replicas must be between 1 and 100000")
	}
	if c.WatchAccessRecheck.Duration < 5*time.Second || c.WatchAccessRecheck.Duration > time.Hour {
		add("watch_access_recheck must be between 5s and 1h")
	}
	if c.MaxTailLines < 1 || c.MaxTailLines > 1000000 || c.DefaultTailLines < 1 || c.DefaultTailLines > c.MaxTailLines {
		add("default_tail_lines/max_tail_lines must satisfy 1 <= default <= max <= 1000000")
	}
	if c.MaxLogBytes < 64<<10 || c.MaxLogBytes > 1<<30 {
		add("max_log_bytes must be between 64 KiB and 1 GiB")
	}
	if c.LogChunkBytes < 1<<10 || c.LogChunkBytes > 1<<20 {
		add("log_chunk_bytes must be between 1 KiB and 1 MiB")
	}
	if c.MaxEvents < 1 || c.MaxEvents > 10000 {
		add("max_events must be between 1 and 10000")
	}
	if _, err := c.ExecMinRole(); err != nil {
		errs = append(errs, err)
	}
	e := c.Exec
	if e.MaxCommandArgs < 1 || e.MaxCommandArgs > 256 {
		add("exec.max_command_args must be between 1 and 256")
	}
	if e.MaxArgBytes < 16 || e.MaxArgBytes > 64<<10 {
		add("exec.max_arg_bytes must be between 16 and 65536")
	}
	if err := validateCommand(e.DefaultCommand, e.MaxCommandArgs, e.MaxArgBytes); err != nil {
		add("exec.default_command: %v", err)
	}
	if !strings.HasPrefix(e.WebSocketPath, "/") || strings.ContainsAny(e.WebSocketPath, "?# ") {
		add("exec.websocket_path must be an absolute path")
	}
	if e.MaxPendingTargets < 1 || e.MaxPendingTargets > 100000 {
		add("exec.max_pending_targets must be between 1 and 100000")
	}
	if e.TargetTTL.Duration < 5*time.Second || e.TargetTTL.Duration > 10*time.Minute {
		add("exec.target_ttl must be between 5s and 10m")
	}
	return errors.Join(errs...)
}

// validateCommand checks an exec command (argument array, no shell).
func validateCommand(cmd []string, maxArgs, maxBytes int) error {
	if len(cmd) == 0 {
		return errors.New("command must not be empty")
	}
	if len(cmd) > maxArgs {
		return fmt.Errorf("at most %d arguments", maxArgs)
	}
	for i, a := range cmd {
		if len(a) > maxBytes {
			return fmt.Errorf("argument %d longer than %d bytes", i, maxBytes)
		}
		if strings.ContainsRune(a, 0) || !isPrintableUTF8(a) {
			return fmt.Errorf("argument %d contains control characters or invalid UTF-8", i)
		}
	}
	if cmd[0] == "" {
		return errors.New("the program must not be empty")
	}
	return nil
}

func isPrintableUTF8(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}
