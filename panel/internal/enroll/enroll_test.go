package enroll

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/pki"
)

func TestSanitizeName(t *testing.T) {
	tests := []struct{ in, want string }{
		{"web01", "web01"},
		{"Web01.Example.ORG", "web01.example.org"},
		{"my_host name", "my-host-name"},
		{"---", ""},
		{"", ""},
	}
	for _, tt := range tests {
		if got := SanitizeName(tt.in); got != tt.want {
			t.Errorf("SanitizeName(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestValidateLabels(t *testing.T) {
	tests := []struct {
		name    string
		labels  map[string]string
		wantErr bool
	}{
		{"ok", map[string]string{"env": "prod", "zenitdeck.io/role": "game"}, false},
		{"bad key", map[string]string{"bad key": "x"}, true},
		{"empty key", map[string]string{"": "x"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := ValidateLabels(tt.labels); (err != nil) != tt.wantErr {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestNameWithSuffix(t *testing.T) {
	long := strings.Repeat("a", 63)
	// 60 characters, then ".-b" at positions 61-63: cutting for "-2" ends in "-".
	dotted := strings.Repeat("b", 60) + ".-c"
	tests := []struct {
		name string
		base string
		n    int
		want string
	}{
		{"no suffix", "web01", 1, "web01"},
		{"short base", "web01", 2, "web01-2"},
		{"63 characters, second", long, 2, strings.Repeat("a", 61) + "-2"},
		{"63 characters, tenth", long, 10, strings.Repeat("a", 60) + "-10"},
		{"63 characters, 999th", long, 999, strings.Repeat("a", 59) + "-999"},
		{"cut ends in separators", dotted, 2, strings.Repeat("b", 60) + "-2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := nameWithSuffix(tt.base, tt.n)
			if got != tt.want {
				t.Fatalf("nameWithSuffix = %q, want %q", got, tt.want)
			}
			if err := ValidateName(got); err != nil {
				t.Fatalf("result does not validate: %v", err)
			}
			if len(got) > 63 {
				t.Fatalf("%d characters", len(got))
			}
		})
	}
}

func TestIsNameConflict(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"servers.name", &pgconn.PgError{Code: "23505", ConstraintName: "servers_name_key"}, true},
		{"wrapped", fmt.Errorf("insert: %w", &pgconn.PgError{Code: "23505", ConstraintName: "servers_name_key"}), true},
		{"other constraint", &pgconn.PgError{Code: "23505", ConstraintName: "agent_certs_pkey"}, false},
		{"other code", &pgconn.PgError{Code: "40001", ConstraintName: "servers_name_key"}, false},
		{"plain error", errors.New("x"), false},
		{"nil", nil, false},
	}
	for _, tt := range tests {
		if got := isNameConflict(tt.err); got != tt.want {
			t.Errorf("%s: isNameConflict = %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestInstallCommandsRedactTokenFromArgv(t *testing.T) {
	caData, err := pki.Generate()
	if err != nil {
		t.Fatal(err)
	}
	ca, err := pki.Load(caData)
	if err != nil {
		t.Fatal(err)
	}
	svc := &Service{ca: ca, opts: Options{PublicURL: "https://deck.example.org"}}
	const tok = "zdt_secret-token-value-123"
	caArg := "--ca " + ca.Fingerprint()

	for _, tc := range []struct {
		name string
		cmd  string
	}{
		{"install", svc.InstallCommand(tok)},
		{"verified", svc.VerifiedInstallCommand(tok, "sha256:deadbeef")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, bad := range []string{tok, "--token", "sudo env "} {
				if strings.Contains(tc.cmd, bad) {
					t.Errorf("command contains %q:\n%s", bad, tc.cmd)
				}
			}
			for _, want := range []string{"ZENITDECK_ENROLL_TOKEN", "sudo --preserve-env=ZENITDECK_ENROLL_TOKEN", caArg} {
				if !strings.Contains(tc.cmd, want) {
					t.Errorf("command missing %q:\n%s", want, tc.cmd)
				}
			}
			// Keep --ca <fp> whitespace-delimited for scripts parsing installCommand.
			after := strings.SplitN(tc.cmd, "--ca ", 2)[1]
			if got := strings.Fields(after)[0]; got != ca.Fingerprint() {
				t.Errorf("parsed --ca = %q, want %q", got, ca.Fingerprint())
			}
		})
	}
}
