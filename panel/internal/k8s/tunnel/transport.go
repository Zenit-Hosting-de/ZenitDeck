package tunnel

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"k8s.io/client-go/rest"
)

// Dialer opens tunnels (*Gateway).
type Dialer interface {
	Dial(ctx context.Context, clusterID uuid.UUID, id Identity) (*Conn, error)
}

var _ Dialer = (*Gateway)(nil)

// HostSuffix is the pseudo host name suffix of tunnel URLs.
const HostSuffix = ".tunnel.zenitdeck"

// Host returns the pseudo host of a cluster ("cluster-<id>.tunnel.zenitdeck").
// It never resolves; the cluster agent replaces it with the API server.
func Host(clusterID uuid.UUID) string { return "cluster-" + clusterID.String() + HostSuffix }

// ErrBackgroundWrite is returned for a non-read request with the background identity.
var ErrBackgroundWrite = errors.New("tunnel: the background identity is read-only")

// Transport is an http.RoundTripper that sends every request over its own
// tunnel to the cluster's API server, as one identity. Requests are written
// as HTTP/1.1 (TLS is not used inside the tunnel: the tunnel itself runs in
// the mTLS gRPC connection of the cluster agent, which talks TLS to the API
// server).
//
// An upgrade response ("101 Switching Protocols", SPDY or WebSocket for exec,
// attach and port-forward) returns a Body that is the tunnel itself: it
// implements net.Conn (and io.ReadWriteCloser), reading first what was
// buffered after the response header.
type Transport struct {
	Dialer    Dialer
	ClusterID uuid.UUID
	Identity  Identity
	// ResponseHeaderTimeout bounds the wait for the response header
	// (0: until the request context ends).
	ResponseHeaderTimeout time.Duration
}

// IsReadRequest reports whether a request only reads (GET/HEAD/OPTIONS and
// no upgrade). Exec, attach and port-forward (upgrades, also via GET) and the
// API server proxy subresources are writes.
func IsReadRequest(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
	default:
		return false
	}
	if hasUpgradeIntent(r.Header) {
		return false
	}
	p := r.URL.Path
	for _, sub := range []string{"/exec", "/attach", "/portforward", "/proxy"} {
		if strings.HasSuffix(p, sub) || strings.Contains(p, sub+"/") {
			return false
		}
	}
	return true
}

func headerValuesCI(h http.Header, name string) []string {
	var out []string
	for k, vals := range h {
		if strings.EqualFold(k, name) {
			out = append(out, vals...)
		}
	}
	return out
}

func headerHasTokenCI(h http.Header, name, token string) bool {
	for _, v := range headerValuesCI(h, name) {
		for _, t := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(t), token) {
				return true
			}
		}
	}
	return false
}

func hasNonEmptyHeaderCI(h http.Header, name string) bool {
	for _, v := range headerValuesCI(h, name) {
		if strings.TrimSpace(v) != "" {
			return true
		}
	}
	return false
}

func isPrintableASCII(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < ' ' || s[i] > '~' {
			return false
		}
	}
	return true
}

func singleUpgradeValue(h http.Header) (string, bool) {
	vals := headerValuesCI(h, "Upgrade")
	if len(vals) != 1 {
		return "", false
	}
	v := vals[0]
	if strings.TrimSpace(v) == "" || strings.Contains(v, ",") || !isPrintableASCII(v) {
		return "", false
	}
	return v, true
}

func hasUpgradeIntent(h http.Header) bool {
	return headerHasTokenCI(h, "Connection", "upgrade") || hasNonEmptyHeaderCI(h, "Upgrade")
}

func isUpgrade(h http.Header) bool {
	if !headerHasTokenCI(h, "Connection", "upgrade") {
		return false
	}
	_, ok := singleUpgradeValue(h)
	return ok
}

// RoundTrip implements http.RoundTripper.
func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.roundTrip(req)
	if err != nil && req.Body != nil {
		_ = req.Body.Close()
	}
	return resp, err
}

func (t *Transport) roundTrip(req *http.Request) (*http.Response, error) {
	if req.URL == nil {
		return nil, errors.New("tunnel: request without URL")
	}
	if t.Identity.Background && !IsReadRequest(req) {
		return nil, ErrBackgroundWrite
	}
	ctx := req.Context()
	conn, err := t.Dialer.Dial(ctx, t.ClusterID, t.Identity)
	if err != nil {
		return nil, err
	}
	out := req.Clone(ctx)
	out.Body = req.Body
	out.URL.Scheme, out.URL.Host = "http", Host(t.ClusterID)
	out.Host = Host(t.ClusterID)
	upgrade := isUpgrade(req.Header)
	// One request per tunnel.
	out.Close = !upgrade
	// Credentials and impersonation never come from the request. Delete on
	// case-insensitive matches so non-canonical map keys cannot bypass
	// http.Header.Del and smuggle headers across the tunnel.
	for k := range out.Header {
		lk := strings.ToLower(k)
		if lk == "authorization" || strings.HasPrefix(lk, "impersonate-") || strings.HasPrefix(lk, "x-remote-") {
			delete(out.Header, k)
		}
	}

	// Watch the context until the response body is closed.
	stop := make(chan struct{})
	var stopOnce sync.Once
	stopWatch := func() { stopOnce.Do(func() { close(stop) }) }
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-stop:
		case <-conn.Done():
		}
	}()
	fail := func(err error) (*http.Response, error) {
		stopWatch()
		_ = conn.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}

	writeErr := make(chan error, 1)
	go func() { writeErr <- out.Write(conn) }()

	br := bufio.NewReaderSize(conn, 32<<10)
	type readRes struct {
		resp *http.Response
		err  error
	}
	respCh := make(chan readRes, 1)
	go func() {
		r, err := http.ReadResponse(br, req) //nolint:bodyclose // returned to the caller; on failure fail() closes the tunnel under it
		respCh <- readRes{r, err}
	}()
	var timeout <-chan time.Time
	if t.ResponseHeaderTimeout > 0 {
		tm := time.NewTimer(t.ResponseHeaderTimeout)
		defer tm.Stop()
		timeout = tm.C
	}
	var rr readRes
	for done := false; !done; {
		select {
		case err := <-writeErr:
			if err != nil {
				return fail(fmt.Errorf("tunnel: write request: %w", err))
			}
			writeErr = nil
		case rr = <-respCh:
			done = true
		case <-timeout:
			return fail(errors.New("tunnel: timeout awaiting response headers"))
		}
	}
	if rr.err != nil {
		return fail(fmt.Errorf("tunnel: read response: %w", rr.err))
	}
	resp := rr.resp
	if resp.StatusCode == http.StatusSwitchingProtocols {
		reqUp, reqOK := singleUpgradeValue(req.Header)
		resUp, resOK := singleUpgradeValue(resp.Header)
		if !upgrade || !headerHasTokenCI(resp.Header, "Connection", "upgrade") ||
			!reqOK || !resOK || !strings.EqualFold(reqUp, resUp) {
			_ = resp.Body.Close()
			return fail(errors.New("tunnel: unexpected 101 response"))
		}
		resp.Body = &UpgradedConn{Conn: conn, r: br, stop: stopWatch}
		return resp, nil
	}
	resp.Body = &body{ReadCloser: resp.Body, conn: conn, stop: stopWatch}
	return resp, nil
}

// body closes the tunnel with the response body.
type body struct {
	io.ReadCloser
	conn *Conn
	stop func()
	once sync.Once
}

func (b *body) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if errors.Is(err, io.EOF) {
		b.closeConn()
	}
	return n, err
}

func (b *body) closeConn() {
	b.once.Do(func() {
		b.stop()
		_ = b.conn.Close()
	})
}

// Close ends the tunnel first: net/http drains an unread body on Close,
// which would block forever on a watch stream.
func (b *body) Close() error {
	b.closeConn()
	err := b.ReadCloser.Close()
	if errors.Is(err, net.ErrClosed) {
		err = nil
	}
	return err
}

// UpgradedConn is the Body of an upgrade response: the tunnel as net.Conn,
// with the bytes already buffered after the response header read first.
type UpgradedConn struct {
	*Conn
	r    *bufio.Reader
	stop func()
	once sync.Once
}

// Read implements io.Reader.
func (u *UpgradedConn) Read(p []byte) (int, error) { return u.r.Read(p) }

// Close implements io.Closer.
func (u *UpgradedConn) Close() error {
	u.once.Do(u.stop)
	return u.Conn.Close()
}

var _ net.Conn = (*UpgradedConn)(nil)

// DialContext opens a tunnel for t's cluster and identity, for libraries that
// dial themselves (e.g. the SPDY executor via UpgradeTransport). The address
// is ignored.
func (t *Transport) DialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	if t.Identity.Background {
		return nil, ErrBackgroundWrite // upgrades are never reads
	}
	return t.Dialer.Dial(ctx, t.ClusterID, t.Identity)
}

// UpgradeTransport returns an *http.Transport dialing tunnels without
// connection reuse, e.g. for spdy.NewRoundTripperWithConfig(
// RoundTripperConfig{UpgradeTransport: ...}) with a "http://" host.
func (t *Transport) UpgradeTransport() *http.Transport {
	return &http.Transport{DialContext: t.DialContext, DisableKeepAlives: true, ForceAttemptHTTP2: false}
}

// Factory builds client-go configurations that use tunnels.
type Factory struct {
	Dialer Dialer
	// QPS and Burst of the client-go rate limiter (defaults 50/100).
	QPS   float32
	Burst int
	// Timeout of non-streaming requests (0: none).
	Timeout time.Duration
}

func (f *Factory) config(clusterID uuid.UUID, id Identity) *rest.Config {
	qps, burst := f.QPS, f.Burst
	if qps <= 0 {
		qps = 50
	}
	if burst <= 0 {
		burst = 100
	}
	tr := &Transport{Dialer: f.Dialer, ClusterID: clusterID, Identity: id, ResponseHeaderTimeout: 60 * time.Second}
	return &rest.Config{
		Host:      "http://" + Host(clusterID),
		Transport: tr,
		QPS:       qps,
		Burst:     burst,
		Timeout:   f.Timeout,
		UserAgent: "zenitdeck-panel",
	}
}

// BackgroundConfig returns a read-only configuration without impersonation
// (the cluster agent's ServiceAccount; informers, health, node listing).
// Non-read requests fail locally with ErrBackgroundWrite (and the agent
// refuses them as well).
func (f *Factory) BackgroundConfig(clusterID uuid.UUID) *rest.Config {
	return f.config(clusterID, BackgroundIdentity())
}

// UserConfig returns a configuration that impersonates a ZenitDeck user
// ("zenitdeck:user:<username>", groups "zenitdeck:role:<role>"). Kubernetes
// RBAC of that identity decides; readonly clusters additionally refuse writes
// in the cluster agent.
func (f *Factory) UserConfig(clusterID uuid.UUID, username string, roles []string) (*rest.Config, error) {
	id, err := UserIdentity(username, roles)
	if err != nil {
		return nil, err
	}
	return f.config(clusterID, id), nil
}

// RBACManagerConfig returns the configuration of RBAC reconciles: the acting
// user (empty: the panel) plus RBACManagerGroup (full mode only).
func (f *Factory) RBACManagerConfig(clusterID uuid.UUID, actor string) (*rest.Config, error) {
	id, err := RBACManagerIdentity(actor)
	if err != nil {
		return nil, err
	}
	return f.config(clusterID, id), nil
}

// TransportFor returns the tunnel transport of a configuration built by the
// factory (for upgrades: UpgradeTransport).
func TransportFor(cfg *rest.Config) (*Transport, bool) {
	t, ok := cfg.Transport.(*Transport)
	return t, ok
}
