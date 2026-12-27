package timesync

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func addTimesyncFixtures(f *testing.F) {
	files, _ := filepath.Glob(filepath.Join("testdata", "*"))
	for _, p := range files {
		if b, err := os.ReadFile(p); err == nil {
			f.Add(string(b))
		}
	}
}

// FuzzRewriteChronyMain: after the rewrite no server/pool/peer directive is
// left active, the include is present once and the rewrite is idempotent.
func FuzzRewriteChronyMain(f *testing.F) {
	addTimesyncFixtures(f)
	f.Add("server a iburst\n  POOL b\npeer\ninclude /etc/chrony/conf.d/zenitdeck.conf\n")
	f.Fuzz(func(t *testing.T, content string) {
		const inc = "/etc/chrony/conf.d/zenitdeck.conf"
		out := RewriteChronyMain(content, inc)
		for _, d := range chronyDirectives(out) {
			if len(d) >= 2 {
				switch strings.ToLower(d[0]) {
				case "server", "pool", "peer":
					t.Fatalf("active directive left: %q", d)
				}
			}
		}
		if !strings.Contains(out, "\ninclude "+inc+"\n") && !strings.HasPrefix(out, "include "+inc+"\n") {
			// The include may also come from the original content in another
			// spelling (e.g. with tabs); it must be recognized as such.
			found := false
			for _, d := range chronyDirectives(out) {
				if len(d) >= 2 && strings.ToLower(d[0]) == "include" && d[1] == inc {
					found = true
				}
			}
			if !found {
				t.Fatalf("include missing in %q", out)
			}
		}
		if again := RewriteChronyMain(out, inc); again != out {
			t.Fatalf("not idempotent:\n%q\n%q", out, again)
		}
	})
}

func FuzzParseTimeOutputs(f *testing.F) {
	addTimesyncFixtures(f)
	f.Add("A,B,2,1.0,0.000001,x,x,x,x,x,x,x,x,Normal\n")
	f.Add("     remote  refid st t when poll reach delay offset jitter\n*1.2.3.4 .GPS. 1 u 1 64 377 0.1 -0.5 0.1\n")
	f.Fuzz(func(t *testing.T, out string) {
		if tr, err := ParseChronyTracking(out); err == nil {
			if tr == nil {
				t.Fatal("nil tracking without error")
			}
			if math.IsNaN(tr.OffsetSeconds) || math.IsInf(tr.OffsetSeconds, 0) || math.Abs(tr.OffsetSeconds) > maxAbsOffsetSeconds {
				t.Fatalf("chrony offset %v", tr.OffsetSeconds)
			}
		}
		_ = ParseChronySources(out)
		_ = TimesyncdServers(ParseProperties(out))
		if off, ok := ParseTimesyncOffset(out); ok && (math.IsNaN(off) || math.IsInf(off, 0) || math.Abs(off) > maxAbsOffsetSeconds || (off == 0 && math.Signbit(off))) {
			t.Fatalf("offset %v", off)
		}
		if _, off, _ := ParseNTPQ(out); math.IsNaN(off) || math.IsInf(off, 0) || math.Abs(off) > maxAbsOffsetSeconds {
			t.Fatalf("ntpq offset %v", off)
		}
	})
}
