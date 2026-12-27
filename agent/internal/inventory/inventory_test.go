package inventory

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/encoding/protojson"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

const debianOSRelease = `PRETTY_NAME="Debian GNU/Linux 12 (bookworm)"
NAME="Debian GNU/Linux"
VERSION_ID="12"
VERSION="12 (bookworm)"
ID=debian
# comment
HOME_URL="https://www.debian.org/"
QUOTED='single quoted'
ESCAPED="a \"b\" c"
`

const x86CPUInfo = `processor	: 0
vendor_id	: GenuineIntel
model name	: Intel(R) Xeon(R) CPU E5-2680 v4 @ 2.40GHz
flags		: fpu vme

processor	: 1
vendor_id	: GenuineIntel
model name	: Intel(R) Xeon(R) CPU E5-2680 v4 @ 2.40GHz
`

const arm64CPUInfo = `processor	: 0
BogoMIPS	: 108.00
CPU implementer	: 0x41

processor	: 1
BogoMIPS	: 108.00

processor	: 2

processor	: 3

Hardware	: BCM2835
`

const arm32CPUInfo = `Processor	: ARMv7 Processor rev 4 (v7l)
processor	: 0
BogoMIPS	: 38.40
`

const memInfo = `MemTotal:       16303428 kB
MemFree:         1234567 kB
`

const procStat = `cpu  10132153 290696 3084719 46828483 16683 0 25195 0 0 0
cpu0 1393280 32966 572056 13343292 6130 0 17875 0 0 0
intr 1462898
ctxt 4176534
btime 1764590400
processes 26442
`

func TestParseOSRelease(t *testing.T) {
	m := ParseOSRelease(debianOSRelease)
	tests := []struct{ key, want string }{
		{"ID", "debian"},
		{"PRETTY_NAME", "Debian GNU/Linux 12 (bookworm)"},
		{"VERSION_ID", "12"},
		{"QUOTED", "single quoted"},
		{"ESCAPED", `a "b" c`},
		{"MISSING", ""},
	}
	for _, tt := range tests {
		t.Run(tt.key, func(t *testing.T) {
			if got := m[tt.key]; got != tt.want {
				t.Fatalf("%s = %q, want %q", tt.key, got, tt.want)
			}
		})
	}
}

func TestParseCPUInfo(t *testing.T) {
	tests := []struct {
		name      string
		in        string
		wantCount int
		wantModel string
	}{
		{"x86", x86CPUInfo, 2, "Intel(R) Xeon(R) CPU E5-2680 v4 @ 2.40GHz"},
		{"arm64 without model name", arm64CPUInfo, 4, "BCM2835"},
		{"arm32", arm32CPUInfo, 1, "ARMv7 Processor rev 4 (v7l)"},
		{"empty", "", 0, ""},
		{"negative processor ignored", "processor : -1\nprocessor : 0\n", 1, ""},
		{"line exceeding 64KiB", "flags : " + strings.Repeat("a", 70<<10) + "\nprocessor : 0\nprocessor : 1\nmodel name : Big\n", 2, "Big"},
		{"nul and invalid utf8 cleaned", "model name : \x00\xff\nmodel name : Intel\x00\xffCore\nprocessor : 0\n", 1, "IntelCore"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n, m := ParseCPUInfo(tt.in)
			if n != tt.wantCount || m != tt.wantModel {
				t.Fatalf("got (%d, %q), want (%d, %q)", n, m, tt.wantCount, tt.wantModel)
			}
		})
	}
}

func TestParseMemTotal(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want uint64
	}{
		{"kB", memInfo, 16303428 * 1024},
		{"no unit", "MemTotal: 42\n", 42},
		{"missing", "MemFree: 1 kB\n", 0},
		{"garbage", "MemTotal: lots\n", 0},
		{"kB overflow", fmt.Sprintf("MemTotal: %d kB\n", uint64(math.MaxUint64/1024)+1), 0},
		{"nul corrupted line", "MemTotal: 100 kB\x00\n", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ParseMemTotal(tt.in); got != tt.want {
				t.Fatalf("got %d want %d", got, tt.want)
			}
		})
	}
}

func TestParseBootTime(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		want    time.Time
		wantErr bool
	}{
		{"present", procStat, time.Unix(1764590400, 0).UTC(), false},
		{"missing", "cpu 1 2 3\n", time.Time{}, true},
		{"invalid", "btime abc\n", time.Time{}, true},
		{"negative rejected", "btime -1\n", time.Time{}, true},
		{"past protobuf max rejected", fmt.Sprintf("btime %d\n", int64(maxBootTimeSecs)+1), time.Time{}, true},
		{"nul rejected", "btime 1764590400\x00\n", time.Time{}, true},
		{"long line before btime", "intr " + strings.Repeat("1", (1<<20)+1024) + "\nbtime 1764590400\n", time.Unix(1764590400, 0).UTC(), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseBootTime(tt.in)
			if (err != nil) != tt.wantErr || !got.Equal(tt.want) {
				t.Fatalf("got (%v, %v), want (%v, err=%v)", got, err, tt.want, tt.wantErr)
			}
		})
	}
}

func TestParseMachineID(t *testing.T) {
	tests := []struct{ in, want string }{
		{"0123456789abcdef0123456789ABCDEF\n", "0123456789abcdef0123456789abcdef"},
		{"short", ""},
		{"zz23456789abcdef0123456789abcdef", ""},
		{"0123456789abcdef\x00123456789abcdef", ""},
		{"K123456789abcdef0123456789abcdef", ""},
		{"", ""},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			if got := ParseMachineID(tt.in); got != tt.want {
				t.Fatalf("got %q want %q", got, tt.want)
			}
		})
	}
}

func TestParseDetectVirt(t *testing.T) {
	tests := []struct{ in, want string }{
		{"kvm\n", "kvm"},
		{"none\n", "none"},
		{"\x00\n\xffkvm\x00\nextra\n", "kvm"},
		{"", ""},
	}
	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			if got := ParseDetectVirt(tt.in); got != tt.want {
				t.Fatalf("got %q want %q", got, tt.want)
			}
		})
	}
}

func TestParseOSReleaseBoundsAndCleaning(t *testing.T) {
	var b strings.Builder
	for i := range maxOSReleaseKeys + 50 {
		fmt.Fprintf(&b, "K%d=v%d\n", i, i)
	}
	fmt.Fprintf(&b, "%s=too-long-key\n", strings.Repeat("X", maxOSReleaseKeyLen+1))
	fmt.Fprintf(&b, "PRETTY_NAME=\"Debian\x00\xff %s\"\n", strings.Repeat("é", 400))
	fmt.Fprintf(&b, "ID=deb\x00ian\n")

	m := ParseOSRelease(b.String())
	if len(m) != maxOSReleaseKeys {
		t.Fatalf("map len = %d, want capped at %d", len(m), maxOSReleaseKeys)
	}
	// Fresh input focusing on cleaning & rune-safe truncation.
	m2 := ParseOSRelease("ID=deb\x00ian\xff\nPRETTY_NAME=\"a\x00\xff" + strings.Repeat("é", 400) + "\"\n" + strings.Repeat("K", maxOSReleaseKeyLen+1) + "=ignored\n")
	if m2["ID"] != "debian" {
		t.Fatalf("ID = %q, want debian", m2["ID"])
	}
	if _, ok := m2[strings.Repeat("K", maxOSReleaseKeyLen+1)]; ok {
		t.Fatal("oversized key must be ignored")
	}
	pn := m2["PRETTY_NAME"]
	if len(pn) > maxFieldLen || !utf8.ValidString(pn) || strings.ContainsRune(pn, 0) {
		t.Fatalf("PRETTY_NAME invalid: len=%d valid=%v", len(pn), utf8.ValidString(pn))
	}
}

func TestCollectSymlinkFIFOAndSizeSafety(t *testing.T) {
	outsideDir := t.TempDir()
	outsideMachineID := filepath.Join(outsideDir, "machine-id")
	if err := os.WriteFile(outsideMachineID, []byte("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	outsideOSRelease := filepath.Join(outsideDir, "os-release")
	if err := os.WriteFile(outsideOSRelease, []byte("ID=escaped\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	for _, d := range []string{"etc", "usr/lib", "proc"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Intra-root relative symlink for /etc/os-release must work.
	if err := os.WriteFile(filepath.Join(root, "usr/lib/os-release"), []byte("ID=inside\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../usr/lib/os-release", filepath.Join(root, "etc/os-release")); err != nil {
		t.Fatal(err)
	}
	// Escaping symlink for /etc/machine-id must be blocked.
	if err := os.Symlink(outsideMachineID, filepath.Join(root, "etc/machine-id")); err != nil {
		t.Fatal(err)
	}
	// Intra-root symlink for /proc/cpuinfo must be blocked by O_NOFOLLOW.
	if err := os.WriteFile(filepath.Join(root, "proc/real-cpuinfo"), []byte("processor : 0\nmodel name : Fake\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real-cpuinfo", filepath.Join(root, "proc/cpuinfo")); err != nil {
		t.Fatal(err)
	}
	// FIFO at /proc/meminfo must not block.
	if err := syscall.Mkfifo(filepath.Join(root, "proc/meminfo"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Oversized /proc/stat must be ignored.
	if err := os.WriteFile(filepath.Join(root, "proc/stat"), []byte("btime 1764590400\n"+strings.Repeat("x", maxProcStatFileBytes)), 0o644); err != nil {
		t.Fatal(err)
	}

	c := Collector{
		Root:       root,
		DetectVirt: func(context.Context) string { return "kvm\x00\xff" },
		Interfaces: func() ([]*agentv1.NetworkInterface, error) {
			return []*agentv1.NetworkInterface{{Name: "eth0\x00", Mac: "aa:bb\xff", Addresses: []string{"10.0.0.2/24\x00\xff"}}}, nil
		},
		Uname: func() (string, string, error) { return "6.1\x00\xff", "x86_64\x00\xff", nil },
	}
	inv := c.Collect(context.Background())
	if inv.GetOsId() != "inside" {
		t.Fatalf("os_id = %q, want inside", inv.GetOsId())
	}
	if inv.GetMachineId() != "" {
		t.Fatalf("escaping machine-id symlink must be rejected, got %q", inv.GetMachineId())
	}
	if inv.GetCpuModel() != "" {
		t.Fatalf("proc/cpuinfo symlink must be rejected, got %q", inv.GetCpuModel())
	}
	if inv.GetMemoryTotalBytes() != 0 {
		t.Fatalf("FIFO meminfo must return 0, got %d", inv.GetMemoryTotalBytes())
	}
	if inv.GetBootTime() != nil {
		t.Fatalf("oversized proc/stat must be ignored, got %v", inv.GetBootTime())
	}
	if inv.GetVirtualization() != "kvm" || inv.GetKernel() != "6.1" || inv.GetArch() != "x86_64" {
		t.Fatalf("dirty strings not cleaned: virt=%q kernel=%q arch=%q", inv.GetVirtualization(), inv.GetKernel(), inv.GetArch())
	}
	if inv.GetInterfaces()[0].GetName() != "eth0" || inv.GetInterfaces()[0].GetMac() != "aa:bb" || inv.GetInterfaces()[0].GetAddresses()[0] != "10.0.0.2/24" {
		t.Fatalf("interface strings not cleaned: %+v", inv.GetInterfaces()[0])
	}
	if _, err := protojson.Marshal(inv); err != nil {
		t.Fatalf("protojson.Marshal failed: %v", err)
	}

	// Escaping symlink on /etc/os-release falls back only to in-root /usr/lib/os-release.
	if err := os.Remove(filepath.Join(root, "etc/os-release")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideOSRelease, filepath.Join(root, "etc/os-release")); err != nil {
		t.Fatal(err)
	}
	inv2 := c.Collect(context.Background())
	if inv2.GetOsId() != "inside" {
		t.Fatalf("escaping os-release must not be read, got %q", inv2.GetOsId())
	}
	if err := os.Remove(filepath.Join(root, "usr/lib/os-release")); err != nil {
		t.Fatal(err)
	}
	if got := c.Collect(context.Background()).GetOsId(); got != "" {
		t.Fatalf("escaping os-release without fallback must be empty, got %q", got)
	}

	// Non-existent Root must never fall back to host /.
	inv3 := Collector{
		Root:       filepath.Join(root, "does-not-exist"),
		DetectVirt: func(context.Context) string { return "" },
		Interfaces: func() ([]*agentv1.NetworkInterface, error) { return nil, nil },
		Uname:      func() (string, string, error) { return "6.1", "x86_64", nil },
	}.Collect(context.Background())
	if inv3.GetOsId() != "" || inv3.GetMachineId() != "" || inv3.GetMemoryTotalBytes() != 0 {
		t.Fatalf("missing root leaked host data: %+v", inv3)
	}
}

func TestCollectFromFixtureRoot(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		"etc/os-release": debianOSRelease,
		"etc/machine-id": "0123456789abcdef0123456789abcdef\n",
		"proc/cpuinfo":   x86CPUInfo,
		"proc/meminfo":   memInfo,
		"proc/stat":      procStat,
	}
	for p, c := range files {
		full := filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	c := Collector{
		Root:       root,
		DetectVirt: func(context.Context) string { return "kvm" },
		Interfaces: func() ([]*agentv1.NetworkInterface, error) {
			return []*agentv1.NetworkInterface{{Name: "eth0", Mac: "aa:bb:cc:dd:ee:ff", Addresses: []string{"10.0.0.2/24"}}}, nil
		},
		Uname: func() (string, string, error) { return "6.1.0-28-amd64", "x86_64", nil },
	}
	inv := c.Collect(context.Background())
	if inv.GetOsId() != "debian" || inv.GetOsVersion() != "12" || inv.GetOsName() != "Debian GNU/Linux 12 (bookworm)" {
		t.Fatalf("os: %+v", inv)
	}
	if inv.GetKernel() != "6.1.0-28-amd64" || inv.GetArch() != "x86_64" {
		t.Fatalf("uname: %+v", inv)
	}
	if inv.GetCpuCount() != 2 || inv.GetMemoryTotalBytes() != 16303428*1024 || inv.GetMachineId() == "" {
		t.Fatalf("hw: %+v", inv)
	}
	if inv.GetBootTime().AsTime().Unix() != 1764590400 || inv.GetVirtualization() != "kvm" || len(inv.GetInterfaces()) != 1 {
		t.Fatalf("misc: %+v", inv)
	}

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got := c.Collect(context.Background())
			if got.GetOsId() != "debian" || got.GetCpuCount() != 2 {
				t.Errorf("concurrent collect mismatch: %+v", got)
			}
		}()
	}
	wg.Wait()
}

func TestCollectRealSystem(t *testing.T) {
	inv := Collector{DetectVirt: func(context.Context) string { return "" }}.Collect(context.Background())
	if inv.GetCpuCount() == 0 || inv.GetArch() == "" {
		t.Fatalf("unexpected inventory %+v", inv)
	}
}
