package accounts

import (
	"bytes"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

func TestKeyFileRenderPreservesForeignLines(t *testing.T) {
	foreign := keyLine(ed25519Key(t), "foreign@host")
	block := BeginMarker + "\n" + blockNote + "\nOLD\n" + EndMarker + "\n"
	tests := []struct {
		name  string
		in    string
		lines []string
		want  string
	}{
		{"empty file, no keys", "", nil, ""},
		{"empty file, new block", "", []string{"K1"}, BeginMarker + "\n" + blockNote + "\nK1\n" + EndMarker + "\n"},
		{"append after foreign", foreign + "\n", []string{"K1"},
			foreign + "\n" + BeginMarker + "\n" + blockNote + "\nK1\n" + EndMarker + "\n"},
		{"foreign without trailing newline", foreign, []string{"K1"},
			foreign + "\n" + BeginMarker + "\n" + blockNote + "\nK1\n" + EndMarker + "\n"},
		{"foreign without trailing newline, no keys", foreign, nil, foreign},
		{"replace block in the middle, CRLF and odd bytes kept",
			"# head\r\n" + foreign + "  \n" + block + "\n\n  # tail \t\n",
			[]string{"K1", "K2"},
			"# head\r\n" + foreign + "  \n" + BeginMarker + "\n" + blockNote + "\nK1\nK2\n" + EndMarker + "\n\n\n  # tail \t\n"},
		{"remove block", "a\n" + block + "b\n", nil, "a\nb\n"},
		{"block at end without final newline", "a\n" + strings.TrimSuffix(block, "\n"), []string{"K"},
			"a\n" + BeginMarker + "\n" + blockNote + "\nK\n" + EndMarker + "\n"},
		{"markers with trailing blanks and CRLF", "a\n" + BeginMarker + " \r\nOLD\r\n" + EndMarker + "\r\nb", []string{"K"},
			"a\n" + BeginMarker + "\n" + blockNote + "\nK\n" + EndMarker + "\nb"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kf, err := ParseKeyFile([]byte(tt.in))
			if err != nil {
				t.Fatal(err)
			}
			got := kf.Render(tt.lines)
			if string(got) != tt.want {
				t.Fatalf("render:\n got %q\nwant %q", got, tt.want)
			}
			// Idempotent: rendering the same keys again changes nothing.
			kf2, err := ParseKeyFile(got)
			if err != nil {
				t.Fatal(err)
			}
			if again := kf2.Render(tt.lines); !bytes.Equal(again, got) {
				t.Fatalf("not idempotent:\n1st %q\n2nd %q", got, again)
			}
			if len(tt.lines) > 0 && !kf2.HasBlock {
				t.Fatal("block missing after render")
			}
			if len(tt.lines) > 0 && !slicesEqual(kf2.Managed[1:], tt.lines) {
				t.Fatalf("managed lines = %q", kf2.Managed)
			}
		})
	}
}

func slicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestParseKeyFileErrors(t *testing.T) {
	tests := []struct{ name, in string }{
		{"two blocks", BeginMarker + "\n" + EndMarker + "\n" + BeginMarker + "\n" + EndMarker + "\n"},
		{"begin without end", "a\n" + BeginMarker + "\nx\n"},
		{"end without begin", EndMarker + "\n"},
		{"nested begin", BeginMarker + "\n" + BeginMarker + "\n" + EndMarker + "\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := ParseKeyFile([]byte(tt.in)); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}

func TestKeyFileManagedAndForeignKeys(t *testing.T) {
	a, b, c := ed25519Key(t), ecdsaKey(t), ed25519Key(t)
	in := "# comment\n" + keyLine(a, "foreign-a") + "\n" +
		`no-pty,from="10.0.0.0/8" ` + keyLine(c, "foreign-c") + "\n" +
		"garbage line\n" +
		BeginMarker + "\n" + blockNote + "\n" +
		`from="10.0.0.1,!10.0.0.2",no-pty ` + keyLine(b, "managed-b") + "\n" +
		"not a key\n" +
		EndMarker + "\n"
	kf, err := ParseKeyFile([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	foreign := kf.ForeignKeys()
	if len(foreign) != 2 || foreign[0].GetComment() != "foreign-a" || foreign[0].GetFingerprint() != ssh.FingerprintSHA256(a) ||
		foreign[1].GetFingerprint() != ssh.FingerprintSHA256(c) {
		t.Fatalf("foreign = %v", foreign)
	}
	for _, f := range foreign {
		if f.GetKey() != "" || f.GetType() != "" || len(f.GetOptions()) != 0 {
			t.Fatalf("foreign key exposes more than comment and fingerprint: %v", f)
		}
	}
	managed := kf.ManagedKeys()
	if len(managed) != 1 {
		t.Fatalf("managed = %v", managed)
	}
	m := managed[0]
	if m.GetType() != b.Type() || m.GetComment() != "managed-b" || m.GetFingerprint() != ssh.FingerprintSHA256(b) {
		t.Fatalf("managed = %v", m)
	}
	if want := []string{"from=10.0.0.1,!10.0.0.2", "no-pty"}; !slicesEqual(m.GetOptions(), want) {
		t.Fatalf("options = %q, want %q", m.GetOptions(), want)
	}
	// Round trip: what ListKeys reports can be sent back unchanged.
	line, _, err := ValidateKey(m, DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	if want := `from="10.0.0.1,!10.0.0.2",no-pty ` + keyLine(b, "managed-b"); line != want {
		t.Fatalf("line = %q, want %q", line, want)
	}
}

func TestValidateOptions(t *testing.T) {
	tests := []struct {
		name         string
		opts         []string
		allowCommand bool
		want         string
		wantErr      bool
	}{
		{"none", nil, false, "", false},
		{"flags", []string{"no-pty", "no-port-forwarding", "no-agent-forwarding", "no-X11-forwarding"}, false,
			"no-pty,no-port-forwarding,no-agent-forwarding,no-X11-forwarding", false},
		{"from list", []string{"from=10.0.0.0/8,*.example.org,!bad.example.org,2001:db8::/32"}, false,
			`from="10.0.0.0/8,*.example.org,!bad.example.org,2001:db8::/32"`, false},
		{"from bad cidr", []string{"from=10.0.0.0/99"}, false, "", true},
		{"from quote injection", []string{`from=1.2.3.4" ,command="/bin/sh`}, false, "", true},
		{"from empty", []string{"from="}, false, "", true},
		{"from without value", []string{"from"}, false, "", true},
		{"command denied by policy", []string{"command=/usr/bin/true"}, false, "", true},
		{"command allowed", []string{"command=/usr/local/bin/backup --run"}, true, `command="/usr/local/bin/backup --run"`, false},
		{"command quote", []string{`command=/bin/echo "x"`}, true, "", true},
		{"command backslash", []string{`command=/bin/echo \x`}, true, "", true},
		{"command newline", []string{"command=/bin/true\nssh-ed25519 AAAA"}, true, "", true},
		{"flag with value", []string{"no-pty=1"}, false, "", true},
		{"unknown option", []string{"permitopen=localhost:80"}, false, "", true},
		{"environment", []string{"environment=LD_PRELOAD=/tmp/x"}, false, "", true},
		{"wrong case", []string{"No-Pty"}, false, "", true},
		{"duplicate", []string{"no-pty", "no-pty"}, false, "", true},
		{"too many", strings.Split(strings.Repeat("no-pty,", 17), ",")[:17], false, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ValidateOptions(tt.opts, tt.allowCommand)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if err == nil && strings.Join(got, ",") != tt.want {
				t.Fatalf("got %q, want %q", strings.Join(got, ","), tt.want)
			}
		})
	}
}

func TestValidateKey(t *testing.T) {
	ed, ec := ed25519Key(t), ecdsaKey(t)
	r2048, r3072 := rsaKeys(t)
	cfg := DefaultConfig()
	edOnly := DefaultConfig()
	edOnly.AllowedKeyTypes = []string{KeyTypeED25519}

	bad := protoKey(ed, "x")
	bad.Key = "!!!"
	mismatch := protoKey(ed, "x")
	mismatch.Type = KeyTypeECDSA256
	truncated := protoKey(ed, "x")
	truncated.Key = truncated.Key[:20]

	tests := []struct {
		name    string
		key     *agentv1.AuthorizedKey
		cfg     Config
		wantErr bool
	}{
		{"ed25519", protoKey(ed, "alice@laptop"), cfg, false},
		{"ed25519 no comment", protoKey(ed, ""), cfg, false},
		{"ecdsa", protoKey(ec, "c"), cfg, false},
		{"rsa 3072", protoKey(r3072, "c"), cfg, false},
		{"rsa 2048 too short", protoKey(r2048, "c"), cfg, true},
		{"ecdsa not allowed", protoKey(ec, "c"), edOnly, true},
		{"bad base64", bad, cfg, true},
		{"type mismatch", mismatch, cfg, true},
		{"truncated blob", truncated, cfg, true},
		{"comment newline", protoKey(ed, "a\nssh-ed25519 AAAA"), cfg, true},
		{"comment leading blank", protoKey(ed, " a"), cfg, true},
		{"comment too long", protoKey(ed, strings.Repeat("a", 257)), cfg, true},
		{"comment with blanks", protoKey(ed, "Alice A <a@b>"), cfg, false},
		{"bad option", protoKey(ed, "c", "permitopen=x"), cfg, true},
		{"nil", nil, cfg, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			line, fp, err := ValidateKey(tt.key, tt.cfg)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil {
				return
			}
			pk, comment, _, rest, perr := ssh.ParseAuthorizedKey([]byte(line))
			if perr != nil || len(rest) != 0 || comment != tt.key.GetComment() || ssh.FingerprintSHA256(pk) != fp {
				t.Fatalf("line %q does not parse back (%v)", line, perr)
			}
		})
	}
}

func TestBuildManagedLines(t *testing.T) {
	a, b := ed25519Key(t), ed25519Key(t)
	cfg := DefaultConfig()
	cfg.MaxKeys = 2
	tests := []struct {
		name    string
		keys    []*agentv1.AuthorizedKey
		want    int
		wantErr bool
	}{
		{"empty", nil, 0, false},
		{"two", []*agentv1.AuthorizedKey{protoKey(a, "a"), protoKey(b, "b")}, 2, false},
		{"duplicate with other comment", []*agentv1.AuthorizedKey{protoKey(a, "a"), protoKey(a, "other")}, 0, true},
		{"too many", []*agentv1.AuthorizedKey{protoKey(a, "a"), protoKey(b, "b"), protoKey(ed25519Key(t), "c")}, 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := BuildManagedLines(tt.keys, cfg)
			if (err != nil) != tt.wantErr || len(got) != tt.want {
				t.Fatalf("got %d lines, err %v", len(got), err)
			}
		})
	}
}
