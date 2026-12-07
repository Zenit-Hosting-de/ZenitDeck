package containers

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Engine is a minimal Docker Engine API client over a unix socket. Podman's
// Docker-compatible API (podman.socket) speaks the same protocol. Paths are
// unversioned so the daemon uses its own API version (Docker 29 removed API
// versions below 1.44).
type Engine struct {
	socket string
	hc     *http.Client
}

// maxResponseBytes bounds JSON responses read from the engine.
const maxResponseBytes = 64 << 20

// NewEngine returns a client for the engine socket at socketPath.
func NewEngine(socketPath string) *Engine {
	dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", socketPath)
	}
	tr := &http.Transport{
		DialContext:         dial,
		MaxIdleConns:        4,
		IdleConnTimeout:     30 * time.Second,
		DisableCompression:  true,
		TLSHandshakeTimeout: 0,
		Proxy:               nil, // never proxy local socket traffic
	}
	return &Engine{socket: socketPath, hc: &http.Client{Transport: tr}}
}

// SocketPath returns the socket the engine talks to.
func (e *Engine) SocketPath() string { return e.socket }

// APIError is a non-2xx answer of the engine.
type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("engine API: HTTP %d", e.Status)
	}
	return fmt.Sprintf("engine API: %s (HTTP %d)", e.Message, e.Status)
}

// IsNotFound reports a 404 from the engine.
func IsNotFound(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == http.StatusNotFound
}

func (e *Engine) newRequest(ctx context.Context, method, path string, q url.Values, body any) (*http.Request, error) {
	u := "http://engine" + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

// do sends a request and returns the response for 2xx answers; other
// answers become *APIError.
func (e *Engine) do(ctx context.Context, method, path string, q url.Values, body any) (*http.Response, error) {
	req, err := e.newRequest(ctx, method, path, q, body)
	if err != nil {
		return nil, err
	}
	resp, err := e.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("engine API %s %s: %w", method, path, err)
	}
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		return nil, apiError(resp)
	}
	return resp, nil
}

func apiError(resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var m struct {
		Message string `json:"message"`
	}
	msg := ""
	if json.Unmarshal(b, &m) == nil {
		msg = m.Message
	} else {
		msg = strings.TrimSpace(string(b))
	}
	return &APIError{Status: resp.StatusCode, Message: truncate(msg, 512)}
}

// getJSON GETs path and decodes the JSON answer into out.
func (e *Engine) getJSON(ctx context.Context, path string, q url.Values, out any) error {
	return e.callJSON(ctx, http.MethodGet, path, q, nil, out)
}

func (e *Engine) callJSON(ctx context.Context, method, path string, q url.Values, body, out any) error {
	resp, err := e.do(ctx, method, path, q, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBytes))
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseBytes)).Decode(out); err != nil {
		return fmt.Errorf("engine API %s %s: decode: %w", method, path, err)
	}
	return nil
}

// stream returns the body of a streaming endpoint (logs, pull progress).
func (e *Engine) stream(ctx context.Context, method, path string, q url.Values) (io.ReadCloser, http.Header, error) {
	resp, err := e.do(ctx, method, path, q, nil)
	if err != nil {
		return nil, nil, err
	}
	return resp.Body, resp.Header, nil
}

// hijack POSTs body to path with "Upgrade: tcp" and returns the raw
// bidirectional connection (exec start). The engine answers 101 Switching
// Protocols (Docker) or 200 with a hijacked connection (older engines and
// Podman); both are handled.
func (e *Engine) hijack(ctx context.Context, path string, body any) (io.ReadWriteCloser, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", e.socket)
	if err != nil {
		return nil, fmt.Errorf("engine API: %w", err)
	}
	req, err := http.NewRequest(http.MethodPost, "http://engine"+path, bytes.NewReader(b))
	if err != nil {
		conn.Close()
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "tcp")
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	if err := req.Write(conn); err != nil {
		conn.Close()
		return nil, fmt.Errorf("engine API: %w", err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("engine API: %w", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols && resp.StatusCode != http.StatusOK {
		err := apiError(resp)
		resp.Body.Close()
		conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	return &hijackedConn{r: br, Conn: conn}, nil
}

type hijackedConn struct {
	r *bufio.Reader
	net.Conn
}

func (h *hijackedConn) Read(p []byte) (int, error) { return h.r.Read(p) }

// CloseWrite half-closes the connection (stdin EOF) if supported.
func (h *hijackedConn) CloseWrite() error {
	if cw, ok := h.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}
