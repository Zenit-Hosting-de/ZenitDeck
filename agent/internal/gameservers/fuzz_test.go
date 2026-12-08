package gameservers

import "testing"

// FuzzVDF: the app manifest lives in the instance directory owned by the
// (unprivileged) game user, and SteamCMD output comes from the network.
func FuzzVDF(f *testing.F) {
	f.Add(`"AppState" { "appid" "896660" "buildid" "12345" "UserConfig" { "language" "english" } }`)
	f.Add("log line\n\"896660\"\n{\n\"depots\"\n{\n\"branches\"\n{\n\"public\"\n{\n\"buildid\" \"9\"\n}\n}\n}\n}\n")
	f.Add(`"a" { "b" "c\"d" // comment` + "\n" + `} }`)
	f.Add(`"{" "}" { } "x`)
	f.Fuzz(func(t *testing.T, s string) {
		_, _ = parseVDF(s)
		if b, err := installedBuildID(s); err == nil && !buildIDRe.MatchString(b) {
			t.Fatalf("build id %q", b)
		}
		if b, err := latestBuildID(s, 896660, ""); err == nil && !buildIDRe.MatchString(b) {
			t.Fatalf("build id %q", b)
		}
	})
}
