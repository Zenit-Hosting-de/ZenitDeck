package accounts

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"strings"
	"sync"
	"testing"

	"golang.org/x/crypto/ssh"
)

// testKeys are generated once per test binary.
var (
	testKeysOnce sync.Once
	tkEd1        string
	tkEd2        string
	tkEd3        string
	tkECDSA      string
	tkRSA2048    string
	tkRSA3072    string
	tkPrivatePEM string
)

func authorizedLine(t testing.TB, pub any, comment string) string {
	t.Helper()
	pk, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pk)))
	if comment != "" {
		line += " " + comment
	}
	return line
}

func loadTestKeys(t testing.TB) {
	t.Helper()
	testKeysOnce.Do(func() {
		ed := func(c string) string {
			pub, _, err := ed25519.GenerateKey(rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			return authorizedLine(t, pub, c)
		}
		tkEd1, tkEd2, tkEd3 = ed("alice@laptop"), ed("bob@desk"), ed("")
		ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		tkECDSA = authorizedLine(t, &ec.PublicKey, "ec")
		r2, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		tkRSA2048 = authorizedLine(t, &r2.PublicKey, "weak")
		r3, err := rsa.GenerateKey(rand.Reader, 3072)
		if err != nil {
			t.Fatal(err)
		}
		tkRSA3072 = authorizedLine(t, &r3.PublicKey, "strong")
		der, _ := x509.MarshalPKCS8PrivateKey(r2)
		tkPrivatePEM = string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	})
}

func TestParsePublicKey(t *testing.T) {
	loadTestKeys(t)
	pol := DefaultConfig().KeyPolicy()
	edOnly := KeyPolicy{AllowedTypes: []string{"ssh-ed25519"}, MinRSABits: 3072}
	edBlob := strings.Fields(tkEd1)[1]
	ecBlob := strings.Fields(tkECDSA)[1]

	tests := []struct {
		name        string
		line        string
		pol         KeyPolicy
		wantErr     error
		wantType    string
		wantComment string
		wantBits    int
	}{
		{name: "ed25519 with comment", line: tkEd1, pol: pol, wantType: "ssh-ed25519", wantComment: "alice@laptop", wantBits: 256},
		{name: "ed25519 without comment", line: tkEd3, pol: pol, wantType: "ssh-ed25519", wantBits: 256},
		{name: "surrounding blanks trimmed", line: "  " + tkEd1 + "  \t", pol: pol, wantType: "ssh-ed25519", wantComment: "alice@laptop", wantBits: 256},
		{name: "comment whitespace collapsed", line: "ssh-ed25519 " + edBlob + "  a   b ", pol: pol, wantType: "ssh-ed25519", wantComment: "a b", wantBits: 256},
		{name: "ecdsa p256", line: tkECDSA, pol: pol, wantType: "ecdsa-sha2-nistp256", wantComment: "ec", wantBits: 256},
		{name: "rsa 3072", line: tkRSA3072, pol: pol, wantType: "ssh-rsa", wantComment: "strong", wantBits: 3072},
		{name: "rsa 2048 too weak", line: tkRSA2048, pol: pol, wantErr: ErrKeyTooWeak},
		{name: "type not allowed", line: tkECDSA, pol: edOnly, wantErr: ErrKeyType},
		{name: "empty", line: "   ", pol: pol, wantErr: ErrKeyEmpty},
		{name: "options rejected", line: `command="/bin/true" ` + tkEd1, pol: pol, wantErr: ErrKeyOptions},
		{name: "from option rejected", line: `from="10.0.0.1",no-pty ` + tkEd1, pol: pol, wantErr: ErrKeyOptions},
		{name: "two lines", line: tkEd1 + "\n" + tkEd2, pol: pol, wantErr: ErrKeyMultiline},
		{name: "carriage return inside", line: tkEd1 + "\rx", pol: pol, wantErr: ErrKeyMultiline},
		{name: "trailing CRLF trimmed", line: tkEd1 + "\r\n", pol: pol, wantType: "ssh-ed25519", wantComment: "alice@laptop", wantBits: 256},
		{name: "private key", line: tkPrivatePEM, pol: pol, wantErr: ErrKeyPrivate},
		{name: "garbage", line: "ssh-ed25519 notbase64!!", pol: pol, wantErr: ErrKeyInvalid},
		{name: "declared type mismatch", line: "ssh-ed25519 " + ecBlob, pol: pol, wantErr: ErrKeyInvalid},
		{name: "too long", line: "ssh-ed25519 " + strings.Repeat("A", MaxKeyLineBytes), pol: pol, wantErr: ErrKeyTooLong},
		{name: "control char in comment", line: "ssh-ed25519 " + edBlob + " evil\x1b[31m", pol: pol, wantErr: ErrCommentInvalid},
		{name: "invalid utf8", line: "ssh-ed25519 " + edBlob + " \xff", pol: pol, wantErr: ErrKeyInvalid},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pk, err := ParsePublicKey(tc.line, tc.pol)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if pk.Type != tc.wantType || pk.Comment != tc.wantComment || pk.Bits != tc.wantBits {
				t.Fatalf("got type=%q comment=%q bits=%d", pk.Type, pk.Comment, pk.Bits)
			}
			if !strings.HasPrefix(pk.Fingerprint, "SHA256:") || len(pk.Fingerprint) != 50 {
				t.Fatalf("fingerprint %q", pk.Fingerprint)
			}
			// The normalized line parses again to the same key.
			again, err := ParsePublicKey(pk.Line(), tc.pol)
			if err != nil || again != pk {
				t.Fatalf("round trip: %+v, %v", again, err)
			}
			typ, fp, c, err := FingerprintOfLine(pk.Line())
			if err != nil || typ != pk.Type || fp != pk.Fingerprint || c != pk.Comment {
				t.Fatalf("FingerprintOfLine = %q %q %q %v", typ, fp, c, err)
			}
		})
	}
}

func TestNormalizeComment(t *testing.T) {
	tests := []struct {
		in, want string
		wantErr  bool
	}{
		{in: "", want: ""},
		{in: " a  b\tc ", want: "a b c"},
		{in: "Jürgen (Ops)", want: "Jürgen (Ops)"},
		{in: "a\nb", wantErr: true},
		{in: "a\x00", wantErr: true},
		{in: strings.Repeat("x", MaxCommentBytes+1), wantErr: true},
	}
	for _, tc := range tests {
		got, err := NormalizeComment(tc.in)
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Errorf("NormalizeComment(%q) = %q, %v", tc.in, got, err)
		}
	}
}

func TestValidateKeyName(t *testing.T) {
	tests := []struct {
		in string
		ok bool
	}{
		{"alice laptop", true}, {"ci@build-01", true}, {"A", true},
		{"", false}, {" leading", false}, {"semi;colon", false}, {strings.Repeat("a", 65), false},
	}
	for _, tc := range tests {
		if err := ValidateKeyName(tc.in); (err == nil) != tc.ok {
			t.Errorf("ValidateKeyName(%q) = %v", tc.in, err)
		}
	}
}
