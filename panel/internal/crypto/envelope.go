// Package crypto implements envelope encryption for secrets stored by the panel.
//
// Every value is encrypted with a fresh random data encryption key (DEK) using
// AES-256-GCM. The DEK is wrapped with the key encryption key (KEK), which never
// touches the database. The caller supplies associated data (e.g. table and row id)
// so ciphertexts cannot be moved between records.
package crypto

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
)

const (
	formatVersion  = 1
	keySize        = 32
	maxKEKFileSize = 4096
)

var kekIDPrefix = []byte("zenitdeck-kek-id:")

// ErrDecrypt is returned when a ciphertext cannot be decrypted.
var ErrDecrypt = errors.New("decryption failed")

// KEK is a key encryption key. Multiple KEKs may be loaded for rotation: the
// primary one encrypts, all of them can decrypt.
type KEK struct {
	id  string
	key []byte
}

// ID returns a short, non-secret identifier derived from the key.
func (k KEK) ID() string { return k.id }

func (k KEK) valid() bool { return k.id != "" && len(k.key) == keySize }

// NewKEK wraps raw key material (32 bytes).
func NewKEK(raw []byte) (KEK, error) {
	if len(raw) != keySize {
		return KEK{}, fmt.Errorf("master key must be %d bytes, got %d", keySize, len(raw))
	}
	idInput := make([]byte, 0, len(kekIDPrefix)+len(raw))
	idInput = append(idInput, kekIDPrefix...)
	idInput = append(idInput, raw...)
	sum := sha256.Sum256(idInput)
	clear(idInput)
	return KEK{id: hex.EncodeToString(sum[:4]), key: append([]byte(nil), raw...)}, nil
}

// ParseKEK decodes a base64 (std or URL) encoded 32 byte key.
func ParseKEK(encoded string) (KEK, error) {
	buf := []byte(encoded)
	defer clear(buf)
	return parseKEKBytes(buf)
}

func parseKEKBytes(data []byte) (KEK, error) {
	trimmed := bytes.TrimSpace(data)
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		dst := make([]byte, enc.DecodedLen(len(trimmed)))
		n, err := enc.Decode(dst, trimmed)
		if err != nil {
			clear(dst)
			continue
		}
		kek, kerr := NewKEK(dst[:n])
		clear(dst)
		return kek, kerr
	}
	return KEK{}, errors.New("master key is not valid base64")
}

// LoadKEK reads the key from the environment variable or, if fileVar is set, from that file.
func LoadKEK(envValue, filePath string) (KEK, error) {
	switch {
	case envValue != "":
		return ParseKEK(envValue)
	case filePath != "":
		f, err := os.Open(filePath)
		if err != nil {
			return KEK{}, fmt.Errorf("read master key file: %w", err)
		}
		defer f.Close()
		data, err := io.ReadAll(io.LimitReader(f, maxKEKFileSize+1))
		defer clear(data)
		if err != nil {
			return KEK{}, fmt.Errorf("read master key file: %w", err)
		}
		if len(data) > maxKEKFileSize {
			return KEK{}, fmt.Errorf("read master key file: exceeds %d bytes", maxKEKFileSize)
		}
		return parseKEKBytes(data)
	default:
		return KEK{}, errors.New("no master key configured (set ZENITDECK_MASTER_KEY or master_key_file)")
	}
}

// GenerateKEKString returns a new random key, base64 encoded.
func GenerateKEKString() (string, error) {
	raw := make([]byte, keySize)
	defer clear(raw)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(raw), nil
}

// Sealer encrypts and decrypts values.
type Sealer struct {
	primary KEK
	keys    map[string]KEK
}

// NewSealer returns a sealer that encrypts with primary and can decrypt with primary and old.
func NewSealer(primary KEK, old ...KEK) *Sealer {
	s := &Sealer{primary: primary, keys: make(map[string]KEK, len(old)+1)}
	for _, k := range old {
		if k.valid() {
			s.keys[k.id] = k
		}
	}
	if primary.valid() {
		s.keys[primary.id] = primary
	}
	return s
}

// Seal encrypts plaintext. Layout:
//
//	version(1) | len(kekID)(1) | kekID | wrapNonce(12) | len(wrapped)(2) | wrappedDEK | nonce(12) | ciphertext
func (s *Sealer) Seal(plaintext, aad []byte) ([]byte, error) {
	if s == nil || !s.primary.valid() || len(s.primary.id) > math.MaxUint8 {
		return nil, errors.New("sealer has invalid primary key")
	}
	dek := make([]byte, keySize)
	defer clear(dek)
	if _, err := rand.Read(dek); err != nil {
		return nil, err
	}
	wrapNonce, wrapped, err := gcmSeal(s.primary.key, dek, []byte("dek:"+s.primary.id))
	if err != nil {
		return nil, err
	}
	if len(wrapped) > math.MaxUint16 {
		return nil, errors.New("wrapped DEK exceeds maximum length")
	}
	nonce, ct, err := gcmSeal(dek, plaintext, aad)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, 1+1+len(s.primary.id)+len(wrapNonce)+2+len(wrapped)+len(nonce)+len(ct))
	out = append(out, formatVersion, byte(len(s.primary.id)))
	out = append(out, s.primary.id...)
	out = append(out, wrapNonce...)
	out = binary.BigEndian.AppendUint16(out, uint16(len(wrapped)))
	out = append(out, wrapped...)
	out = append(out, nonce...)
	out = append(out, ct...)
	return out, nil
}

// Open decrypts a value produced by Seal with the same associated data.
func (s *Sealer) Open(sealed, aad []byte) ([]byte, error) {
	if s == nil {
		return nil, ErrDecrypt
	}
	r := reader{b: sealed}
	if v := r.byte(); v != formatVersion {
		return nil, ErrDecrypt
	}
	id := string(r.next(int(r.byte())))
	wrapNonce := r.next(12)
	wrapped := r.next(int(r.uint16()))
	nonce := r.next(12)
	ct := r.rest()
	if r.err {
		return nil, ErrDecrypt
	}
	kek, ok := s.keys[id]
	if !ok || !kek.valid() {
		return nil, fmt.Errorf("%w: unknown key id %q", ErrDecrypt, id)
	}
	dek, err := gcmOpen(kek.key, wrapNonce, wrapped, []byte("dek:"+id))
	if err != nil {
		clear(dek)
		return nil, ErrDecrypt
	}
	defer clear(dek)
	if len(dek) != keySize {
		return nil, ErrDecrypt
	}
	pt, err := gcmOpen(dek, nonce, ct, aad)
	if err != nil {
		clear(pt)
		return nil, ErrDecrypt
	}
	return pt, nil
}

func gcmSeal(key, plaintext, aad []byte) (nonce, ct []byte, err error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, nil, err
	}
	nonce = make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, nil, err
	}
	return nonce, gcm.Seal(nil, nonce, plaintext, aad), nil
}

func gcmOpen(key, nonce, ct, aad []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return gcm.Open(nil, nonce, ct, aad)
}

type reader struct {
	b   []byte
	err bool
}

func (r *reader) next(n int) []byte {
	if r.err || n < 0 || len(r.b) < n {
		r.err = true
		return nil
	}
	v := r.b[:n]
	r.b = r.b[n:]
	return v
}

func (r *reader) byte() byte {
	v := r.next(1)
	if v == nil {
		return 0
	}
	return v[0]
}

func (r *reader) uint16() uint16 {
	v := r.next(2)
	if v == nil {
		return 0
	}
	return binary.BigEndian.Uint16(v)
}

func (r *reader) rest() []byte {
	if r.err {
		return nil
	}
	v := r.b
	r.b = nil
	return v
}
