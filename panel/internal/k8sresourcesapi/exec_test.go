package k8sresourcesapi

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/coder/websocket"
	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	utilexec "k8s.io/client-go/util/exec"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/crypto"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/informers"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/terminal"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/web"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

func pod(ns, name string, containers []string, ann map[string]string, phase corev1.PodPhase) runtime.Object {
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, Annotations: ann}, Status: corev1.PodStatus{Phase: phase}}
	for _, c := range containers {
		p.Spec.Containers = append(p.Spec.Containers, corev1.Container{Name: c})
	}
	return p
}

func TestExecTargets(t *testing.T) {
	ts := NewExecTargets(time.Minute, 2)
	now := time.Now()
	ts.now = func() time.Time { return now }
	alice, bob := uuid.New(), uuid.New()
	id1, err := ts.Add(ExecTarget{UserID: alice, Pod: "a"})
	if err != nil {
		t.Fatal(err)
	}
	id2, _ := ts.Add(ExecTarget{UserID: alice, Pod: "b"})
	if _, err := ts.Add(ExecTarget{UserID: alice}); !errors.Is(err, ErrTooManyExecTargets) {
		t.Fatalf("limit: %v", err)
	}
	steps := []struct {
		name string
		id   uuid.UUID
		user uuid.UUID
		adv  time.Duration
		ok   bool
	}{
		{"foreign user", id1, bob, 0, false},
		{"owner", id1, alice, 0, true},
		{"one time", id1, alice, 0, false},
		{"expired", id2, alice, 2 * time.Minute, false},
	}
	for _, st := range steps {
		now = now.Add(st.adv)
		x, ok := ts.Take(st.id, st.user)
		if ok != st.ok || (ok && x.Pod != "a") {
			t.Fatalf("%s: ok = %v, %+v", st.name, ok, x)
		}
	}
	if _, err := ts.Add(ExecTarget{UserID: bob}); err != nil || ts.Pending() != 1 {
		t.Fatalf("expired targets not pruned: %v %d", err, ts.Pending())
	}
}

func TestCreateExecTicket(t *testing.T) {
	tests := []struct {
		name          string
		p             func(now time.Time) auth.Principal
		cfg           func(*Config)
		req           *apiv1.CreateK8SExecTicketRequest
		deny          bool
		cluster       string // "ro", "off"
		want          connect.Code
		wantContainer string
	}{
		{"operator single container", func(n time.Time) auth.Principal { return operatorP(true, n) }, nil,
			&apiv1.CreateK8SExecTicketRequest{Namespace: "team", Pod: "one", Cols: 80, Rows: 24}, false, "", 0, "app"},
		{"default container annotation", func(n time.Time) auth.Principal { return operatorP(true, n) }, nil,
			&apiv1.CreateK8SExecTicketRequest{Namespace: "team", Pod: "two", Command: []string{"bash", "-l"}}, false, "", 0, "main"},
		{"explicit container", func(n time.Time) auth.Principal { return operatorP(true, n) }, nil,
			&apiv1.CreateK8SExecTicketRequest{Namespace: "team", Pod: "three", Container: "b"}, false, "", 0, "b"},
		{"several containers", func(n time.Time) auth.Principal { return operatorP(true, n) }, nil,
			&apiv1.CreateK8SExecTicketRequest{Namespace: "team", Pod: "three"}, false, "", connect.CodeInvalidArgument, ""},
		{"unknown container", func(n time.Time) auth.Principal { return operatorP(true, n) }, nil,
			&apiv1.CreateK8SExecTicketRequest{Namespace: "team", Pod: "three", Container: "zzz"}, false, "", connect.CodeNotFound, ""},
		{"pod finished", func(n time.Time) auth.Principal { return operatorP(true, n) }, nil,
			&apiv1.CreateK8SExecTicketRequest{Namespace: "team", Pod: "done"}, false, "", connect.CodeFailedPrecondition, ""},
		{"readonly", func(time.Time) auth.Principal { return readonlyP() }, nil,
			&apiv1.CreateK8SExecTicketRequest{Namespace: "team", Pod: "one"}, false, "", connect.CodePermissionDenied, ""},
		{"operator below admin min role", func(n time.Time) auth.Principal { return operatorP(true, n) }, func(c *Config) { c.Exec.MinRole = "admin" },
			&apiv1.CreateK8SExecTicketRequest{Namespace: "team", Pod: "one"}, false, "", connect.CodePermissionDenied, ""},
		{"admin with admin min role", adminP, func(c *Config) { c.Exec.MinRole = "admin" },
			&apiv1.CreateK8SExecTicketRequest{Namespace: "team", Pod: "one"}, false, "", 0, "app"},
		{"stale MFA", func(n time.Time) auth.Principal { return operatorP(false, n) }, nil,
			&apiv1.CreateK8SExecTicketRequest{Namespace: "team", Pod: "one"}, false, "", connect.CodePermissionDenied, ""},
		{"disabled", adminP, func(c *Config) { c.Exec.Enabled = false },
			&apiv1.CreateK8SExecTicketRequest{Namespace: "team", Pod: "one"}, false, "", connect.CodeFailedPrecondition, ""},
		{"rbac denies exec", func(n time.Time) auth.Principal { return operatorP(true, n) }, nil,
			&apiv1.CreateK8SExecTicketRequest{Namespace: "team", Pod: "one"}, true, "", connect.CodePermissionDenied, ""},
		{"control characters in command", func(n time.Time) auth.Principal { return operatorP(true, n) }, nil,
			&apiv1.CreateK8SExecTicketRequest{Namespace: "team", Pod: "one", Command: []string{"sh", "-c", "a\nb"}}, false, "", connect.CodeInvalidArgument, ""},
		{"bad size", func(n time.Time) auth.Principal { return operatorP(true, n) }, nil,
			&apiv1.CreateK8SExecTicketRequest{Namespace: "team", Pod: "one", Cols: 5000, Rows: 1}, false, "", connect.CodeInvalidArgument, ""},
		{"readonly cluster", func(n time.Time) auth.Principal { return operatorP(true, n) }, nil,
			&apiv1.CreateK8SExecTicketRequest{Namespace: "team", Pod: "one"}, false, "ro", connect.CodeFailedPrecondition, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, envOpts{cfg: tc.cfg, kubeObjs: []runtime.Object{
				pod("team", "one", []string{"app"}, nil, corev1.PodRunning),
				pod("team", "two", []string{"sidecar", "main"}, map[string]string{defaultContainerAnnotation: "main"}, corev1.PodRunning),
				pod("team", "three", []string{"a", "b"}, nil, corev1.PodRunning),
				pod("team", "done", []string{"app"}, nil, corev1.PodSucceeded),
			}})
			e.access.deny = func(informers.AccessRequest) bool { return tc.deny }
			tc.req.ClusterId = e.cluster.String()
			if tc.cluster == "ro" {
				tc.req.ClusterId = e.roCluster.String()
			}
			p := tc.p(e.now)
			resp, err := e.svc.CreateExecTicket(ctxAs(p), connect.NewRequest(tc.req))
			if code(err) != tc.want {
				t.Fatalf("code = %v (%v), want %v", code(err), err, tc.want)
			}
			en := e.audit.last(t)
			if en.Action != ActionExec || en.Details["subresource"] != "exec" || en.Details["name"] != tc.req.Pod {
				t.Fatalf("audit = %+v", en)
			}
			if err != nil {
				if en.Result != audit.ResultDenied || e.targets.Pending() != 0 {
					t.Fatalf("audit result %s, pending %d", en.Result, e.targets.Pending())
				}
				return
			}
			if en.Result != audit.ResultOK || en.Details["container"] != tc.wantContainer || resp.Msg.WebsocketPath != "/ws/k8s-exec" {
				t.Fatalf("audit %+v resp %+v", en, resp.Msg)
			}
			e.access.mu.Lock()
			last := e.access.calls[len(e.access.calls)-1]
			e.access.mu.Unlock()
			if last.Verb != "create" || last.Subresource != "exec" || last.Name != tc.req.Pod || last.User.Name != p.Username {
				t.Fatalf("access check = %+v", last)
			}
			claims, err := e.tickets.Redeem(resp.Msg.Ticket, terminal.RedeemCheck{SessionToken: "session-token", UserID: p.UserID})
			if err != nil {
				t.Fatal(err)
			}
			if claims.LoginUser != tc.wantContainer || claims.ServerName != "k8s:prod/team/"+tc.req.Pod {
				t.Fatalf("claims = %+v", claims)
			}
			tgt, ok := e.targets.Take(claims.ServerID, p.UserID)
			wantCmd := tc.req.Command
			if len(wantCmd) == 0 {
				wantCmd = []string{"/bin/sh"}
			}
			if !ok || tgt.Container != tc.wantContainer || strings.Join(tgt.Command, " ") != strings.Join(wantCmd, " ") || tgt.User.Name != p.Username {
				t.Fatalf("target = %+v %v", tgt, ok)
			}
		})
	}
}

func TestCreateExecTicketAuditFailureRevokes(t *testing.T) {
	e := newEnv(t, envOpts{kubeObjs: []runtime.Object{pod("team", "one", []string{"app"}, nil, corev1.PodRunning)}})
	e.audit.err = errors.New("db down")
	_, err := e.svc.CreateExecTicket(ctxAs(operatorP(true, e.now)), connect.NewRequest(&apiv1.CreateK8SExecTicketRequest{
		ClusterId: e.cluster.String(), Namespace: "team", Pod: "one"}))
	if code(err) != connect.CodeInternal || e.targets.Pending() != 0 {
		t.Fatalf("err = %v, pending = %d", err, e.targets.Pending())
	}
}

// echoExecutor echoes stdin to stdout until "exit\r", then exits with 3.
type echoExecutor struct {
	mu     sync.Mutex
	sizes  []remotecommand.TerminalSize
	target ExecTarget
	cfg    *rest.Config
}

func (x *echoExecutor) Stream(remotecommand.StreamOptions) error {
	return errors.New("use StreamWithContext")
}

func (x *echoExecutor) StreamWithContext(ctx context.Context, o remotecommand.StreamOptions) error {
	if !o.Tty || o.Stderr != nil {
		return errors.New("expected a TTY without stderr")
	}
	go func() {
		for {
			sz := o.TerminalSizeQueue.Next()
			if sz == nil {
				return
			}
			x.mu.Lock()
			x.sizes = append(x.sizes, *sz)
			x.mu.Unlock()
		}
	}()
	buf := make([]byte, 1024)
	var line strings.Builder
	for {
		n, err := o.Stdin.Read(buf)
		if n > 0 {
			if _, werr := o.Stdout.Write(buf[:n]); werr != nil {
				return werr
			}
			line.Write(buf[:n])
			if strings.Contains(line.String(), "exit\r") {
				return utilexec.CodeExitError{Err: errors.New("exit"), Code: 3}
			}
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return nil
		}
	}
}

func TestExecOpenerStream(t *testing.T) {
	targets := NewExecTargets(time.Minute, 4)
	uc := &userClients{}
	ex := &echoExecutor{}
	o := &ExecOpener{Targets: targets, Clients: uc, NewExecutor: func(cfg *rest.Config, tg ExecTarget) (remotecommand.Executor, error) {
		ex.target, ex.cfg = tg, cfg
		return ex, nil
	}}
	user := uuid.New()
	id, _ := targets.Add(ExecTarget{ClusterID: uuid.New(), Namespace: "team", Pod: "one", Container: "app", Command: []string{"sh"},
		UserID: user, User: informers.User{Name: "otto", Roles: []string{"operator"}}})
	if _, err := o.Open(context.Background(), terminal.OpenParams{ServerID: id, UserID: uuid.New()}); !errors.Is(err, ErrExecTarget) {
		t.Fatalf("foreign user: %v", err)
	}
	// The failed attempt did not consume the target of its owner.
	st, err := o.Open(context.Background(), terminal.OpenParams{ServerID: id, UserID: user, Cols: 100, Rows: 30})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if ids := uc.identities(); len(ids) != 1 || ids[0].Name != "otto" {
		t.Fatalf("exec not impersonated: %+v", ids)
	}
	send := func(f *agentv1.StreamFrame) {
		if err := st.Send(f); err != nil {
			t.Fatal(err)
		}
	}
	send(&agentv1.StreamFrame{Frame: &agentv1.StreamFrame_Resize{Resize: &agentv1.StreamResize{Cols: 120, Rows: 40}}})
	send(&agentv1.StreamFrame{Frame: &agentv1.StreamFrame_Data{Data: &agentv1.StreamData{Data: []byte("ls\r")}}})
	var out strings.Builder
	var closeFrame *agentv1.StreamClose
	sendErr := make(chan error, 1)
	go func() {
		sendErr <- st.Send(&agentv1.StreamFrame{Frame: &agentv1.StreamFrame_Data{Data: &agentv1.StreamData{Data: []byte("exit\r")}}})
	}()
	for closeFrame == nil {
		f, err := st.Recv()
		if err != nil {
			t.Fatalf("recv: %v (out %q)", err, out.String())
		}
		switch fr := f.GetFrame().(type) {
		case *agentv1.StreamFrame_Data:
			out.Write(fr.Data.GetData())
		case *agentv1.StreamFrame_Close:
			closeFrame = fr.Close
		}
	}
	if err := <-sendErr; err != nil {
		t.Fatal(err)
	}
	if out.String() != "ls\rexit\r" || closeFrame.GetExitCode() != 3 || closeFrame.GetError() != "" {
		t.Fatalf("out %q close %+v", out.String(), closeFrame)
	}
	if _, err := st.Recv(); !errors.Is(err, io.EOF) {
		t.Fatalf("after close: %v", err)
	}
	// The initial size, then the latest resize (an unread older size is
	// replaced by a newer one).
	deadline := time.Now().Add(2 * time.Second)
	for {
		ex.mu.Lock()
		sizes := append([]remotecommand.TerminalSize(nil), ex.sizes...)
		ex.mu.Unlock()
		if len(sizes) > 0 && sizes[len(sizes)-1] == (remotecommand.TerminalSize{Width: 120, Height: 40}) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("sizes = %+v", sizes)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// --- end to end through the terminal WebSocket handler --------------------------

type memTermStore struct {
	mu       sync.Mutex
	sessions map[uuid.UUID]terminal.Session
	ends     []terminal.SessionEnd
	chunks   int
}

func (m *memTermStore) CreateSession(_ context.Context, s terminal.Session) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessions[s.ID] = s
	return nil
}

func (m *memTermStore) FinishSession(_ context.Context, e terminal.SessionEnd) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ends = append(m.ends, e)
	return nil
}

func (m *memTermStore) GetSession(_ context.Context, id uuid.UUID) (terminal.Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[id]
	if !ok {
		return s, terminal.ErrSessionNotFound
	}
	return s, nil
}

func (m *memTermStore) ListSessions(context.Context, terminal.SessionFilter) ([]terminal.Session, error) {
	return nil, nil
}

func (m *memTermStore) WriteChunk(context.Context, uuid.UUID, int32, []byte) error {
	m.mu.Lock()
	m.chunks++
	m.mu.Unlock()
	return nil
}

func (m *memTermStore) ReadChunks(context.Context, uuid.UUID, int32, int) ([]terminal.Chunk, error) {
	return nil, nil
}

type fakeSessions struct{ p auth.Principal }

func (f fakeSessions) Authenticate(_ context.Context, token string) (auth.Principal, error) {
	if token != "session-token" {
		return auth.Principal{}, errors.New("bad session")
	}
	return f.p, nil
}

func (f fakeSessions) Revalidate(ctx context.Context, token string) (auth.Principal, error) {
	return f.Authenticate(ctx, token)
}

func TestExecWebSocketEndToEnd(t *testing.T) {
	e := newEnv(t, envOpts{kubeObjs: []runtime.Object{pod("team", "one", []string{"app"}, nil, corev1.PodRunning)}})
	p := operatorP(true, e.now)
	raw := make([]byte, 32)
	_, _ = rand.Read(raw)
	kek, err := crypto.NewKEK(raw)
	if err != nil {
		t.Fatal(err)
	}
	store := &memTermStore{sessions: map[uuid.UUID]terminal.Session{}}
	tcfg := terminal.DefaultConfig()
	tcfg.MinRole = "operator"
	ex := &echoExecutor{}
	var srvURL string
	mux := http.NewServeMux()
	srv := httptest.NewServer(web.ClientIPMiddleware(nil, mux))
	defer srv.Close()
	srvURL = srv.URL
	ws, err := terminal.NewWSHandler(terminal.WSOptions{
		Config: tcfg, PublicURL: srvURL, Tickets: e.tickets, Auth: fakeSessions{p: p},
		Opener: &ExecOpener{Targets: e.targets, Clients: e.user, NewExecutor: func(*rest.Config, ExecTarget) (remotecommand.Executor, error) { return ex, nil }},
		Store:  store, Sealer: crypto.NewSealer(kek), Audit: e.audit,
	})
	if err != nil {
		t.Fatal(err)
	}
	mux.Handle(e.svc.cfg.Exec.WebSocketPath, ws)

	ctx := web.WithClientIP(ctxAs(p), "127.0.0.1")
	resp, err := e.svc.CreateExecTicket(ctx, connect.NewRequest(&apiv1.CreateK8SExecTicketRequest{
		ClusterId: e.cluster.String(), Namespace: "team", Pod: "one", Cols: 90, Rows: 20}))
	if err != nil {
		t.Fatal(err)
	}
	dctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	h := http.Header{}
	h.Set("Origin", srvURL)
	h.Set("Cookie", auth.SessionCookie+"=session-token")
	conn, _, err := websocket.Dial(dctx, "ws"+strings.TrimPrefix(srvURL, "http")+resp.Msg.WebsocketPath+"?ticket="+resp.Msg.Ticket, &websocket.DialOptions{HTTPHeader: h})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	readJSON := func() map[string]any {
		for {
			typ, b, err := conn.Read(dctx)
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			if typ == websocket.MessageText {
				var m map[string]any
				_ = json.Unmarshal(b, &m)
				return m
			}
		}
	}
	if m := readJSON(); m["type"] != "ready" {
		t.Fatalf("first message = %v", m)
	}
	if err := conn.Write(dctx, websocket.MessageBinary, []byte("echo hi\r")); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	for !strings.Contains(out.String(), "echo hi\r") {
		typ, b, err := conn.Read(dctx)
		if err != nil {
			t.Fatal(err)
		}
		if typ == websocket.MessageBinary {
			out.Write(b)
		}
	}
	if err := conn.Write(dctx, websocket.MessageBinary, []byte("exit\r")); err != nil {
		t.Fatal(err)
	}
	var exit map[string]any
	for exit == nil {
		typ, b, err := conn.Read(dctx)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if typ == websocket.MessageText {
			var m map[string]any
			_ = json.Unmarshal(b, &m)
			if m["type"] == "exit" {
				exit = m
			}
		}
	}
	if exit["code"] != float64(3) {
		t.Fatalf("exit = %v", exit)
	}
	// Read on so that the client answers the server's close frame.
	for {
		if _, _, err := conn.Read(dctx); err != nil {
			if websocket.CloseStatus(err) != websocket.StatusNormalClosure {
				t.Fatalf("close: %v", err)
			}
			break
		}
	}
	// The session was recorded and audited as a terminal session.
	deadline := time.Now().Add(5 * time.Second)
	for {
		store.mu.Lock()
		done := len(store.ends) == 1 && store.chunks > 0
		var sess terminal.Session
		for _, s := range store.sessions {
			sess = s
		}
		store.mu.Unlock()
		if done {
			if sess.ServerName != "k8s:prod/team/one" || sess.LoginUser != "app" || sess.Username != "otto" {
				t.Fatalf("session = %+v", sess)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("session not finished/recorded: ends %d chunks %d audit %d", len(store.ends), store.chunks, len(e.audit.all()))
		}
		time.Sleep(10 * time.Millisecond)
	}
	var actions []string
	for _, en := range e.audit.all() {
		actions = append(actions, en.Action+":"+en.Result)
	}
	got := strings.Join(actions, ",")
	if !strings.HasPrefix(got, "k8s.pod.exec:ok,terminal.session.start:ok") || !strings.Contains(got, "terminal.session.end") {
		t.Fatalf("audit = %s", got)
	}
}
