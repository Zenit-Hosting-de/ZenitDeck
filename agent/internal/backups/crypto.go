package backups

import (
	"bufio"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// Encrypted object format of the builtin engine (client side, AES-256-GCM):
//
//	header  = "ZDBK" 0x01 0x00 0x00 0x00 || salt (32 bytes)
//	key     = HKDF-SHA256(job key, salt, "zenitdeck-backup-object-v1")
//	chunk_i = AES-GCM(key, nonce_i, plaintext_i, aad = header)
//	nonce_i = uint88 big endian i || last flag (0x01 on the final chunk)
//
// Plaintext chunks are ChunkSize bytes except the final one (0..ChunkSize
// bytes). This is the STREAM construction (also used by age): reordering,
// truncation and appending are detected because the chunk counter and the
// final flag are part of the nonce. A fresh salt per object gives every
// object its own key, so random nonces are never needed.

// Format constants.
const (
	KeySize   = 32
	ChunkSize = 64 << 10
	saltSize  = 32
	tagSize   = 16
)

var magic = []byte{'Z', 'D', 'B', 'K', 1, 0, 0, 0}

// HeaderSize is the size of the object header.
const HeaderSize = 8 + saltSize

// ErrDecrypt is returned for any authentication failure.
var ErrDecrypt = errors.New("backup object: authentication failed (wrong key or corrupted data)")

func deriveKey(jobKey, salt []byte, info string) ([]byte, error) {
	if len(jobKey) != KeySize {
		return nil, fmt.Errorf("job key must be %d bytes", KeySize)
	}
	return hkdf.Key(sha256.New, jobKey, salt, info, KeySize)
}

// ResticPassword derives the restic repository password from the job key.
func ResticPassword(jobKey []byte) (string, error) {
	k, err := deriveKey(jobKey, nil, "zenitdeck-backup-restic-v1")
	if err != nil {
		return "", err
	}
	return base64.RawStdEncoding.EncodeToString(k), nil
}

func newGCM(key []byte) (cipher.AEAD, error) {
	b, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(b)
}

func nonce(counter uint64, last bool) []byte {
	n := make([]byte, 12)
	// 88 bit counter: the upper 3 bytes stay zero (2^64 chunks are plenty).
	binary.BigEndian.PutUint64(n[3:11], counter)
	if last {
		n[11] = 1
	}
	return n
}

// EncryptWriter encrypts a stream. Close writes the final chunk; it does not
// close the underlying writer.
type EncryptWriter struct {
	w       io.Writer
	aead    cipher.AEAD
	header  []byte
	buf     []byte
	counter uint64
	closed  bool
	out     []byte
}

// NewEncryptWriter writes the header to w and returns the writer.
func NewEncryptWriter(w io.Writer, jobKey []byte) (*EncryptWriter, error) {
	salt := make([]byte, saltSize)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	key, err := deriveKey(jobKey, salt, "zenitdeck-backup-object-v1")
	if err != nil {
		return nil, err
	}
	aead, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	header := append(append([]byte{}, magic...), salt...)
	if _, err := w.Write(header); err != nil {
		return nil, err
	}
	return &EncryptWriter{w: w, aead: aead, header: header, buf: make([]byte, 0, ChunkSize), out: make([]byte, 0, ChunkSize+tagSize)}, nil
}

// Write implements io.Writer.
func (e *EncryptWriter) Write(p []byte) (int, error) {
	if e.closed {
		return 0, errors.New("write after close")
	}
	n := 0
	for len(p) > 0 {
		if len(e.buf) == ChunkSize {
			// More data follows, so the buffered chunk is not the last one.
			if err := e.flush(false); err != nil {
				return n, err
			}
		}
		k := copy(e.buf[len(e.buf):ChunkSize], p)
		e.buf = e.buf[:len(e.buf)+k]
		p = p[k:]
		n += k
	}
	return n, nil
}

func (e *EncryptWriter) flush(last bool) error {
	if e.counter == 1<<63 {
		return errors.New("stream too long")
	}
	e.out = e.aead.Seal(e.out[:0], nonce(e.counter, last), e.buf, e.header)
	e.counter++
	e.buf = e.buf[:0]
	_, err := e.w.Write(e.out)
	return err
}

// Close writes the final chunk.
func (e *EncryptWriter) Close() error {
	if e.closed {
		return nil
	}
	e.closed = true
	return e.flush(true)
}

// DecryptReader decrypts a stream written by EncryptWriter. Read returns
// ErrDecrypt on tampering, truncation or a wrong key; io.EOF only after the
// authenticated final chunk.
type DecryptReader struct {
	r       *bufio.Reader
	aead    cipher.AEAD
	header  []byte
	counter uint64
	plain   []byte
	ct      []byte
	done    bool
	err     error
}

// NewDecryptReader reads the header from r.
func NewDecryptReader(r io.Reader, jobKey []byte) (*DecryptReader, error) {
	header := make([]byte, HeaderSize)
	if _, err := io.ReadFull(r, header); err != nil {
		return nil, fmt.Errorf("%w: short header", ErrDecrypt)
	}
	for i := range magic {
		if header[i] != magic[i] {
			return nil, fmt.Errorf("%w: not a ZenitDeck backup object", ErrDecrypt)
		}
	}
	key, err := deriveKey(jobKey, header[len(magic):], "zenitdeck-backup-object-v1")
	if err != nil {
		return nil, err
	}
	aead, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	return &DecryptReader{r: bufio.NewReaderSize(r, ChunkSize+tagSize+1), aead: aead, header: header, ct: make([]byte, ChunkSize+tagSize)}, nil
}

// Read implements io.Reader.
func (d *DecryptReader) Read(p []byte) (int, error) {
	for len(d.plain) == 0 {
		if d.err != nil {
			return 0, d.err
		}
		if d.done {
			return 0, io.EOF
		}
		d.err = d.next()
	}
	n := copy(p, d.plain)
	d.plain = d.plain[n:]
	return n, nil
}

func (d *DecryptReader) next() error {
	n, err := io.ReadFull(d.r, d.ct)
	last := false
	switch {
	case err == nil:
		if _, perr := d.r.Peek(1); perr == io.EOF {
			last = true
		} else if perr != nil {
			return perr
		}
	case errors.Is(err, io.ErrUnexpectedEOF):
		last = true
	case errors.Is(err, io.EOF):
		return fmt.Errorf("%w: missing final chunk", ErrDecrypt)
	default:
		return err
	}
	if n < tagSize {
		return fmt.Errorf("%w: truncated chunk", ErrDecrypt)
	}
	plain, oerr := d.aead.Open(d.ct[:0:0], nonce(d.counter, last), d.ct[:n], d.header)
	if oerr != nil {
		return ErrDecrypt
	}
	d.counter++
	d.plain = plain
	if last {
		d.done = true
	}
	return nil
}
