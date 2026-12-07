package backups

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestParseScheduleNext(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Skip("no tzdata")
	}
	base := time.Date(2026, 3, 10, 10, 30, 0, 0, time.UTC) // Tuesday
	tests := []struct {
		name string
		expr string
		loc  *time.Location
		from time.Time
		want time.Time
	}{
		{"daily", "0 3 * * *", time.UTC, base, time.Date(2026, 3, 11, 3, 0, 0, 0, time.UTC)},
		{"macro daily", "@daily", time.UTC, base, time.Date(2026, 3, 11, 0, 0, 0, 0, time.UTC)},
		{"every 15m", "*/15 * * * *", time.UTC, base, time.Date(2026, 3, 10, 10, 45, 0, 0, time.UTC)},
		{"strictly after", "30 10 * * *", time.UTC, base, time.Date(2026, 3, 11, 10, 30, 0, 0, time.UTC)},
		{"weekday names", "0 2 * * SUN", time.UTC, base, time.Date(2026, 3, 15, 2, 0, 0, 0, time.UTC)},
		{"dow 7 is sunday", "0 2 * * 7", time.UTC, base, time.Date(2026, 3, 15, 2, 0, 0, 0, time.UTC)},
		{"monthly", "@monthly", time.UTC, base, time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)},
		{"month names", "0 0 1 jan *", time.UTC, base, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)},
		{"dom or dow", "0 0 13 * 5", time.UTC, base, time.Date(2026, 3, 13, 0, 0, 0, 0, time.UTC)},
		{"range step", "0 8-18/5 * * *", time.UTC, base, time.Date(2026, 3, 10, 13, 0, 0, 0, time.UTC)},
		{"timezone", "0 3 * * *", berlin, base, time.Date(2026, 3, 11, 2, 0, 0, 0, time.UTC)},
		{"impossible", "0 0 30 2 *", time.UTC, base, time.Time{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, err := ParseSchedule(tt.expr)
			if err != nil {
				t.Fatal(err)
			}
			got := s.Next(tt.from, tt.loc)
			if !got.Equal(tt.want) {
				t.Fatalf("Next = %v, want %v", got.UTC(), tt.want)
			}
		})
	}
}

func TestParseScheduleInvalid(t *testing.T) {
	for _, expr := range []string{"", "* * * *", "60 * * * *", "* 24 * * *", "* * 0 * *", "* * * 13 *", "* * * * 8",
		"*/0 * * * *", "5-1 * * * *", "a * * * *", "1,,2 * * * *", "@reboot", strings.Repeat("1 ", 100)} {
		if _, err := ParseSchedule(expr); err == nil {
			t.Errorf("ParseSchedule(%q) succeeded", expr)
		}
	}
}

func TestMinInterval(t *testing.T) {
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tt := range []struct {
		expr string
		want time.Duration
	}{
		{"*/5 * * * *", 5 * time.Minute},
		{"0 * * * *", time.Hour},
		{"0 3 * * *", 24 * time.Hour},
		{"0,10 3 * * *", 10 * time.Minute},
	} {
		s, err := ParseSchedule(tt.expr)
		if err != nil {
			t.Fatal(err)
		}
		if got := s.MinInterval(from, time.UTC); got != tt.want {
			t.Errorf("%s: MinInterval = %s, want %s", tt.expr, got, tt.want)
		}
	}
}

func TestTargetInputValidate(t *testing.T) {
	ok := TargetInput{Name: "s3-main", Endpoint: "https://s3.example.com", Bucket: "zenit-backups", Prefix: "prod/a",
		Region: "eu-central-1", AccessKeyID: "AKIAEXAMPLE", SecretAccessKey: "secret/key+1"}
	tests := []struct {
		name      string
		mut       func(*TargetInput)
		allowHTTP bool
		creds     bool
		wantErr   bool
	}{
		{"ok", nil, false, true, false},
		{"bad name", func(t *TargetInput) { t.Name = "-x" }, false, true, true},
		{"http denied", func(t *TargetInput) { t.Endpoint = "http://minio:9000" }, false, true, true},
		{"http allowed", func(t *TargetInput) { t.Endpoint = "http://minio:9000" }, true, true, false},
		{"endpoint with path", func(t *TargetInput) { t.Endpoint = "https://s3.example.com/x" }, false, true, true},
		{"endpoint with userinfo", func(t *TargetInput) { t.Endpoint = "https://a:b@s3.example.com" }, false, true, true},
		{"endpoint ip", func(t *TargetInput) { t.Endpoint = "https://10.0.0.5:9000" }, false, true, false},
		{"bucket upper", func(t *TargetInput) { t.Bucket = "Backups" }, false, true, true},
		{"bucket dots", func(t *TargetInput) { t.Bucket = "a..b" }, false, true, true},
		{"prefix traversal", func(t *TargetInput) { t.Prefix = "a/../b" }, false, true, true},
		{"prefix leading slash", func(t *TargetInput) { t.Prefix = "/a" }, false, true, true},
		{"region", func(t *TargetInput) { t.Region = "EU WEST" }, false, true, true},
		{"missing creds on create", func(t *TargetInput) { t.AccessKeyID, t.SecretAccessKey = "", "" }, false, true, true},
		{"missing creds on update", func(t *TargetInput) { t.AccessKeyID, t.SecretAccessKey = "", "" }, false, false, false},
		{"secret without id", func(t *TargetInput) { t.AccessKeyID = "" }, false, false, true},
		{"secret with newline", func(t *TargetInput) { t.SecretAccessKey = "a\nb" }, false, true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := ok
			if tt.mut != nil {
				tt.mut(&in)
			}
			err := in.Validate(tt.allowHTTP, tt.creds)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil {
				if !errors.Is(err, ErrInvalid) {
					t.Fatalf("error %v does not wrap ErrInvalid", err)
				}
				if strings.Contains(err.Error(), in.SecretAccessKey) && in.SecretAccessKey != "" {
					t.Fatalf("error leaks the secret: %v", err)
				}
			}
		})
	}
}

func TestValidateSources(t *testing.T) {
	dir := func(p string, inc ...string) Source {
		return Source{Label: "dir:" + p, Directory: &DirectorySource{Path: p, Include: inc}}
	}
	db := func(label string, d DatabaseSource) Source { return Source{Label: label, Database: &d} }
	tests := []struct {
		name    string
		src     []Source
		wantErr bool
	}{
		{"ok", []Source{dir("/srv/app"), db("pg:app", DatabaseSource{Kind: DBPostgres, Name: "app"})}, false},
		{"empty", nil, true},
		{"relative path", []Source{dir("srv/app")}, true},
		{"traversal path", []Source{dir("/srv/../etc")}, true},
		{"root", []Source{dir("/")}, true},
		{"comma", []Source{dir("/srv/a,b")}, true},
		{"pattern traversal", []Source{dir("/srv/app", "../etc/*")}, true},
		{"pattern absolute", []Source{dir("/srv/app", "/etc/*")}, true},
		{"pattern doublestar", []Source{dir("/srv/app", "**/x")}, true},
		{"pattern ok", []Source{dir("/srv/app", "uploads/*.jpg")}, false},
		{"duplicate label", []Source{dir("/srv/app"), dir("/srv/app")}, true},
		{"bad label", []Source{{Label: "-x", Directory: &DirectorySource{Path: "/srv"}}}, true},
		{"both", []Source{{Label: "x", Directory: &DirectorySource{Path: "/srv"}, Database: &DatabaseSource{Kind: DBMySQL, Name: "a"}}}, true},
		{"neither", []Source{{Label: "x"}}, true},
		{"db kind", []Source{db("x", DatabaseSource{Kind: "oracle", Name: "a"})}, true},
		{"db name injection", []Source{db("x", DatabaseSource{Kind: DBMySQL, Name: "a;drop"})}, true},
		{"db option injection", []Source{db("x", DatabaseSource{Kind: DBPostgres, Name: "-ffoo"})}, true},
		{"db host", []Source{db("x", DatabaseSource{Kind: DBPostgres, Name: "a", Host: "--host=evil"})}, true},
		{"db user", []Source{db("x", DatabaseSource{Kind: DBPostgres, Name: "a", Username: "a b"})}, true},
		{"db port", []Source{db("x", DatabaseSource{Kind: DBPostgres, Name: "a", Port: 70000})}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateSources(tt.src, 32, 64)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
	if err := ValidateSources([]Source{dir("/a"), dir("/b")}, 1, 64); err == nil {
		t.Fatal("max sources not enforced")
	}
}

func TestSplitSourcesRemovesPasswords(t *testing.T) {
	src := []Source{
		{Label: "pg", Database: &DatabaseSource{Kind: DBPostgres, Name: "app", Password: "s3cr3t-pw"}},
		{Label: "dir", Directory: &DirectorySource{Path: "/srv"}},
	}
	b, pw, err := splitSources(src)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "s3cr3t-pw") || strings.Contains(string(b), "password") {
		t.Fatalf("sources JSON contains the password: %s", b)
	}
	if pw["pg"] != "s3cr3t-pw" || len(pw) != 1 {
		t.Fatalf("passwords = %v", pw)
	}
	if src[0].Database.Password != "s3cr3t-pw" {
		t.Fatal("input was modified")
	}
	// The password field is never marshaled.
	j, _ := json.Marshal(src[0])
	if strings.Contains(string(j), "s3cr3t") {
		t.Fatalf("Source marshals the password: %s", j)
	}
}

func TestValidateRestore(t *testing.T) {
	job := Job{SourceList: []Source{
		{Label: "dir:/srv", Directory: &DirectorySource{Path: "/srv"}},
		{Label: "pg", Database: &DatabaseSource{Kind: DBPostgres, Name: "app"}},
	}}
	tests := []struct {
		name    string
		p       RestoreParams
		wantErr bool
	}{
		{"dir ok", RestoreParams{TargetPath: "/var/restore/x"}, false},
		{"dir labels", RestoreParams{TargetPath: "/var/restore/x", SourceLabels: []string{"dir:/srv"}}, false},
		{"nothing", RestoreParams{}, true},
		{"relative", RestoreParams{TargetPath: "var/restore"}, true},
		{"traversal", RestoreParams{TargetPath: "/var/restore/../../etc"}, true},
		{"root", RestoreParams{TargetPath: "/"}, true},
		{"unknown label", RestoreParams{TargetPath: "/x/y", SourceLabels: []string{"nope"}}, true},
		{"db label as dir", RestoreParams{TargetPath: "/x/y", SourceLabels: []string{"pg"}}, true},
		{"labels without path", RestoreParams{SourceLabels: []string{"dir:/srv"}, Databases: []DatabaseRestore{{SourceLabel: "pg", TargetName: "app"}}}, true},
		{"db ok", RestoreParams{Databases: []DatabaseRestore{{SourceLabel: "pg", TargetName: "app_restored", Create: true}}}, false},
		{"db create needs identifier", RestoreParams{Databases: []DatabaseRestore{{SourceLabel: "pg", TargetName: "app-x", Create: true}}}, true},
		{"db injection", RestoreParams{Databases: []DatabaseRestore{{SourceLabel: "pg", TargetName: "a;drop"}}}, true},
		{"db unknown", RestoreParams{Databases: []DatabaseRestore{{SourceLabel: "x", TargetName: "a"}}}, true},
		{"db twice", RestoreParams{Databases: []DatabaseRestore{{SourceLabel: "pg", TargetName: "a"}, {SourceLabel: "pg", TargetName: "b"}}}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := ValidateRestore(job, tt.p); (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestAccessKeyHint(t *testing.T) {
	for in, want := range map[string]string{"AKIAIOSFODNN7EXAMPLE": "AKIA…MPLE", "abc": "•••", "": ""} {
		if got := AccessKeyHint(in); got != want {
			t.Errorf("AccessKeyHint(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestConfigValidate(t *testing.T) {
	c := Config{}
	c.ApplyDefaults()
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	c.DefaultTimezone = "Mars/Base"
	c.SchedulerBatch = -1
	err := c.Validate()
	if err == nil || !strings.Contains(err.Error(), "default_timezone") || !strings.Contains(err.Error(), "scheduler_batch") {
		t.Fatalf("err = %v", err)
	}
}

func TestRepoIDStable(t *testing.T) {
	a, b := RepoID([16]byte{1}, [16]byte{2}), RepoID([16]byte{1}, [16]byte{2})
	if a != b || a == RepoID([16]byte{1}, [16]byte{3}) {
		t.Fatal("RepoID not deterministic per (job, server)")
	}
}
