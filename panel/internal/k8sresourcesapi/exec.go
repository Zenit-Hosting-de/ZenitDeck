package k8sresourcesapi

// Exec into pods reuses the web terminal (panel/internal/terminal): a second
// terminal.WSHandler instance, mounted at Config.Exec.WebSocketPath with its
// own TicketStore and ExecOpener as session source, provides the WebSocket
// protocol, Origin/cookie/ticket checks, idle and duration limits, session
// re-checks, the asciicast recording (terminal_sessions /
// terminal_recording_chunks) and the start/end audit records.
//
//   - CreateExecTicket checks role, fresh second factor, the cluster and the
//     user's Kubernetes permission (SelfSubjectAccessReview create
//     pods/exec, impersonated), resolves the container, registers an
//     ExecTarget and issues a ticket whose ServerID is the target id and
//     ServerName "k8s:<cluster>/<namespace>/<pod>" (stored as the session's
//     server name; the container is stored as login user).
//   - ExecOpener.Open (terminal.Opener) takes the target (one time, bound to
//     the user) and runs the exec impersonated as the user through the
//     tunnel (SPDY over tunnel.Transport.UpgradeTransport). The exec stream
//     is adapted to terminal.AgentStream (Data/Resize/Close frames).

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	spdy "k8s.io/apimachinery/pkg/util/httpstream/spdy" //nolint:staticcheck // SA1019: client-go remotecommand still needs the apimachinery Upgrader
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	utilexec "k8s.io/client-go/util/exec"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/informers"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/tunnel"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/terminal"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/web"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

var podsGVR = schema.GroupVersionResource{Version: "v1", Resource: "pods"}

// defaultContainerAnnotation names the default container of a pod (kubectl).
const defaultContainerAnnotation = "kubectl.kubernetes.io/default-container"

// ErrTooManyExecTargets is returned when too many exec tickets are pending.
var ErrTooManyExecTargets = errors.New("too many pending exec sessions")

// ExecTarget is an authorized exec waiting for its WebSocket.
type ExecTarget struct {
	ClusterID   uuid.UUID
	ClusterName string
	Namespace   string
	Pod         string
	Container   string
	Command     []string
	UserID      uuid.UUID
	User        informers.User
	expires     time.Time
}

// ExecTargets holds issued exec targets until their WebSocket opens.
type ExecTargets struct {
	ttl time.Duration
	max int
	now func() time.Time

	mu sync.Mutex
	m  map[uuid.UUID]ExecTarget
}

// NewExecTargets returns a store (ttl: Config.Exec.TargetTTL, max:
// Config.Exec.MaxPendingTargets).
func NewExecTargets(ttl time.Duration, maxPending int) *ExecTargets {
	return &ExecTargets{ttl: ttl, max: maxPending, now: time.Now, m: map[uuid.UUID]ExecTarget{}}
}

// Add stores a target and returns its id.
func (t *ExecTargets) Add(x ExecTarget) (uuid.UUID, error) {
	id, err := uuid.NewV7()
	if err != nil {
		return uuid.Nil, err
	}
	now := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()
	for k, v := range t.m {
		if !now.Before(v.expires) {
			delete(t.m, k)
		}
	}
	if len(t.m) >= t.max {
		return uuid.Nil, ErrTooManyExecTargets
	}
	x.expires = now.Add(t.ttl)
	t.m[id] = x
	return id, nil
}

// Take removes and returns the target if it exists, is not expired and
// belongs to userID.
func (t *ExecTargets) Take(id, userID uuid.UUID) (ExecTarget, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	x, ok := t.m[id]
	if !ok || x.UserID != userID {
		return ExecTarget{}, false
	}
	delete(t.m, id)
	if !t.now().Before(x.expires) {
		return ExecTarget{}, false
	}
	return x, true
}

// Remove drops a target (ticket not issued).
func (t *ExecTargets) Remove(id uuid.UUID) {
	t.mu.Lock()
	delete(t.m, id)
	t.mu.Unlock()
}

// Pending returns the number of stored targets.
func (t *ExecTargets) Pending() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.m)
}

// --- CreateExecTicket ----------------------------------------------------------

// CreateExecTicket implements K8sResourceServiceHandler.
func (s *Service) CreateExecTicket(ctx context.Context, req *connect.Request[apiv1.CreateK8SExecTicketRequest]) (*connect.Response[apiv1.CreateK8SExecTicketResponse], error) {
	m := req.Msg
	p := principal(ctx)
	clusterID, _ := parseCluster(m.GetClusterId())
	e := s.entry(ctx, ActionExec, "create", target{cluster: clusterID, gvr: podsGVR, namespace: m.GetNamespace(), name: m.GetPod()}, false)
	e.Details["subresource"] = "exec"
	e.Details["container"] = m.GetContainer()
	e.Details["command"] = strings.Join(m.GetCommand(), " ")

	switch {
	case !s.cfg.Exec.Enabled:
		return nil, s.fail(ctx, e, connect.NewError(connect.CodeFailedPrecondition, errors.New("exec into pods is disabled")))
	case p.Role < s.execMinRole:
		return nil, s.fail(ctx, e, connect.NewError(connect.CodePermissionDenied, errors.New("insufficient role")))
	case s.cfg.Exec.FreshMFA && !p.FreshMFA(s.now(), s.d.FreshMFAWindow):
		return nil, s.fail(ctx, e, auth.FreshMFAError())
	}
	if err := informers.ValidateNamespace(m.GetNamespace(), false); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	if err := informers.ValidateName(m.GetPod()); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	if c := m.GetContainer(); c != "" {
		if err := informers.ValidateLabel(c); err != nil {
			return nil, s.fail(ctx, e, invalid(err))
		}
	}
	cmd := m.GetCommand()
	if len(cmd) == 0 {
		cmd = s.cfg.Exec.DefaultCommand
		e.Details["command"] = strings.Join(cmd, " ")
	}
	if err := validateCommand(cmd, s.cfg.Exec.MaxCommandArgs, s.cfg.Exec.MaxArgBytes); err != nil {
		return nil, s.fail(ctx, e, invalid(err))
	}
	cols, rows, err := terminal.NormalizeSize(m.GetCols(), m.GetRows())
	if err != nil {
		return nil, s.fail(ctx, e, invalid(err))
	}
	id, info, err := s.cluster(ctx, m.GetClusterId())
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	if err := s.writable(info); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	e.Details["cluster_name"] = info.Name
	u := kubeUser(p)
	areq := informers.AccessRequest{ClusterID: id, User: u, GVR: podsGVR, Subresource: "exec", Namespace: m.GetNamespace(), Name: m.GetPod()}
	if err := s.d.Access.CheckAll(ctx, areq, "create"); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	container, err := s.execContainer(ctx, id, u, m.GetNamespace(), m.GetPod(), m.GetContainer())
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	e.Details["container"] = container
	token := s.d.SessionToken(ctx)
	if token == "" {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("unauthenticated"))
	}
	tid, err := s.d.ExecTargets.Add(ExecTarget{ClusterID: id, ClusterName: info.Name, Namespace: m.GetNamespace(), Pod: m.GetPod(),
		Container: container, Command: append([]string(nil), cmd...), UserID: p.UserID, User: u})
	if err != nil {
		return nil, s.fail(ctx, e, connect.NewError(connect.CodeResourceExhausted, err))
	}
	ticket, exp, err := s.d.ExecTickets.Issue(terminal.TicketClaims{
		UserID: p.UserID, Username: p.Username, ServerID: tid,
		ServerName: ExecServerName(info.Name, m.GetNamespace(), m.GetPod()),
		Cols:       cols, Rows: rows, LoginUser: container,
		SessionHash: terminal.HashSession(token), ClientIP: web.ClientIP(ctx),
	})
	if err != nil {
		s.d.ExecTargets.Remove(tid)
		code := connect.CodeInternal
		if errors.Is(err, terminal.ErrTooManyTickets) {
			code = connect.CodeResourceExhausted
		}
		return nil, s.fail(ctx, e, connect.NewError(code, err))
	}
	e.Details["exec_target_id"] = tid.String()
	e.Details["expires_at"] = exp.UTC().Format(time.RFC3339)
	e.Result = audit.ResultOK
	if err := s.writeAudit(ctx, e); err != nil {
		s.d.ExecTickets.Revoke(ticket) // no exec without audit record
		s.d.ExecTargets.Remove(tid)
		return nil, connect.NewError(connect.CodeInternal, errors.New("audit failed"))
	}
	return connect.NewResponse(&apiv1.CreateK8SExecTicketResponse{Ticket: ticket, ExpiresAt: timestamppb.New(exp), WebsocketPath: s.cfg.Exec.WebSocketPath}), nil
}

// ExecServerName is the server name stored with exec terminal sessions.
func ExecServerName(cluster, namespace, pod string) string {
	return "k8s:" + cluster + "/" + namespace + "/" + pod
}

// execContainer reads the pod (impersonated) and returns the container to
// exec into: the requested one (must exist), the default-container
// annotation or the only container.
func (s *Service) execContainer(ctx context.Context, cluster uuid.UUID, u informers.User, ns, pod, want string) (string, error) {
	cs, err := s.d.Clients.UserKube(cluster, u)
	if err != nil {
		return "", err
	}
	ctx, cancel := s.timeout(ctx)
	defer cancel()
	po, err := cs.CoreV1().Pods(ns).Get(ctx, pod, metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	if po.Status.Phase == corev1.PodSucceeded || po.Status.Phase == corev1.PodFailed {
		return "", connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("pod is %s", strings.ToLower(string(po.Status.Phase))))
	}
	names := make([]string, 0, len(po.Spec.Containers))
	for _, c := range po.Spec.Containers {
		names = append(names, c.Name)
	}
	switch {
	case want != "":
		for _, n := range names {
			if n == want {
				return want, nil
			}
		}
		return "", connect.NewError(connect.CodeNotFound, fmt.Errorf("pod has no container %q (containers: %s)", want, strings.Join(names, ", ")))
	case po.Annotations[defaultContainerAnnotation] != "":
		d := po.Annotations[defaultContainerAnnotation]
		for _, n := range names {
			if n == d {
				return d, nil
			}
		}
	}
	if len(names) == 1 {
		return names[0], nil
	}
	return "", invalidf("the pod has several containers, choose one of: %s", strings.Join(names, ", "))
}

// --- session source ----------------------------------------------------------

// ExecutorFunc builds the exec stream of a target with the user's rest.Config.
type ExecutorFunc func(cfg *rest.Config, t ExecTarget) (remotecommand.Executor, error)

// SPDYExecutor runs the exec through the tunnel (SPDY upgrade over
// tunnel.Transport.UpgradeTransport, impersonated as cfg's identity).
func SPDYExecutor(cfg *rest.Config, t ExecTarget) (remotecommand.Executor, error) {
	tr, ok := tunnel.TransportFor(cfg)
	if !ok {
		return nil, errors.New("exec: configuration does not use the tunnel")
	}
	rt, err := spdy.NewRoundTripperWithConfig(spdy.RoundTripperConfig{UpgradeTransport: tr.UpgradeTransport()})
	if err != nil {
		return nil, err
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	u := cs.CoreV1().RESTClient().Post().Resource("pods").Namespace(t.Namespace).Name(t.Pod).SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{Container: t.Container, Command: t.Command, Stdin: true, Stdout: true, TTY: true},
			scheme.ParameterCodec).URL()
	return remotecommand.NewSPDYExecutorForTransports(rt, rt, http.MethodPost, u)
}

// ExecOpener is the terminal.Opener of the exec WebSocket handler.
type ExecOpener struct {
	Targets *ExecTargets
	Clients informers.UserClients
	// NewExecutor defaults to SPDYExecutor.
	NewExecutor ExecutorFunc
	Log         *slog.Logger
}

var _ terminal.Opener = (*ExecOpener)(nil)

// ErrExecTarget is returned for unknown, expired or foreign exec targets.
var ErrExecTarget = errors.New("exec session expired or unknown; request a new ticket")

// Open implements terminal.Opener.
func (o *ExecOpener) Open(_ context.Context, p terminal.OpenParams) (terminal.AgentStream, error) {
	t, ok := o.Targets.Take(p.ServerID, p.UserID)
	if !ok {
		return nil, ErrExecTarget
	}
	cfg, err := o.Clients.UserREST(t.ClusterID, t.User)
	if err != nil {
		return nil, err
	}
	nf := o.NewExecutor
	if nf == nil {
		nf = SPDYExecutor
	}
	ex, err := nf(cfg, t)
	if err != nil {
		return nil, err
	}
	log := o.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	st := newExecStream(p.Cols, p.Rows)
	go st.run(ex, log.With("cluster_id", t.ClusterID, "namespace", t.Namespace, "pod", t.Pod, "container", t.Container, "user", t.User.Name))
	return st, nil
}

// execStream adapts a remotecommand exec to terminal.AgentStream.
type execStream struct {
	ctx    context.Context
	cancel context.CancelFunc
	stdinR *io.PipeReader
	stdinW *io.PipeWriter
	out    chan *agentv1.StreamFrame
	sizes  chan remotecommand.TerminalSize

	mu        sync.Mutex
	finished  bool
	closeOnce sync.Once
}

func newExecStream(cols, rows uint32) *execStream {
	ctx, cancel := context.WithCancel(context.Background())
	r, w := io.Pipe()
	st := &execStream{ctx: ctx, cancel: cancel, stdinR: r, stdinW: w,
		out: make(chan *agentv1.StreamFrame, 64), sizes: make(chan remotecommand.TerminalSize, 1)}
	st.sizes <- remotecommand.TerminalSize{Width: uint16(min(cols, 65535)), Height: uint16(min(rows, 65535))}
	return st
}

func (st *execStream) run(ex remotecommand.Executor, log *slog.Logger) {
	err := ex.StreamWithContext(st.ctx, remotecommand.StreamOptions{
		Stdin: st.stdinR, Stdout: stdoutWriter{st}, Tty: true, TerminalSizeQueue: st,
	})
	cl := &agentv1.StreamClose{}
	var exitErr utilexec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &exitErr):
		cl.ExitCode = int32(exitErr.ExitStatus())
	case st.ctx.Err() != nil:
		// Closed by the panel side.
	default:
		log.Warn("pod exec failed", "err", err)
		cl.ExitCode = -1
		cl.Error = clipMsg(err.Error())
	}
	_ = st.stdinR.Close()
	select {
	case st.out <- &agentv1.StreamFrame{Frame: &agentv1.StreamFrame_Close{Close: cl}}:
	case <-st.ctx.Done():
	}
}

// stdoutWriter turns exec output into Data frames.
type stdoutWriter struct{ st *execStream }

func (w stdoutWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	data := append([]byte(nil), p...)
	select {
	case w.st.out <- &agentv1.StreamFrame{Frame: &agentv1.StreamFrame_Data{Data: &agentv1.StreamData{Data: data}}}:
		return len(p), nil
	case <-w.st.ctx.Done():
		return 0, io.ErrClosedPipe
	}
}

// Next implements remotecommand.TerminalSizeQueue.
func (st *execStream) Next() *remotecommand.TerminalSize {
	select {
	case sz := <-st.sizes:
		return &sz
	case <-st.ctx.Done():
		return nil
	}
}

// Send implements terminal.AgentStream (browser -> pod).
func (st *execStream) Send(f *agentv1.StreamFrame) error {
	switch fr := f.GetFrame().(type) {
	case *agentv1.StreamFrame_Data:
		if _, err := st.stdinW.Write(fr.Data.GetData()); err != nil {
			return err
		}
	case *agentv1.StreamFrame_Resize:
		sz := remotecommand.TerminalSize{Width: uint16(min(fr.Resize.GetCols(), 65535)), Height: uint16(min(fr.Resize.GetRows(), 65535))}
		// Keep only the latest size.
		select {
		case <-st.sizes:
		default:
		}
		select {
		case st.sizes <- sz:
		default:
		}
	case *agentv1.StreamFrame_Close:
		_ = st.stdinW.Close() // EOF ends the shell
	}
	return nil
}

// Recv implements terminal.AgentStream (pod -> browser). After the Close
// frame it returns io.EOF.
func (st *execStream) Recv() (*agentv1.StreamFrame, error) {
	st.mu.Lock()
	done := st.finished
	st.mu.Unlock()
	if done {
		return nil, io.EOF
	}
	select {
	case f := <-st.out:
		if f.GetClose() != nil {
			st.mu.Lock()
			st.finished = true
			st.mu.Unlock()
		}
		return f, nil
	case <-st.ctx.Done():
		return nil, io.EOF
	}
}

// Close implements terminal.AgentStream: ends the exec.
func (st *execStream) Close() {
	st.closeOnce.Do(func() {
		st.cancel()
		_ = st.stdinW.CloseWithError(io.EOF)
	})
}
