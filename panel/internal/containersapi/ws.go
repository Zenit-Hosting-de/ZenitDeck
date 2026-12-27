package containersapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/containers"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/streams"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/terminal"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/web"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

// DefaultMaxActiveStreams is the default cap on concurrent container streams
// served by a WSHandler.
const DefaultMaxActiveStreams = 128

// Container logs and exec over WebSocket (ARCHITECTURE.md 3.5: WebSocket
// only for bidirectional streams; logs use the same endpoint style so the
// browser needs one mechanism). The data path reuses the agent data streams
// (panel/internal/streams): logs open a STREAM_PURPOSE_CONTAINER_LOGS stream,
// exec a STREAM_PURPOSE_CONTAINER_EXEC stream, each authorized by a signed
// container action built by StreamAuthorizer (agent proto, field 80).
//
// Browser protocol:
//   - agent output: binary messages (raw bytes; logs as written by the
//     runtime, exec as TTY output)
//   - exec input: binary messages; resize: text {"type":"resize","cols":N,"rows":N}
//   - end: text {"type":"exit","code":N,"error":"..."} followed by a close
//     frame (codes as in panel/internal/terminal)

// StreamAuthorizer builds the signed action that authorizes a container
// stream on the agent (the codec for the agent proto, see doc.go of
// panel/internal/containers).
type StreamAuthorizer func(c StreamClaims) (func(*agentv1.ActionEnvelope), error)

// StreamOpener opens container data streams.
type StreamOpener interface {
	Open(ctx context.Context, c StreamClaims, auditID string) (terminal.AgentStream, error)
}

// BrokerStreamOpener opens streams through the data-stream broker.
type BrokerStreamOpener struct {
	Broker    terminal.StreamBroker
	Signer    streams.EnvelopeSigner
	Authorize StreamAuthorizer
	// TTL of the authorizing action (default and maximum 60s).
	TTL time.Duration
	Now func() time.Time
}

// Open implements StreamOpener.
func (o *BrokerStreamOpener) Open(ctx context.Context, c StreamClaims, auditID string) (terminal.AgentStream, error) {
	if o.Authorize == nil {
		return nil, containers.ErrUnsupported
	}
	set, err := o.Authorize(c)
	if err != nil {
		return nil, err
	}
	now := time.Now
	if o.Now != nil {
		now = o.Now
	}
	signed, actionID, err := streams.Authorize(o.Signer, streams.Authorization{
		AgentID: c.ServerID, RequestedBy: c.Username, AuditID: auditID, TTL: o.TTL, Set: set,
	}, now())
	if err != nil {
		return nil, err
	}
	purpose := agentv1.StreamPurpose_STREAM_PURPOSE_CONTAINER_LOGS
	if c.Kind == apiv1.ContainerStreamKind_CONTAINER_STREAM_KIND_EXEC {
		purpose = agentv1.StreamPurpose_STREAM_PURPOSE_CONTAINER_EXEC
	}
	s, err := o.Broker.Open(ctx, streams.OpenRequest{AgentID: c.ServerID, User: c.UserID.String(), Purpose: purpose,
		Authorization: signed, ActionID: actionID})
	if err != nil {
		return nil, err
	}
	return s, nil
}

// SessionAuthenticator resolves the session cookie (*auth.Service).
type SessionAuthenticator interface {
	Authenticate(ctx context.Context, token string) (auth.Principal, error)
	Revalidate(ctx context.Context, token string) (auth.Principal, error)
}

// WSAuditor writes audit entries (*audit.Logger).
type WSAuditor interface {
	Write(ctx context.Context, e audit.Entry) error
}

// WSOptions configures the WebSocket handler.
type WSOptions struct {
	Config    containers.Config
	PublicURL string
	Tickets   *TicketStore
	Auth      SessionAuthenticator
	Opener    StreamOpener
	Audit     WSAuditor
	Log       *slog.Logger
	// MaxActive caps concurrent streams (default DefaultMaxActiveStreams).
	MaxActive int
	// RecheckInterval re-validates the panel session (default 1m).
	RecheckInterval time.Duration
	WriteTimeout    time.Duration
	Now             func() time.Time
}

// WSHandler serves LogsPath and ExecPath.
type WSHandler struct {
	o        WSOptions
	origin   string
	host     string
	mu       sync.Mutex
	active   int
	closed   bool
	wg       sync.WaitGroup
	shutdown chan struct{}
	stopOnce sync.Once
}

// NewWSHandler returns the handler.
func NewWSHandler(o WSOptions) (*WSHandler, error) {
	if o.Tickets == nil || o.Auth == nil || o.Opener == nil || o.Audit == nil {
		return nil, errors.New("containersapi: tickets, auth, opener and audit are required")
	}
	u, err := url.Parse(o.PublicURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, errors.New("containersapi: public URL must be absolute")
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.MaxActive <= 0 {
		o.MaxActive = DefaultMaxActiveStreams
	}
	if o.RecheckInterval <= 0 {
		o.RecheckInterval = time.Minute
	}
	if o.WriteTimeout <= 0 {
		o.WriteTimeout = 15 * time.Second
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return &WSHandler{o: o, origin: u.Scheme + "://" + u.Host, host: u.Host, shutdown: make(chan struct{})}, nil
}

// Active returns the number of running streams.
func (h *WSHandler) Active() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.active
}

// Shutdown stops accepting new streams, closes running streams, and waits
// until they end or ctx expires.
func (h *WSHandler) Shutdown(ctx context.Context) error {
	h.mu.Lock()
	h.closed = true
	h.mu.Unlock()
	h.stopOnce.Do(func() { close(h.shutdown) })
	done := make(chan struct{})
	go func() { h.wg.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Wait stops accepting new streams and blocks until all running streams have
// ended (call after closing the listener).
func (h *WSHandler) Wait() {
	h.mu.Lock()
	h.closed = true
	h.mu.Unlock()
	h.wg.Wait()
}

func (h *WSHandler) acquire() (ok, shuttingDown bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return false, true
	}
	if h.active >= h.o.MaxActive {
		return false, false
	}
	h.active++
	h.wg.Add(1)
	return true, false
}

func (h *WSHandler) release() {
	h.mu.Lock()
	h.active--
	h.mu.Unlock()
	h.wg.Done()
}

func (h *WSHandler) roleOK(kind apiv1.ContainerStreamKind, role auth.Role) bool {
	switch kind {
	case apiv1.ContainerStreamKind_CONTAINER_STREAM_KIND_LOGS:
		return role >= auth.RoleOperator
	case apiv1.ContainerStreamKind_CONTAINER_STREAM_KIND_EXEC:
		minRole, err := h.o.Config.ExecMinRole()
		return err == nil && role >= minRole
	default:
		return false
	}
}

// ServeHTTP authenticates the request and bridges the stream.
func (h *WSHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !h.o.Config.Enabled {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if r.Header.Get("Origin") != h.origin {
		http.Error(w, "cross-origin request rejected", http.StatusForbidden)
		return
	}
	ctx := r.Context()
	ip := clientIP(r)
	var token string
	if c, err := r.Cookie(auth.SessionCookie); err == nil {
		token = c.Value
	}
	p, err := h.o.Auth.Authenticate(ctx, token)
	if err != nil || !p.MFA {
		http.Error(w, "not authenticated", http.StatusUnauthorized)
		return
	}
	ok, shuttingDown := h.acquire()
	if !ok {
		if shuttingDown {
			http.Error(w, "panel is shutting down", http.StatusServiceUnavailable)
		} else {
			http.Error(w, "too many concurrent streams", http.StatusTooManyRequests)
		}
		return
	}
	defer h.release()
	e := audit.Entry{ActorUserID: uuid.NullUUID{UUID: p.UserID, Valid: true}, Actor: p.Username, IP: ip,
		Action: "container.stream.start", Result: audit.ResultDenied, Details: map[string]any{"path": r.URL.Path}}
	cl, err := h.o.Tickets.Redeem(r.URL.Query().Get("ticket"), RedeemCheck{SessionToken: token, ClientIP: ip, UserID: p.UserID, Path: r.URL.Path})
	if err != nil {
		e.Error = err.Error()
		h.audit(ctx, e)
		http.Error(w, "invalid stream ticket", http.StatusForbidden)
		return
	}
	e.TargetKind, e.TargetID = "server", cl.ServerID.String()
	e.Details["container"], e.Details["kind"] = cl.ContainerID, cl.Kind.String()
	if !h.roleOK(cl.Kind, p.Role) {
		e.Error = "insufficient role"
		h.audit(ctx, e)
		http.Error(w, "insufficient role", http.StatusForbidden)
		return
	}
	if cl.Kind == apiv1.ContainerStreamKind_CONTAINER_STREAM_KIND_EXEC {
		e.Details["command"], e.Details["user"] = cl.Command, cl.User
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: []string{h.host}, CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		h.o.Log.Warn("container websocket upgrade failed", "err", err)
		return
	}
	conn.SetReadLimit(int64(h.o.Config.Streams.MaxMessageBytes))
	h.run(context.WithoutCancel(ctx), conn, cl, token, e)
}

func clientIP(r *http.Request) string {
	if ip := web.ClientIP(r.Context()); ip != "" {
		return ip
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func (h *WSHandler) audit(ctx context.Context, e audit.Entry) {
	if err := h.o.Audit.Write(ctx, cleanAuditEntry(e)); err != nil {
		h.o.Log.Error("container stream audit failed", "action", e.Action, "err", err)
	}
}

type wsMessage struct {
	Type  string `json:"type"`
	Cols  uint32 `json:"cols,omitempty"`
	Rows  uint32 `json:"rows,omitempty"`
	Code  int32  `json:"code"`
	Error string `json:"error,omitempty"`
}

// end reasons
const (
	endExit         = "exit"
	endClient       = "client_closed"
	endAgentError   = "agent_error"
	endIdle         = "idle_timeout"
	endMaxDuration  = "max_duration"
	endShutdown     = "panel_shutdown"
	endSession      = "session_ended"
	endOpenFailed   = "open_failed"
	endProtocol     = "protocol_error"
	closeOpenFailed = websocket.StatusCode(4001)
	closeIdle       = websocket.StatusCode(4002)
	closeMax        = websocket.StatusCode(4003)
	closeShutdown   = websocket.StatusCode(4005)
	closeAgentError = websocket.StatusCode(4006)
	closeProtocol   = websocket.StatusCode(4007)
	closeSession    = websocket.StatusCode(4008)
)

func (h *WSHandler) run(ctx context.Context, conn *websocket.Conn, cl StreamClaims, token string, e audit.Entry) {
	start := h.o.Now()
	auditID := audit.NewActionID()
	e.Details[audit.DetailAuditID] = auditID
	// ioCtx is used for the WebSocket reads and writes. It must not be the
	// end signal: coder/websocket closes the TCP connection at once when the
	// context of a pending Read is cancelled, so the close frame with the end
	// reason (conn.Close below) would never reach the browser. It is
	// cancelled only after conn.Close.
	ioCtx, ioCancel := context.WithCancel(ctx)
	defer ioCancel()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	// Fail-closed: record the start audit entry before opening the agent stream.
	e.Result = audit.ResultOK
	if err := h.o.Audit.Write(ctx, cleanAuditEntry(e)); err != nil {
		h.o.Log.Error("container stream start audit failed", "action", e.Action, "err", err)
		_ = conn.Close(websocket.StatusInternalError, "audit failed")
		return
	}

	st, err := h.o.Opener.Open(ctx, cl, auditID)
	if err != nil {
		end := audit.Entry{ActorUserID: e.ActorUserID, Actor: e.Actor, IP: e.IP, Action: "container.stream.end",
			TargetKind: e.TargetKind, TargetID: e.TargetID, Result: audit.ResultError, Error: err.Error(),
			Details: map[string]any{"container": cl.ContainerID, "kind": cl.Kind.String(), "reason": endOpenFailed,
				audit.DetailAuditID: auditID}}
		h.audit(ctx, end)
		_ = conn.Close(closeOpenFailed, truncateReason("stream could not be opened: "+err.Error()))
		return
	}
	var closeStreamOnce sync.Once
	closeStream := func() { closeStreamOnce.Do(st.Close) }
	defer closeStream()

	var reason atomic.Value
	setReason := func(r string, code websocket.StatusCode, msg string) {
		if reason.CompareAndSwap(nil, r) {
			cancel(&closeCause{code: code, msg: msg})
		}
	}
	var last atomic.Int64
	last.Store(h.o.Now().UnixNano())
	var exitCode atomic.Int32

	var pumpWG sync.WaitGroup
	pumpWG.Add(2)

	// agent -> client
	go func() {
		defer pumpWG.Done()
		for {
			f, err := st.Recv()
			if err != nil {
				setReason(endAgentError, closeAgentError, "agent stream ended")
				return
			}
			switch x := f.GetFrame().(type) {
			case *agentv1.StreamFrame_Data:
				last.Store(h.o.Now().UnixNano())
				wctx, wc := context.WithTimeout(ioCtx, h.o.WriteTimeout)
				err := conn.Write(wctx, websocket.MessageBinary, x.Data.GetData())
				wc()
				if err != nil {
					setReason(endClient, websocket.StatusNormalClosure, "")
					return
				}
			case *agentv1.StreamFrame_Close:
				exitCode.Store(x.Close.GetExitCode())
				b, _ := json.Marshal(wsMessage{Type: "exit", Code: x.Close.GetExitCode(), Error: x.Close.GetError()})
				wctx, wc := context.WithTimeout(ioCtx, h.o.WriteTimeout)
				_ = conn.Write(wctx, websocket.MessageText, b)
				wc()
				setReason(endExit, websocket.StatusNormalClosure, "")
				return
			}
		}
	}()

	// client -> agent
	exec := cl.Kind == apiv1.ContainerStreamKind_CONTAINER_STREAM_KIND_EXEC
	go func() {
		defer pumpWG.Done()
		for {
			typ, data, err := conn.Read(ioCtx)
			if err != nil {
				setReason(endClient, websocket.StatusNormalClosure, "")
				return
			}
			if !exec {
				continue // logs are read-only
			}
			last.Store(h.o.Now().UnixNano())
			var f *agentv1.StreamFrame
			if typ == websocket.MessageBinary {
				f = &agentv1.StreamFrame{Frame: &agentv1.StreamFrame_Data{Data: &agentv1.StreamData{Data: data}}}
			} else {
				var m wsMessage
				if json.Unmarshal(data, &m) != nil || m.Type != "resize" || m.Cols == 0 || m.Rows == 0 || m.Cols > 1000 || m.Rows > 1000 {
					setReason(endProtocol, closeProtocol, "invalid control message")
					return
				}
				f = &agentv1.StreamFrame{Frame: &agentv1.StreamFrame_Resize{Resize: &agentv1.StreamResize{Cols: m.Cols, Rows: m.Rows}}}
			}
			if err := st.Send(f); err != nil {
				setReason(endAgentError, closeAgentError, "agent stream ended")
				return
			}
		}
	}()

	// watchdog: idle timeout, max duration, session recheck, shutdown
	sc := h.o.Config.Streams
	tick := time.NewTicker(min(time.Second*5, sc.IdleTimeout.Duration))
	defer tick.Stop()
	nextRecheck := start.Add(h.o.RecheckInterval)
loop:
	for {
		select {
		case <-ctx.Done():
			break loop
		case <-h.shutdown:
			setReason(endShutdown, closeShutdown, "panel shutting down")
			break loop
		case <-tick.C:
			now := h.o.Now()
			switch {
			case now.Sub(start) >= sc.MaxDuration.Duration:
				setReason(endMaxDuration, closeMax, "maximum duration reached")
			case exec && now.Sub(time.Unix(0, last.Load())) >= sc.IdleTimeout.Duration:
				setReason(endIdle, closeIdle, "idle timeout")
			case !now.Before(nextRecheck):
				nextRecheck = now.Add(h.o.RecheckInterval)
				if p, err := h.o.Auth.Revalidate(ctx, token); err != nil || !p.MFA || p.UserID != cl.UserID || !h.roleOK(cl.Kind, p.Role) {
					setReason(endSession, closeSession, "panel session ended")
				}
			}
		}
	}
	code, msg := websocket.StatusNormalClosure, ""
	var cc *closeCause
	if errors.As(context.Cause(ctx), &cc) {
		code, msg = cc.code, cc.msg
	}
	if exec {
		_ = st.Send(&agentv1.StreamFrame{Frame: &agentv1.StreamFrame_Close{Close: &agentv1.StreamClose{}}})
	}
	_ = conn.Close(code, msg)
	ioCancel()
	closeStream()
	pumpWG.Wait()
	r, _ := reason.Load().(string)
	end := audit.Entry{ActorUserID: e.ActorUserID, Actor: e.Actor, IP: e.IP, Action: "container.stream.end",
		TargetKind: e.TargetKind, TargetID: e.TargetID, Result: audit.ResultOK,
		Details: map[string]any{"container": cl.ContainerID, "kind": cl.Kind.String(), "reason": r, "exit_code": exitCode.Load(),
			"duration_seconds": int(h.o.Now().Sub(start).Seconds()), audit.DetailAuditID: auditID}}
	h.audit(context.WithoutCancel(ctx), end)
}

type closeCause struct {
	code websocket.StatusCode
	msg  string
}

func (c *closeCause) Error() string { return c.msg }

// truncateReason keeps a close reason clean and within the 123 byte limit.
func truncateReason(s string) string {
	return textutil.Clean(s, 120)
}

// ProtoStreamAuthorizer is the StreamAuthorizer for the agent proto
// (ContainerLogs with follow / ContainerExec with a TTY).
func ProtoStreamAuthorizer(c StreamClaims) (func(*agentv1.ActionEnvelope), error) {
	exec := c.Kind == apiv1.ContainerStreamKind_CONTAINER_STREAM_KIND_EXEC
	return containers.StreamAction(exec, c.ContainerID, c.TailLines, c.Timestamps, c.Command, c.User, c.Cols, c.Rows), nil
}
