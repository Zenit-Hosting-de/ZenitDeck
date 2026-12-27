package backups

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
)

func TestKeepStoredPasswords(t *testing.T) {
	srv := uuid.NullUUID{UUID: uuid.New(), Valid: true}
	other := uuid.NullUUID{UUID: uuid.New(), Valid: true}
	cluster := uuid.NullUUID{UUID: uuid.New(), Valid: true}
	pg := func(mut func(*DatabaseSource)) Source {
		d := &DatabaseSource{Kind: DBPostgres, Name: "app", Host: "db.internal", Port: 5432, Username: "backup"}
		if mut != nil {
			mut(d)
		}
		return Source{Label: "pg", Database: d}
	}
	oldSources := []Source{{Label: "dir", Directory: &DirectorySource{Path: "/srv"}}, pg(nil)}
	stored := map[string]string{"pg": "S3cret"}
	base := jobScope{ServerID: srv}
	tests := []struct {
		name  string
		src   Source
		pw    string
		scope jobScope
		want  string // kept password; "" with wantErr
		err   bool
	}{
		{"unchanged", pg(nil), "", base, "S3cret", false},
		{"database name changed", pg(func(d *DatabaseSource) { d.Name = "other" }), "", base, "", true},
		{"new password", pg(func(d *DatabaseSource) { d.Host = "attacker.example" }), "new", base, "new", false},
		{"host changed", pg(func(d *DatabaseSource) { d.Host = "attacker.example" }), "", base, "", true},
		{"port changed", pg(func(d *DatabaseSource) { d.Port = 6543 }), "", base, "", true},
		{"user changed", pg(func(d *DatabaseSource) { d.Username = "postgres" }), "", base, "", true},
		{"kind changed", pg(func(d *DatabaseSource) { d.Kind = DBMySQL }), "", base, "", true},
		{"server changed", pg(nil), "", jobScope{ServerID: other}, "", true},
		{"cluster instead of server", pg(nil), "", jobScope{ClusterID: cluster, ClusterRole: "db"}, "", true},
		{"label without stored password", Source{Label: "new", Database: &DatabaseSource{Kind: DBPostgres, Name: "x"}}, "", base, "", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pw := map[string]string{}
			if tc.pw != "" {
				pw[tc.src.Label] = tc.pw
			}
			err := keepStoredPasswords(pw, stored, oldSources, base, []Source{oldSources[0], tc.src}, tc.scope)
			if tc.err {
				if !errors.Is(err, ErrInvalid) {
					t.Fatalf("err = %v, want ErrInvalid", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if pw[tc.src.Label] != tc.want {
				t.Fatalf("password = %q, want %q", pw[tc.src.Label], tc.want)
			}
		})
	}
	// A cluster role change also needs the password again.
	cl := jobScope{ClusterID: cluster, ClusterRole: "db"}
	if err := keepStoredPasswords(map[string]string{}, stored, oldSources, cl, []Source{pg(nil)}, jobScope{ClusterID: cluster, ClusterRole: "web"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("cluster role change: %v", err)
	}
}

func TestRequiresAdminUpdate(t *testing.T) {
	tgtA, tgtB := uuid.New(), uuid.New()
	srvA, srvB := uuid.New(), uuid.New()
	clA := uuid.New()
	baseDB := DatabaseSource{Kind: DBPostgres, Name: "app", Host: "db.internal", Port: 5432, Username: "backup"}
	baseSources := []Source{
		{Label: "dir", Directory: &DirectorySource{Path: "/srv"}},
		{Label: "pg", Database: &baseDB},
	}
	cur := sqlc.BackupJob{TargetID: tgtA, ServerID: nullUUID(srvA)}
	baseIn := func() JobInput {
		d := baseDB
		return JobInput{
			TargetID: tgtA, ServerID: srvA,
			Sources: []Source{
				{Label: "dir", Directory: &DirectorySource{Path: "/srv"}},
				{Label: "pg", Database: &d},
			},
		}
	}
	stored := map[string]string{"pg": "secret"}
	tests := []struct {
		name           string
		stored         map[string]string
		activeRestores int
		mut            func(*JobInput)
		pw             map[string]string
		wantAdmin      bool
	}{
		{"no creds no restore: db name change ok", nil, 0, func(in *JobInput) { in.Sources[1].Database.Name = "other" }, nil, false},
		{"no creds no restore: target change ok", nil, 0, func(in *JobInput) { in.TargetID = tgtB }, nil, false},
		{"stored creds: unchanged ok", stored, 0, func(in *JobInput) { in.Description = "updated" }, nil, false},
		{"stored creds: db name change", stored, 0, func(in *JobInput) { in.Sources[1].Database.Name = "other" }, nil, true},
		{"stored creds: db name change with new pw", stored, 0, func(in *JobInput) { in.Sources[1].Database.Name = "other" }, map[string]string{"pg": "new"}, true},
		{"stored creds: db host change", stored, 0, func(in *JobInput) { in.Sources[1].Database.Host = "evil" }, map[string]string{"pg": "new"}, true},
		{"stored creds: db removed", stored, 0, func(in *JobInput) { in.Sources = in.Sources[:1] }, nil, true},
		{"stored creds: target changed", stored, 0, func(in *JobInput) { in.TargetID = tgtB }, nil, true},
		{"stored creds: server changed", stored, 0, func(in *JobInput) { in.ServerID = srvB }, nil, true},
		{"stored creds: cluster changed", stored, 0, func(in *JobInput) { in.ServerID, in.ClusterID, in.ClusterRole = uuid.Nil, clA, "db" }, nil, true},
		{"active restore: harmless update ok", stored, 1, func(in *JobInput) { in.Description = "notes"; in.Schedule = "0 4 * * *" }, nil, false},
		{"active restore: target change blocked", nil, 1, func(in *JobInput) { in.TargetID = tgtB }, nil, true},
		{"active restore: scope change blocked", nil, 1, func(in *JobInput) { in.ServerID = srvB }, nil, true},
		{"active restore: db name change blocked", nil, 1, func(in *JobInput) { in.Sources[1].Database.Name = "other" }, nil, true},
		{"active restore: db added blocked", nil, 1, func(in *JobInput) {
			in.Sources = append(in.Sources, Source{Label: "pg2", Database: &DatabaseSource{Kind: DBPostgres, Name: "x"}})
		}, nil, true},
		{"active restore: password change blocked", stored, 1, nil, map[string]string{"pg": "rotated"}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			in := baseIn()
			if tc.mut != nil {
				tc.mut(&in)
			}
			got, _ := requiresAdminUpdate(cur, baseSources, tc.stored, in, tc.pw, tc.activeRestores)
			if got != tc.wantAdmin {
				t.Fatalf("requiresAdminUpdate = %v, want %v", got, tc.wantAdmin)
			}
		})
	}
}

func TestBackupsSanitizeHelpers(t *testing.T) {
	if got := truncate("a\x00b\xffc", 10); got != "ab\uFFFDc" || strings.ContainsRune(got, 0) || !utf8.ValidString(got) {
		t.Fatalf("truncate = %q", got)
	}
	if got := (Actor{Name: "op\x00"}).name(); got != "op" {
		t.Fatalf("Actor.name = %q", got)
	}
	if got := (Actor{Name: "\x00"}).name(); got != "system" {
		t.Fatalf("Actor.name empty = %q", got)
	}
	if !hasControl("bad\x00text") || !hasControl("bad\xffutf8") {
		t.Fatal("hasControl did not reject NUL / invalid UTF-8")
	}
}
