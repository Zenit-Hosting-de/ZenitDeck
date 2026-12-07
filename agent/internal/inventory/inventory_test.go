package inventory

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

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
}

func TestCollectRealSystem(t *testing.T) {
	inv := Collector{DetectVirt: func(context.Context) string { return "" }}.Collect(context.Background())
	if inv.GetCpuCount() == 0 || inv.GetArch() == "" {
		t.Fatalf("unexpected inventory %+v", inv)
	}
}
