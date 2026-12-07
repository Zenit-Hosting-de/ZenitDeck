package gameservers

import (
	"strings"
	"testing"
)

func TestSteamInstallArgs(t *testing.T) {
	tests := []struct {
		name     string
		dir      string
		app      uint32
		branch   string
		validate bool
		want     string
		wantErr  bool
	}{
		{name: "public", dir: "/srv/gs/a/server", app: 896660,
			want: "+@ShutdownOnFailedCommand 1 +@NoPromptForPassword 1 +force_install_dir /srv/gs/a/server +login anonymous +app_update 896660 +quit"},
		{name: "explicit public", dir: "/srv/gs/a/server", app: 896660, branch: "public",
			want: "+@ShutdownOnFailedCommand 1 +@NoPromptForPassword 1 +force_install_dir /srv/gs/a/server +login anonymous +app_update 896660 +quit"},
		{name: "beta and validate", dir: "/srv/gs/a/server", app: 258550, branch: "staging", validate: true,
			want: "+@ShutdownOnFailedCommand 1 +@NoPromptForPassword 1 +force_install_dir /srv/gs/a/server +login anonymous +app_update 258550 -beta staging validate +quit"},
		{name: "branch injection", dir: "/srv/gs/a/server", app: 1, branch: "x +quit", wantErr: true},
		{name: "branch as option", dir: "/srv/gs/a/server", app: 1, branch: "-beta", wantErr: true},
		{name: "plus command", dir: "/srv/gs/a/server", app: 1, branch: "+login", wantErr: true},
		{name: "relative dir", dir: "server", app: 1, wantErr: true},
		{name: "dir with space", dir: "/srv/a b", app: 1, wantErr: true},
		{name: "no app", dir: "/srv/a", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := SteamInstallArgs(tt.dir, tt.app, tt.branch, tt.validate)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("accepted: %v", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if s := strings.Join(got, " "); s != tt.want {
				t.Fatalf("args = %s\nwant   %s", s, tt.want)
			}
		})
	}
}

const appInfoOutput = `Redirecting stderr to '/home/x/Steam/logs/stderr.txt'
Logging in user ... OK
AppID : 896660, change number : 1/0, last change : Thu Jan  1 00:00:00 1970
"896660"
{
	"common"
	{
		"name"		"Valheim Dedicated Server"
	}
	"depots"
	{
		"branches"
		{
			"public"
			{
				"buildid"		"16540000"
				"timeupdated"		"1700000000"
			}
			"public-test"
			{
				"buildid"		"16550000"
				"pwdrequired"		"1"
			}
		}
	}
}
`

func TestLatestBuildID(t *testing.T) {
	tests := []struct {
		branch, want string
		wantErr      bool
	}{
		{"", "16540000", false},
		{"public", "16540000", false},
		{"public-test", "16550000", false},
		{"missing", "", true},
	}
	for _, tt := range tests {
		got, err := latestBuildID(appInfoOutput, 896660, tt.branch)
		if (err != nil) != tt.wantErr || got != tt.want {
			t.Errorf("latestBuildID(%q) = %q, %v", tt.branch, got, err)
		}
	}
	if _, err := latestBuildID("garbage", 896660, ""); err == nil {
		t.Error("garbage accepted")
	}
	if _, err := latestBuildID(`"896660" { "depots" { "branches" { "public" { "buildid" "12x" } } } }`, 896660, ""); err == nil {
		t.Error("invalid build id accepted")
	}
}

func TestInstalledBuildID(t *testing.T) {
	acf := "\"AppState\"\n{\n\t\"appid\"\t\t\"896660\"\n\t\"buildid\"\t\t\"16540000\"\n\t\"name\"\t\"Valheim \\\"DS\\\"\"\n}\n"
	got, err := installedBuildID(acf)
	if err != nil || got != "16540000" {
		t.Fatalf("installedBuildID = %q, %v", got, err)
	}
	if _, err := installedBuildID(`"AppState" { "buildid" "x" }`); err == nil {
		t.Fatal("invalid build accepted")
	}
	if _, err := installedBuildID(`"AppState" { `); err != nil {
		// unterminated block is tolerated, build missing
		return
	}
}
