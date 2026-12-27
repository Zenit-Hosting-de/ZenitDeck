package gameservers

import (
	"bufio"
	"context"
	"crypto/sha1" //nolint:gosec
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// sourceServer is a minimal Source RCON server.
func sourceServer(t *testing.T, password string) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				br := bufio.NewReader(c)
				id, typ, body, err := readRCON(br)
				if err != nil || typ != rconAuth {
					return
				}
				if body != password {
					_ = writeRCON(c, -1, rconExecCommand, "")
					return
				}
				_ = writeRCON(c, id, rconExecCommand, "")
				id, _, body, err = readRCON(br)
				if err != nil {
					return
				}
				_ = writeRCON(c, id, rconResponseValue, "echo: "+body)
			}(c)
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

func TestSourceRCON(t *testing.T) {
	port := sourceServer(t, "pw123")
	r := SourceRCON{Timeout: 2 * time.Second}
	tests := []struct {
		name, pw, cmd, want string
		wantErr             bool
	}{
		{"ok", "pw123", "list", "echo: list", false},
		{"wrong password", "nope", "list", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := r.Exec(context.Background(), port, tt.pw, tt.cmd)
			if (err != nil) != tt.wantErr || got != tt.want {
				t.Fatalf("Exec = %q, %v", got, err)
			}
		})
	}
	if _, err := r.Exec(context.Background(), port, "pw123", strings.Repeat("x", 5000)); err == nil {
		t.Fatal("oversized body accepted")
	}
}

func TestSourceRCONAuthNoFallthrough(t *testing.T) {
	type pkt struct {
		id, typ int32
		body    string
	}
	tests := []struct {
		name    string
		replies []pkt
		wantErr bool
	}{
		{"two response values without auth", []pkt{{1, rconResponseValue, ""}, {1, rconResponseValue, ""}}, true},
		{"auth fail id on response value", []pkt{{-1, rconResponseValue, ""}}, true},
		{"auth response wrong id", []pkt{{99, rconExecCommand, ""}}, true},
		{"empty response then auth fail", []pkt{{1, rconResponseValue, ""}, {-1, rconExecCommand, ""}}, true},
		{"unexpected auth packet type", []pkt{{1, 9, ""}}, true},
		{"empty response then auth ok", []pkt{{1, rconResponseValue, ""}, {1, rconExecCommand, ""}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			cmdReceived := make(chan bool, 1)
			go func() {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				defer c.Close()
				br := bufio.NewReader(c)
				if _, typ, _, err := readRCON(br); err != nil || typ != rconAuth {
					return
				}
				for _, p := range tt.replies {
					if err := writeRCON(c, p.id, p.typ, p.body); err != nil {
						return
					}
				}
				_ = c.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
				id, typ, body, err := readRCON(br)
				if err == nil && typ == rconExecCommand {
					cmdReceived <- true
					_ = writeRCON(c, id, rconResponseValue, "echo: "+body)
					return
				}
				cmdReceived <- false
			}()
			r := SourceRCON{Timeout: 2 * time.Second}
			got, err := r.Exec(context.Background(), ln.Addr().(*net.TCPAddr).Port, "pw", "whoami")
			if (err != nil) != tt.wantErr {
				t.Fatalf("Exec = %q, %v; wantErr=%v", got, err, tt.wantErr)
			}
			if !tt.wantErr && got != "echo: whoami" {
				t.Fatalf("got %q", got)
			}
			if tt.wantErr {
				select {
				case ran := <-cmdReceived:
					if ran {
						t.Fatal("command sent to server despite auth failure")
					}
				case <-time.After(time.Second):
					t.Fatal("timed out waiting for server")
				}
			}
		})
	}
}

func TestReadRCONRejectsBadSize(t *testing.T) {
	var b []byte
	b = binary.LittleEndian.AppendUint32(b, 1<<30)
	b = append(b, make([]byte, 8)...)
	if _, _, _, err := readRCON(strings.NewReader(string(b))); err == nil {
		t.Fatal("huge packet accepted")
	}
}

// webRCONServer is a minimal Rust WebRCON server.
func webRCONServer(t *testing.T, password string) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				br := bufio.NewReader(c)
				req, err := http.ReadRequest(br)
				if err != nil {
					return
				}
				if req.URL.Path != "/"+password {
					_, _ = c.Write([]byte("HTTP/1.1 401 Unauthorized\r\nContent-Length: 0\r\n\r\n"))
					return
				}
				h := sha1.Sum([]byte(req.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11")) //nolint:gosec
				_, _ = c.Write([]byte("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " +
					base64.StdEncoding.EncodeToString(h[:]) + "\r\n\r\n"))
				_, payload, err := wsReadMessage(br, c)
				if err != nil {
					return
				}
				var m webRCONMessage
				_ = json.Unmarshal(payload, &m)
				// A broadcast first, then a ping, then the answer.
				writeServerFrame(c, 0x1, []byte(`{"Identifier":0,"Message":"log line","Type":"Generic"}`))
				writeServerFrame(c, 0x9, []byte("p"))
				resp, _ := json.Marshal(webRCONMessage{Identifier: m.Identifier, Message: "ok: " + m.Message, Type: "Generic"})
				writeServerFrame(c, 0x1, resp)
				_, _, _ = wsReadMessage(br, c)
			}(c)
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

func writeServerFrame(c net.Conn, op byte, p []byte) {
	hdr := []byte{0x80 | op}
	if len(p) < 126 {
		hdr = append(hdr, byte(len(p)))
	} else {
		hdr = append(hdr, 126)
		hdr = binary.BigEndian.AppendUint16(hdr, uint16(len(p)))
	}
	_, _ = c.Write(append(hdr, p...))
}

func TestWebRCON(t *testing.T) {
	port := webRCONServer(t, "secretpw")
	r := WebRCON{Timeout: 2 * time.Second}
	got, err := r.Exec(context.Background(), port, "secretpw", "serverinfo")
	if err != nil || got != "ok: serverinfo" {
		t.Fatalf("Exec = %q, %v", got, err)
	}
	if _, err := r.Exec(context.Background(), port, "wrong", "serverinfo"); err == nil {
		t.Fatal("wrong password accepted")
	}
}
