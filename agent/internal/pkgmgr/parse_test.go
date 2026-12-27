package pkgmgr

import (
	"reflect"
	"testing"
)

func TestValidName(t *testing.T) {
	tests := []struct {
		name string
		ok   bool
	}{
		{"libssl3", true},
		{"libc6:amd64", true},
		{"libc6:arm64", true},
		{"libc6:i386", true},
		{"libstdc++6", true},
		{"libstdc++", true},
		{"g++", true},
		{"gcc-c++", true},
		{"g++-13", true},
		{"clang++", true},
		{"g++:amd64", true},
		{"NetworkManager", true},
		{"python3.11-pip", true},
		{"lib32-expat", true},
		{"perl-Net_SSLeay", true},
		{"qt6-base@1", true},
		{"", false},
		{"-y", false},
		{"-flag", false},
		{"--allow-downgrades", false},
		{"openssh-server-", false},
		{"openssh-server+", false},
		{"pkg+", false},
		{"pkg-", false},
		{"foo+", false},
		{"foo-", false},
		{"a+", false},
		{"pkg+++", false},
		{"pkg-++", false},
		{"pkg.++", false},
		{"pkg_++", false},
		{"pkg@++", false},
		{"pkg++-", false},
		{"pkg+-+", false},
		{"pkg+++:amd64", false},
		{"g++++", false},
		{"g++-++", false},
		{"pkg=1.0", false},
		{"pkg/stable", false},
		{"openssh-server-:amd64", false},
		{"pkg+:amd64", false},
		{"libc6:amd64-", false},
		{"libc6:amd64+", false},
		{"libc6:-amd64", false},
		{"libc6:amd_64", false},
		{"pkg:", false},
		{":amd64", false},
		{".hidden", false},
		{"foo bar", false},
		{"foo;rm", false},
		{"foo*", false},
		{"../etc/passwd", false},
		{"foo/bar", false},
		{"foo$(id)", false},
		{"foo\n", false},
		{"foo\t", false},
		{"foo\r", false},
		{"foo\x00", false},
		{"foo\x1b", false},
		{"pkg:AMD64", false},
		{string(make([]byte, 200)), false},
	}
	for _, tt := range tests {
		if got := ValidName(tt.name); got != tt.ok {
			t.Errorf("ValidName(%q) = %v, want %v", tt.name, got, tt.ok)
		}
	}
}

func TestValidateNames(t *testing.T) {
	many := make([]string, MaxNames+1)
	for i := range many {
		many[i] = "p" + itoa(i)
	}
	tests := []struct {
		names []string
		ok    bool
	}{
		{[]string{"curl"}, true},
		{[]string{"curl", "openssl"}, true},
		{nil, false},
		{[]string{"curl", "curl"}, false},
		{[]string{"curl", "-f"}, false},
		{many, false},
		{many[:MaxNames], true},
	}
	for i, tt := range tests {
		if err := ValidateNames(tt.names); (err == nil) != tt.ok {
			t.Errorf("case %d: err = %v, want ok=%v", i, err, tt.ok)
		}
	}
}

func TestCompareVersions(t *testing.T) {
	tests := []struct {
		a, b string
		want int
	}{
		{"1.0", "1.0", 0},
		{"1.0", "1.1", -1},
		{"1.10", "1.9", 1},
		{"6.1.0-21-amd64", "6.1.0-20-amd64", 1},
		{"6.1.0-9-amd64", "6.1.0-10-amd64", -1},
		{"5.14.0-427.13.1.el9_4.x86_64", "5.14.0-427.2.1.el9_4.x86_64", 1},
		{"6.9.3-arch1-1", "6.9.10-arch1-1", -1},
		{"1:1.0", "2.0", 1},
		{"1.0~rc1", "1.0", -1},
		{"2.36-9+deb12u13", "2.36-9+deb12u10", 1},
		{"1.0a", "1.0", 1},
		{"1.0", "1.0.1", -1},
		{"4.1.1-1", "4.1.1-1", 0},
		{"5.8.5-1", "5.9.0-1", -1},
	}
	for _, tt := range tests {
		if got := CompareVersions(tt.a, tt.b); got != tt.want {
			t.Errorf("CompareVersions(%q, %q) = %d, want %d", tt.a, tt.b, got, tt.want)
		}
		if got := CompareVersions(tt.b, tt.a); got != -tt.want {
			t.Errorf("CompareVersions(%q, %q) = %d, want %d", tt.b, tt.a, got, -tt.want)
		}
	}
}

func names(u []Upgrade) []string {
	var n []string
	for _, x := range u {
		n = append(n, x.Name)
	}
	return n
}

func securityNames(u []Upgrade) []string { return names(filterSecurity(u)) }

func TestParseApt(t *testing.T) {
	tests := []struct {
		name         string
		list, sim    string
		wantNames    []string
		wantSecurity []string
		check        func(t *testing.T, u []Upgrade)
	}{
		{
			name: "debian12", list: "apt/debian12-list.txt", sim: "apt/debian12-sim.txt",
			wantNames:    []string{"libpam-modules", "libpam-modules-bin", "libpam-runtime", "libpam0g", "libzstd1", "zlib1g"},
			wantSecurity: []string{"libpam-modules", "libpam-modules-bin", "libpam-runtime", "libpam0g", "libzstd1", "zlib1g"},
			check: func(t *testing.T, u []Upgrade) {
				want := Upgrade{Name: "zlib1g", Arch: "amd64", CurrentVersion: "1:1.2.13.dfsg-1", CandidateVersion: "1:1.2.13.dfsg-1+deb12u1", Repository: "oldstable-security", Security: true}
				if u[5] != want {
					t.Errorf("zlib1g = %+v, want %+v", u[5], want)
				}
				if u[2].Arch != "all" {
					t.Errorf("libpam-runtime arch = %q", u[2].Arch)
				}
			},
		},
		{
			name: "ubuntu2404", list: "apt/ubuntu2404-list.txt", sim: "apt/ubuntu2404-sim.txt",
			wantNames:    []string{"bsdutils", "libblkid1", "libmount1", "libsmartcols1", "libssl3t64", "libuuid1", "mount", "util-linux"},
			wantSecurity: []string{"bsdutils", "libblkid1", "libmount1", "libsmartcols1", "libssl3t64", "libuuid1", "mount", "util-linux"},
			check: func(t *testing.T, u []Upgrade) {
				if u[0].Repository != "noble-updates,noble-security" || u[0].CurrentVersion != "1:2.39.3-9ubuntu6.6" {
					t.Errorf("bsdutils = %+v", u[0])
				}
			},
		},
		{
			name: "debian12 mixed", list: "apt/debian12-mixed-list.txt", sim: "apt/debian12-mixed-sim.txt",
			wantNames:    []string{"base-files", "libc6", "libssl3", "linux-image-6.1.0-41-amd64", "linux-image-amd64", "tzdata"},
			wantSecurity: []string{"libssl3", "linux-image-6.1.0-41-amd64", "linux-image-amd64"},
			check: func(t *testing.T, u []Upgrade) {
				k := u[3]
				if k.CurrentVersion != "" || k.CandidateVersion != "6.1.158-1" || k.Repository != "oldstable-security" || k.Arch != "amd64" {
					t.Errorf("new kernel = %+v", k)
				}
				if u[1].Arch != "i386" || u[1].Security {
					t.Errorf("libc6:i386 = %+v", u[1])
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			u := MergeAptSimulation(ParseAptList(fixture(t, tt.list)), ParseAptSimulation(fixture(t, tt.sim)))
			if got := names(u); !reflect.DeepEqual(got, tt.wantNames) {
				t.Fatalf("names = %v, want %v", got, tt.wantNames)
			}
			if got := securityNames(u); !reflect.DeepEqual(got, tt.wantSecurity) {
				t.Errorf("security = %v, want %v", got, tt.wantSecurity)
			}
			tt.check(t, u)
		})
	}
}

func TestParseAptSimulationOrigins(t *testing.T) {
	sim := ParseAptSimulation(fixture(t, "apt/ubuntu2404-sim.txt"))
	if len(sim) != 8 {
		t.Fatalf("got %d Inst entries, want 8", len(sim))
	}
	want := AptSimEntry{
		Name: "bsdutils", Arch: "amd64", Current: "1:2.39.3-9ubuntu6.6", Candidate: "1:2.39.3-9ubuntu6.7",
		Origins: []string{"Ubuntu:24.04/noble-updates", "Ubuntu:24.04/noble-security"}, Security: true,
	}
	if !reflect.DeepEqual(sim[0], want) {
		t.Errorf("got %+v, want %+v", sim[0], want)
	}
	// Trailing dependency annotations of Inst lines are ignored.
	deb := ParseAptSimulation(fixture(t, "apt/debian12-sim.txt"))
	if deb[1].Name != "libpam-modules-bin" || deb[1].Arch != "amd64" || !deb[1].Security {
		t.Errorf("got %+v", deb[1])
	}
}

func TestParseDNFCheckUpdate(t *testing.T) {
	tests := []struct {
		file  string
		want  []string
		check func(t *testing.T, u []Upgrade)
	}{
		{
			file: "dnf/rocky9-check-update.txt",
			want: []string{"curl-minimal", "expat", "libcurl-minimal", "libmodulemd", "python3", "python3-libs", "sqlite-libs", "systemd-libs", "vim-minimal"},
			check: func(t *testing.T, u []Upgrade) {
				want := Upgrade{Name: "vim-minimal", Arch: "x86_64", CandidateVersion: "2:8.2.2637-44.el9_9", Repository: "baseos"}
				if u[8] != want {
					t.Errorf("got %+v", u[8])
				}
			},
		},
		{
			file: "dnf/fedora43-dnf5-check-update.txt",
			want: []string{"NetworkManager", "curl", "golang-github-prometheus-client-golang-devel", "kernel-core"},
			check: func(t *testing.T, u []Upgrade) {
				if u[2].Arch != "noarch" || u[2].CandidateVersion != "1.23.2-1.fc43" || u[2].Repository != "updates" {
					t.Errorf("wrapped line parsed as %+v", u[2])
				}
			},
		},
		{
			file:  "dnf/rocky9-dnf4-check-update-obsoletes.txt",
			want:  []string{"openssl-libs"},
			check: func(*testing.T, []Upgrade) {},
		},
		{file: "dnf/needs-restarting-ok.txt", want: nil, check: func(*testing.T, []Upgrade) {}},
	}
	for _, tt := range tests {
		t.Run(tt.file, func(t *testing.T) {
			u := ParseDNFCheckUpdate(fixture(t, tt.file))
			if got := names(u); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("names = %v, want %v", got, tt.want)
			}
			tt.check(t, u)
		})
	}
}

func TestParseDNFUpdateInfo(t *testing.T) {
	tests := []struct {
		file  string
		count int
		idx   int
		want  Advisory
	}{
		{"dnf/rocky9-updateinfo.txt", 8, 7, Advisory{ID: "RLSA-2026:100487", Severity: "Important", Name: "vim-minimal", Arch: "x86_64", Version: "2:8.2.2637-44.el9_9"}},
		{"dnf/rocky9-updateinfo.txt", 8, 3, Advisory{ID: "RLSA-2026:106120", Severity: "Moderate", Name: "libmodulemd", Arch: "x86_64", Version: "2.13.0-3.el9_9"}},
		{"dnf/fedora43-dnf5-updateinfo.txt", 7, 0, Advisory{ID: "FEDORA-2026-063caa9112", Severity: "", Name: "libssh", Arch: "x86_64", Version: "0.11.5-1.fc43"}},
		{"dnf/fedora43-dnf5-updateinfo.txt", 7, 4, Advisory{ID: "FEDORA-2026-3ee4dad1c6", Severity: "Critical", Name: "ca-certificates", Arch: "noarch", Version: "2026.2.92_v9.0.319-2.fc43"}},
	}
	for _, tt := range tests {
		adv := ParseDNFUpdateInfo(fixture(t, tt.file))
		if len(adv) != tt.count {
			t.Fatalf("%s: %d advisories, want %d", tt.file, len(adv), tt.count)
		}
		if adv[tt.idx] != tt.want {
			t.Errorf("%s[%d] = %+v, want %+v", tt.file, tt.idx, adv[tt.idx], tt.want)
		}
	}
}

func TestApplyDNFAdvisories(t *testing.T) {
	u := ParseDNFCheckUpdate(fixture(t, "dnf/fedora43-dnf5-check-update.txt"))
	ApplyDNFAdvisories(u, ParseDNFUpdateInfo(fixture(t, "dnf/fedora43-dnf5-updateinfo-avail.txt")))
	got := map[string][2]any{}
	for _, x := range u {
		got[x.Name] = [2]any{x.Security, x.Severity}
	}
	want := map[string][2]any{
		"NetworkManager": {false, ""},
		"curl":           {true, "Moderate"},
		"golang-github-prometheus-client-golang-devel": {false, ""},
		"kernel-core": {true, "Important"}, // max of None and Important
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestParseNEVRA(t *testing.T) {
	tests := []struct {
		in                  string
		name, arch, version string
		ok                  bool
	}{
		{"glibc-2.34-100.el9_4.2.x86_64", "glibc", "x86_64", "2.34-100.el9_4.2", true},
		{"vim-minimal-2:8.2.2637-44.el9_9.x86_64", "vim-minimal", "x86_64", "2:8.2.2637-44.el9_9", true},
		{"python3-libs-3.9.25-17.el9_9.x86_64", "python3-libs", "x86_64", "3.9.25-17.el9_9", true},
		{"nodots", "", "", "", false},
		{"foo-1.noarch", "", "", "", false},
	}
	for _, tt := range tests {
		n, a, v, ok := ParseNEVRA(tt.in)
		if n != tt.name || a != tt.arch || v != tt.version || ok != tt.ok {
			t.Errorf("ParseNEVRA(%q) = %q %q %q %v", tt.in, n, a, v, ok)
		}
	}
}

func TestParseRPMQuery(t *testing.T) {
	m := ParseRPMQuery(fixture(t, "dnf/rpm-qa.txt"))
	if m["kernel-core.x86_64"] != "5.14.0-611.9.1.el9_9" || m["vim-minimal.x86_64"] != "2:8.2.2637-21.el9" {
		t.Errorf("got %v", m)
	}
}

func TestParseNeedsRestarting(t *testing.T) {
	tests := []struct {
		exit     int
		file     string
		required bool
		reasons  []string
		ok       bool
	}{
		{0, "dnf/needs-restarting-ok.txt", false, nil, true},
		{1, "dnf/needs-restarting-required.txt", true, []string{"updated since boot: kernel, systemd"}, true},
		{1, "", false, nil, false}, // "No such command" (plugin missing)
		{2, "", false, nil, false},
	}
	for _, tt := range tests {
		outp := "No such command: needs-restarting."
		if tt.file != "" {
			outp = fixture(t, tt.file)
		}
		r, reasons, ok := ParseNeedsRestarting(tt.exit, outp)
		if r != tt.required || !reflect.DeepEqual(reasons, tt.reasons) || ok != tt.ok {
			t.Errorf("exit %d %s: got %v %v %v", tt.exit, tt.file, r, reasons, ok)
		}
	}
}

func TestParsePacman(t *testing.T) {
	u := ParsePacmanQu(fixture(t, "pacman/qu.txt") + "linux 6.17.9.arch1-1 -> 6.17.10.arch1-1 [ignored]\n")
	if len(u) != 11 {
		t.Fatalf("got %d upgrades, want 11 (ignored skipped)", len(u))
	}
	if u[3] != (Upgrade{Name: "expat", CurrentVersion: "2.10.0-1", CandidateVersion: "2.11.0-1"}) {
		t.Errorf("got %+v", u[3])
	}
	avgs, err := ParseArchAudit(fixture(t, "pacman/arch-audit-u.json"))
	if err != nil {
		t.Fatal(err)
	}
	ApplyArchAudit(u, avgs)
	got := map[string]string{}
	for _, x := range u {
		if x.Security {
			got[x.Name] = x.Severity
		}
	}
	// xz: fixed version 5.9.0-1 is newer than the candidate 5.8.5-1.
	want := map[string]string{"openssl": "High", "expat": "Medium"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("security = %v, want %v", got, want)
	}
	if a, err := ParseArchAudit(""); err != nil || a != nil {
		t.Errorf("empty output: %v %v", a, err)
	}
	if _, err := ParseArchAudit("Error: failed"); err == nil {
		t.Error("expected error for non-JSON output")
	}
}

func TestSeverity(t *testing.T) {
	tests := []struct{ a, b, want string }{
		{"", "Low", "Low"},
		{"Important", "Moderate", "Important"},
		{"Moderate", "Critical", "Critical"},
		{"High", "Medium", "High"},
		{"Low", "None", "Low"},
	}
	for _, tt := range tests {
		if got := maxSeverity(tt.a, tt.b); got != tt.want {
			t.Errorf("maxSeverity(%q,%q) = %q, want %q", tt.a, tt.b, got, tt.want)
		}
	}
}
