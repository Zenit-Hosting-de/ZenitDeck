package k8sprov

import (
	"strings"
	"testing"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"
)

func FuzzParsers(f *testing.F) {
	f.Add([]byte("NAME=\"Ubuntu\"\nID=ubuntu\nVERSION_ID=\"24.04\"\n"))
	f.Add([]byte("Filename\tType\tSize\tUsed\tPriority\n/swap.img file 2097148 0 -2\n"))
	f.Add([]byte("  sl  local_address rem_address   st\n   0: 00000000:1F90 00000000:0000 0A 00000000:00000000\n"))
	f.Add([]byte("abc123  k3s-airgap-images-amd64.tar.zst\n" + strings.Repeat("0", 64) + " *k3s\n"))
	f.Add([]byte("Name Location Size Created\non-demand-1 file:///var/lib/rancher/k3s/server/db/snapshots/on-demand-1 1234 2024-01-01T00:00:00Z\n"))
	f.Add([]byte("k3s version v1.30.2+k3s1 (abc)\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		_ = ParseOSRelease(data)
		_ = ParseSwaps(data)
		for port := range ParseProcNet(data, true) {
			if port == 0 || port > 65535 {
				t.Fatalf("port %d", port)
			}
		}
		_ = ParseProcNet(data, false)
		if sums, err := ParseChecksums(data); err == nil {
			for name, sum := range sums {
				if strings.ContainsAny(name, "/\\") || name == ".." || len(sum) != 64 {
					t.Fatalf("checksum entry %q=%q", name, sum)
				}
			}
		}
		for _, s := range ParseSnapshotList(string(data)) {
			if _, err := proto.Marshal(s); err != nil {
				t.Fatalf("snapshot not marshalable: %v", err)
			}
		}
		if v := parseInstalledVersion(string(data)); strings.ContainsFunc(v, func(r rune) bool { return r < '!' || r > '~' }) {
			t.Fatalf("version %q", v)
		}
		_, _ = ParseVersion(DistroK3s, string(data))
		_, _ = ParseVersion(DistroRKE2, string(data))
		_, _, _ = parseMajorMinor(string(data))
	})
}

func TestTruncateKeepsUTF8(t *testing.T) {
	s := strings.Repeat("ä", 40) // 2 bytes per rune
	if got := truncate(s, 63); !utf8.ValidString(got) || len(got) > 63+3 {
		t.Fatalf("truncate = %q", got)
	}
}

func TestParseInstalledVersion(t *testing.T) {
	for in, want := range map[string]string{
		"k3s version v1.30.2+k3s1 (abc)\ngo version go1.22\n": "v1.30.2+k3s1",
		"rke2 version v1.29.4+rke2r1 (def)\n":                 "v1.29.4+rke2r1",
		"k3s version v0\xec\n":                                "v0",
		"k3s version 1.30\n":                                  "",
		"something else\n":                                    "",
	} {
		if got := parseInstalledVersion(in); got != want {
			t.Errorf("parseInstalledVersion(%q) = %q, want %q", in, got, want)
		}
	}
}
