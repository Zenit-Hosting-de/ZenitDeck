// Package gameservers installs and runs gameservers on standalone servers
// (Phase 3 step 3): Minecraft, Palworld, Valheim, Rust, ... from the
// templates of proto/gamecatalog.
//
// Layout and isolation (docs/SECURITY.md 4.3):
//   - every instance has its own unprivileged system user zd-gs-<instance>
//     (useradd --system, nologin shell, no supplementary groups) and the
//     directory <root>/<instance> (default /srv/zenitdeck/gameservers,
//     mode 0750, owned by that user) with server/ (game files), data/
//     (saves where the game supports a separate directory) and home/ (HOME of
//     SteamCMD);
//   - the game runs under the systemd unit zd-gs-<instance>.service rendered
//     from a fixed template (unit.go): NoNewPrivileges, ProtectSystem=strict,
//     ReadWritePaths only the instance directory, PrivateTmp, no
//     capabilities;
//   - SteamCMD runs as the instance user (never as root), with an argument
//     array and the app id from the template; Minecraft's server.jar is
//     downloaded only from the hosts of the template and verified against the
//     SHA-1 of Mojang's version manifest;
//   - config files are written through os.Root (no symlink can lead out of
//     the instance directory, which the game user controls) and chowned to
//     the instance user;
//   - console commands reach the game over RCON / WebRCON on 127.0.0.1 or a
//     systemd-managed stdin FIFO, as the template defines.
//
// The agent keeps the full settings (including secrets) of each instance in
// <state_dir>/<instance>.json (root only, mode 0600); the panel only knows
// the keys of secret settings.
package gameservers

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

// Defaults.
const (
	DefaultRoot                  = "/srv/zenitdeck/gameservers"
	DefaultStateDir              = "/var/lib/zenitdeck/gameservers"
	DefaultUnitDir               = "/etc/systemd/system"
	DefaultConsoleDir            = "/run/zenitdeck/gameservers"
	DefaultUseradd               = "/usr/sbin/useradd"
	DefaultUserdel               = "/usr/sbin/userdel"
	DefaultSystemctl             = "/usr/bin/systemctl"
	DefaultNologin               = "/usr/sbin/nologin"
	DefaultMaxInstances          = 32
	DefaultInstallTimeoutSeconds = 3600
	DefaultCommandTimeoutSeconds = 60
	DefaultRCONTimeoutSeconds    = 10
	DefaultMaxCommandBytes       = 512
	DefaultMaxDownloadBytes      = 512 << 20
	DefaultMaxOutputBytes        = 64 << 10
	DefaultConsoleTail           = 200
)

// Config is the "gameservers" section of the agent configuration
// (agent.json "gameservers"). Zero values take the defaults.
type Config struct {
	// Root holds the instance directories.
	Root string `json:"root,omitempty"`
	// StateDir holds the instance state files (root only).
	StateDir string `json:"state_dir,omitempty"`
	// UnitDir is where the systemd units are written.
	UnitDir string `json:"unit_dir,omitempty"`
	// ConsoleDir holds the stdin FIFOs of stdin consoles (root owned; never
	// inside an instance directory).
	ConsoleDir string `json:"console_dir,omitempty"`
	// SteamCMDPath is the absolute path of steamcmd (e.g.
	// /usr/games/steamcmd). Empty: SteamCMD templates cannot be installed.
	SteamCMDPath string `json:"steamcmd_path,omitempty"`
	// JavaPath is the absolute path of the Java runtime for Minecraft.
	// Empty: Minecraft templates cannot be installed.
	JavaPath string `json:"java_path,omitempty"`
	// TemplateDir holds additional template JSON files (must match the
	// panel's gameservers.template_dir).
	TemplateDir string `json:"template_dir,omitempty"`
	// Commands overrides the paths of useradd, userdel, systemctl, nologin.
	Commands Commands `json:"commands,omitempty"`
	// MaxInstances limits the instances on this server.
	MaxInstances int `json:"max_instances,omitempty"`
	// InstallTimeoutSeconds bounds installs and updates (download/SteamCMD).
	InstallTimeoutSeconds int `json:"install_timeout_seconds,omitempty"`
	// CommandTimeoutSeconds bounds useradd/systemctl calls.
	CommandTimeoutSeconds int `json:"command_timeout_seconds,omitempty"`
	// RCONTimeoutSeconds bounds one RCON exchange.
	RCONTimeoutSeconds int `json:"rcon_timeout_seconds,omitempty"`
	// MaxCommandBytes limits console commands.
	MaxCommandBytes int `json:"max_command_bytes,omitempty"`
	// MaxDownloadBytes limits a downloaded server jar.
	MaxDownloadBytes int64 `json:"max_download_bytes,omitempty"`
	// MaxOutputBytes limits the installer output kept for the result.
	MaxOutputBytes int `json:"max_output_bytes,omitempty"`
	// ConsoleTail is the default journal backlog of the live console.
	ConsoleTail int `json:"console_tail,omitempty"`
}

// Commands are the external programs (absolute paths).
type Commands struct {
	Useradd   string `json:"useradd,omitempty"`
	Userdel   string `json:"userdel,omitempty"`
	Systemctl string `json:"systemctl,omitempty"`
	Nologin   string `json:"nologin,omitempty"`
}

// WithDefaults fills zero values.
func (c Config) WithDefaults() Config {
	def := func(s *string, v string) {
		if *s == "" {
			*s = v
		}
	}
	defI := func(n *int, v int) {
		if *n == 0 {
			*n = v
		}
	}
	def(&c.Root, DefaultRoot)
	def(&c.StateDir, DefaultStateDir)
	def(&c.UnitDir, DefaultUnitDir)
	def(&c.ConsoleDir, DefaultConsoleDir)
	def(&c.Commands.Useradd, DefaultUseradd)
	def(&c.Commands.Userdel, DefaultUserdel)
	def(&c.Commands.Systemctl, DefaultSystemctl)
	def(&c.Commands.Nologin, DefaultNologin)
	defI(&c.MaxInstances, DefaultMaxInstances)
	defI(&c.InstallTimeoutSeconds, DefaultInstallTimeoutSeconds)
	defI(&c.CommandTimeoutSeconds, DefaultCommandTimeoutSeconds)
	defI(&c.RCONTimeoutSeconds, DefaultRCONTimeoutSeconds)
	defI(&c.MaxCommandBytes, DefaultMaxCommandBytes)
	defI(&c.MaxOutputBytes, DefaultMaxOutputBytes)
	defI(&c.ConsoleTail, DefaultConsoleTail)
	if c.MaxDownloadBytes == 0 {
		c.MaxDownloadBytes = DefaultMaxDownloadBytes
	}
	return c
}

// Validate checks the configuration (after WithDefaults).
func (c Config) Validate() error {
	var errs []error
	abs := func(name, p string, optional bool) {
		if p == "" && optional {
			return
		}
		if !filepath.IsAbs(p) || filepath.Clean(p) != p || p == "/" {
			errs = append(errs, fmt.Errorf("gameservers.%s: must be a clean absolute path", name))
		}
	}
	abs("root", c.Root, false)
	abs("state_dir", c.StateDir, false)
	abs("unit_dir", c.UnitDir, false)
	abs("console_dir", c.ConsoleDir, false)
	abs("steamcmd_path", c.SteamCMDPath, true)
	abs("java_path", c.JavaPath, true)
	abs("template_dir", c.TemplateDir, true)
	abs("commands.useradd", c.Commands.Useradd, false)
	abs("commands.userdel", c.Commands.Userdel, false)
	abs("commands.systemctl", c.Commands.Systemctl, false)
	abs("commands.nologin", c.Commands.Nologin, false)
	for _, p := range []string{c.Root, c.StateDir} {
		if p == c.UnitDir {
			errs = append(errs, errors.New("gameservers: root/state_dir must differ from unit_dir"))
		}
	}
	if c.ConsoleDir == c.Root || strings.HasPrefix(c.ConsoleDir+"/", c.Root+"/") {
		errs = append(errs, errors.New("gameservers: console_dir must not be inside root"))
	}
	if c.Root == c.StateDir {
		errs = append(errs, errors.New("gameservers: root and state_dir must differ"))
	}
	rng := func(name string, v, lo, hi int) {
		if v < lo || v > hi {
			errs = append(errs, fmt.Errorf("gameservers.%s: must be between %d and %d", name, lo, hi))
		}
	}
	rng("max_instances", c.MaxInstances, 1, 1000)
	rng("install_timeout_seconds", c.InstallTimeoutSeconds, 60, 86400)
	rng("command_timeout_seconds", c.CommandTimeoutSeconds, 5, 600)
	rng("rcon_timeout_seconds", c.RCONTimeoutSeconds, 1, 120)
	rng("max_command_bytes", c.MaxCommandBytes, 16, 4096)
	rng("max_output_bytes", c.MaxOutputBytes, 1024, 1<<20)
	rng("console_tail", c.ConsoleTail, 0, 1000)
	if c.MaxDownloadBytes < 1<<20 || c.MaxDownloadBytes > 4<<30 {
		errs = append(errs, errors.New("gameservers.max_download_bytes: must be between 1 MiB and 4 GiB"))
	}
	return errors.Join(errs...)
}

func (c Config) installTimeout() time.Duration {
	return time.Duration(c.InstallTimeoutSeconds) * time.Second
}

func (c Config) commandTimeout() time.Duration {
	return time.Duration(c.CommandTimeoutSeconds) * time.Second
}

func (c Config) rconTimeout() time.Duration { return time.Duration(c.RCONTimeoutSeconds) * time.Second }
