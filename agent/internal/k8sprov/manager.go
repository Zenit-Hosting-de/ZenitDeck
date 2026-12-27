package k8sprov

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/pkgmgr"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// ErrBusy is returned while another Kubernetes operation runs.
var ErrBusy = errors.New("another kubernetes operation is running")

// ProgressFunc reports progress. Messages never contain secrets.
type ProgressFunc func(message string, percent uint32)

// Manager executes the Kubernetes provisioning operations on the host.
type Manager struct {
	Cfg      Config
	Sys      *pkgmgr.System
	Probe    Probe
	Download Downloader
	// Arch overrides the host architecture (tests); "" = runtime.GOARCH.
	Arch string
	// Now returns the current time; nil = time.Now.
	Now func() time.Time
	// Kill terminates a process on uninstall; nil sends SIGKILL.
	Kill func(pid int) error

	mu sync.Mutex
}

// New returns a manager for the host (sys nil) with the HTTPS downloader.
func New(cfg Config, sys *pkgmgr.System) (*Manager, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if sys == nil {
		sys = pkgmgr.HostSystem()
	}
	dl, err := NewHTTPDownloader(cfg.CABundle)
	if err != nil {
		return nil, err
	}
	return &Manager{Cfg: cfg, Sys: sys, Probe: NewHostProbe(sys), Download: dl}, nil
}

// Validate checks an action against the configuration.
func (m *Manager) Validate(a *agentv1.KubernetesAction) error { return ValidateAction(&m.Cfg, a) }

func (m *Manager) lock() error {
	if !m.mu.TryLock() {
		return ErrBusy
	}
	return nil
}

func (m *Manager) p(s string) string { return filepath.Join(m.Sys.Root, s) }

func (m *Manager) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func (m *Manager) arch() string {
	if m.Arch != "" {
		return m.Arch
	}
	return runtime.GOARCH
}

func (m *Manager) layout(name string) layout {
	dc, _ := m.Cfg.Distro(name)
	return layout{name: name, cfg: dc}
}

func (m *Manager) exists(p string) bool {
	_, err := os.Lstat(m.p(p))
	return err == nil
}

func (m *Manager) seconds(n int) time.Duration { return time.Duration(n) * time.Second }

// run starts an absolute program (path relative to the root).
func (m *Manager) run(ctx context.Context, timeout time.Duration, prog string, args []string, env []string) (pkgmgr.Result, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return m.Sys.Runner.Run(ctx, pkgmgr.Command{Path: m.p(prog), Args: args, Env: env})
}

// tool runs a program from the fixed search path.
func (m *Manager) tool(ctx context.Context, timeout time.Duration, name string, args ...string) (pkgmgr.Result, error) {
	p, ok := m.Sys.LookPath(name)
	if !ok {
		return pkgmgr.Result{}, &pkgmgr.MissingProgramError{Name: name}
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return m.Sys.Runner.Run(ctx, pkgmgr.Command{Path: p, Args: args})
}

func cmdErr(what string, res pkgmgr.Result, err error) error {
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("%s failed (exit %d): %s", what, res.ExitCode, tail(res.Stderr+"\n"+res.Stdout, 5, 600))
	}
	return nil
}

// tail returns the last n non-empty lines of s, at most limit bytes.
func tail(s string, n, limit int) string {
	var lines []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	out := strings.Join(lines, " | ")
	if len(out) > limit {
		out = "..." + out[len(out)-limit:]
	}
	return out
}

func (m *Manager) systemctl(ctx context.Context, timeout time.Duration, args ...string) error {
	res, err := m.tool(ctx, timeout, "systemctl", args...)
	return cmdErr("systemctl "+strings.Join(args, " "), res, err)
}

// unitState returns the systemd ActiveState of unit ("unknown" on errors).
func (m *Manager) unitState(ctx context.Context, unit string) string {
	res, err := m.tool(ctx, m.seconds(m.Cfg.CommandTimeoutSeconds), "systemctl", "show", "-p", "ActiveState", "--value", unit)
	if err != nil || res.ExitCode != 0 {
		return "unknown"
	}
	s := strings.TrimSpace(res.Stdout)
	if s == "" || len(s) > 32 {
		return "unknown"
	}
	return s
}

func running(state string) bool {
	return state == "active" || state == "activating" || state == "reloading" || state == "deactivating"
}

// installation is a detected k3s/RKE2 installation.
type installation struct {
	distro   string
	role     string
	version  string
	unit     string
	state    string
	foreign  bool // config.yaml exists and was not written by ZenitDeck
	nodeName string
}

// unitDirs are searched for units of installations made without ZenitDeck.
func (m *Manager) unitCandidates(l layout, role string) []string {
	return []string{
		l.unitPath(role),
		path.Join(l.cfg.InstallDir, "lib/systemd/system", l.unit(role)),
		path.Join("/usr/lib/systemd/system", l.unit(role)),
	}
}

func (m *Manager) unitExists(l layout, role string) bool {
	for _, p := range m.unitCandidates(l, role) {
		if m.exists(p) {
			return true
		}
	}
	return false
}

// detect finds an installed distribution (nil if none).
func (m *Manager) detect(ctx context.Context) (*installation, error) {
	var found []*installation
	for _, name := range []string{DistroK3s, DistroRKE2} {
		l := m.layout(name)
		srv, agt := m.unitExists(l, RoleServer), m.unitExists(l, RoleAgent)
		if !m.exists(l.binary()) && !srv && !agt {
			continue
		}
		in := &installation{distro: name, role: RoleServer}
		switch {
		case srv && agt:
			// The RKE2 tarball ships both units: take the running one.
			if running(m.unitState(ctx, l.unit(RoleAgent))) && !running(m.unitState(ctx, l.unit(RoleServer))) {
				in.role = RoleAgent
			}
		case agt:
			in.role = RoleAgent
		}
		in.unit = l.unit(in.role)
		in.state = m.unitState(ctx, in.unit)
		if m.exists(l.binary()) {
			res, err := m.run(ctx, m.seconds(m.Cfg.CommandTimeoutSeconds), l.binary(), []string{"--version"}, nil)
			if err == nil && res.ExitCode == 0 {
				in.version = parseInstalledVersion(res.Stdout)
			}
		}
		if data, err := os.ReadFile(m.p(l.configFile())); err == nil {
			first, _, _ := strings.Cut(string(data), "\n")
			in.foreign = first != ManagedHeader
			in.nodeName = configValue(string(data), "node-name")
		}
		found = append(found, in)
	}
	switch len(found) {
	case 0:
		return nil, nil
	case 1:
		return found[0], nil
	}
	return nil, errors.New("both k3s and rke2 are installed")
}

// configValue reads a quoted scalar written by RenderConfig.
func configValue(cfg, key string) string {
	for _, line := range strings.Split(cfg, "\n") {
		if v, ok := strings.CutPrefix(line, key+": "); ok {
			if uq, err := strconv.Unquote(v); err == nil && dnsLabelRe.MatchString(uq) {
				return uq
			}
		}
	}
	return ""
}

// require returns the installation of distro (and role, if not "").
func (m *Manager) require(ctx context.Context, distro, role string) (*installation, error) {
	in, err := m.detect(ctx)
	if err != nil {
		return nil, err
	}
	if in == nil || in.distro != distro {
		return nil, fmt.Errorf("%s is not installed", distro)
	}
	if role != "" && in.role != role {
		return nil, fmt.Errorf("operation requires a %s %s node, this is a %s node", distro, role, in.role)
	}
	return in, nil
}

// ---------------------------------------------------------------------------
// Preflight
// ---------------------------------------------------------------------------

func protoName(p agentv1.KubernetesPortProtocol) string {
	if p == agentv1.KubernetesPortProtocol_KUBERNETES_PORT_PROTOCOL_UDP {
		return "udp"
	}
	return "tcp"
}

// Preflight checks the host.
func (m *Manager) Preflight(ctx context.Context, op *agentv1.KubernetesPreflight) (*agentv1.KubernetesPreflightResult, error) {
	if err := m.lock(); err != nil {
		return nil, err
	}
	defer m.mu.Unlock()
	name, _ := distroName(op.GetDistribution())
	role, _ := roleName(op.GetRole())
	l := m.layout(name)
	res := &agentv1.KubernetesPreflightResult{}
	check := func(n string, st agentv1.KubernetesCheckStatus, msg string) {
		res.Checks = append(res.Checks, &agentv1.KubernetesCheck{Name: n, Status: st, Message: msg})
	}
	const (
		ok   = agentv1.KubernetesCheckStatus_KUBERNETES_CHECK_STATUS_OK
		warn = agentv1.KubernetesCheckStatus_KUBERNETES_CHECK_STATUS_WARNING
		fail = agentv1.KubernetesCheckStatus_KUBERNETES_CHECK_STATUS_FAILED
	)
	softFail := func(hard bool) agentv1.KubernetesCheckStatus {
		if hard {
			return fail
		}
		return warn
	}
	pr := m.Probe

	// OS
	if osi, err := pr.OS(); err != nil {
		check("os", warn, "cannot read os-release")
	} else {
		res.OsId, res.OsVersion = osi.ID, osi.Version
		supported := contains(m.Cfg.SupportedOS, osi.ID)
		for _, l := range osi.IDLike {
			supported = supported || contains(m.Cfg.SupportedOS, l)
		}
		if supported {
			check("os", ok, osi.ID+" "+osi.Version)
		} else {
			check("os", warn, "operating system "+osi.ID+" is not in the supported list")
		}
	}
	// Architecture
	res.Arch = pr.Arch()
	if supportedArch(res.Arch) {
		check("arch", ok, res.Arch)
	} else {
		check("arch", fail, "no release artifacts for architecture "+res.Arch)
	}
	// Kernel
	if k, err := pr.Kernel(); err != nil {
		check("kernel", warn, "cannot read kernel version")
	} else {
		res.Kernel = k
		wantMaj, wantMin, _ := parseMajorMinor(m.Cfg.MinKernel)
		maj, mnr, parsed := parseMajorMinor(k)
		switch {
		case !parsed:
			check("kernel", warn, "cannot parse kernel version")
		case m.Cfg.MinKernel != "" && (maj < wantMaj || (maj == wantMaj && mnr < wantMin)):
			check("kernel", warn, "kernel older than "+m.Cfg.MinKernel)
		default:
			check("kernel", ok, k)
		}
	}
	// Swap
	if total, err := pr.SwapTotal(); err != nil {
		check("swap", warn, "cannot read /proc/swaps")
	} else {
		res.SwapTotalBytes, res.SwapEnabled = total, total > 0
		if total > 0 {
			check("swap", softFail(m.Cfg.SwapFails), "swap is enabled")
		} else {
			check("swap", ok, "swap is off")
		}
	}
	// Time sync
	if svc, synced, err := pr.TimeSync(ctx); err != nil {
		check("time_sync", warn, "cannot determine time synchronization")
	} else {
		res.TimeSyncService, res.TimeSynchronized = svc, synced
		if synced {
			check("time_sync", ok, "synchronized ("+svc+")")
		} else {
			check("time_sync", softFail(m.Cfg.TimeSyncFails), "clock is not synchronized")
		}
	}
	// Ports
	ports := op.GetPorts()
	if len(ports) == 0 {
		specs := l.cfg.ServerPorts
		if role == RoleAgent {
			specs = l.cfg.AgentPorts
		}
		for _, s := range specs {
			pp := agentv1.KubernetesPortProtocol_KUBERNETES_PORT_PROTOCOL_TCP
			if s.Protocol == "udp" {
				pp = agentv1.KubernetesPortProtocol_KUBERNETES_PORT_PROTOCOL_UDP
			}
			ports = append(ports, &agentv1.KubernetesPort{Port: uint32(s.Port), To: uint32(s.To), Protocol: pp})
		}
	}
	if tcp, udp, err := pr.PortsInUse(); err != nil {
		check("ports", warn, "cannot read listening sockets")
	} else {
		var busy []string
		for _, p := range ports {
			used := tcp
			if p.GetProtocol() == agentv1.KubernetesPortProtocol_KUBERNETES_PORT_PROTOCOL_UDP {
				used = udp
			}
			free := true
			to := p.GetTo()
			if to == 0 {
				to = p.GetPort()
			}
			for n := p.GetPort(); n <= to; n++ {
				if used[n] {
					free = false
					busy = append(busy, strconv.Itoa(int(n))+"/"+protoName(p.GetProtocol()))
				}
			}
			res.Ports = append(res.Ports, &agentv1.KubernetesPortCheck{Port: p, Free: free})
		}
		if len(busy) > 0 {
			check("ports", fail, "ports in use: "+strings.Join(busy, ", "))
		} else {
			check("ports", ok, strconv.Itoa(len(ports))+" port entries free")
		}
	}
	// Existing installation
	if in, err := m.detect(ctx); err != nil {
		check("existing_install", fail, err.Error())
	} else if in != nil {
		res.ExistingInstall = &agentv1.KubernetesExistingInstall{
			Distribution: distroEnum(in.distro), Role: roleEnum(in.role), Version: in.version, UnitState: in.state,
		}
		check("existing_install", fail, fmt.Sprintf("%s %s (%s) is already installed", in.distro, in.version, in.role))
	} else {
		check("existing_install", ok, "no k3s or RKE2 installation found")
	}
	// cgroups
	if v, ctl, err := pr.Cgroup(); err != nil {
		check("cgroup", warn, "cannot determine cgroup version")
	} else {
		res.CgroupVersion = uint32(v)
		for _, want := range m.Cfg.CgroupControllers {
			if !contains(ctl, want) {
				res.CgroupMissingControllers = append(res.CgroupMissingControllers, want)
			}
		}
		switch {
		case len(res.CgroupMissingControllers) > 0:
			check("cgroup", fail, "missing cgroup controllers: "+strings.Join(res.CgroupMissingControllers, ", "))
		case v == 1:
			check("cgroup", warn, "cgroup v1 is deprecated by Kubernetes")
		default:
			check("cgroup", ok, "cgroup v"+strconv.Itoa(v))
		}
	}
	// Resources
	need := m.Cfg.Server
	if role == RoleAgent {
		need = m.Cfg.Agent
	}
	res.CpuCount = uint32(pr.CPUCount())
	if int(res.CpuCount) < need.MinCPU {
		check("cpu", fail, fmt.Sprintf("%d CPUs, %d required", res.CpuCount, need.MinCPU))
	} else {
		check("cpu", ok, fmt.Sprintf("%d CPUs", res.CpuCount))
	}
	if mem, err := pr.MemoryTotal(); err != nil {
		check("memory", warn, "cannot read memory size")
	} else {
		res.MemoryTotalBytes = mem
		if mem < uint64(need.MinMemoryMiB)<<20 {
			check("memory", fail, fmt.Sprintf("%d MiB memory, %d MiB required", mem>>20, need.MinMemoryMiB))
		} else {
			check("memory", ok, fmt.Sprintf("%d MiB memory", mem>>20))
		}
	}
	if free, err := pr.DiskFree(path.Dir(l.cfg.DataDir)); err != nil {
		check("disk", warn, "cannot determine free disk space")
	} else {
		res.DiskFreeBytes = free
		if free < uint64(need.MinDiskMiB)<<20 {
			check("disk", warn, fmt.Sprintf("%d MiB free, %d MiB recommended", free>>20, need.MinDiskMiB))
		} else {
			check("disk", ok, fmt.Sprintf("%d MiB free", free>>20))
		}
	}
	res.Passed = true
	for _, c := range res.Checks {
		if c.Status == fail {
			res.Passed = false
		}
	}
	return res, nil
}

// ---------------------------------------------------------------------------
// Install / upgrade
// ---------------------------------------------------------------------------

// writeFrom writes r atomically to dst (absolute path including root).
func writeFrom(r io.Reader, dst string, perm os.FileMode) error {
	//nolint:gosec // bin/, share/ and unit directories must stay world-readable
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), "."+filepath.Base(dst)+".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := io.Copy(tmp, r); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Rename(name, dst); err != nil {
		_ = os.Remove(name)
		return err
	}
	return nil
}

func copyFile(src, dst string, perm os.FileMode) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	return writeFrom(f, dst, perm)
}

func fileSHA256(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// rke2TarEntry returns the permission of an allowed RKE2 tarball entry.
func rke2TarEntry(name string) (os.FileMode, bool) {
	switch name {
	case "bin/rke2", "bin/rke2-killall.sh", "bin/rke2-uninstall.sh":
		return 0o755, true
	}
	if strings.HasPrefix(name, "share/rke2/") && !strings.Contains(name, "..") && artifactPathRe(name) {
		return 0o644, true
	}
	return 0, false
}

func artifactPathRe(name string) bool {
	for _, part := range strings.Split(name, "/") {
		if !artifactNameRe.MatchString(part) {
			return false
		}
	}
	return true
}

// extractRKE2 installs the allowlisted files of the RKE2 tarball below
// installDir (absolute, including root).
func extractRKE2(tarball, installDir string, limit int64) error {
	f, err := os.Open(tarball)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("rke2 tarball: %w", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	var total int64
	found := false
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("rke2 tarball: %w", err)
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		name := path.Clean(strings.TrimPrefix(h.Name, "./"))
		perm, ok := rke2TarEntry(name)
		if !ok {
			continue
		}
		if h.Size < 0 || limit < 0 || h.Size > limit || total > limit-h.Size {
			return errors.New("rke2 tarball: content too large")
		}
		total += h.Size
		if err := writeFrom(io.LimitReader(tr, h.Size), filepath.Join(installDir, filepath.FromSlash(name)), perm); err != nil {
			return fmt.Errorf("install %s: %w", name, err)
		}
		if name == "bin/rke2" {
			found = true
		}
	}
	if !found {
		return errors.New("rke2 tarball does not contain bin/rke2")
	}
	return nil
}

// installArtifacts downloads, verifies and installs the binary (and the
// airgap images). Returns the SHA-256 of the installed binary.
func (m *Manager) installArtifacts(ctx context.Context, l layout, version string, airgap bool, progress ProgressFunc) (string, error) {
	arch := m.arch()
	if !supportedArch(arch) {
		return "", fmt.Errorf("no release artifacts for architecture %s", arch)
	}
	f := &fetcher{dl: m.Download, cfg: &m.Cfg, dc: l.cfg, version: version, dir: m.p(path.Join(m.Cfg.StateDir, "downloads"))}
	progress(fmt.Sprintf("downloading %s %s checksums", l.name, version), 5)
	if err := f.loadChecksums(ctx, l.checksumFile(arch)); err != nil {
		return "", err
	}
	progress(fmt.Sprintf("downloading %s %s", l.name, version), 10)
	file, sum, err := f.fetch(ctx, l.artifact(arch))
	if err != nil {
		return "", err
	}
	defer os.Remove(file)
	var images string
	if airgap {
		progress(fmt.Sprintf("downloading %s %s airgap images", l.name, version), 30)
		images, _, err = f.fetch(ctx, l.airgapArtifact(arch))
		if err != nil {
			return "", err
		}
		defer os.Remove(images)
	}
	progress("installing binary", 50)
	if l.name == DistroK3s {
		if err := copyFile(file, m.p(l.binary()), 0o755); err != nil {
			return "", fmt.Errorf("install binary: %w", err)
		}
	} else {
		if err := extractRKE2(file, m.p(l.cfg.InstallDir), m.Cfg.MaxArtifactBytes*4); err != nil {
			return "", err
		}
		if sum, err = fileSHA256(m.p(l.binary())); err != nil {
			return "", err
		}
	}
	if images != "" {
		if err := copyFile(images, m.p(path.Join(l.imagesDir(), l.airgapArtifact(arch))), 0o644); err != nil {
			return "", fmt.Errorf("install airgap images: %w", err)
		}
	}
	return sum, nil
}

// writeIfChanged writes data to p (relative to root) unless it has that
// content already.
func (m *Manager) writeIfChanged(p string, data []byte, perm os.FileMode) (bool, error) {
	if old, err := os.ReadFile(m.p(p)); err == nil && string(old) == string(data) {
		if fi, err := os.Stat(m.p(p)); err == nil && fi.Mode().Perm() == perm {
			return false, nil
		}
	}
	if err := writeFrom(strings.NewReader(string(data)), m.p(p), perm); err != nil {
		return false, fmt.Errorf("write %s: %w", p, err)
	}
	return true, nil
}

// InstallRequest is an install of a server or agent node.
type InstallRequest struct {
	Distro  string
	Role    string
	Version string
	Params  NodeParams
	Airgap  bool
}

// Install installs (or re-applies the configuration of) a node.
// Idempotent: a node of the same distribution, role and version gets its
// configuration rewritten and is restarted only if something changed.
func (m *Manager) Install(ctx context.Context, req InstallRequest, progress ProgressFunc) (*agentv1.KubernetesInstallResult, error) {
	if err := m.lock(); err != nil {
		return nil, err
	}
	defer m.mu.Unlock()
	if progress == nil {
		progress = func(string, uint32) {}
	}
	l := m.layout(req.Distro)
	in, err := m.detect(ctx)
	if err != nil {
		return nil, err
	}
	res := &agentv1.KubernetesInstallResult{
		Distribution: distroEnum(req.Distro), Role: roleEnum(req.Role), Version: req.Version, Unit: l.unit(req.Role),
	}
	needBinary := true
	if in != nil {
		switch {
		case in.distro != req.Distro:
			return nil, fmt.Errorf("%s is already installed", in.distro)
		case in.role != req.Role:
			return nil, fmt.Errorf("%s is already installed as %s", in.distro, in.role)
		case in.foreign:
			return nil, fmt.Errorf("existing %s installation was not made by ZenitDeck", in.distro)
		case in.version != "" && in.version != req.Version:
			return nil, fmt.Errorf("%s %s is installed; use upgrade to change the version", in.distro, in.version)
		}
		needBinary = in.version == ""
	}
	if needBinary {
		sum, err := m.installArtifacts(ctx, l, req.Version, req.Airgap, progress)
		if err != nil {
			return nil, err
		}
		res.BinarySha256, res.Changed = sum, true
	} else if sum, err := fileSHA256(m.p(l.binary())); err == nil {
		res.BinarySha256 = sum
	}
	// From here on the node is changed: finish even if the action ends.
	ctx = context.WithoutCancel(ctx)
	progress("writing configuration", 60)
	//nolint:gosec // like the distribution itself; config.yaml is 0600
	if err := os.MkdirAll(m.p(l.cfg.ConfigDir), 0o755); err != nil {
		return nil, err
	}
	changed, err := m.writeIfChanged(l.configFile(), RenderConfig(req.Distro, req.Role, req.Params), 0o600)
	if err != nil {
		return nil, err
	}
	res.Changed = res.Changed || changed
	unitChanged, err := m.writeIfChanged(l.unitPath(req.Role), RenderUnit(req.Distro, req.Role, l.binary()), 0o644)
	if err != nil {
		return nil, err
	}
	res.Changed = res.Changed || unitChanged
	timeout := m.seconds(m.Cfg.CommandTimeoutSeconds)
	if unitChanged {
		if err := m.systemctl(ctx, timeout, "daemon-reload"); err != nil {
			return nil, err
		}
	}
	if err := m.systemctl(ctx, timeout, "enable", res.Unit); err != nil {
		return nil, err
	}
	state := m.unitState(ctx, res.Unit)
	if res.Changed || state != "active" {
		progress("starting "+res.Unit, 70)
		if err := m.systemctl(ctx, m.seconds(m.Cfg.StartTimeoutSeconds), "restart", res.Unit); err != nil {
			return nil, err
		}
		res.Changed = true
	}
	res.UnitState = m.unitState(ctx, res.Unit)
	progress("done", 100)
	return res, nil
}

// Upgrade replaces the binary with version and restarts the node.
func (m *Manager) Upgrade(ctx context.Context, op *agentv1.KubernetesUpgrade, progress ProgressFunc) (*agentv1.KubernetesInstallResult, error) {
	if err := m.lock(); err != nil {
		return nil, err
	}
	defer m.mu.Unlock()
	if progress == nil {
		progress = func(string, uint32) {}
	}
	name, _ := distroName(op.GetDistribution())
	in, err := m.require(ctx, name, "")
	if err != nil {
		return nil, err
	}
	if in.foreign {
		return nil, fmt.Errorf("existing %s installation was not made by ZenitDeck", name)
	}
	cur, err := ParseVersion(name, in.version)
	if err != nil {
		return nil, fmt.Errorf("cannot determine installed version: %w", err)
	}
	target, _ := ParseVersion(name, op.GetVersion())
	l := m.layout(name)
	res := &agentv1.KubernetesInstallResult{
		Distribution: op.GetDistribution(), Role: roleEnum(in.role), Version: target.Raw, Unit: in.unit,
	}
	switch c := target.Compare(cur); {
	case c == 0:
		res.UnitState = in.state
		res.BinarySha256, _ = fileSHA256(m.p(l.binary()))
		return res, nil
	case c < 0:
		return nil, fmt.Errorf("downgrade from %s to %s is not supported", cur.Raw, target.Raw)
	case target.Major != cur.Major || target.Minor > cur.Minor+1:
		return nil, fmt.Errorf("upgrade from %s to %s skips a minor version", cur.Raw, target.Raw)
	}
	sum, err := m.installArtifacts(ctx, l, target.Raw, op.GetAirgapImages(), progress)
	if err != nil {
		return nil, err
	}
	ctx = context.WithoutCancel(ctx)
	progress("restarting "+in.unit, 70)
	if err := m.systemctl(ctx, m.seconds(m.Cfg.StartTimeoutSeconds), "restart", in.unit); err != nil {
		return nil, err
	}
	res.BinarySha256, res.Changed = sum, true
	res.UnitState = m.unitState(ctx, in.unit)
	progress("done", 100)
	return res, nil
}

// ---------------------------------------------------------------------------
// Uninstall
// ---------------------------------------------------------------------------

// unescapeMount decodes the octal escapes of /proc/self/mounts.
func unescapeMount(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+4 <= len(s) {
			if v, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(v))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// mountsBelow returns the mount points below any of prefixes, deepest first.
func mountsBelow(mounts string, prefixes []string) []string {
	var out []string
	for _, line := range strings.Split(mounts, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		mp := unescapeMount(f[1])
		for _, p := range prefixes {
			if mp == p || strings.HasPrefix(mp, strings.TrimSuffix(p, "/")+"/") || (strings.HasSuffix(p, "-") && strings.HasPrefix(mp, p)) {
				out = append(out, mp)
				break
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return len(out[i]) > len(out[j]) })
	return out
}

// Uninstall stops the node and removes the distribution.
func (m *Manager) Uninstall(ctx context.Context, op *agentv1.KubernetesUninstall, progress ProgressFunc) (*agentv1.KubernetesInstallResult, error) {
	if err := m.lock(); err != nil {
		return nil, err
	}
	defer m.mu.Unlock()
	if progress == nil {
		progress = func(string, uint32) {}
	}
	name, _ := distroName(op.GetDistribution())
	l := m.layout(name)
	in, err := m.detect(ctx)
	if err != nil {
		return nil, err
	}
	res := &agentv1.KubernetesInstallResult{Distribution: op.GetDistribution(), UnitState: "removed"}
	if in == nil {
		return res, nil
	}
	if in.distro != name {
		return nil, fmt.Errorf("installed distribution is %s, not %s", in.distro, name)
	}
	res.Role, res.Version, res.Unit, res.Changed = roleEnum(in.role), in.version, in.unit, true
	ctx = context.WithoutCancel(ctx)
	timeout := m.seconds(m.Cfg.StartTimeoutSeconds)
	progress("stopping "+name, 10)
	for _, role := range []string{RoleServer, RoleAgent} {
		if !m.unitExists(l, role) {
			continue
		}
		if err := m.systemctl(ctx, timeout, "disable", "--now", l.unit(role)); err != nil {
			return nil, err
		}
	}
	progress("stopping containers", 30)
	m.killBelow(path.Join(l.cfg.DataDir, "data") + "/")
	progress("unmounting", 40)
	mounts, err := os.ReadFile(m.p("/proc/self/mounts"))
	if err != nil {
		return nil, fmt.Errorf("read /proc/self/mounts: %w (nothing was deleted)", err)
	}
	prefixes := []string{"/run/k3s", l.cfg.DataDir, l.cfg.ConfigDir, "/var/lib/kubelet/pods", "/var/lib/kubelet/plugins", "/run/netns/cni-"}
	prefixes = append(prefixes, l.cfg.RemovePaths...)
	for _, mp := range mountsBelow(string(mounts), prefixes) {
		res, err := m.tool(ctx, m.seconds(m.Cfg.CommandTimeoutSeconds), "umount", "-l", mp)
		if err := cmdErr("umount "+mp, res, err); err != nil {
			return nil, fmt.Errorf("%w (nothing was deleted)", err)
		}
	}
	progress("removing network interfaces", 50)
	for _, iface := range m.Cfg.CleanupInterfaces {
		if !m.exists(path.Join("/sys/class/net", iface)) {
			continue
		}
		res, err := m.tool(ctx, m.seconds(m.Cfg.CommandTimeoutSeconds), "ip", "link", "delete", iface)
		if err := cmdErr("ip link delete "+iface, res, err); err != nil {
			return nil, err
		}
	}
	progress("removing files", 70)
	remove := []string{l.binary(), l.cfg.ConfigDir, l.cfg.DataDir}
	if name == DistroRKE2 {
		remove = append(remove,
			path.Join(l.cfg.InstallDir, "bin/rke2-killall.sh"), path.Join(l.cfg.InstallDir, "bin/rke2-uninstall.sh"),
			path.Join(l.cfg.InstallDir, "share/rke2"))
	}
	for _, role := range []string{RoleServer, RoleAgent} {
		remove = append(remove, l.unitPath(role), path.Join(l.cfg.InstallDir, "lib/systemd/system", l.unit(role)))
	}
	remove = append(remove, l.cfg.RemovePaths...)
	for _, p := range remove {
		if err := os.RemoveAll(m.p(p)); err != nil {
			return nil, fmt.Errorf("remove %s: %w", p, err)
		}
	}
	if err := m.systemctl(ctx, m.seconds(m.Cfg.CommandTimeoutSeconds), "daemon-reload"); err != nil {
		return nil, err
	}
	progress("done", 100)
	return res, nil
}

// killBelow kills processes whose executable lies below prefix (container
// shims of the distribution survive the unit stop because of KillMode=process).
func (m *Manager) killBelow(prefix string) {
	entries, err := os.ReadDir(m.p("/proc"))
	if err != nil {
		return
	}
	kill := m.Kill
	if kill == nil {
		kill = func(pid int) error { return syscall.Kill(pid, syscall.SIGKILL) }
	}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 1 || pid == os.Getpid() {
			continue
		}
		exe, err := os.Readlink(m.p(path.Join("/proc", e.Name(), "exe")))
		if err != nil {
			continue
		}
		if strings.HasPrefix(exe, prefix) {
			_ = kill(pid)
		}
	}
}

// ---------------------------------------------------------------------------
// Token, status, service control
// ---------------------------------------------------------------------------

// ReadJoinToken returns the server token of a server node.
func (m *Manager) ReadJoinToken(ctx context.Context, op *agentv1.KubernetesReadJoinToken) (*agentv1.KubernetesJoinToken, error) {
	if err := m.lock(); err != nil {
		return nil, err
	}
	defer m.mu.Unlock()
	name, _ := distroName(op.GetDistribution())
	if _, err := m.require(ctx, name, RoleServer); err != nil {
		return nil, err
	}
	l := m.layout(name)
	data, err := os.ReadFile(m.p(l.tokenFile()))
	if err != nil {
		return nil, errors.New("join token not available (server not initialized yet?)")
	}
	tok := strings.TrimSpace(string(data))
	if ValidateToken(tok) != nil {
		// Never echo the file content.
		return nil, errors.New("join token file has an unexpected format")
	}
	return &agentv1.KubernetesJoinToken{Distribution: op.GetDistribution(), Token: tok}, nil
}

// NodeStatus reports the installation.
func (m *Manager) NodeStatus(ctx context.Context) (*agentv1.KubernetesNodeStatus, error) {
	if err := m.lock(); err != nil {
		return nil, err
	}
	defer m.mu.Unlock()
	in, err := m.detect(ctx)
	if err != nil {
		return nil, err
	}
	if in == nil {
		return &agentv1.KubernetesNodeStatus{}, nil
	}
	st := &agentv1.KubernetesNodeStatus{
		Installed: true, Distribution: distroEnum(in.distro), Role: roleEnum(in.role), Version: in.version,
		Unit: in.unit, UnitState: in.state, NodeName: in.nodeName,
		ManagedConfig: !in.foreign && m.exists(m.layout(in.distro).configFile()),
	}
	if in.role == RoleServer && in.state == "active" {
		res, err := m.kubectl(ctx, m.layout(in.distro), "get", "--raw", "/readyz")
		st.ApiReady = err == nil && res.ExitCode == 0 && strings.TrimSpace(res.Stdout) == "ok"
	}
	return st, nil
}

func (m *Manager) kubectl(ctx context.Context, l layout, args ...string) (pkgmgr.Result, error) {
	prog, lead := l.kubectl()
	if !m.exists(prog) {
		return pkgmgr.Result{}, errors.New("kubectl of the distribution not found")
	}
	all := append(append(append([]string(nil), lead...), "--kubeconfig", m.p(l.kubeconfig())), args...)
	return m.run(ctx, m.seconds(m.Cfg.CommandTimeoutSeconds), prog, all, nil)
}

// ServiceControl starts, stops or restarts the unit.
func (m *Manager) ServiceControl(ctx context.Context, op *agentv1.KubernetesServiceControl) (*agentv1.KubernetesInstallResult, error) {
	if err := m.lock(); err != nil {
		return nil, err
	}
	defer m.mu.Unlock()
	name, _ := distroName(op.GetDistribution())
	in, err := m.require(ctx, name, "")
	if err != nil {
		return nil, err
	}
	ctx = context.WithoutCancel(ctx)
	if err := m.systemctl(ctx, m.seconds(m.Cfg.StartTimeoutSeconds), serviceVerb(op.GetOperation()), in.unit); err != nil {
		return nil, err
	}
	return &agentv1.KubernetesInstallResult{
		Distribution: op.GetDistribution(), Role: roleEnum(in.role), Version: in.version, Unit: in.unit,
		UnitState: m.unitState(ctx, in.unit), Changed: true,
	}, nil
}

// ---------------------------------------------------------------------------
// etcd snapshots and restore
// ---------------------------------------------------------------------------

// s3Args returns the flags and environment for an S3 target. Credentials go
// into the environment (AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY, read by
// the distribution), never onto the world-readable command line.
func s3Args(s *agentv1.KubernetesS3Config) ([]string, []string) {
	if s == nil {
		return nil, nil
	}
	args := []string{"--etcd-s3", "--etcd-s3-endpoint=" + s.GetEndpoint(), "--etcd-s3-bucket=" + s.GetBucket()}
	if s.GetFolder() != "" {
		args = append(args, "--etcd-s3-folder="+s.GetFolder())
	}
	if s.GetRegion() != "" {
		args = append(args, "--etcd-s3-region="+s.GetRegion())
	}
	if s.GetInsecureHttp() {
		args = append(args, "--etcd-s3-insecure")
	}
	var env []string
	if s.GetAccessKey() != "" {
		env = append(env, "AWS_ACCESS_KEY_ID="+s.GetAccessKey(), "AWS_SECRET_ACCESS_KEY="+s.GetSecretKey())
	}
	return args, env
}

// MaxSnapshots bounds the listed snapshots.
const MaxSnapshots = 1000

// ParseSnapshotList parses the table of "etcd-snapshot ls"
// (Name Location Size Created).
func ParseSnapshotList(out string) []*agentv1.KubernetesEtcdSnapshotInfo {
	var list []*agentv1.KubernetesEtcdSnapshotInfo
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) != 4 || f[0] == "Name" {
			continue
		}
		size, err := strconv.ParseUint(f[2], 10, 64)
		if err != nil || !snapshotFileRe.MatchString(f[0]) {
			continue
		}
		if !strings.HasPrefix(f[1], "file://") && !strings.HasPrefix(f[1], "s3://") {
			continue
		}
		list = append(list, &agentv1.KubernetesEtcdSnapshotInfo{
			Name: f[0], Location: truncate(strings.ToValidUTF8(f[1], "\uFFFD"), 1024), SizeBytes: size,
			Created: truncate(strings.ToValidUTF8(f[3], "\uFFFD"), 64),
		})
		if len(list) == MaxSnapshots {
			break
		}
	}
	return list
}

func (m *Manager) listSnapshots(ctx context.Context, l layout, s3 *agentv1.KubernetesS3Config) ([]*agentv1.KubernetesEtcdSnapshotInfo, error) {
	args, env := s3Args(s3)
	res, err := m.run(ctx, m.seconds(m.Cfg.SnapshotTimeoutSeconds), l.binary(), append([]string{"etcd-snapshot", "ls"}, args...), env)
	if err := cmdErr("etcd-snapshot ls", res, err); err != nil {
		return nil, err
	}
	return ParseSnapshotList(res.Stdout), nil
}

// EtcdSnapshot takes an on-demand snapshot.
func (m *Manager) EtcdSnapshot(ctx context.Context, op *agentv1.KubernetesEtcdSnapshot, progress ProgressFunc) (*agentv1.KubernetesEtcdSnapshots, error) {
	if err := m.lock(); err != nil {
		return nil, err
	}
	defer m.mu.Unlock()
	name, _ := distroName(op.GetDistribution())
	if _, err := m.require(ctx, name, RoleServer); err != nil {
		return nil, err
	}
	l := m.layout(name)
	if progress != nil {
		progress("taking etcd snapshot", 10)
	}
	args, env := s3Args(op.GetS3())
	res, err := m.run(context.WithoutCancel(ctx), m.seconds(m.Cfg.SnapshotTimeoutSeconds), l.binary(),
		append([]string{"etcd-snapshot", "save", "--name", op.GetName()}, args...), env)
	if err := cmdErr("etcd-snapshot save", res, err); err != nil {
		return nil, err
	}
	list, err := m.listSnapshots(ctx, l, op.GetS3())
	if err != nil {
		return nil, err
	}
	out := &agentv1.KubernetesEtcdSnapshots{Snapshots: list}
	var newest string
	for _, s := range list {
		if strings.HasPrefix(s.GetName(), op.GetName()+"-") && s.GetCreated() >= newest {
			newest, out.CreatedName = s.GetCreated(), s.GetName()
		}
	}
	return out, nil
}

// EtcdSnapshotList lists the snapshots.
func (m *Manager) EtcdSnapshotList(ctx context.Context, op *agentv1.KubernetesEtcdSnapshotList) (*agentv1.KubernetesEtcdSnapshots, error) {
	if err := m.lock(); err != nil {
		return nil, err
	}
	defer m.mu.Unlock()
	name, _ := distroName(op.GetDistribution())
	if _, err := m.require(ctx, name, RoleServer); err != nil {
		return nil, err
	}
	list, err := m.listSnapshots(ctx, m.layout(name), op.GetS3())
	if err != nil {
		return nil, err
	}
	return &agentv1.KubernetesEtcdSnapshots{Snapshots: list}, nil
}

// EtcdRestore restores a snapshot (RESTORE) or makes a server rejoin a
// restored cluster (REJOIN).
func (m *Manager) EtcdRestore(ctx context.Context, op *agentv1.KubernetesEtcdRestore, progress ProgressFunc) (*agentv1.KubernetesEtcdRestoreResult, error) {
	if err := m.lock(); err != nil {
		return nil, err
	}
	defer m.mu.Unlock()
	if progress == nil {
		progress = func(string, uint32) {}
	}
	name, _ := distroName(op.GetDistribution())
	in, err := m.require(ctx, name, RoleServer)
	if err != nil {
		return nil, err
	}
	l := m.layout(name)
	ctx = context.WithoutCancel(ctx)
	out := &agentv1.KubernetesEtcdRestoreResult{Mode: op.GetMode(), Snapshot: op.GetSnapshot()}
	switch op.GetMode() {
	case agentv1.KubernetesRestoreMode_KUBERNETES_RESTORE_MODE_RESTORE:
		if running(in.state) {
			return nil, fmt.Errorf("%s is %s: stop it on all servers before the restore", in.unit, in.state)
		}
		restorePath := op.GetSnapshot()
		if op.GetS3() == nil {
			restorePath = path.Join(l.snapshotDir(), op.GetSnapshot())
			fi, err := os.Lstat(m.p(restorePath))
			if err != nil || !fi.Mode().IsRegular() {
				return nil, fmt.Errorf("snapshot %s not found in %s", op.GetSnapshot(), l.snapshotDir())
			}
			restorePath = m.p(restorePath)
		}
		args, env := s3Args(op.GetS3())
		progress("restoring etcd snapshot", 20)
		res, err := m.run(ctx, m.seconds(m.Cfg.RestoreTimeoutSeconds), l.binary(),
			append([]string{"server", "--cluster-reset", "--cluster-reset-restore-path=" + restorePath}, args...), env)
		if err := cmdErr("cluster reset", res, err); err != nil {
			return nil, err
		}
	case agentv1.KubernetesRestoreMode_KUBERNETES_RESTORE_MODE_REJOIN:
		if running(in.state) {
			progress("stopping "+in.unit, 10)
			if err := m.systemctl(ctx, m.seconds(m.Cfg.StartTimeoutSeconds), "stop", in.unit); err != nil {
				return nil, err
			}
		}
		if m.exists(l.dbDir()) {
			moved := l.dbDir() + ".zenitdeck-" + m.now().UTC().Format("20060102T150405Z")
			if err := os.Rename(m.p(l.dbDir()), m.p(moved)); err != nil {
				return nil, fmt.Errorf("move etcd data: %w", err)
			}
			out.MovedDataDir = moved
		}
	}
	progress("starting "+in.unit, 70)
	if err := m.systemctl(ctx, m.seconds(m.Cfg.StartTimeoutSeconds), "start", in.unit); err != nil {
		return nil, err
	}
	out.UnitState = m.unitState(ctx, in.unit)
	progress("done", 100)
	return out, nil
}

// ---------------------------------------------------------------------------
// Bootstrap manifest
// ---------------------------------------------------------------------------

// MaxApplyLines bounds KubernetesManifestApplyResult.objects.
const MaxApplyLines = 256

// ApplyBootstrapManifest applies yaml with the local admin kubeconfig.
func (m *Manager) ApplyBootstrapManifest(ctx context.Context, op *agentv1.KubernetesApplyBootstrapManifest) (*agentv1.KubernetesManifestApplyResult, error) {
	if err := m.lock(); err != nil {
		return nil, err
	}
	defer m.mu.Unlock()
	name, _ := distroName(op.GetDistribution())
	if _, err := m.require(ctx, name, RoleServer); err != nil {
		return nil, err
	}
	l := m.layout(name)
	if !m.exists(l.kubeconfig()) {
		return nil, errors.New("admin kubeconfig not found (server not ready?)")
	}
	dir := m.p(path.Join(m.Cfg.StateDir, "manifests"))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(dir, "bootstrap-*.yaml")
	if err != nil {
		return nil, err
	}
	defer os.Remove(f.Name())
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return nil, err
	}
	if _, err := f.Write(op.GetYaml()); err != nil {
		_ = f.Close()
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	res, err := m.kubectl(context.WithoutCancel(ctx), l, "apply", "--server-side", "--force-conflicts",
		"--field-manager=zenitdeck", "-f", f.Name())
	if err != nil {
		return nil, fmt.Errorf("kubectl apply: %w", err)
	}
	if res.ExitCode != 0 {
		// Only kubectl's error lines: object data of the manifest (which may
		// contain secrets) is never echoed.
		return nil, fmt.Errorf("kubectl apply failed (exit %d): %s", res.ExitCode, errorLines(res.Stderr))
	}
	out := &agentv1.KubernetesManifestApplyResult{}
	for _, line := range strings.Split(res.Stdout, "\n") {
		if line = strings.TrimSpace(line); line != "" && len(out.Objects) < MaxApplyLines {
			out.Objects = append(out.Objects, truncate(line, 256))
		}
	}
	return out, nil
}

func errorLines(stderr string) string {
	var out []string
	for _, l := range strings.Split(stderr, "\n") {
		l = strings.TrimSpace(l)
		if strings.HasPrefix(l, "error:") || strings.HasPrefix(l, "Error from server") {
			out = append(out, truncate(l, 200))
		}
		if len(out) == 3 {
			break
		}
	}
	if len(out) == 0 {
		return "see agent host"
	}
	return strings.Join(out, " | ")
}
