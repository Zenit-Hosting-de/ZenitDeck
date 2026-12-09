package setup

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadRootOnlyEnv(t *testing.T) {
	saved := rootOnlyOwner
	rootOnlyOwner = uint32(os.Getuid()) // #nosec G115 -- uids fit in uint32
	t.Cleanup(func() { rootOnlyOwner = saved })
	const key = "ZENITDECK_MIGRATION_DATABASE_URL"
	write := func(t *testing.T, content string, mode os.FileMode) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), "migrate.env")
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for _, tc := range []struct {
		name, content string
		mode          os.FileMode
		want, err     string
	}{
		{"plain", "# comment\n; other\nZENITDECK_MIGRATION_DATABASE_URL=postgres://o:p%40ss@h/db?sslmode=disable\n", 0o600, "postgres://o:p%40ss@h/db?sslmode=disable", ""},
		{"quoted, last wins", "ZENITDECK_MIGRATION_DATABASE_URL=postgres://a\n ZENITDECK_MIGRATION_DATABASE_URL = \"postgres://b c\"\n", 0o400, "postgres://b c", ""},
		{"other keys only", "ZENITDECK_DATABASE_URL=postgres://x\nZENITDECK_MIGRATION_DATABASE_URL_X=y\n", 0o600, "", "does not set"},
		{"empty value", "ZENITDECK_MIGRATION_DATABASE_URL=\n", 0o600, "", "does not set"},
		{"group readable", "ZENITDECK_MIGRATION_DATABASE_URL=postgres://a\n", 0o640, "", "must be 0600"},
		{"world readable", "ZENITDECK_MIGRATION_DATABASE_URL=postgres://a\n", 0o604, "", "must be 0600"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ReadRootOnlyEnv(write(t, tc.content, tc.mode), key)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("err %v, want %q", err, tc.err)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("got %q, %v; want %q", got, err, tc.want)
			}
		})
	}

	t.Run("symlink refused", func(t *testing.T) {
		target := write(t, key+"=postgres://a\n", 0o600)
		link := filepath.Join(t.TempDir(), "link.env")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadRootOnlyEnv(link, key); err == nil {
			t.Fatal("symlink accepted")
		}
	})
	t.Run("not owned by root", func(t *testing.T) {
		rootOnlyOwner = uint32(os.Getuid()) + 1                // #nosec G115 -- test
		defer func() { rootOnlyOwner = uint32(os.Getuid()) }() // #nosec G115 -- test
		if _, err := ReadRootOnlyEnv(write(t, key+"=postgres://a\n", 0o600), key); err == nil || !strings.Contains(err.Error(), "owned by uid") {
			t.Fatalf("foreign owner: %v", err)
		}
	})
	t.Run("missing", func(t *testing.T) {
		if _, err := ReadRootOnlyEnv(filepath.Join(t.TempDir(), "nope"), key); !os.IsNotExist(err) {
			t.Fatalf("missing file: %v", err)
		}
	})
}
