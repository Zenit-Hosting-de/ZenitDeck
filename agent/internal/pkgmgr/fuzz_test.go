package pkgmgr

import (
	"os"
	"path/filepath"
	"testing"
)

func addPkgFixtures(f *testing.F) {
	files, _ := filepath.Glob(filepath.Join("testdata", "*", "*"))
	for _, p := range files {
		if b, err := os.ReadFile(p); err == nil {
			f.Add(string(b))
		}
	}
}

// FuzzParsers runs every package manager output parser on the same input;
// they read the output of tools whose data comes from (possibly hostile)
// repositories and must not panic.
func FuzzParsers(f *testing.F) {
	addPkgFixtures(f)
	f.Add("Inst libc6 [2.36-9] (2.36-9+deb12u1 Debian-Security:12/stable-security [amd64])\n")
	f.Add("foo.x86_64 1:2.3-4.el9 baseos\nObsoleting Packages\n")
	f.Fuzz(func(t *testing.T, out string) {
		for _, u := range append(append(ParseAptList(out), ParseDNFCheckUpdate(out)...), ParsePacmanQu(out)...) {
			if u.Name == "" {
				t.Fatalf("upgrade without name from %q", out)
			}
		}
		_ = ParseAptSimulation(out)
		_, _, _ = ParseNeedsRestarting(0, out)
		_, _, _ = ParseNeedsRestarting(1, out)
		_ = ParseDNFUpdateInfo(out)
		_, _, _, _ = ParseNEVRA(out)
		_ = ParseRPMQuery(out)
		_, _ = ParseArchAudit(out)
		_ = ParseDpkgQuery(out)
		_ = MatchPacmanQuery([]string{"bash", "linux"}, out)
	})
}

// FuzzCompareVersions checks that the version order is consistent.
func FuzzCompareVersions(f *testing.F) {
	f.Add("1:2.3-4", "2.3-4")
	f.Add("1.0~rc1", "1.0")
	f.Add("1.0a", "1.0.1")
	f.Add("00010", "10")
	f.Add("1.0+b1", "1.0-1")
	f.Fuzz(func(t *testing.T, a, b string) {
		ab, ba := CompareVersions(a, b), CompareVersions(b, a)
		if ab != -ba {
			t.Fatalf("CompareVersions(%q, %q) = %d but reverse = %d", a, b, ab, ba)
		}
		if CompareVersions(a, a) != 0 {
			t.Fatalf("CompareVersions(%q, %q) != 0", a, a)
		}
	})
}
