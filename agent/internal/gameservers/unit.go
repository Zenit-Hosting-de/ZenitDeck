package gameservers

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/zenit-hosting-de/zenitdeck/proto/gamecatalog"
)

// UnitSpec is the input of RenderUnit. Every field comes from the template
// and validated settings (gamecatalog.Render) or from the agent config.
type UnitSpec struct {
	InstanceID   string
	TemplateID   string
	TemplateName string
	User         string
	// Dir is the instance directory (the only writable path).
	Dir string
	// WorkDir is the working directory of the game (install dir).
	WorkDir string
	Command string
	Args    []string
	Env     []gamecatalog.EnvVar
	// EnvironmentFile is an optional root-only (0600) systemd EnvironmentFile=
	// holding secret environment variables.
	EnvironmentFile string
	StopSignal      string
	StopTimeout     int
	// ConsoleFIFO is the stdin FIFO of stdin consoles ("" otherwise).
	ConsoleFIFO string
}

var (
	envNameRe  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)
	unitTextRe = regexp.MustCompile(`^[A-Za-z0-9 ()._+-]{1,128}$`)
)

// systemdQuote quotes one word for ExecStart= / Environment=: it is wrapped in
// double quotes, backslashes and quotes are escaped, and the specifier and
// variable characters % and $ are doubled. Control characters are rejected.
func systemdQuote(s string) (string, error) {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("control character in %q", s)
		}
	}
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, `%`, `%%`, `$`, `$$`)
	return `"` + r.Replace(s) + `"`, nil
}

// RenderEnvFile renders environment variables for a systemd EnvironmentFile=.
// Values are double-quoted with backslashes and double quotes escaped; systemd
// does not perform specifier (%) or variable ($) expansion in EnvironmentFile=.
func RenderEnvFile(vars []gamecatalog.EnvVar) (string, error) {
	var b strings.Builder
	repl := strings.NewReplacer(`\`, `\\`, `"`, `\"`)
	for _, e := range vars {
		if !envNameRe.MatchString(e.Name) {
			return "", fmt.Errorf("invalid environment name %q", e.Name)
		}
		for _, r := range e.Value {
			if r < 0x20 || r == 0x7f {
				return "", fmt.Errorf("control character in environment variable %q", e.Name)
			}
		}
		fmt.Fprintf(&b, "%s=\"%s\"\n", e.Name, repl.Replace(e.Value))
	}
	return b.String(), nil
}

func cleanAbs(p string) bool {
	return filepath.IsAbs(p) && filepath.Clean(p) == p && !strings.ContainsAny(p, " \"'\\$%\n\r\t")
}

func (u UnitSpec) validate() error {
	var errs []error
	if err := gamecatalog.ValidateInstanceID(u.InstanceID); err != nil {
		errs = append(errs, err)
	}
	if gamecatalog.ValidateTemplateID(u.TemplateID) != nil {
		errs = append(errs, errors.New("invalid template id"))
	}
	if !unitTextRe.MatchString(u.TemplateName) {
		errs = append(errs, errors.New("template name not usable in a unit description"))
	}
	if u.User != gamecatalog.UserName(u.InstanceID) {
		errs = append(errs, errors.New("user does not match the instance"))
	}
	for _, p := range []string{u.Dir, u.WorkDir, u.Command} {
		if !cleanAbs(p) {
			errs = append(errs, fmt.Errorf("path %q must be a clean absolute path without special characters", p))
		}
	}
	if !strings.HasPrefix(u.WorkDir+"/", u.Dir+"/") {
		errs = append(errs, errors.New("work dir must be inside the instance directory"))
	}
	if u.ConsoleFIFO != "" && !cleanAbs(u.ConsoleFIFO) {
		errs = append(errs, errors.New("invalid console FIFO path"))
	}
	if u.EnvironmentFile != "" && !cleanAbs(u.EnvironmentFile) {
		errs = append(errs, errors.New("invalid environment file path"))
	}
	for _, e := range u.Env {
		if !envNameRe.MatchString(e.Name) {
			errs = append(errs, fmt.Errorf("invalid environment name %q", e.Name))
		}
	}
	switch u.StopSignal {
	case "", "SIGTERM", "SIGINT":
	default:
		errs = append(errs, errors.New("invalid stop signal"))
	}
	if u.StopTimeout < 0 || u.StopTimeout > 600 {
		errs = append(errs, errors.New("invalid stop timeout"))
	}
	return errors.Join(errs...)
}

// RenderUnit renders the hardened service unit of an instance from a fixed
// template.
func RenderUnit(u UnitSpec) (string, error) {
	if err := u.validate(); err != nil {
		return "", err
	}
	exec := make([]string, 0, len(u.Args)+1)
	for _, w := range append([]string{u.Command}, u.Args...) {
		q, err := systemdQuote(w)
		if err != nil {
			return "", err
		}
		exec = append(exec, q)
	}
	sig := u.StopSignal
	if sig == "" {
		sig = "SIGTERM"
	}
	stop := u.StopTimeout
	if stop == 0 {
		stop = 60
	}
	var b strings.Builder
	w := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }
	w("# Managed by ZenitDeck (gameserver %s, template %s). Do not edit: changes are overwritten.", u.InstanceID, u.TemplateID)
	w("[Unit]")
	w("Description=ZenitDeck gameserver %s (%s)", u.InstanceID, u.TemplateName)
	w("After=network-online.target")
	w("Wants=network-online.target")
	if u.ConsoleFIFO != "" {
		sock := gamecatalog.SocketUnitName(u.InstanceID)
		w("Requires=%s", sock)
		w("After=%s", sock)
	}
	w("")
	w("[Service]")
	w("Type=simple")
	w("User=%s", u.User)
	w("Group=%s", u.User)
	w("WorkingDirectory=%s", u.WorkDir)
	q, err := systemdQuote("HOME=" + u.Dir + "/home")
	if err != nil {
		return "", err
	}
	w("Environment=%s", q)
	for _, e := range u.Env {
		q, err := systemdQuote(e.Name + "=" + e.Value)
		if err != nil {
			return "", err
		}
		w("Environment=%s", q)
	}
	if u.EnvironmentFile != "" {
		w("EnvironmentFile=%s", u.EnvironmentFile)
	}
	w("ExecStart=%s", strings.Join(exec, " "))
	if u.ConsoleFIFO != "" {
		w("Sockets=%s", gamecatalog.SocketUnitName(u.InstanceID))
		w("StandardInput=socket")
	} else {
		w("StandardInput=null")
	}
	w("StandardOutput=journal")
	w("StandardError=journal")
	w("SyslogIdentifier=%s", strings.TrimSuffix(gamecatalog.UnitName(u.InstanceID), ".service"))
	w("KillSignal=%s", sig)
	w("TimeoutStopSec=%d", stop)
	w("Restart=on-failure")
	w("RestartSec=10")
	w("UMask=0027")
	w("LimitNOFILE=65536")
	w("# Hardening (docs/SECURITY.md 4.3): the game runs unprivileged and can only write its instance directory.")
	w("NoNewPrivileges=yes")
	w("ProtectSystem=strict")
	w("ReadWritePaths=%s", u.Dir)
	w("ProtectHome=yes")
	w("PrivateTmp=yes")
	w("PrivateDevices=yes")
	w("ProtectKernelTunables=yes")
	w("ProtectKernelModules=yes")
	w("ProtectKernelLogs=yes")
	w("ProtectControlGroups=yes")
	w("ProtectClock=yes")
	w("ProtectHostname=yes")
	w("RestrictSUIDSGID=yes")
	w("RestrictRealtime=yes")
	w("RestrictNamespaces=yes")
	w("LockPersonality=yes")
	w("RemoveIPC=yes")
	w("RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK")
	w("CapabilityBoundingSet=")
	w("AmbientCapabilities=")
	w("")
	w("[Install]")
	w("WantedBy=multi-user.target")
	return b.String(), nil
}

// RenderSocket renders the console FIFO socket unit of stdin consoles. The
// FIFO lives in the root-owned console directory (never in the instance
// directory, which the game user controls).
func RenderSocket(instanceID, fifo string) (string, error) {
	if err := gamecatalog.ValidateInstanceID(instanceID); err != nil {
		return "", err
	}
	if !cleanAbs(fifo) {
		return "", errors.New("invalid console FIFO path")
	}
	var b strings.Builder
	w := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }
	w("# Managed by ZenitDeck (gameserver %s console). Do not edit: changes are overwritten.", instanceID)
	w("[Unit]")
	w("Description=ZenitDeck gameserver %s console", instanceID)
	w("")
	w("[Socket]")
	w("ListenFIFO=%s", fifo)
	w("SocketMode=0600")
	w("RemoveOnStop=yes")
	w("Service=%s", gamecatalog.UnitName(instanceID))
	return b.String(), nil
}
