package metrics

import (
	"strings"
	"testing"
)

// FuzzProcParsers feeds arbitrary content to the /proc parsers.
func FuzzProcParsers(f *testing.F) {
	f.Add("cpu  10 0 5 100 1 0 0 0 0 0\ncpu0 1 2 3 4 5 6 7 8\n")
	f.Add("0.10 0.20 0.30 1/200 12345\n")
	f.Add("MemTotal:  16000 kB\nMemAvailable: 8000 kB\nSwapTotal: 0 kB\nSwapFree: 0 kB\n")
	f.Add("123.45 678.90\n")
	f.Add("Inter-|   Receive\n face |bytes\n  eth0: 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16\n")
	f.Add("   8       0 sda 1 2 3 4 5 6 7 8 9 10 11\n")
	f.Add("/dev/sda1 /mnt/with\\040space ext4 rw 0 0\n/dev/x /a\\ \\9 xfs rw 0 0\n")
	f.Fuzz(func(t *testing.T, content string) {
		_, _ = ParseProcStat(content)
		_, _ = ParseLoadAvg(content)
		_, _ = ParseMemInfo(content)
		_, _ = ParseUptime(content)
		_, _ = ParseNetDev(content)
		_, _ = ParseDiskStats(content)
		for _, m := range ParseMounts(content) {
			if m.FSType == "" || strings.ContainsAny(m.FSType, " \t\n") {
				t.Fatalf("fstype %q", m.FSType)
			}
		}
	})
}
