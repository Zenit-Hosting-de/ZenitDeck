package sysctl

import (
	"maps"
	"strings"
	"testing"
)

// FuzzParseConf: whatever the drop-in contains, the parsed values render
// into a file that parses back to the same values, and keys are canonical.
func FuzzParseConf(f *testing.F) {
	f.Add("# c\nnet.ipv4.ip_forward = 1\n-net/ipv4/conf/eth0.100/rp_filter=2\n; x\nkernel.pid_max =  4194304 \n")
	f.Add("a..b = 1\n../x = 2\nnet.core.somaxconn\n=\n")
	f.Fuzz(func(t *testing.T, s string) {
		m := ParseConf(s)
		for k, v := range m {
			if c, err := Canonical(k); err != nil || c != k {
				t.Fatalf("key %q not canonical (%q, %v)", k, c, err)
			}
			if Normalize(v) != v || strings.Contains(v, "\n") {
				t.Fatalf("value %q not normalized", v)
			}
		}
		if back := ParseConf(FormatConf(m)); !maps.Equal(back, m) {
			t.Fatalf("round trip: %q != %q", back, m)
		}
	})
}

// FuzzCanonical: accepted keys never contain empty, "." or ".." path
// components (they are joined below /proc/sys).
func FuzzCanonical(f *testing.F) {
	for _, s := range []string{"net.ipv4.ip_forward", "net/ipv4/conf/eth0.100/rp_filter", "a/../b", "..", "a./b"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, key string) {
		comps, err := components(key)
		if err != nil {
			return
		}
		for _, c := range comps {
			if c == "" || c == "." || c == ".." || strings.Contains(c, "/") {
				t.Fatalf("key %q yields component %q", key, c)
			}
		}
		canon, err := Canonical(key)
		if err != nil {
			t.Fatalf("Canonical(%q): %v", key, err)
		}
		// The canonical form denotes the same parameter.
		comps2, err := components(canon)
		if err != nil || strings.Join(comps2, "\x00") != strings.Join(comps, "\x00") {
			t.Fatalf("canonical %q of %q differs: %q vs %q (%v)", canon, key, comps2, comps, err)
		}
	})
}
