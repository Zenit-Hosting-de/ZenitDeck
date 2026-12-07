package crypto

import (
	"bytes"
	"errors"
	"testing"
)

func mustKEK(t *testing.T) KEK {
	t.Helper()
	s, err := GenerateKEKString()
	if err != nil {
		t.Fatal(err)
	}
	k, err := ParseKEK(s)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestSealOpen(t *testing.T) {
	k1, k2 := mustKEK(t), mustKEK(t)
	sealed, err := NewSealer(k1).Seal([]byte("secret"), []byte("aad"))
	if err != nil {
		t.Fatal(err)
	}
	tampered := bytes.Clone(sealed)
	tampered[len(tampered)-1] ^= 1

	tests := []struct {
		name    string
		sealer  *Sealer
		data    []byte
		aad     string
		wantErr bool
	}{
		{"same key", NewSealer(k1), sealed, "aad", false},
		{"rotated, old key still known", NewSealer(k2, k1), sealed, "aad", false},
		{"wrong key", NewSealer(k2), sealed, "aad", true},
		{"wrong aad", NewSealer(k1), sealed, "other", true},
		{"tampered", NewSealer(k1), tampered, "aad", true},
		{"truncated", NewSealer(k1), sealed[:10], "aad", true},
		{"empty", NewSealer(k1), nil, "aad", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pt, err := tt.sealer.Open(tt.data, []byte(tt.aad))
			if tt.wantErr {
				if !errors.Is(err, ErrDecrypt) {
					t.Fatalf("expected ErrDecrypt, got %v", err)
				}
				return
			}
			if err != nil || string(pt) != "secret" {
				t.Fatalf("got %q, %v", pt, err)
			}
		})
	}
}

func TestParseKEK(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		wantErr bool
	}{
		{"std base64", "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=", false},
		{"too short", "AAAA", true},
		{"not base64", "!!!", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseKEK(tt.in)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v", err)
			}
		})
	}
}
