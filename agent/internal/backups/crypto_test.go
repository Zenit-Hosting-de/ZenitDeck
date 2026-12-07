package backups

import (
	"bytes"
	"crypto/rand"
	"errors"
	"io"
	"testing"
)

func testKey(b byte) []byte { return bytes.Repeat([]byte{b}, KeySize) }

func encrypt(t *testing.T, key, plain []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w, err := NewEncryptWriter(&buf, key)
	if err != nil {
		t.Fatal(err)
	}
	// Write in odd sized pieces to exercise buffering.
	for p := plain; len(p) > 0; {
		n := min(len(p), 7777)
		if _, err := w.Write(p[:n]); err != nil {
			t.Fatal(err)
		}
		p = p[n:]
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func decrypt(key, ct []byte) ([]byte, error) {
	r, err := NewDecryptReader(bytes.NewReader(ct), key)
	if err != nil {
		return nil, err
	}
	return io.ReadAll(r)
}

func TestEncryptionRoundtrip(t *testing.T) {
	for _, size := range []int{0, 1, 100, ChunkSize - 1, ChunkSize, ChunkSize + 1, 3*ChunkSize + 5, 4 * ChunkSize} {
		plain := make([]byte, size)
		_, _ = rand.Read(plain)
		ct := encrypt(t, testKey(1), plain)
		got, err := decrypt(testKey(1), ct)
		if err != nil {
			t.Fatalf("size %d: %v", size, err)
		}
		if !bytes.Equal(got, plain) {
			t.Fatalf("size %d: roundtrip mismatch", size)
		}
		if bytes.Contains(ct, plain[:min(size, 64)]) && size >= 16 {
			t.Fatalf("size %d: plaintext visible in ciphertext", size)
		}
	}
}

func TestEncryptionTampering(t *testing.T) {
	plain := make([]byte, 3*ChunkSize+100)
	_, _ = rand.Read(plain)
	ct := encrypt(t, testKey(2), plain)
	chunk := ChunkSize + tagSize
	cases := []struct {
		name   string
		mutate func([]byte) []byte
		key    []byte
	}{
		{name: "wrong key", mutate: func(b []byte) []byte { return b }, key: testKey(3)},
		{name: "flipped bit", mutate: func(b []byte) []byte { b[HeaderSize+10] ^= 1; return b }},
		{name: "flipped salt", mutate: func(b []byte) []byte { b[9] ^= 1; return b }},
		{name: "truncated at chunk boundary", mutate: func(b []byte) []byte { return b[:HeaderSize+2*chunk] }},
		{name: "truncated mid chunk", mutate: func(b []byte) []byte { return b[:len(b)-5] }},
		{name: "final chunk dropped", mutate: func(b []byte) []byte { return b[:HeaderSize+3*chunk] }},
		{name: "chunks swapped", mutate: func(b []byte) []byte {
			out := append([]byte{}, b[:HeaderSize]...)
			out = append(out, b[HeaderSize+chunk:HeaderSize+2*chunk]...)
			out = append(out, b[HeaderSize:HeaderSize+chunk]...)
			return append(out, b[HeaderSize+2*chunk:]...)
		}},
		{name: "appended data", mutate: func(b []byte) []byte { return append(b, 1, 2, 3) }},
		{name: "bad magic", mutate: func(b []byte) []byte { b[0] = 'X'; return b }},
		{name: "empty", mutate: func(b []byte) []byte { return nil }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			key := tc.key
			if key == nil {
				key = testKey(2)
			}
			_, err := decrypt(key, tc.mutate(append([]byte{}, ct...)))
			if !errors.Is(err, ErrDecrypt) {
				t.Fatalf("expected ErrDecrypt, got %v", err)
			}
		})
	}
}

func TestResticPasswordDerivation(t *testing.T) {
	a, err := ResticPassword(testKey(1))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := ResticPassword(testKey(1))
	c, _ := ResticPassword(testKey(2))
	if a != b || a == c || len(a) < 40 {
		t.Fatalf("unexpected passwords %q %q %q", a, b, c)
	}
	if _, err := ResticPassword([]byte("short")); err == nil {
		t.Fatal("short key accepted")
	}
}
