package gameservers

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1" //nolint:gosec // RFC 6455 handshake
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Console clients talk to the game on 127.0.0.1 only.

// RCONClient sends one command and returns the response.
type RCONClient interface {
	Exec(ctx context.Context, port int, password, command string) (string, error)
}

const (
	rconAuth          = 3
	rconExecCommand   = 2
	rconResponseValue = 0
	rconMaxPacket     = 4096 + 14
	maxRCONResponse   = 64 << 10
)

// SourceRCON implements the Source RCON protocol (Minecraft, Palworld).
type SourceRCON struct {
	Timeout time.Duration
	// Host defaults to 127.0.0.1 (tests may override).
	Host string
}

func (r SourceRCON) dial(ctx context.Context, port int) (net.Conn, error) {
	host := r.Host
	if host == "" {
		host = "127.0.0.1"
	}
	d := net.Dialer{Timeout: r.Timeout}
	c, err := d.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return nil, err
	}
	dl := time.Now().Add(r.Timeout)
	if d, ok := ctx.Deadline(); ok && d.Before(dl) {
		dl = d
	}
	_ = c.SetDeadline(dl)
	return c, nil
}

func writeRCON(w io.Writer, id, typ int32, body string) error {
	if len(body) > 4096 {
		return errors.New("rcon: body too long")
	}
	size := int32(4 + 4 + len(body) + 2)
	buf := make([]byte, 0, size+4)
	buf = binary.LittleEndian.AppendUint32(buf, uint32(size))
	buf = binary.LittleEndian.AppendUint32(buf, uint32(id))
	buf = binary.LittleEndian.AppendUint32(buf, uint32(typ))
	buf = append(buf, body...)
	buf = append(buf, 0, 0)
	_, err := w.Write(buf)
	return err
}

func readRCON(r io.Reader) (id, typ int32, body string, err error) {
	var hdr [12]byte
	if _, err = io.ReadFull(r, hdr[:]); err != nil {
		return
	}
	size := int32(binary.LittleEndian.Uint32(hdr[0:4]))
	if size < 10 || size > rconMaxPacket {
		err = fmt.Errorf("rcon: invalid packet size %d", size)
		return
	}
	id = int32(binary.LittleEndian.Uint32(hdr[4:8]))
	typ = int32(binary.LittleEndian.Uint32(hdr[8:12]))
	rest := make([]byte, size-8)
	if _, err = io.ReadFull(r, rest); err != nil {
		return
	}
	body = strings.TrimRight(string(rest), "\x00")
	return
}

// Exec implements RCONClient.
func (r SourceRCON) Exec(ctx context.Context, port int, password, command string) (string, error) {
	c, err := r.dial(ctx, port)
	if err != nil {
		return "", fmt.Errorf("rcon connect: %w", err)
	}
	defer c.Close()
	br := bufio.NewReader(c)
	const authID int32 = 1
	if err := writeRCON(c, authID, rconAuth, password); err != nil {
		return "", err
	}
	// Some servers send an empty RESPONSE_VALUE before the auth response.
	authed := false
	for i := 0; i < 2; i++ {
		id, typ, _, err := readRCON(br)
		if err != nil {
			return "", fmt.Errorf("rcon auth: %w", err)
		}
		if typ == rconExecCommand { // SERVERDATA_AUTH_RESPONSE
			if id == -1 || id != authID {
				return "", errors.New("rcon: authentication failed")
			}
			authed = true
			break
		}
		if typ != rconResponseValue || id == -1 {
			return "", errors.New("rcon: authentication failed")
		}
	}
	if !authed {
		return "", errors.New("rcon: authentication failed: missing auth response")
	}
	if err := writeRCON(c, 2, rconExecCommand, command); err != nil {
		return "", err
	}
	_, typ, body, err := readRCON(br)
	if err != nil {
		return "", fmt.Errorf("rcon: %w", err)
	}
	if typ != rconResponseValue {
		return "", fmt.Errorf("rcon: unexpected packet type %d", typ)
	}
	return body, nil
}

// WebRCON implements Rust's WebSocket RCON (JSON messages over
// ws://127.0.0.1:<port>/<password>), with a minimal RFC 6455 client.
type WebRCON struct {
	Timeout time.Duration
	Host    string
}

type webRCONMessage struct {
	Identifier int    `json:"Identifier"`
	Message    string `json:"Message"`
	Name       string `json:"Name,omitempty"`
	Type       string `json:"Type,omitempty"`
}

// Exec implements RCONClient.
func (r WebRCON) Exec(ctx context.Context, port int, password, command string) (string, error) {
	host := r.Host
	if host == "" {
		host = "127.0.0.1"
	}
	d := net.Dialer{Timeout: r.Timeout}
	c, err := d.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return "", fmt.Errorf("webrcon connect: %w", err)
	}
	defer c.Close()
	dl := time.Now().Add(r.Timeout)
	if d, ok := ctx.Deadline(); ok && d.Before(dl) {
		dl = d
	}
	_ = c.SetDeadline(dl)
	br := bufio.NewReader(c)
	if err := wsHandshake(c, br, host, port, "/"+url.PathEscape(password)); err != nil {
		return "", err
	}
	id := 1000 + int(time.Now().UnixNano()%100000)
	msg, _ := json.Marshal(webRCONMessage{Identifier: id, Message: command, Name: "ZenitDeck"})
	if err := wsWriteFrame(c, 0x1, msg); err != nil {
		return "", err
	}
	for i := 0; i < 256; i++ {
		op, payload, err := wsReadMessage(br, c)
		if err != nil {
			return "", fmt.Errorf("webrcon: %w", err)
		}
		if op == 0x8 {
			return "", errors.New("webrcon: connection closed by server")
		}
		if op != 0x1 {
			continue
		}
		var m webRCONMessage
		if json.Unmarshal(payload, &m) != nil || m.Identifier != id {
			continue // broadcast log line
		}
		_ = wsWriteFrame(c, 0x8, []byte{0x03, 0xe8})
		return m.Message, nil
	}
	return "", errors.New("webrcon: no response")
}

func wsHandshake(c net.Conn, br *bufio.Reader, host string, port int, path string) error {
	key := make([]byte, 16)
	if _, err := rand.Read(key); err != nil {
		return err
	}
	k := base64.StdEncoding.EncodeToString(key)
	req := "GET " + path + " HTTP/1.1\r\nHost: " + net.JoinHostPort(host, strconv.Itoa(port)) +
		"\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: " + k + "\r\nSec-WebSocket-Version: 13\r\n\r\n"
	if _, err := io.WriteString(c, req); err != nil {
		return err
	}
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		return fmt.Errorf("webrcon handshake: %w", err)
	}
	// A 101 response has no body; the connection continues with frames.
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		return fmt.Errorf("webrcon handshake: %s (wrong password?)", resp.Status)
	}
	h := sha1.Sum([]byte(k + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11")) //nolint:gosec
	if resp.Header.Get("Sec-WebSocket-Accept") != base64.StdEncoding.EncodeToString(h[:]) {
		return errors.New("webrcon handshake: invalid accept key")
	}
	return nil
}

// wsWriteFrame writes one masked client frame.
func wsWriteFrame(w io.Writer, op byte, payload []byte) error {
	hdr := []byte{0x80 | op}
	n := len(payload)
	switch {
	case n < 126:
		hdr = append(hdr, 0x80|byte(n))
	case n <= 0xffff:
		hdr = append(hdr, 0x80|126)
		hdr = binary.BigEndian.AppendUint16(hdr, uint16(n))
	default:
		hdr = append(hdr, 0x80|127)
		hdr = binary.BigEndian.AppendUint64(hdr, uint64(n))
	}
	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return err
	}
	hdr = append(hdr, mask[:]...)
	masked := make([]byte, n)
	for i := range payload {
		masked[i] = payload[i] ^ mask[i%4]
	}
	_, err := w.Write(append(hdr, masked...))
	return err
}

// wsReadMessage reads one (possibly fragmented) message; it answers pings.
func wsReadMessage(r *bufio.Reader, w io.Writer) (byte, []byte, error) {
	var msgOp byte
	var msg []byte
	for {
		var h [2]byte
		if _, err := io.ReadFull(r, h[:]); err != nil {
			return 0, nil, err
		}
		fin, op := h[0]&0x80 != 0, h[0]&0x0f
		masked := h[1]&0x80 != 0
		n := uint64(h[1] & 0x7f)
		switch n {
		case 126:
			var b [2]byte
			if _, err := io.ReadFull(r, b[:]); err != nil {
				return 0, nil, err
			}
			n = uint64(binary.BigEndian.Uint16(b[:]))
		case 127:
			var b [8]byte
			if _, err := io.ReadFull(r, b[:]); err != nil {
				return 0, nil, err
			}
			n = binary.BigEndian.Uint64(b[:])
		}
		if n > maxRCONResponse || uint64(len(msg))+n > maxRCONResponse {
			return 0, nil, errors.New("message too large")
		}
		var mask [4]byte
		if masked {
			if _, err := io.ReadFull(r, mask[:]); err != nil {
				return 0, nil, err
			}
		}
		p := make([]byte, n)
		if _, err := io.ReadFull(r, p); err != nil {
			return 0, nil, err
		}
		if masked {
			for i := range p {
				p[i] ^= mask[i%4]
			}
		}
		switch {
		case op == 0x9: // ping
			if err := wsWriteFrame(w, 0xA, p); err != nil {
				return 0, nil, err
			}
			continue
		case op == 0xA:
			continue
		case op >= 0x8:
			return op, p, nil
		case op != 0:
			msgOp = op
		}
		msg = append(msg, p...)
		if fin {
			return msgOp, msg, nil
		}
	}
}
