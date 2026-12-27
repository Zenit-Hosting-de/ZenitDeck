// Package terminal implements the web terminal of the panel (Phase 1 step 7,
// docs/ARCHITECTURE.md 3.5, SECURITY.md 4.3):
//
//   - TerminalService.CreateTerminalTicket (Connect) checks role, fresh
//     second factor and the server's "terminal" capability and issues a
//     one-time ticket (TicketStore).
//   - WSHandler serves GET /ws/terminal?ticket=...: it checks Origin, session
//     cookie and ticket, writes the start audit record, opens a TERMINAL data
//     stream with a signed TerminalOpen action (BrokerOpener) and bridges the
//     WebSocket with the agent stream.
//   - Recorder records every session as asciicast v2 (input and output),
//     gzip-compressed and encrypted, into terminal_recording_chunks.
//   - TerminalService.ListSessions / GetRecording give access to the records.
package terminal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/crypto"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/streams"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/telemetry"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/web"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// WebSocketPath is the path of the terminal WebSocket endpoint.
const WebSocketPath = "/ws/terminal"

// Close codes sent to the browser (4000-4999 are application defined).
const (
	CloseOpenFailed      websocket.StatusCode = 4001
	CloseIdleTimeout     websocket.StatusCode = 4002
	CloseMaxDuration     websocket.StatusCode = 4003
	CloseRecordingFailed websocket.StatusCode = 4004
	CloseShutdown        websocket.StatusCode = 4005
	CloseAgentError      websocket.StatusCode = 4006
	CloseProtocolError   websocket.StatusCode = 4007
	CloseSessionEnded    websocket.StatusCode = 4008
	CloseRecordingLimit  websocket.StatusCode = 4009
)

// End reasons stored with the session and in the audit log.
const (
	ReasonExit            = "exit"
	ReasonClientClosed    = "client_closed"
	ReasonAgentClosed     = "agent_closed"
	ReasonAgentError      = "agent_error"
	ReasonIdleTimeout     = "idle_timeout"
	ReasonMaxDuration     = "max_duration"
	ReasonRecordingFailed = "recording_failed"
	ReasonShutdown        = "panel_shutdown"
	ReasonProtocolError   = "protocol_error"
	ReasonOpenFailed      = "open_failed"
	// ReasonSessionEnded: the panel session behind the terminal is no longer
	// valid (logout, user locked, expired, second factor or role withdrawn).
	ReasonSessionEnded = "session_ended"
	// ReasonRecordingLimit: the recording reached its size limit and input
	// could no longer be recorded (terminal.on_recording_limit).
	ReasonRecordingLimit = "recording_limit"
)

// EndReasons lists every end reason (label values of
// zenitdeck_terminal_sessions_total{reason}).
var EndReasons = []string{
	ReasonExit, ReasonClientClosed, ReasonAgentClosed, ReasonAgentError, ReasonIdleTimeout, ReasonMaxDuration,
	ReasonRecordingFailed, ReasonShutdown, ReasonProtocolError, ReasonOpenFailed, ReasonSessionEnded, ReasonRecordingLimit,
}

// SessionAuthenticator resolves the session cookie (*auth.Service).
// Authenticate records activity on the session, Revalidate does not.
type SessionAuthenticator interface {
	Authenticate(ctx context.Context, token string) (auth.Principal, error)
	Revalidate(ctx context.Context, token string) (auth.Principal, error)
}

// Auditor writes audit entries (*audit.Logger).
type Auditor interface {
	Write(ctx context.Context, e audit.Entry) error
}

var (
	_ SessionAuthenticator = (*auth.Service)(nil)
	_ Auditor              = (*audit.Logger)(nil)
)

// WSOptions configures the WebSocket handler.
type WSOptions struct {
	Config Config
	// PublicURL is the panel's public URL; the Origin header must match its
	// scheme://host exactly.
	PublicURL string
	Tickets   *TicketStore
	Auth      SessionAuthenticator
	Opener    Opener
	Store     Store
	Sealer    *crypto.Sealer
	Audit     Auditor
	Log       *slog.Logger
	// WriteTimeout bounds a single WebSocket write (default 15s).
	WriteTimeout time.Duration
	// RecheckInterval is how often the panel session behind a running
	// terminal is validated again (auth.stream_recheck_interval; default 1m).
	// The terminal ends once the session is logged out, expired or locked, or
	// the user lost the second factor or the required role (SECURITY.md 4.8).
	RecheckInterval time.Duration
	Now             func() time.Time
	// Metrics records zenitdeck_terminal_sessions_total (nil: not exported).
	Metrics *telemetry.Metrics
}

// WSHandler serves the terminal WebSocket.
type WSHandler struct {
	o       WSOptions
	minRole auth.Role
	origin  string
	host    string

	mu       sync.Mutex
	active   map[uuid.UUID]*session
	wg       sync.WaitGroup
	shutdown chan struct{}
	closing  bool
}

// NewWSHandler validates the options and returns the handler.
func NewWSHandler(o WSOptions) (*WSHandler, error) {
	if err := o.Config.Validate(); err != nil {
		return nil, err
	}
	if o.Tickets == nil || o.Auth == nil || o.Opener == nil || o.Store == nil || o.Sealer == nil || o.Audit == nil {
		return nil, errors.New("terminal: incomplete WebSocket handler options")
	}
	u, err := url.Parse(o.PublicURL)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, fmt.Errorf("terminal: invalid public URL %q", o.PublicURL)
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	if o.WriteTimeout <= 0 {
		o.WriteTimeout = 15 * time.Second
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.RecheckInterval <= 0 {
		o.RecheckInterval = time.Minute
	}
	o.Metrics = telemetry.Discard(o.Metrics)
	for _, r := range EndReasons {
		o.Metrics.TerminalSessions.WithLabelValues(r)
	}
	role, _ := o.Config.Role()
	return &WSHandler{
		o: o, minRole: role, origin: u.Scheme + "://" + u.Host, host: u.Host,
		active: map[uuid.UUID]*session{}, shutdown: make(chan struct{}),
	}, nil
}

// Active returns the number of running sessions.
func (h *WSHandler) Active() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.active)
}

// Shutdown ends all running sessions (recorded and audited as
// "panel_shutdown") and waits until they are finished or ctx ends. New
// connections are rejected afterwards.
func (h *WSHandler) Shutdown(ctx context.Context) error {
	h.mu.Lock()
	if !h.closing {
		h.closing = true
		close(h.shutdown)
	}
	h.mu.Unlock()
	done := make(chan struct{})
	go func() { h.wg.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// enterSession registers an incoming session in h.wg unless Shutdown has
// already started, preventing wg.Add from racing with wg.Wait.
func (h *WSHandler) enterSession() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closing {
		return false
	}
	h.wg.Add(1)
	return true
}

func (h *WSHandler) shuttingDown() bool {
	select {
	case <-h.shutdown:
		return true
	default:
		return false
	}
}

// ServeHTTP authenticates the request and runs the terminal session.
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
	// CSRF / cross-site WebSocket hijacking: the Origin must be the panel.
	if r.Header.Get("Origin") != h.origin {
		http.Error(w, "cross-origin request rejected", http.StatusForbidden)
		return
	}
	if h.shuttingDown() {
		http.Error(w, "panel is shutting down", http.StatusServiceUnavailable)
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
		// Not audited (no authenticated user; avoids audit flooding).
		http.Error(w, "not authenticated", http.StatusUnauthorized)
		return
	}
	entry := audit.Entry{
		ActorUserID: uuid.NullUUID{UUID: p.UserID, Valid: true}, Actor: p.Username, IP: ip,
		Action: "terminal.session.start", Result: audit.ResultDenied,
	}
	claims, err := h.o.Tickets.Redeem(r.URL.Query().Get("ticket"), RedeemCheck{SessionToken: token, ClientIP: ip, UserID: p.UserID})
	if err != nil {
		entry.Error = err.Error()
		h.writeAudit(ctx, entry)
		http.Error(w, "invalid terminal ticket", http.StatusForbidden)
		return
	}
	entry.TargetKind, entry.TargetID = "server", claims.ServerID.String()
	if p.Role < h.minRole {
		entry.Error = "insufficient role"
		h.writeAudit(ctx, entry)
		http.Error(w, "insufficient role", http.StatusForbidden)
		return
	}
	if !h.enterSession() {
		http.Error(w, "panel is shutting down", http.StatusServiceUnavailable)
		return
	}
	defer h.wg.Done()
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		// Origin was checked exactly above; this keeps the library check
		// consistent behind reverse proxies that rewrite Host.
		OriginPatterns:  []string{h.host},
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		h.o.Log.Warn("terminal websocket upgrade failed", "err", err, "user", p.Username)
		return // Accept wrote the response
	}
	conn.SetReadLimit(int64(h.o.Config.MaxMessageBytes))

	// r.Context() must not be used after the upgrade (hijacked connection).
	h.run(context.WithoutCancel(ctx), conn, p, claims, ip, token)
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

func (h *WSHandler) writeAudit(ctx context.Context, e audit.Entry) {
	if err := h.o.Audit.Write(ctx, e); err != nil {
		h.o.Log.Error("terminal audit failed", "action", e.Action, "err", err)
	}
}

// ---------------------------------------------------------------------------

// controlMessage is a JSON text frame.
type controlMessage struct {
	Type      string `json:"type"`
	Cols      uint32 `json:"cols,omitempty"`
	Rows      uint32 `json:"rows,omitempty"`
	Data      string `json:"data,omitempty"`
	Code      *int32 `json:"code,omitempty"`
	Message   string `json:"message,omitempty"`
	SessionID string `json:"session_id,omitempty"`
}

type endInfo struct {
	reason   string
	exitCode *int32
	err      error
}

type session struct {
	h      *WSHandler
	id     uuid.UUID
	conn   *websocket.Conn
	stream AgentStream
	rec    *Recorder
	log    *slog.Logger
	// token is the panel session token the terminal was opened with and
	// userID its user; both are re-checked while the terminal runs.
	token  string
	userID uuid.UUID

	lastActivity atomic.Int64
	// typed is set by browser input since the last session re-check; typing
	// in the terminal counts as activity of the panel session.
	typed    atomic.Bool
	inBytes  atomic.Int64
	outBytes atomic.Int64

	endOnce sync.Once
	ended   chan struct{}
	end     endInfo

	truncated chan struct{}
	exhausted chan struct{}
}

func (s *session) finish(e endInfo) {
	s.endOnce.Do(func() {
		s.end = e
		close(s.ended)
	})
}

func (s *session) touch() { s.lastActivity.Store(s.h.o.Now().UnixNano()) }

func (s *session) writeControl(ctx context.Context, m controlMessage) error {
	b, _ := json.Marshal(m)
	wctx, cancel := context.WithTimeout(ctx, s.h.o.WriteTimeout)
	defer cancel()
	return s.conn.Write(wctx, websocket.MessageText, b)
}

func (h *WSHandler) run(ctx context.Context, conn *websocket.Conn, p auth.Principal, c TicketClaims, ip, token string) {
	start := h.o.Now()
	id, err := uuid.NewV7()
	if err != nil {
		_ = conn.Close(websocket.StatusInternalError, "internal error")
		return
	}
	log := h.o.Log.With("terminal_session", id, "user", p.Username, "server_id", c.ServerID)
	rec := Session{
		ID: id, UserID: p.UserID, Username: p.Username, ServerID: c.ServerID, ServerName: c.ServerName,
		LoginUser: c.LoginUser, ClientIP: ip, Cols: c.Cols, Rows: c.Rows, StartedAt: start,
	}
	startEntry := audit.Entry{
		Time: start, ActorUserID: uuid.NullUUID{UUID: p.UserID, Valid: true}, Actor: p.Username, IP: ip,
		Action: "terminal.session.start", TargetKind: "server", TargetID: c.ServerID.String(),
		Details: map[string]any{
			"session_id": id.String(), "server_name": c.ServerName, "login_user": c.LoginUser,
			"cols": c.Cols, "rows": c.Rows,
		},
		Result: audit.ResultOK,
	}
	// The session record and the start audit entry exist before the agent is
	// asked to open the PTY (ARCHITECTURE.md 3.5); without them no terminal.
	if err := h.o.Store.CreateSession(ctx, rec); err != nil {
		log.Error("create terminal session", "err", err)
		_ = conn.Close(websocket.StatusInternalError, "internal error")
		return
	}
	if err := h.o.Audit.Write(ctx, startEntry); err != nil {
		log.Error("audit terminal start", "err", err)
		h.o.Metrics.TerminalSessions.WithLabelValues(ReasonOpenFailed).Inc()
		h.finishRecord(ctx, log, id, endInfo{reason: ReasonOpenFailed, err: errors.New("audit failed")}, 0, 0, 0, false, start)
		_ = conn.Close(websocket.StatusInternalError, "internal error")
		return
	}

	s := &session{
		h: h, id: id, conn: conn, log: log, token: token, userID: p.UserID,
		ended: make(chan struct{}), truncated: make(chan struct{}, 1), exhausted: make(chan struct{}, 1),
	}
	s.touch()
	s.rec, err = NewRecorder(RecorderOptions{
		SessionID: id, Sealer: h.o.Sealer, Store: h.o.Store,
		Header: CastHeader{
			Width: c.Cols, Height: c.Rows, Timestamp: start.Unix(),
			Title: fmt.Sprintf("%s → %s@%s", p.Username, loginOrDefault(c.LoginUser), c.ServerName),
			Env:   map[string]string{"TERM": h.o.Config.Term},
		},
		MaxBytes: h.o.Config.MaxRecordingBytes, InputReserve: h.o.Config.recordingInputReserve(),
		ChunkBytes: h.o.Config.RecordingChunkBytes, FlushInterval: h.o.Config.RecordingFlushInterval.Duration,
		OnTruncate: func() {
			select {
			case s.truncated <- struct{}{}:
			default:
			}
		},
		OnExhausted: func() {
			select {
			case s.exhausted <- struct{}{}:
			default:
			}
		},
		Start: start, Now: h.o.Now,
	})
	if err != nil {
		log.Error("terminal recorder", "err", err)
		h.endSession(ctx, s, p, c, ip, start, endInfo{reason: ReasonOpenFailed, err: err})
		_ = conn.Close(websocket.StatusInternalError, "internal error")
		return
	}

	h.mu.Lock()
	h.active[id] = s
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.active, id)
		h.mu.Unlock()
	}()

	stream, err := h.o.Opener.Open(ctx, OpenParams{
		ServerID: c.ServerID, UserID: p.UserID, Username: p.Username, SessionID: id,
		Cols: c.Cols, Rows: c.Rows, LoginUser: c.LoginUser, Term: h.o.Config.Term,
	})
	if err != nil {
		log.Warn("terminal open failed", "err", err)
		_ = s.writeControl(ctx, controlMessage{Type: "error", Message: openErrorMessage(err)})
		_ = conn.Close(CloseOpenFailed, "open failed")
		h.endSession(ctx, s, p, c, ip, start, endInfo{reason: ReasonOpenFailed, err: err})
		return
	}
	s.stream = stream
	log.Info("terminal session started", "login_user", c.LoginUser)
	if err := s.writeControl(ctx, controlMessage{Type: "ready", SessionID: id.String()}); err != nil {
		s.finish(endInfo{reason: ReasonClientClosed})
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); s.agentToClient(ctx) }()
	go func() { defer wg.Done(); s.clientToAgent(ctx) }()
	s.watch(ctx)

	// Tear down: tell the side that did not end the session.
	e := s.end
	if e.reason != ReasonExit && e.reason != ReasonAgentClosed && e.reason != ReasonAgentError {
		sendClose(stream)
	}
	stream.Close()
	if e.reason == ReasonClientClosed {
		_ = conn.CloseNow()
	} else {
		code, msg := closeFor(e)
		if e.reason == ReasonExit {
			_ = s.writeControl(ctx, controlMessage{Type: "exit", Code: e.exitCode})
		} else {
			_ = s.writeControl(ctx, controlMessage{Type: "error", Message: msg})
		}
		_ = conn.Close(code, msg)
	}
	wg.Wait()
	h.endSession(ctx, s, p, c, ip, start, e)
}

// sendClose asks the agent to end the shell (best effort; Close follows).
func sendClose(st AgentStream) {
	done := make(chan struct{})
	go func() {
		_ = st.Send(&agentv1.StreamFrame{Frame: &agentv1.StreamFrame_Close{Close: &agentv1.StreamClose{}}})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
	}
}

func loginOrDefault(u string) string {
	if u == "" {
		return "root"
	}
	return u
}

func closeFor(e endInfo) (websocket.StatusCode, string) {
	switch e.reason {
	case ReasonExit, ReasonAgentClosed:
		return websocket.StatusNormalClosure, "session ended"
	case ReasonIdleTimeout:
		return CloseIdleTimeout, "idle timeout"
	case ReasonMaxDuration:
		return CloseMaxDuration, "maximum session duration reached"
	case ReasonRecordingFailed:
		return CloseRecordingFailed, "recording failed"
	case ReasonShutdown:
		return CloseShutdown, "panel shutting down"
	case ReasonProtocolError:
		return CloseProtocolError, "protocol error"
	case ReasonSessionEnded:
		return CloseSessionEnded, "panel session ended"
	case ReasonRecordingLimit:
		return CloseRecordingLimit, "recording size limit reached"
	}
	return CloseAgentError, "connection to the server lost"
}

func openErrorMessage(err error) string {
	switch {
	case errors.Is(err, streams.ErrNotConnected), errors.Is(err, streams.ErrAgentGone):
		return "server is not connected"
	case errors.Is(err, streams.ErrRejected):
		return "the agent rejected the terminal (local policy or login user)"
	case errors.Is(err, streams.ErrOpenTimeout):
		return "the agent did not open the terminal in time"
	case errors.Is(err, streams.ErrLimit):
		return "too many concurrent streams"
	}
	return "terminal could not be opened"
}

// agentToClient forwards agent output to the browser and records it.
func (s *session) agentToClient(ctx context.Context) {
	for {
		f, err := s.stream.Recv()
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, streams.ErrClosed) {
				s.finish(endInfo{reason: ReasonAgentClosed})
			} else {
				s.finish(endInfo{reason: ReasonAgentError, err: err})
			}
			return
		}
		switch fr := f.GetFrame().(type) {
		case *agentv1.StreamFrame_Data:
			data := fr.Data.GetData()
			if len(data) == 0 {
				continue
			}
			s.touch()
			s.outBytes.Add(int64(len(data)))
			s.rec.Output(data)
			wctx, cancel := context.WithTimeout(ctx, s.h.o.WriteTimeout)
			err := s.conn.Write(wctx, websocket.MessageBinary, data)
			cancel()
			if err != nil {
				s.finish(endInfo{reason: ReasonClientClosed})
				return
			}
		case *agentv1.StreamFrame_Close:
			code := fr.Close.GetExitCode()
			e := endInfo{reason: ReasonExit, exitCode: &code}
			if msg := fr.Close.GetError(); msg != "" {
				e = endInfo{reason: ReasonAgentError, exitCode: &code, err: errors.New(msg)}
			}
			s.finish(e)
			return
		default:
			// Other frame types are not part of the terminal protocol.
		}
	}
}

// clientToAgent forwards browser input and resize requests to the agent.
func (s *session) clientToAgent(ctx context.Context) {
	for {
		typ, msg, err := s.conn.Read(ctx)
		if err != nil {
			s.finish(endInfo{reason: ReasonClientClosed})
			return
		}
		switch typ {
		case websocket.MessageBinary:
			if !s.input(msg) {
				return
			}
		case websocket.MessageText:
			var m controlMessage
			if err := json.Unmarshal(msg, &m); err != nil {
				s.finish(endInfo{reason: ReasonProtocolError, err: errors.New("invalid control message")})
				return
			}
			switch m.Type {
			case "input":
				if !s.input([]byte(m.Data)) {
					return
				}
			case "resize":
				if !validResize(m.Cols, m.Rows) {
					s.finish(endInfo{reason: ReasonProtocolError, err: errors.New("invalid terminal size")})
					return
				}
				s.touch()
				if !s.rec.Resize(m.Cols, m.Rows) {
					s.finish(endRecordingLimit)
					return
				}
				if err := s.stream.Send(&agentv1.StreamFrame{Frame: &agentv1.StreamFrame_Resize{Resize: &agentv1.StreamResize{Cols: m.Cols, Rows: m.Rows}}}); err != nil {
					s.finish(endInfo{reason: ReasonAgentError, err: err})
					return
				}
			case "ping":
				// Application-level keepalive from the browser; counts as activity
				// only for the connection, not for the idle timeout.
			default:
				s.finish(endInfo{reason: ReasonProtocolError, err: fmt.Errorf("unknown control message %q", truncateStr(m.Type, 32))})
				return
			}
		}
	}
}

func (s *session) input(data []byte) bool {
	if len(data) == 0 {
		return true
	}
	s.touch()
	s.typed.Store(true)
	s.inBytes.Add(int64(len(data)))
	if !s.rec.Input(data) {
		// Not recorded: not forwarded either (SECURITY.md 4.3).
		s.finish(endRecordingLimit)
		return false
	}
	if err := s.stream.Send(&agentv1.StreamFrame{Frame: &agentv1.StreamFrame_Data{Data: &agentv1.StreamData{Data: data}}}); err != nil {
		s.finish(endInfo{reason: ReasonAgentError, err: err})
		return false
	}
	return true
}

// watch enforces idle and duration limits, keeps the WebSocket alive and
// reacts to recording failures until the session ends.
func (s *session) watch(ctx context.Context) {
	cfg := s.h.o.Config
	maxDur := time.NewTimer(cfg.MaxDuration.Duration)
	defer maxDur.Stop()
	var idleTick <-chan time.Time
	if cfg.IdleTimeout.Duration > 0 {
		t := time.NewTicker(max(cfg.IdleTimeout.Duration/10, 10*time.Millisecond))
		defer t.Stop()
		idleTick = t.C
	}
	var pingTick <-chan time.Time
	if cfg.PingInterval.Duration > 0 {
		t := time.NewTicker(cfg.PingInterval.Duration)
		defer t.Stop()
		pingTick = t.C
	}
	recheck := time.NewTicker(s.h.o.RecheckInterval)
	defer recheck.Stop()
	pinging := atomic.Bool{}
	checking := atomic.Bool{}
	for {
		select {
		case <-s.ended:
			return
		case <-s.h.shutdown:
			s.finish(endInfo{reason: ReasonShutdown})
		case <-maxDur.C:
			s.finish(endInfo{reason: ReasonMaxDuration})
		case <-idleTick:
			if s.h.o.Now().Sub(time.Unix(0, s.lastActivity.Load())) >= cfg.IdleTimeout.Duration {
				s.finish(endInfo{reason: ReasonIdleTimeout})
			}
		case <-pingTick:
			if pinging.CompareAndSwap(false, true) {
				go func() {
					defer pinging.Store(false)
					pctx, cancel := context.WithTimeout(ctx, cfg.PingInterval.Duration)
					defer cancel()
					if err := s.conn.Ping(pctx); err != nil {
						s.finish(endInfo{reason: ReasonClientClosed})
					}
				}()
			}
		case <-recheck.C:
			if checking.CompareAndSwap(false, true) {
				go func() {
					defer checking.Store(false)
					s.recheckSession(ctx)
				}()
			}
		case <-s.rec.Failed():
			s.log.Error("terminal recording failed, ending session", "err", s.rec.Err())
			s.finish(endInfo{reason: ReasonRecordingFailed, err: s.rec.Err()})
		case <-s.truncated:
			if cfg.OnRecordingLimit == RecordingLimitEndSession {
				s.log.Warn("terminal recording size limit reached, ending session")
				s.finish(endRecordingLimit)
				continue
			}
			s.log.Info("terminal recording size limit reached, recording input only")
			_ = s.writeControl(ctx, controlMessage{Type: "notice", Message: "recording truncated"})
		case <-s.exhausted:
			s.log.Warn("terminal recording input reserve exhausted, ending session")
			s.finish(endRecordingLimit)
		}
	}
}

// endRecordingLimit ends a session whose input can no longer be recorded.
var endRecordingLimit = endInfo{reason: ReasonRecordingLimit, err: errors.New("recording size limit reached")}

// recheckSession validates the panel session behind the terminal again, like
// the re-check of long-lived API streams (auth.stream_recheck_interval), and
// ends the terminal when the session is gone or no longer allowed. Input
// typed since the last check counts as session activity; output alone does
// not keep the panel session alive.
func (s *session) recheckSession(ctx context.Context) {
	cctx, cancel := context.WithTimeout(ctx, s.h.o.RecheckInterval)
	defer cancel()
	check := s.h.o.Auth.Revalidate
	if s.typed.Swap(false) {
		check = s.h.o.Auth.Authenticate
	}
	p, err := check(cctx, s.token)
	var reason error
	switch {
	case err != nil:
		// Fails closed like the API stream re-check.
		reason = errors.New("panel session no longer valid")
	case p.UserID != s.userID:
		reason = errors.New("panel session belongs to another user")
	case !p.MFA:
		reason = errors.New("second factor no longer satisfied")
	case p.Role < s.h.minRole:
		reason = errors.New("role no longer allowed to use the terminal")
	default:
		return
	}
	s.log.Info("terminal session ended by session re-check", "why", reason)
	s.finish(endInfo{reason: ReasonSessionEnded, err: reason})
}

// endSession finalizes recording, session record and end audit entry.
func (h *WSHandler) endSession(ctx context.Context, s *session, p auth.Principal, c TicketClaims, ip string, start time.Time, e endInfo) {
	var recBytes int64
	var truncated bool
	if s.rec != nil {
		s.rec.Marker("session ended: " + e.reason)
		if err := s.rec.Close(); err != nil && e.err == nil {
			e.err = fmt.Errorf("recording: %w", err)
		}
		recBytes, truncated = s.rec.Stats()
	}
	in, out := s.inBytes.Load(), s.outBytes.Load()
	now := h.finishRecord(ctx, s.log, s.id, e, in, out, recBytes, truncated, start)
	h.o.Metrics.TerminalSessions.WithLabelValues(e.reason).Inc()

	entry := audit.Entry{
		Time: now, ActorUserID: uuid.NullUUID{UUID: p.UserID, Valid: true}, Actor: p.Username, IP: ip,
		Action: "terminal.session.end", TargetKind: "server", TargetID: c.ServerID.String(),
		Details: map[string]any{
			"session_id": s.id.String(), "server_name": c.ServerName, "login_user": c.LoginUser,
			"reason": e.reason, "duration_seconds": int64(now.Sub(start).Seconds()),
			"input_bytes": in, "output_bytes": out, "recording_bytes": recBytes, "recording_truncated": truncated,
		},
		Result: audit.ResultOK,
	}
	if e.exitCode != nil {
		entry.Details["exit_code"] = *e.exitCode
	}
	if e.err != nil {
		entry.Result, entry.Error = audit.ResultError, truncateStr(e.err.Error(), 512)
	}
	h.writeAudit(ctx, entry)
	s.log.Info("terminal session ended", "reason", e.reason, "duration", now.Sub(start), "input_bytes", in, "output_bytes", out)
}

func (h *WSHandler) finishRecord(ctx context.Context, log *slog.Logger, id uuid.UUID, e endInfo, in, out, recBytes int64, truncated bool, start time.Time) time.Time {
	now := h.o.Now()
	fctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := h.o.Store.FinishSession(fctx, SessionEnd{
		ID: id, EndedAt: now, ExitCode: e.exitCode, EndReason: e.reason,
		InputBytes: in, OutputBytes: out, RecordingBytes: recBytes, RecordingTruncated: truncated,
	}); err != nil {
		log.Error("finish terminal session", "err", err)
	}
	return now
}

func truncateStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
