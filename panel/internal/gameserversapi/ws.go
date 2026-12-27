package gameserversapi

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
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gameservers"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/streams"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/terminal"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/web"
	"github.com/zenit-hosting-de/zenitdeck/proto/gamecatalog"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// DefaultMaxActiveStreams is the default cap on concurrent gameserver console
// WebSockets served by a WSHandler.
const DefaultMaxActiveStreams = 128

// Live gameserver console over WebSocket (ARCHITECTURE.md 3.5). The data
// path reuses the agent data streams: a stream with the configured purpose
// (STREAM_PURPOSE_GAMESERVER_CONSOLE) authorized by a signed
// GameserverAction.console (agent proto field 90, op 12).
//
// Browser protocol:
//   - server output: binary messages (journal lines, command echo and RCON
//     responses, UTF-8)
//   - client input: text {"type":"input","data":"<one command>"}; each
//     command is validated (single printable line, console.max_command_bytes)
//     and audited (gameserver.console.input) before it is forwarded
//   - end: text {"type":"exit","code":N,"error":"..."} followed by a close
//     frame (4001 open failed, 4002 idle, 4003 max duration, 4005 panel
//     shutdown, 4006 agent error, 4007 protocol error, 4008 session ended)

// ConsoleOpener opens console data streams.
type ConsoleOpener interface {
	Open(ctx context.Context, c ConsoleClaims, auditID string) (terminal.AgentStream, error)
}

// BrokerConsoleOpener opens consoles through the data-stream broker.
type BrokerConsoleOpener struct {
	Broker terminal.StreamBroker
	Signer streams.EnvelopeSigner
	// Purpose is STREAM_PURPOSE_GAMESERVER_CONSOLE (added to streams.proto
	// by the integration step; zero is rejected).
	Purpose agentv1.StreamPurpose
	// TTL of the authorizing action (default and maximum 60s).
	TTL time.Duration
	Now func() time.Time
}

// ConsoleAction returns the envelope setter authorizing a console stream.
func ConsoleAction(instance string, tail uint32) func(*agentv1.ActionEnvelope) {
	a := &agentv1.GameserverAction{Op: &agentv1.GameserverAction_Console{Console: &agentv1.GameserverConsoleAttach{InstanceId: instance, TailLines: tail}}}
	return func(e *agentv1.ActionEnvelope) { e.Action = &agentv1.ActionEnvelope_Gameservers{Gameservers: a} }
}

// Open implements ConsoleOpener.
func (o *BrokerConsoleOpener) Open(ctx context.Context, c ConsoleClaims, auditID string) (terminal.AgentStream, error) {
	if o.Purpose == agentv1.StreamPurpose_STREAM_PURPOSE_UNSPECIFIED {
		return nil, errors.New("gameserver console stream purpose not configured")
	}
	if err := gamecatalog.ValidateInstanceID(c.InstanceName); err != nil {
		return nil, err
	}
	now := time.Now
	if o.Now != nil {
		now = o.Now
	}
	signed, actionID, err := streams.Authorize(o.Signer, streams.Authorization{
		AgentID: c.ServerID, RequestedBy: c.Username, AuditID: auditID, TTL: o.TTL, Set: ConsoleAction(c.InstanceName, c.TailLines),
	}, now())
	if err != nil {
		return nil, err
	}
	s, err := o.Broker.Open(ctx, streams.OpenRequest{AgentID: c.ServerID, User: c.UserID.String(), Purpose: o.Purpose,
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
	Config    gameservers.Config
	PublicURL string
	Tickets   *TicketStore
	Auth      SessionAuthenticator
	Opener    ConsoleOpener
	Audit     WSAuditor
	Log       *slog.Logger
	// MaxActive caps concurrent consoles (default DefaultMaxActiveStreams).
	MaxActive int
	// RecheckInterval re-validates the panel session (default 1m).
	RecheckInterval time.Duration
	WriteTimeout    time.Duration
	Now             func() time.Time
}

// WSHandler serves ConsolePath.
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
		return nil, errors.New("gameserversapi: tickets, auth, opener and audit are required")
	}
	u, err := url.Parse(o.PublicURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, errors.New("gameserversapi: public URL must be absolute")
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

// Active returns the number of running consoles.
func (h *WSHandler) Active() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.active
}

// Shutdown stops accepting new consoles, closes running consoles, and waits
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

// Wait stops accepting new consoles and blocks until all running consoles have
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

func (h *WSHandler) roleOK(r auth.Role) bool {
	minRole, err := h.o.Config.ConsoleMinRole()
	return err == nil && r >= minRole
}

// ServeHTTP authenticates the request and bridges the console.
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
			http.Error(w, "too many concurrent consoles", http.StatusTooManyRequests)
		}
		return
	}
	defer h.release()
	e := audit.Entry{ActorUserID: uuid.NullUUID{UUID: p.UserID, Valid: true}, Actor: p.Username, IP: ip,
		Action: "gameserver.console.start", Result: audit.ResultDenied, Details: map[string]any{}}
	cl, err := h.o.Tickets.Redeem(r.URL.Query().Get("ticket"), RedeemCheck{SessionToken: token, ClientIP: ip, UserID: p.UserID, Path: r.URL.Path})
	if err != nil {
		e.Error = err.Error()
		h.audit(ctx, e)
		http.Error(w, "invalid console ticket", http.StatusForbidden)
		return
	}
	e.TargetKind, e.TargetID = "gameserver", cl.InstanceID.String()
	e.Details["name"], e.Details["server_id"] = cl.InstanceName, cl.ServerID.String()
	if !h.roleOK(p.Role) {
		e.Error = "insufficient role"
		h.audit(ctx, e)
		http.Error(w, "insufficient role", http.StatusForbidden)
		return
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: []string{h.host}, CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		h.o.Log.Warn("gameserver console upgrade failed", "err", err)
		return
	}
	conn.SetReadLimit(int64(h.o.Config.Console.MaxMessageBytes))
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
		h.o.Log.Error("gameserver console audit failed", "action", e.Action, "err", err)
	}
}

type wsMessage struct {
	Type  string `json:"type"`
	Data  string `json:"data,omitempty"`
	Code  int32  `json:"code"`
	Error string `json:"error,omitempty"`
}

// end reasons and close codes
const (
	endExit         = "exit"
	endClient       = "client_closed"
	endAgentError   = "agent_error"
	endIdle         = "idle_timeout"
	endMaxDuration  = "max_duration"
	endShutdown     = "panel_shutdown"
	endSession      = "session_ended"
	endOpenFailed   = "open_failed"
	endAuditFailed  = "audit_failed"
	endProtocol     = "protocol_error"
	closeOpenFailed = websocket.StatusCode(4001)
	closeIdle       = websocket.StatusCode(4002)
	closeMax        = websocket.StatusCode(4003)
	closeShutdown   = websocket.StatusCode(4005)
	closeAgentError = websocket.StatusCode(4006)
	closeProtocol   = websocket.StatusCode(4007)
	closeSession    = websocket.StatusCode(4008)
)

type closeCause struct {
	code websocket.StatusCode
	msg  string
}

func (c *closeCause) Error() string { return c.msg }

func truncateReason(s string) string {
	return textutil.Clean(s, 120)
}

// parseInput validates one client message and returns the command.
func parseInput(typ websocket.MessageType, data []byte, maxBytes int) (string, error) {
	if typ != websocket.MessageText {
		return "", errors.New("binary input is not accepted")
	}
	var m wsMessage
	if err := json.Unmarshal(data, &m); err != nil || m.Type != "input" {
		return "", errors.New("invalid message")
	}
	if err := gamecatalog.ValidateConsoleCommand(m.Data, maxBytes); err != nil {
		return "", err
	}
	return m.Data, nil
}

func (h *WSHandler) run(ctx context.Context, conn *websocket.Conn, cl ConsoleClaims, token string, e audit.Entry) {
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

	// Fail-closed: record the start audit entry before opening the console stream.
	e.Result = audit.ResultOK
	if err := h.o.Audit.Write(ctx, cleanAuditEntry(e)); err != nil {
		h.o.Log.Error("gameserver console start audit failed", "action", e.Action, "err", err)
		_ = conn.Close(websocket.StatusInternalError, "audit failed")
		return
	}

	st, err := h.o.Opener.Open(ctx, cl, auditID)
	if err != nil {
		end := audit.Entry{ActorUserID: e.ActorUserID, Actor: e.Actor, IP: e.IP, Action: "gameserver.console.end",
			TargetKind: e.TargetKind, TargetID: e.TargetID, Result: audit.ResultError, Error: err.Error(),
			Details: map[string]any{"name": cl.InstanceName, "reason": endOpenFailed, audit.DetailAuditID: auditID}}
		h.audit(ctx, end)
		_ = conn.Close(closeOpenFailed, truncateReason("console could not be opened: "+err.Error()))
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
	var commands atomic.Int64
	var writeMu sync.Mutex
	write := func(typ websocket.MessageType, b []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		wctx, wc := context.WithTimeout(ioCtx, h.o.WriteTimeout)
		defer wc()
		return conn.Write(wctx, typ, b)
	}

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
				if write(websocket.MessageBinary, x.Data.GetData()) != nil {
					setReason(endClient, websocket.StatusNormalClosure, "")
					return
				}
			case *agentv1.StreamFrame_Close:
				exitCode.Store(x.Close.GetExitCode())
				b, _ := json.Marshal(wsMessage{Type: "exit", Code: x.Close.GetExitCode(), Error: x.Close.GetError()})
				_ = write(websocket.MessageText, b)
				setReason(endExit, websocket.StatusNormalClosure, "")
				return
			}
		}
	}()

	// client -> agent (one audited command per message)
	go func() {
		defer pumpWG.Done()
		for {
			typ, data, err := conn.Read(ioCtx)
			if err != nil {
				setReason(endClient, websocket.StatusNormalClosure, "")
				return
			}
			cmd, err := parseInput(typ, data, h.o.Config.Console.MaxCommandBytes)
			if err != nil {
				setReason(endProtocol, closeProtocol, truncateReason(err.Error()))
				return
			}
			last.Store(h.o.Now().UnixNano())
			// Fail-closed: audit the command before forwarding it to the agent.
			in := audit.Entry{ActorUserID: e.ActorUserID, Actor: e.Actor, IP: e.IP, Action: "gameserver.console.input",
				TargetKind: e.TargetKind, TargetID: e.TargetID, Result: audit.ResultOK,
				Details: map[string]any{"name": cl.InstanceName, "command": auditCommand(cmd), audit.DetailAuditID: auditID}}
			if err := h.o.Audit.Write(ioCtx, cleanAuditEntry(in)); err != nil {
				h.o.Log.Error("gameserver console input audit failed", "action", in.Action, "err", err)
				setReason(endAuditFailed, websocket.StatusInternalError, "audit failed")
				return
			}
			if err := st.Send(&agentv1.StreamFrame{Frame: &agentv1.StreamFrame_Data{Data: &agentv1.StreamData{Data: []byte(cmd + "\n")}}}); err != nil {
				in.Result, in.Error = audit.ResultError, "agent stream ended"
				h.audit(ioCtx, in)
				setReason(endAgentError, closeAgentError, "agent stream ended")
				return
			}
			commands.Add(1)
		}
	}()

	// watchdog: idle timeout, max duration, session recheck, shutdown
	cc := h.o.Config.Console
	tick := time.NewTicker(min(5*time.Second, cc.IdleTimeout.Duration))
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
			case now.Sub(start) >= cc.MaxDuration.Duration:
				setReason(endMaxDuration, closeMax, "maximum duration reached")
			case now.Sub(time.Unix(0, last.Load())) >= cc.IdleTimeout.Duration:
				setReason(endIdle, closeIdle, "idle timeout")
			case !now.Before(nextRecheck):
				nextRecheck = now.Add(h.o.RecheckInterval)
				if p, err := h.o.Auth.Revalidate(ctx, token); err != nil || !p.MFA || p.UserID != cl.UserID || !h.roleOK(p.Role) {
					setReason(endSession, closeSession, "panel session ended")
				}
			}
		}
	}
	code, msg := websocket.StatusNormalClosure, ""
	var c *closeCause
	if errors.As(context.Cause(ctx), &c) {
		code, msg = c.code, c.msg
	}
	_ = st.Send(&agentv1.StreamFrame{Frame: &agentv1.StreamFrame_Close{Close: &agentv1.StreamClose{}}})
	_ = conn.Close(code, msg)
	ioCancel()
	closeStream()
	pumpWG.Wait()
	r, _ := reason.Load().(string)
	end := audit.Entry{ActorUserID: e.ActorUserID, Actor: e.Actor, IP: e.IP, Action: "gameserver.console.end",
		TargetKind: e.TargetKind, TargetID: e.TargetID, Result: audit.ResultOK,
		Details: map[string]any{"name": cl.InstanceName, "reason": r, "exit_code": exitCode.Load(), "commands": commands.Load(),
			"duration_seconds": int(h.o.Now().Sub(start).Seconds()), audit.DetailAuditID: auditID}}
	h.audit(context.WithoutCancel(ctx), end)
}
