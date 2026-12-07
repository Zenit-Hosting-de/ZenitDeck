package backups

import (
	"errors"
	"testing"

	"github.com/google/uuid"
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
		{"database name changed", pg(func(d *DatabaseSource) { d.Name = "other" }), "", base, "S3cret", false},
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
