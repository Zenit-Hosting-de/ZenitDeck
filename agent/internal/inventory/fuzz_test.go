package inventory

import "testing"

func FuzzParsers(f *testing.F) {
	f.Add("NAME=\"Debian GNU/Linux\"\nVERSION_ID=\"12\"\nID=debian\n")
	f.Add("processor\t: 0\nmodel name\t: AMD EPYC\nprocessor\t: 1\n")
	f.Add("MemTotal:       16303000 kB\n")
	f.Add("btime 1700000000\n")
	f.Add("0123456789abcdef0123456789abcdef\n")
	f.Add("kvm\n")
	f.Fuzz(func(t *testing.T, content string) {
		_ = ParseDetectVirt(content)
		_ = ParseOSRelease(content)
		if n, _ := ParseCPUInfo(content); n < 0 {
			t.Fatalf("cpu count %d", n)
		}
		_ = ParseMemTotal(content)
		_, _ = ParseBootTime(content)
		if id := ParseMachineID(content); len(id) > 64 {
			t.Fatalf("machine id %q", id)
		}
	})
}
