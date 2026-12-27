package clustertools

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/template"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/fsutil"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

//go:embed templates/keepalived.conf.tmpl
var keepalivedTemplate string

var keepalivedTmpl = template.Must(template.New("keepalived.conf").Option("missingkey=error").Parse(keepalivedTemplate))

// MaskedSecret replaces auth_pass in configurations returned to the panel.
const MaskedSecret = "********"

type kaInstance struct {
	Name, State, Interface        string
	VirtualRouterID, Priority     uint32
	AdvertInt                     uint32
	Nopreempt                     bool
	AuthPass                      string
	UnicastSrcIP                  string
	UnicastPeers, TrackInterfaces []string
	VIPs                          []string
}

type kaData struct {
	RouterID  string
	Instances []kaInstance
}

// RenderKeepalived validates k and renders keepalived.conf. With mask the
// auth_pass values are replaced by MaskedSecret.
func RenderKeepalived(k *agentv1.KeepalivedConfig, maxInstances int, mask bool) ([]byte, error) {
	if err := ValidateKeepalived(k, maxInstances); err != nil {
		return nil, err
	}
	d := kaData{RouterID: k.GetRouterId()}
	for _, in := range k.GetInstances() {
		ki := kaInstance{
			Name: in.GetName(), State: in.GetState(), Interface: in.GetInterface(),
			VirtualRouterID: in.GetVirtualRouterId(), Priority: in.GetPriority(), AdvertInt: in.GetAdvertInt(),
			Nopreempt: in.GetNopreempt(), AuthPass: in.GetAuthPass(), UnicastSrcIP: in.GetUnicastSrcIp(),
			UnicastPeers: in.GetUnicastPeers(), TrackInterfaces: in.GetTrackInterfaces(),
		}
		if ki.AdvertInt == 0 {
			ki.AdvertInt = 1
		}
		if mask && ki.AuthPass != "" {
			ki.AuthPass = MaskedSecret
		}
		for _, v := range in.GetVirtualIpaddresses() {
			p, _ := parseVIP(v) // validated above
			ki.VIPs = append(ki.VIPs, p.String())
		}
		d.Instances = append(d.Instances, ki)
	}
	var b bytes.Buffer
	if err := keepalivedTmpl.Execute(&b, d); err != nil {
		return nil, err
	}
	// Defense in depth: the validated values can only produce printable
	// ASCII; anything else means a validation gap.
	for _, c := range b.Bytes() {
		if (c < ' ' && c != '\n') || c > '~' {
			return nil, errors.New("rendered keepalived configuration contains unexpected characters")
		}
	}
	return b.Bytes(), nil
}

// keepalivedState is stored at clustertools.keepalived.state_path.
type keepalivedState struct {
	SHA256 string          `json:"sha256"`
	Config json.RawMessage `json:"config"`
}

func sha(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

func keepalivedSecrets(k *agentv1.KeepalivedConfig) []string {
	var out []string
	for _, in := range k.GetInstances() {
		if p := in.GetAuthPass(); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// KeepalivedRender renders, tests and (unless dry_run) installs keepalived.conf.
func (s *Service) KeepalivedRender(ctx context.Context, op *agentv1.KeepalivedRender, progress func(string)) (*agentv1.KeepalivedRenderResult, error) {
	kc := s.cfg.Keepalived
	content, err := RenderKeepalived(op.GetConfig(), kc.MaxInstances, false)
	if err != nil {
		return nil, err
	}
	masked, err := RenderKeepalived(op.GetConfig(), kc.MaxInstances, true)
	if err != nil {
		return nil, err
	}
	secrets := keepalivedSecrets(op.GetConfig())

	unlock, err := acquire(ctx, s.keepalivedMu)
	if err != nil {
		return nil, err
	}
	defer unlock()

	res := &agentv1.KeepalivedRenderResult{Config: string(masked), Sha256: sha(content)}
	old, err := os.ReadFile(kc.ConfigPath)
	switch {
	case err == nil:
		res.Changed = !bytes.Equal(old, content)
		secrets = append(secrets, extractKeepalivedAuthPasses(old)...)
	case errors.Is(err, os.ErrNotExist):
		old, res.Changed = nil, true
	default:
		return nil, redactErr(fmt.Errorf("read %s: %w", kc.ConfigPath, err), secrets)
	}

	var oldState []byte
	var hasOldState bool
	if !op.GetDryRun() {
		oldState, err = os.ReadFile(kc.StatePath)
		switch {
		case err == nil:
			hasOldState = true
		case errors.Is(err, os.ErrNotExist):
			oldState, hasOldState = nil, false
		default:
			return nil, redactErr(fmt.Errorf("read %s: %w", kc.StatePath, err), secrets)
		}
	}

	dir := filepath.Dir(kc.ConfigPath)
	if err := os.MkdirAll(dir, 0o755); err != nil { // #nosec G301 -- /etc/keepalived is world-readable by convention; the file itself is 0600
		return nil, redactErr(err, secrets)
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(kc.ConfigPath)+".zenitdeck-*")
	if err != nil {
		return nil, redactErr(fmt.Errorf("create temporary file: %w", err), secrets)
	}
	tmpName := tmp.Name()
	keep := false
	defer func() {
		if !keep {
			_ = os.Remove(tmpName)
		}
	}()
	if err := writeAndClose(tmp, content); err != nil {
		return nil, redactErr(err, secrets)
	}

	// Config test of the candidate.
	switch {
	case kc.KeepalivedPath != "" && fileExists(kc.KeepalivedPath):
		progress("testing keepalived configuration")
		r, err := s.runWithSecrets(ctx, s.cfg.timeout(), Cmd{Path: kc.KeepalivedPath, Args: []string{"-t", "-f", tmpName}}, secrets)
		if err != nil {
			return nil, redactErr(err, secrets)
		}
		out := RedactText(strings.ReplaceAll(combined(r), tmpName, kc.ConfigPath), secrets)
		if len(out) > s.cfg.MaxOutputBytes {
			out = out[:s.cfg.MaxOutputBytes]
		}
		res.TestOutput = out
		if r.ExitCode != 0 {
			msg := RedactText(strings.ReplaceAll(lastLineRedacted(r, secrets), tmpName, kc.ConfigPath), secrets)
			return nil, fmt.Errorf("keepalived configuration test failed: %s", msg)
		}
		res.Tested = true
	case kc.RequireConfigTest:
		return nil, fmt.Errorf("keepalived binary %s not found and require_config_test is set", kc.KeepalivedPath)
	}

	if op.GetDryRun() {
		return res, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if res.Changed {
		if old != nil && kc.BackupsKept > 0 {
			bp := fmt.Sprintf("%s.zenitdeck-%s.bak", kc.ConfigPath, s.now().UTC().Format("20060102T150405.000000000Z"))
			if err := fsutil.WriteFileAtomic(bp, old, 0o600); err != nil {
				return nil, redactErr(fmt.Errorf("backup: %w", err), secrets)
			}
			res.BackupPath = bp
		}
		if err := os.Rename(tmpName, kc.ConfigPath); err != nil {
			return nil, redactErr(fmt.Errorf("install %s: %w", kc.ConfigPath, err), secrets)
		}
		keep = true
		syncDir(dir)
		res.Written = true
		if old != nil && kc.BackupsKept > 0 {
			s.pruneBackups(kc.ConfigPath, kc.BackupsKept)
		}
	}

	restoreConfig := func() error {
		if !res.Written {
			return nil
		}
		if old != nil {
			if err := fsutil.WriteFileAtomic(kc.ConfigPath, old, 0o600); err != nil {
				return fmt.Errorf("restore %s: %w", kc.ConfigPath, err)
			}
			return nil
		}
		if err := os.Remove(kc.ConfigPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove %s: %w", kc.ConfigPath, err)
		}
		syncDir(dir)
		return nil
	}
	restoreState := func() error {
		if hasOldState {
			if err := fsutil.WriteFileAtomic(kc.StatePath, oldState, 0o600); err != nil {
				return fmt.Errorf("restore %s: %w", kc.StatePath, err)
			}
			return nil
		}
		if err := os.Remove(kc.StatePath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove %s: %w", kc.StatePath, err)
		}
		syncDir(filepath.Dir(kc.StatePath))
		return nil
	}

	if err := s.saveKeepalivedState(op.GetConfig(), res.Sha256); err != nil {
		errs := []error{err}
		if rbErr := restoreConfig(); rbErr != nil {
			s.log.Warn("clustertools: keepalived config rollback failed", "path", kc.ConfigPath, "err", redactErr(rbErr, secrets))
			errs = append(errs, rbErr)
		}
		return nil, redactErr(errors.Join(errs...), secrets)
	}
	if op.GetReload() {
		progress("reloading " + kc.Unit)
		if _, err := s.runOKWithSecrets(ctx, s.cfg.timeout(), Cmd{Path: s.cfg.SystemctlPath, Args: []string{"reload-or-restart", kc.Unit}}, secrets); err != nil {
			errs := []error{err}
			if rbErr := s.rollbackKeepalived(ctx, kc, res.Written, old, restoreConfig, restoreState, secrets); rbErr != nil {
				errs = append(errs, rbErr)
			}
			return nil, redactErr(errors.Join(errs...), secrets)
		}
		res.Reloaded = true
	}
	return res, nil
}

func (s *Service) rollbackKeepalived(
	ctx context.Context,
	kc KeepalivedConf,
	written bool,
	old []byte,
	restoreConfig func() error,
	restoreState func() error,
	secrets []string,
) error {
	var errs []error
	configRestored := true
	if err := restoreConfig(); err != nil {
		configRestored = false
		s.log.Warn("clustertools: keepalived config rollback failed", "path", kc.ConfigPath, "err", redactErr(err, secrets))
		errs = append(errs, err)
	}
	if err := restoreState(); err != nil {
		s.log.Warn("clustertools: keepalived state rollback failed", "path", kc.StatePath, "err", redactErr(err, secrets))
		errs = append(errs, err)
	}
	if written && old != nil && configRestored {
		rbTimeout := s.rollbackTimeout()
		rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rbTimeout)
		defer cancel()
		if _, err := s.runOKWithSecrets(rbCtx, rbTimeout, Cmd{Path: s.cfg.SystemctlPath, Args: []string{"reload-or-restart", kc.Unit}}, secrets); err != nil {
			s.log.Warn("clustertools: keepalived reload rollback failed", "unit", kc.Unit, "err", redactErr(err, secrets))
			errs = append(errs, fmt.Errorf("rollback reload %s: %w", kc.Unit, err))
		} else {
			s.log.Info("clustertools: rolled back keepalived configuration", "path", kc.ConfigPath, "unit", kc.Unit)
		}
	}
	return errors.Join(errs...)
}

func writeAndClose(f *os.File, data []byte) error {
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}

// pruneBackups keeps the newest n backups of path (names sort by time).
func (s *Service) pruneBackups(path string, n int) {
	matches, err := filepath.Glob(path + ".zenitdeck-*.bak")
	if err != nil || len(matches) <= n {
		return
	}
	sort.Strings(matches)
	for _, m := range matches[:len(matches)-n] {
		if err := os.Remove(m); err != nil {
			s.log.Warn("clustertools: remove old keepalived backup", "path", m, "err", err)
		}
	}
}

func (s *Service) saveKeepalivedState(k *agentv1.KeepalivedConfig, digest string) error {
	c := proto.Clone(k).(*agentv1.KeepalivedConfig)
	for _, in := range c.GetInstances() {
		in.AuthPass = ""
	}
	raw, err := protojson.Marshal(c)
	if err != nil {
		return err
	}
	data, err := json.Marshal(keepalivedState{SHA256: digest, Config: raw})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.cfg.Keepalived.StatePath), 0o700); err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(s.cfg.Keepalived.StatePath, data, 0o600)
}

func (s *Service) loadKeepalivedState() (*keepalivedState, *agentv1.KeepalivedConfig, error) {
	data, err := os.ReadFile(s.cfg.Keepalived.StatePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	var st keepalivedState
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, nil, fmt.Errorf("parse %s: %w", s.cfg.Keepalived.StatePath, err)
	}
	kc := &agentv1.KeepalivedConfig{}
	if err := protojson.Unmarshal(st.Config, kc); err != nil {
		return nil, nil, fmt.Errorf("parse %s: %w", s.cfg.Keepalived.StatePath, err)
	}
	return &st, kc, nil
}

// InterfaceLister reports the addresses of a network interface.
type InterfaceLister interface {
	// Addrs returns the addresses of the interface and whether it is up;
	// an error if it does not exist.
	Addrs(name string) ([]netip.Addr, bool, error)
}

type netInterfaces struct{}

func (netInterfaces) Addrs(name string) ([]netip.Addr, bool, error) {
	ifc, err := net.InterfaceByName(name)
	if err != nil {
		return nil, false, err
	}
	addrs, err := ifc.Addrs()
	if err != nil {
		return nil, false, err
	}
	var out []netip.Addr
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok {
			if ip, ok := netip.AddrFromSlice(n.IP); ok {
				out = append(out, ip.Unmap())
			}
		}
	}
	return out, ifc.Flags&net.FlagUp != 0, nil
}

// ObserveInstance derives the VRRP state of an instance from the addresses
// present on its interface.
func ObserveInstance(in *agentv1.VrrpInstance, l InterfaceLister) *agentv1.VrrpInstanceState {
	st := &agentv1.VrrpInstanceState{
		Name: in.GetName(), Interface: in.GetInterface(), VirtualRouterId: in.GetVirtualRouterId(),
		Priority: in.GetPriority(), ConfiguredState: in.GetState(), VirtualIpaddresses: in.GetVirtualIpaddresses(),
	}
	addrs, up, err := l.Addrs(in.GetInterface())
	if err != nil || !up {
		st.ObservedState = "FAULT"
		return st
	}
	have := map[netip.Addr]bool{}
	for _, a := range addrs {
		have[a] = true
	}
	for _, v := range in.GetVirtualIpaddresses() {
		p, err := parseVIP(v)
		if err == nil && have[p.Addr()] {
			st.PresentAddresses = append(st.PresentAddresses, v)
		}
	}
	switch len(st.PresentAddresses) {
	case 0:
		st.ObservedState = "BACKUP"
	case len(in.GetVirtualIpaddresses()):
		st.ObservedState = "MASTER"
	default:
		st.ObservedState = "PARTIAL"
	}
	return st
}

// KeepalivedStatus reports the service state and the observed VRRP state of
// the instances of the last configuration rendered by the agent.
func (s *Service) KeepalivedStatus(ctx context.Context) (*agentv1.KeepalivedState, error) {
	kc := s.cfg.Keepalived
	out := &agentv1.KeepalivedState{ConfigPath: kc.ConfigPath, Installed: kc.KeepalivedPath != "" && fileExists(kc.KeepalivedPath)}
	r, err := s.run(ctx, s.cfg.timeout(), Cmd{Path: s.cfg.SystemctlPath, Args: []string{"is-active", kc.Unit}})
	if err != nil {
		return nil, err
	}
	out.ActiveState = firstWord(r.Stdout, "unknown")
	r, err = s.run(ctx, s.cfg.timeout(), Cmd{Path: s.cfg.SystemctlPath, Args: []string{"is-enabled", kc.Unit}})
	if err != nil {
		return nil, err
	}
	out.Enabled = firstWord(r.Stdout, "") == "enabled"
	if data, err := os.ReadFile(kc.ConfigPath); err == nil {
		out.ConfigSha256 = sha(data)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read %s: %w", kc.ConfigPath, err)
	}
	st, cfg, err := s.loadKeepalivedState()
	if err != nil {
		return nil, err
	}
	if st == nil {
		return out, nil
	}
	out.Managed = out.ConfigSha256 != "" && st.SHA256 == out.ConfigSha256
	for _, in := range cfg.GetInstances() {
		out.Instances = append(out.Instances, ObserveInstance(in, s.ifaces))
	}
	return out, nil
}

func firstWord(b []byte, def string) string {
	if f := strings.Fields(string(b)); len(f) > 0 {
		return f[0]
	}
	return def
}
