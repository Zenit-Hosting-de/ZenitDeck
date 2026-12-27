package pkgmgr

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	aptListKey = "apt list --upgradable"
	aptSimKey  = "apt-get -s -q -o Debug::NoLocking=1 dist-upgrade"
	aptOpts    = "apt-get -y -q -o Dpkg::Options::=--force-confdef -o Dpkg::Options::=--force-confold -o Dpkg::Use-Pty=0 -o DPkg::Lock::Timeout=120"
)

func TestAPTListUpgrades(t *testing.T) {
	r := newFakeRunner().
		on(aptListKey, out(fixture(t, "apt/debian12-mixed-list.txt"), 0)).
		on(aptSimKey, out(fixture(t, "apt/debian12-mixed-sim.txt"), 0))
	sys := testSystem(t, r, "apt", "apt-get")
	a := &APT{Sys: sys, Cfg: DefaultConfig()}
	for _, secOnly := range []bool{false, true} {
		ul, err := a.ListUpgrades(context.Background(), secOnly)
		if err != nil {
			t.Fatal(err)
		}
		want := 6
		if secOnly {
			want = 3
		}
		if len(ul.Upgrades) != want || ul.Manager != NameAPT || !ul.SecurityInfoAvailable {
			t.Errorf("securityOnly=%v: %+v", secOnly, ul)
		}
	}
	for _, c := range r.calls {
		if !slices.Contains(c.Env, "DEBIAN_FRONTEND=noninteractive") {
			t.Errorf("%s: missing DEBIAN_FRONTEND", c.Key)
		}
	}

	// Errors of apt are reported.
	r2 := newFakeRunner().on(aptListKey, fakeResp{res: Result{ExitCode: 100, Stderr: "E: broken"}})
	a2 := &APT{Sys: testSystem(t, r2, "apt", "apt-get"), Cfg: DefaultConfig()}
	if _, err := a2.ListUpgrades(context.Background(), false); err == nil || !strings.Contains(err.Error(), "E: broken") {
		t.Errorf("err = %v", err)
	}
}

func TestAPTRefresh(t *testing.T) {
	r := newFakeRunner().on("apt-get -q -o DPkg::Lock::Timeout=120 update", out("", 0))
	sys := testSystem(t, r, "apt-get")
	a := &APT{Sys: sys, Cfg: DefaultConfig()}
	if err := a.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !a.refreshedAt().Equal(sys.now()) {
		t.Errorf("refreshedAt = %v", a.refreshedAt())
	}
	r.on("apt-get -q -o DPkg::Lock::Timeout=120 update", fakeResp{res: Result{ExitCode: 100, Stderr: "E: Could not get lock"}})
	r.responses["apt-get -q -o DPkg::Lock::Timeout=120 update"] = r.responses["apt-get -q -o DPkg::Lock::Timeout=120 update"][1:]
	if err := a.Refresh(context.Background()); err == nil {
		t.Error("expected error")
	}
}

func TestAPTUpgrade(t *testing.T) {
	before := fixture(t, "apt/debian12-mixed-list.txt")
	beforeSim := fixture(t, "apt/debian12-mixed-sim.txt")
	// After the upgrade only tzdata is still pending.
	afterList := "Listing...\ntzdata/oldstable-updates 2025b-0+deb12u2 all [upgradable from: 2025b-0+deb12u1]\n"
	afterSim := "Inst tzdata [2025b-0+deb12u1] (2025b-0+deb12u2 Debian:12.12/oldstable-updates [all])\n"

	tests := []struct {
		name         string
		mode         Mode
		names        []string
		autoremove   bool
		progs        []string
		cfg          func(*Config)
		runKey       string
		runExit      int
		wantUpgraded []string
		wantFailed   []string
		wantErr      bool
		wantCalls    []string
	}{
		{
			name: "all", mode: ModeAll, autoremove: true, progs: []string{"apt", "apt-get"},
			runKey:       aptOpts + " dist-upgrade",
			wantUpgraded: []string{"base-files", "libc6", "libssl3", "linux-image-6.1.0-41-amd64", "linux-image-amd64"},
			wantFailed:   []string{"tzdata"},
			wantCalls:    []string{aptOpts + " autoremove"},
		},
		{
			name: "all without full upgrade", mode: ModeAll, progs: []string{"apt", "apt-get"},
			cfg:          func(c *Config) { c.APT.FullUpgrade = false },
			runKey:       aptOpts + " upgrade --with-new-pkgs",
			wantUpgraded: []string{"base-files", "libc6", "libssl3", "linux-image-6.1.0-41-amd64", "linux-image-amd64"},
			wantFailed:   []string{"tzdata"},
		},
		{
			name: "security via unattended-upgrade", mode: ModeSecurity, progs: []string{"apt", "apt-get", "unattended-upgrade"},
			runKey:       "unattended-upgrade -v",
			wantUpgraded: []string{"libssl3", "linux-image-6.1.0-41-amd64", "linux-image-amd64"},
		},
		{
			name: "security explicit", mode: ModeSecurity, progs: []string{"apt", "apt-get"},
			runKey:       aptOpts + " install --only-upgrade -- libssl3 linux-image-6.1.0-41-amd64 linux-image-amd64",
			wantUpgraded: []string{"libssl3", "linux-image-6.1.0-41-amd64", "linux-image-amd64"},
		},
		{
			name: "security explicit when disabled", mode: ModeSecurity, progs: []string{"apt", "apt-get", "unattended-upgrade"},
			cfg:          func(c *Config) { c.APT.UseUnattendedUpgrade = false },
			runKey:       aptOpts + " install --only-upgrade -- libssl3 linux-image-6.1.0-41-amd64 linux-image-amd64",
			wantUpgraded: []string{"libssl3", "linux-image-6.1.0-41-amd64", "linux-image-amd64"},
		},
		{
			name: "names", mode: ModeNames, names: []string{"libssl3", "tzdata", "libc6:i386"}, progs: []string{"apt", "apt-get"},
			runKey:       aptOpts + " install --only-upgrade -- libssl3 tzdata libc6:i386",
			wantUpgraded: []string{"libc6", "libssl3"},
			wantFailed:   []string{"tzdata"},
		},
		{
			name: "names with literal ++", mode: ModeNames, names: []string{"g++", "clang++", "g++-13", "libstdc++6"}, progs: []string{"apt", "apt-get"},
			runKey: aptOpts + " install --only-upgrade -- g++ clang++ g++-13 libstdc++6",
		},
		{
			name: "failing apt-get", mode: ModeAll, autoremove: true, progs: []string{"apt", "apt-get"},
			runKey: aptOpts + " dist-upgrade", runExit: 100,
			wantUpgraded: []string{"base-files", "libc6", "libssl3", "linux-image-6.1.0-41-amd64", "linux-image-amd64"},
			wantFailed:   []string{"tzdata"},
			wantErr:      true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DefaultConfig()
			if tt.cfg != nil {
				tt.cfg(&cfg)
			}
			simKey := aptSimKey
			if !cfg.APT.FullUpgrade {
				simKey = "apt-get -s -q -o Debug::NoLocking=1 upgrade --with-new-pkgs"
			}
			r := newFakeRunner().
				on(aptListKey, out(before, 0), out(afterList, 0)).
				on(simKey, out(beforeSim, 0), out(afterSim, 0)).
				on(tt.runKey, fakeResp{res: Result{ExitCode: tt.runExit, Stderr: "E: Sub-process /usr/bin/dpkg returned an error code (1)"}, lines: []string{"Setting up libssl3:amd64 (3.0.17-1~deb12u3) ..."}}).
				on(aptOpts+" autoremove", out("", 0))
			sys := testSystem(t, r, tt.progs...)
			writeFile(t, sys.Root, "/run/reboot-required", "*** System restart required ***\n", 0o644)
			writeFile(t, sys.Root, "/run/reboot-required.pkgs", "libssl3\nlinux-image-6.1.0-41-amd64\nlibssl3\n", 0o644)
			a := &APT{Sys: sys, Cfg: cfg}
			var progress []string
			rep, err := a.Upgrade(context.Background(), tt.mode, tt.names, tt.autoremove, func(l string) { progress = append(progress, l) })
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if !r.called(tt.runKey) {
				t.Fatalf("command %q not run; calls: %v", tt.runKey, r.keys())
			}
			for _, c := range tt.wantCalls {
				if !r.called(c) {
					t.Errorf("command %q not run", c)
				}
			}
			for _, c := range r.calls {
				wantIso := c.Key == tt.runKey || c.Key == aptOpts+" autoremove"
				if c.Isolate != wantIso {
					t.Errorf("%s: Isolate = %v", c.Key, c.Isolate)
				}
			}
			if tt.wantErr && r.called(aptOpts+" autoremove") {
				t.Error("autoremove must not run after a failed upgrade")
			}
			if !reflect.DeepEqual(rep.Upgraded, tt.wantUpgraded) || !reflect.DeepEqual(rep.Failed, tt.wantFailed) {
				t.Errorf("upgraded=%v failed=%v", rep.Upgraded, rep.Failed)
			}
			if !rep.RebootRequired || rep.ExitCode != tt.runExit {
				t.Errorf("report = %+v", rep)
			}
			if !strings.Contains(rep.LogTail, "Setting up libssl3") || len(progress) == 0 {
				t.Errorf("log tail %q, progress %v", rep.LogTail, progress)
			}
		})
	}
}

func TestAPTUpgradeRejectsInvalidNames(t *testing.T) {
	good := []string{"g++", "gcc-c++", "g++-13", "clang++", "libstdc++6", "g++:amd64"}
	for _, name := range good {
		if !validAPTName(name) {
			t.Errorf("validAPTName(%q) = false, want true", name)
		}
	}
	bad := []string{
		"-o=APT::x",
		"-flag",
		"openssh-server-",
		"openssh-server+",
		"pkg-",
		"pkg+",
		"foo-",
		"foo+",
		"pkg+++",
		"pkg-++",
		"pkg.++",
		"pkg++-",
		"pkg+++:amd64",
		"pkg=1.0",
		"pkg/stable",
		"openssh-server-:amd64",
		"libc6:amd64-",
		"libc6:amd64+",
		"NetworkManager",
		"perl-Net_SSLeay",
		"qt6-base@1",
		"foo bar",
		"pkg\n",
		"pkg\x1b",
	}
	for _, name := range bad {
		r := newFakeRunner()
		a := &APT{Sys: testSystem(t, r, "apt", "apt-get"), Cfg: DefaultConfig()}
		if _, err := a.Upgrade(context.Background(), ModeNames, []string{name}, false, nil); !errors.Is(err, ErrInvalidName) {
			t.Errorf("Upgrade(%q) err = %v, want ErrInvalidName", name, err)
		}
		if len(r.calls) != 0 {
			t.Errorf("Upgrade(%q) ran commands despite invalid name: %v", name, r.keys())
		}
	}

	// Hostile metadata in apt list must also be rejected before install --only-upgrade.
	r := newFakeRunner().
		on(aptListKey, out("Listing...\nopenssh-server-/oldstable-security 1:9.2p1-2 amd64 [upgradable from: 1:9.2p1-1]\n", 0)).
		on(aptSimKey, out("", 0))
	cfg := DefaultConfig()
	cfg.APT.UseUnattendedUpgrade = false
	a := &APT{Sys: testSystem(t, r, "apt", "apt-get"), Cfg: cfg}
	if _, err := a.Upgrade(context.Background(), ModeSecurity, nil, false, nil); !errors.Is(err, ErrInvalidName) {
		t.Fatalf("ModeSecurity hostile name err = %v, want ErrInvalidName", err)
	}
	for _, c := range r.calls {
		if strings.Contains(c.Key, "install") {
			t.Fatalf("apt-get install ran despite invalid security target: %v", r.keys())
		}
	}
}

func TestAPTRebootStatus(t *testing.T) {
	tests := []struct {
		name     string
		files    map[string]string
		required bool
		reasons  []string
	}{
		{"none", nil, false, nil},
		{"flag only", map[string]string{"/run/reboot-required": "*** System restart required ***\n"}, true, []string{"system restart required (/run/reboot-required)"}},
		{"with pkgs", map[string]string{"/var/run/reboot-required": "x", "/var/run/reboot-required.pkgs": "linux-image-6.1.0-41-amd64\nlibc6\nlibc6\n"}, true,
			[]string{"restart required by packages: libc6, linux-image-6.1.0-41-amd64"}},
		{"kernel", map[string]string{
			"/proc/sys/kernel/osrelease":                        "6.1.0-40-amd64\n",
			"/usr/lib/modules/6.1.0-40-amd64/modules.dep":       "",
			"/usr/lib/modules/6.1.0-41-amd64/modules.dep":       "",
			"/usr/lib/modules/6.1.0-39-cloud-amd64/modules.dep": "",
		}, true, []string{"kernel 6.1.0-41-amd64 installed, 6.1.0-40-amd64 running"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sys := testSystem(t, newFakeRunner())
			for p, c := range tt.files {
				writeFile(t, sys.Root, p, c, 0o644)
			}
			ri, err := (&APT{Sys: sys, Cfg: DefaultConfig()}).RebootStatus(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if ri.Required != tt.required || !reflect.DeepEqual(ri.Reasons, tt.reasons) {
				t.Errorf("got %+v", ri)
			}
		})
	}
}

func TestKernelStatus(t *testing.T) {
	tests := []struct {
		name      string
		running   string
		files     []string
		required  bool
		installed string
	}{
		{"container without kernels", "6.18.44", nil, false, ""},
		{"debian current", "6.1.0-41-amd64", []string{"/lib/modules/6.1.0-41-amd64/modules.dep", "/lib/modules/6.1.0-40-amd64/modules.dep"}, false, "6.1.0-41-amd64"},
		{"debian newer", "6.1.0-40-amd64", []string{"/lib/modules/6.1.0-41-amd64/modules.dep", "/lib/modules/6.1.0-40-amd64/modules.dep"}, true, "6.1.0-41-amd64"},
		{"leftover dir without modules ignored", "6.1.0-40-amd64", []string{"/lib/modules/6.1.0-40-amd64/modules.dep", "/lib/modules/6.1.0-42-amd64/kernel/.keep"}, false, "6.1.0-40-amd64"},
		{"rhel newer", "5.14.0-611.5.1.el9_9.x86_64", []string{"/usr/lib/modules/5.14.0-611.5.1.el9_9.x86_64/vmlinuz", "/usr/lib/modules/5.14.0-611.9.1.el9_9.x86_64/vmlinuz"}, true, "5.14.0-611.9.1.el9_9.x86_64"},
		{"arch removed running", "6.17.9-arch1-1", []string{"/usr/lib/modules/6.17.10-arch1-1/vmlinuz"}, true, "6.17.10-arch1-1"},
		{"arch lts flavor not compared", "6.12.60-1-lts", []string{"/usr/lib/modules/6.12.60-1-lts/vmlinuz", "/usr/lib/modules/6.17.10-arch1-1/vmlinuz"}, false, "6.12.60-1-lts"},
		{"boot only", "6.1.0-40-amd64", []string{"/boot/vmlinuz-6.1.0-40-amd64", "/boot/vmlinuz-6.1.0-41-amd64", "/boot/vmlinuz-0-rescue-abc"}, true, "6.1.0-41-amd64"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sys := testSystem(t, newFakeRunner())
			writeFile(t, sys.Root, "/proc/sys/kernel/osrelease", tt.running+"\n", 0o644)
			for _, f := range tt.files {
				writeFile(t, sys.Root, f, "", 0o644)
			}
			ri := sys.KernelStatus()
			if ri.Required != tt.required || ri.InstalledKernel != tt.installed || ri.RunningKernel != tt.running {
				t.Errorf("got %+v", ri)
			}
			if ri.Required && len(ri.Reasons) == 0 {
				t.Error("missing reason")
			}
		})
	}
}

func TestDNF(t *testing.T) {
	const checkKey = "dnf -q check-update"
	const secKey = "dnf -q updateinfo list --security"
	const rpmKey = `rpm -qa --qf %{NAME}.%{ARCH} %|EPOCH?{%{EPOCH}:}:{}|%{VERSION}-%{RELEASE}\n`
	newRunner := func() *fakeRunner {
		return newFakeRunner().
			on(checkKey, out(fixture(t, "dnf/rocky9-check-update.txt"), 100), out("", 0)).
			on(secKey, out(fixture(t, "dnf/rocky9-updateinfo.txt"), 0), out("", 0)).
			on(rpmKey, out(fixture(t, "dnf/rpm-qa.txt"), 0))
	}

	t.Run("list", func(t *testing.T) {
		d := &DNF{Sys: testSystem(t, newRunner(), "dnf", "rpm"), Cfg: DefaultConfig()}
		ul, err := d.ListUpgrades(context.Background(), false)
		if err != nil {
			t.Fatal(err)
		}
		if len(ul.Upgrades) != 9 || !ul.SecurityInfoAvailable || ul.Manager != NameDNF {
			t.Fatalf("got %+v", ul)
		}
		vim := ul.Upgrades[8]
		want := Upgrade{Name: "vim-minimal", Arch: "x86_64", CurrentVersion: "2:8.2.2637-21.el9", CandidateVersion: "2:8.2.2637-44.el9_9", Repository: "baseos", Security: true, Severity: "Important"}
		if vim != want {
			t.Errorf("got %+v", vim)
		}
		if got := securityNames(ul.Upgrades); len(got) != 8 || slices.Contains(got, "systemd-libs") {
			t.Errorf("security = %v", got)
		}
	})
	t.Run("check-update error", func(t *testing.T) {
		r := newFakeRunner().on(checkKey, fakeResp{res: Result{ExitCode: 1, Stderr: "Error: Failed to download metadata for repo 'baseos'"}})
		d := &DNF{Sys: testSystem(t, r, "dnf", "rpm"), Cfg: DefaultConfig()}
		if _, err := d.ListUpgrades(context.Background(), false); err == nil || !strings.Contains(err.Error(), "baseos") {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("updateinfo unavailable", func(t *testing.T) {
		r := newFakeRunner().on(checkKey, out(fixture(t, "dnf/rocky9-check-update.txt"), 100)).
			on(secKey, fakeResp{res: Result{ExitCode: 1}}).on(rpmKey, out("", 0))
		d := &DNF{Sys: testSystem(t, r, "dnf", "rpm"), Cfg: DefaultConfig()}
		ul, err := d.ListUpgrades(context.Background(), false)
		if err != nil || ul.SecurityInfoAvailable || len(securityNames(ul.Upgrades)) != 0 {
			t.Errorf("got %+v, %v", ul, err)
		}
	})

	upgrades := []struct {
		name    string
		mode    Mode
		names   []string
		cfg     func(*Config)
		runKey  string
		wantUpg int
	}{
		{"all", ModeAll, nil, nil, "dnf -y upgrade", 9},
		{"security minimal", ModeSecurity, nil, nil, "dnf -y upgrade-minimal --security", 8},
		{"security latest", ModeSecurity, nil, func(c *Config) { c.DNF.SecurityMinimal = false }, "dnf -y upgrade --security", 8},
		{"names", ModeNames, []string{"expat", "vim-minimal"}, nil, "dnf -y upgrade expat vim-minimal", 2},
	}
	for _, tt := range upgrades {
		t.Run("upgrade "+tt.name, func(t *testing.T) {
			cfg := DefaultConfig()
			if tt.cfg != nil {
				tt.cfg(&cfg)
			}
			r := newRunner().on(tt.runKey, out("Complete!\n", 0)).on("dnf -y autoremove", out("", 0)).
				on("needs-restarting -r", out(fixture(t, "dnf/needs-restarting-required.txt"), 1))
			d := &DNF{Sys: testSystem(t, r, "dnf", "rpm", "needs-restarting"), Cfg: cfg}
			rep, err := d.Upgrade(context.Background(), tt.mode, tt.names, true, nil)
			if err != nil {
				t.Fatalf("err = %v, calls %v", err, r.keys())
			}
			if len(rep.Upgraded) != tt.wantUpg || len(rep.Failed) != 0 || !rep.RebootRequired {
				t.Errorf("report %+v", rep)
			}
			if !r.called(tt.runKey) || !r.called("dnf -y autoremove") {
				t.Errorf("calls %v", r.keys())
			}
		})
	}
}

func TestDNFRebootStatus(t *testing.T) {
	tests := []struct {
		name     string
		progs    []string
		resp     map[string]fakeResp
		required bool
	}{
		{"needs-restarting binary", []string{"dnf", "needs-restarting"}, map[string]fakeResp{"needs-restarting -r": out(fixture(t, "dnf/needs-restarting-required.txt"), 1)}, true},
		{"dnf5 subcommand", []string{"dnf"}, map[string]fakeResp{"dnf -q needs-restarting -r": out(fixture(t, "dnf/needs-restarting-ok.txt"), 0)}, false},
		{"plugin missing", []string{"dnf"}, map[string]fakeResp{"dnf -q needs-restarting -r": out("No such command: needs-restarting.", 1)}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newFakeRunner()
			for k, v := range tt.resp {
				r.on(k, v)
			}
			d := &DNF{Sys: testSystem(t, r, tt.progs...), Cfg: DefaultConfig()}
			ri, err := d.RebootStatus(context.Background())
			if err != nil || ri.Required != tt.required {
				t.Errorf("got %+v, %v", ri, err)
			}
		})
	}
}

func TestPacman(t *testing.T) {
	cfg := DefaultConfig()
	syncKey := "pacman -Sy --dbpath " + cfg.Pacman.DBPath + " --logfile /dev/null --noconfirm"
	quKey := "pacman -Qu --dbpath " + cfg.Pacman.DBPath

	t.Run("refresh fallback and list", func(t *testing.T) {
		r := newFakeRunner().on(syncKey, out("", 0)).on(quKey, out(fixture(t, "pacman/qu.txt"), 0)).
			on("arch-audit -u --json", out(fixture(t, "pacman/arch-audit-u.json"), 0))
		sys := testSystem(t, r, "pacman", "arch-audit", "checkupdates") // no fakeroot
		writeFile(t, sys.Root, "/var/lib/pacman/local/ALPM_DB_VERSION", "9\n", 0o644)
		p := &Pacman{Sys: sys, Cfg: cfg}
		ul, err := p.ListUpgrades(context.Background(), false)
		if err != nil {
			t.Fatal(err)
		}
		if !r.called(syncKey) {
			t.Errorf("missing refresh; calls %v", r.keys())
		}
		link, err := os.Readlink(filepath.Join(sys.Root, cfg.Pacman.DBPath, "local"))
		if err != nil || link != filepath.Join(sys.Root, "/var/lib/pacman/local") {
			t.Errorf("local link = %q, %v", link, err)
		}
		if len(ul.Upgrades) != 11 || !ul.SecurityInfoAvailable || len(securityNames(ul.Upgrades)) != 2 {
			t.Errorf("got %+v", ul)
		}
		// A real directory named "local" is never replaced.
		if err := os.Remove(filepath.Join(sys.Root, cfg.Pacman.DBPath, "local")); err != nil {
			t.Fatal(err)
		}
		writeFile(t, sys.Root, cfg.Pacman.DBPath+"/local/x", "", 0o644)
		if err := p.Refresh(context.Background()); err == nil {
			t.Error("expected error for non-symlink local")
		}
	})
	t.Run("checkupdates with fakeroot", func(t *testing.T) {
		r := newFakeRunner().on("checkupdates", out("", 2))
		sys := testSystem(t, r, "pacman", "checkupdates", "fakeroot")
		if err := (&Pacman{Sys: sys, Cfg: cfg}).Refresh(context.Background()); err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(r.calls[0].Env, "CHECKUPDATES_DB="+cfg.Pacman.DBPath) {
			t.Errorf("env = %v", r.calls[0].Env)
		}
	})
	t.Run("nothing to upgrade, no arch-audit", func(t *testing.T) {
		r := newFakeRunner().on(quKey, out("", 1))
		sys := testSystem(t, r, "pacman")
		writeFile(t, sys.Root, cfg.Pacman.DBPath+"/sync/core.db", "", 0o644)
		ul, err := (&Pacman{Sys: sys, Cfg: cfg}).ListUpgrades(context.Background(), true)
		if err != nil || len(ul.Upgrades) != 0 || ul.SecurityInfoAvailable {
			t.Errorf("got %+v, %v", ul, err)
		}
	})
	t.Run("partial upgrades unsupported", func(t *testing.T) {
		p := &Pacman{Sys: testSystem(t, newFakeRunner(), "pacman"), Cfg: cfg}
		for _, m := range []Mode{ModeSecurity, ModeNames} {
			if _, err := p.Upgrade(context.Background(), m, []string{"openssl"}, false, nil); !errors.Is(err, ErrUnsupported) {
				t.Errorf("mode %v: err = %v", m, err)
			}
		}
	})
	t.Run("full upgrade with orphans", func(t *testing.T) {
		r := newFakeRunner().on(quKey, out(fixture(t, "pacman/qu.txt"), 0), out("", 1)).
			on("pacman -Syu --noconfirm --noprogressbar", out("", 0)).
			on("pacman -Qdtq", out("libfoo\nlibbar\n", 0)).
			on("pacman -Rs --noconfirm --noprogressbar -- libfoo libbar", out("", 0))
		sys := testSystem(t, r, "pacman")
		writeFile(t, sys.Root, cfg.Pacman.DBPath+"/sync/core.db", "", 0o644)
		rep, err := (&Pacman{Sys: sys, Cfg: cfg}).Upgrade(context.Background(), ModeAll, nil, true, nil)
		if err != nil || len(rep.Upgraded) != 11 || len(rep.Failed) != 0 {
			t.Fatalf("got %+v, %v", rep, err)
		}
		if !r.called("pacman -Rs --noconfirm --noprogressbar -- libfoo libbar") {
			t.Errorf("calls %v", r.keys())
		}
	})
}

func TestDetectName(t *testing.T) {
	tests := []struct {
		name, osRelease, configured string
		progs                       []string
		want                        string
		wantErr                     bool
	}{
		{"debian", "ID=debian\n", "auto", []string{"apt-get", "dnf"}, NameAPT, false},
		{"ubuntu like", "ID=pop\nID_LIKE=\"ubuntu debian\"\n", "auto", []string{"apt-get"}, NameAPT, false},
		{"rocky", "ID=\"rocky\"\nID_LIKE=\"rhel centos fedora\"\n", "", []string{"dnf"}, NameDNF, false},
		{"alma like rhel", "ID=unknownel\nID_LIKE=\"rhel\"\n", "auto", []string{"dnf"}, NameDNF, false},
		{"arch", "ID=arch\n", "auto", []string{"pacman"}, NamePacman, false},
		{"id without binary falls back", "ID=debian\n", "auto", []string{"pacman"}, NamePacman, false},
		{"unknown os, binary probe", "ID=foo\n", "auto", []string{"dnf"}, NameDNF, false},
		{"nothing", "ID=alpine\n", "auto", nil, "", false},
		{"override", "ID=debian\n", "dnf", []string{"apt-get", "dnf"}, NameDNF, false},
		{"override missing binary", "ID=debian\n", "pacman", []string{"apt-get"}, "", true},
		{"none", "ID=debian\n", "none", []string{"apt-get"}, "", false},
		{"invalid", "ID=debian\n", "zypper", nil, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sys := testSystem(t, newFakeRunner(), tt.progs...)
			writeFile(t, sys.Root, "/etc/os-release", tt.osRelease, 0o644)
			got, err := DetectName(sys, tt.configured)
			if got != tt.want || (err != nil) != tt.wantErr {
				t.Errorf("got %q, %v", got, err)
			}
		})
	}
}

func TestConfigValidate(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Config)
		ok     bool
	}{
		{"default", func(*Config) {}, true},
		{"manager", func(c *Config) { c.Manager = "yum" }, false},
		{"exec mode", func(c *Config) { c.ExecMode = "sudo" }, false},
		{"exec mode direct", func(c *Config) { c.ExecMode = ExecDirect }, true},
		{"timeout", func(c *Config) { c.ExecTimeoutMinutes = 0 }, false},
		{"max below default", func(c *Config) { c.MaxExecTimeoutMinutes = 30 }, false},
		{"query", func(c *Config) { c.QueryTimeoutMinutes = 500 }, false},
		{"progress", func(c *Config) { c.ProgressIntervalMS = 10 }, false},
		{"reboot method", func(c *Config) { c.RebootMethod = "shutdown" }, false},
		{"reboot check too short", func(c *Config) { c.RebootCheckIntervalSeconds = 59 }, false},
		{"reboot check min", func(c *Config) { c.RebootCheckIntervalSeconds = 60 }, true},
		{"reboot check too long", func(c *Config) { c.RebootCheckIntervalSeconds = 86401 }, false},
		{"lock", func(c *Config) { c.APT.LockTimeoutSeconds = -1 }, false},
		{"needrestart", func(c *Config) { c.APT.NeedrestartMode = "i" }, false},
		{"db path relative", func(c *Config) { c.Pacman.DBPath = "db" }, false},
		{"db path root", func(c *Config) { c.Pacman.DBPath = "/" }, false},
		{"db path unclean", func(c *Config) { c.Pacman.DBPath = "/var/lib/../x" }, false},
	}
	for _, tt := range tests {
		c := DefaultConfig()
		tt.mutate(&c)
		if err := c.Validate(); (err == nil) != tt.ok {
			t.Errorf("%s: err = %v", tt.name, err)
		}
	}
	c := DefaultConfig()
	for _, tc := range []struct {
		req  uint32
		want time.Duration
	}{{0, time.Hour}, {600, 10 * time.Minute}, {100000, 4 * time.Hour}} {
		if got := c.ExecTimeout(tc.req); got != tc.want {
			t.Errorf("ExecTimeout(%d) = %s, want %s", tc.req, got, tc.want)
		}
	}
}
