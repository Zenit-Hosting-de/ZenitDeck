package tunnel

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/pki"

	clusteragentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/clusteragent/v1"
)

type fakeTunnelStream struct {
	grpc.ServerStream
	ctx context.Context

	in          chan *clusteragentv1.TunnelFrame
	sendEntered chan struct{}
	sendOnce    sync.Once
	sendRelease chan struct{}
	recvEntered chan struct{}
	recvOnce    sync.Once
	recvRelease chan struct{}
	helloSent   atomic.Bool

	inSend     atomic.Int32
	inRecv     atomic.Int32
	sendOvlp   atomic.Bool
	recvOvlp   atomic.Bool
	mu         sync.Mutex
	sentFrames []*clusteragentv1.TunnelFrame
	sendErr    error
	recvErr    error
}

func newFakeTunnelStream(ctx context.Context, streamID string) *fakeTunnelStream {
	in := make(chan *clusteragentv1.TunnelFrame, 4)
	in <- &clusteragentv1.TunnelFrame{
		StreamId: streamID,
		Frame:    &clusteragentv1.TunnelFrame_Hello{Hello: &clusteragentv1.TunnelHello{StreamId: streamID}},
	}
	return &fakeTunnelStream{
		ctx:         ctx,
		in:          in,
		sendEntered: make(chan struct{}),
		sendRelease: make(chan struct{}),
		recvEntered: make(chan struct{}),
		recvRelease: make(chan struct{}),
	}
}

func (f *fakeTunnelStream) Context() context.Context { return f.ctx }

func (f *fakeTunnelStream) Send(frame *clusteragentv1.TunnelFrame) error {
	if f.inSend.Add(1) > 1 {
		f.sendOvlp.Store(true)
	}
	defer f.inSend.Add(-1)
	f.sendOnce.Do(func() { close(f.sendEntered) })
	<-f.sendRelease
	f.mu.Lock()
	f.sentFrames = append(f.sentFrames, frame)
	err := f.sendErr
	f.mu.Unlock()
	return err
}

func (f *fakeTunnelStream) Recv() (*clusteragentv1.TunnelFrame, error) {
	if f.inRecv.Add(1) > 1 {
		f.recvOvlp.Store(true)
	}
	defer f.inRecv.Add(-1)
	if !f.helloSent.Swap(true) {
		return <-f.in, nil
	}
	f.recvOnce.Do(func() { close(f.recvEntered) })
	select {
	case <-f.recvRelease:
		f.mu.Lock()
		err := f.recvErr
		f.mu.Unlock()
		if err != nil {
			return nil, err
		}
		return nil, io.EOF
	case <-f.ctx.Done():
		return nil, f.ctx.Err()
	}
}

func (f *fakeTunnelStream) frames() []*clusteragentv1.TunnelFrame {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*clusteragentv1.TunnelFrame(nil), f.sentFrames...)
}

func peerCtxWithCert(cert *x509.Certificate) context.Context {
	return peer.NewContext(context.Background(), &peer.Peer{
		AuthInfo: credentials.TLSInfo{
			State: tls.ConnectionState{
				VerifiedChains: [][]*x509.Certificate{{cert}},
			},
		},
	})
}

func issueTestClusterCert(t *testing.T, agentID uuid.UUID) (*x509.Certificate, string) {
	t.Helper()
	caData, err := pki.Generate()
	if err != nil {
		t.Fatal(err)
	}
	ca, err := pki.Load(caData)
	if err != nil {
		t.Fatal(err)
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: "zenitdeck-cluster-agent"},
	}, priv)
	if err != nil {
		t.Fatal(err)
	}
	issued, err := ca.SignAgentCSR(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}), agentID, pki.KindCluster, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(issued.PEM)
	if block == nil {
		t.Fatal("decode issued cert pem")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return cert, issued.Serial
}

type mockStore struct {
	mu           sync.Mutex
	certCalls    int
	agentCalls   int
	certErr      error
	revoked      bool
	agentRetired bool
	certHook     func()
}

func (m *mockStore) GetAgentCert(_ context.Context, serial string) (sqlc.AgentCert, error) {
	m.mu.Lock()
	m.certCalls++
	hook := m.certHook
	err := m.certErr
	revoked := m.revoked
	m.mu.Unlock()
	if hook != nil {
		hook()
	}
	if err != nil {
		return sqlc.AgentCert{}, err
	}
	rec := sqlc.AgentCert{Serial: serial, AgentKind: pki.KindCluster}
	if revoked {
		now := time.Now()
		rec.RevokedAt = &now
	}
	return rec, nil
}

func (m *mockStore) GetClusterAgent(_ context.Context, id uuid.UUID) (sqlc.ClusterAgent, error) {
	m.mu.Lock()
	m.agentCalls++
	retired := m.agentRetired
	m.mu.Unlock()
	a := sqlc.ClusterAgent{ID: id}
	if retired {
		now := time.Now()
		a.RetiredAt = &now
	}
	return a, nil
}

func (m *mockStore) GetK8sCluster(context.Context, uuid.UUID) (sqlc.K8sCluster, error) {
	return sqlc.K8sCluster{}, nil
}

func (m *mockStore) counts() (int, int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.certCalls, m.agentCalls
}

type agentAwareStore struct {
	*mockStore
	agentID uuid.UUID
}

func (a *agentAwareStore) GetAgentCert(ctx context.Context, serial string) (sqlc.AgentCert, error) {
	rec, err := a.mockStore.GetAgentCert(ctx, serial)
	if err != nil {
		return rec, err
	}
	rec.AgentID = a.agentID
	return rec, nil
}

// TestGatewayTunnelWaitsForStreamIO verifies that Gateway.Tunnel does not
// return while Write/writer is inside stream.Send or pump is inside stream.Recv,
// and that all stream.Send calls stay strictly serialized.
func TestGatewayTunnelWaitsForStreamIO(t *testing.T) {
	agentID, clusterID := uuid.New(), uuid.New()
	cert, serial := issueTestClusterCert(t, agentID)
	g := New(nil, nil, nil, nil, quiet(), Options{OpenTimeout: time.Second, ReconnectGrace: time.Minute})
	c := connectAs(t, g, agentID, clusterID, serial)
	s := c.sess

	streamID := uuid.NewString()
	p, ok := s.addPending(streamID, c)
	if !ok {
		t.Fatal("addPending")
	}

	fs := newFakeTunnelStream(peerCtxWithCert(cert), streamID)
	tunnelDone := make(chan error, 1)
	go func() { tunnelDone <- g.Tunnel(fs) }()

	var ts *tunnelStream
	select {
	case ts = <-p.ch:
	case <-time.After(time.Second):
		t.Fatal("tunnel stream was not claimed")
	}

	var released atomic.Bool
	if !s.acquire(10) {
		t.Fatal("acquire")
	}
	conn := newConn(ts.stream, streamID, clusterID.String(), ts.end)
	if !ts.attachConn(conn, func() {
		s.tunnels.Add(-1)
		released.Store(true)
	}) {
		t.Fatal("attachConn")
	}

	<-fs.recvEntered
	writeDone := make(chan error, 1)
	go func() {
		_, err := conn.Write([]byte("payload"))
		writeDone <- err
	}()
	<-fs.sendEntered

	// Close must not block waiting on a stalled Send, and Write must also unblock.
	if err := conn.Close(); err != nil {
		t.Fatalf("conn.Close = %v", err)
	}
	select {
	case err := <-writeDone:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("Write err = %v, want ErrClosed", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Write did not return after Close")
	}

	// Gateway.Tunnel must stay alive while stream.Send is still executing.
	select {
	case err := <-tunnelDone:
		t.Fatalf("Gateway.Tunnel returned while stream.Send active: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	if released.Load() {
		t.Fatal("tunnel slot released while stream.Send active")
	}

	// Release Send; writer should send TunnelClose next and exit, but Recv is still active.
	close(fs.sendRelease)
	select {
	case err := <-tunnelDone:
		t.Fatalf("Gateway.Tunnel returned while stream.Recv active: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	if fs.sendOvlp.Load() || fs.recvOvlp.Load() {
		t.Fatal("overlapping Send or Recv detected")
	}

	// Release Recv; Gateway.Tunnel should now exit cleanly and release the slot.
	close(fs.recvRelease)
	select {
	case err := <-tunnelDone:
		if err != nil {
			t.Fatalf("Gateway.Tunnel err = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Gateway.Tunnel did not exit after Send and Recv finished")
	}
	if fs.inSend.Load() != 0 || fs.inRecv.Load() != 0 {
		t.Fatalf("in-flight I/O after return: send=%d recv=%d", fs.inSend.Load(), fs.inRecv.Load())
	}
	if !released.Load() || s.tunnels.Load() != 0 {
		t.Fatalf("slot not released after Gateway.Tunnel returned: released=%v tunnels=%d", released.Load(), s.tunnels.Load())
	}
	frames := fs.frames()
	if len(frames) != 2 || frames[0].GetData() == nil || frames[1].GetClose() == nil {
		t.Fatalf("frames = %+v, want [Data, Close]", frames)
	}
}

// TestGatewayTunnelGraceFallback ensures a peer that ignores TunnelClose forever
// cannot hang Gateway.Tunnel indefinitely.
func TestGatewayTunnelGraceFallback(t *testing.T) {
	agentID, clusterID := uuid.New(), uuid.New()
	cert, serial := issueTestClusterCert(t, agentID)
	g := New(nil, nil, nil, nil, quiet(), Options{OpenTimeout: time.Second, ReconnectGrace: time.Minute})
	g.closeGrace = 60 * time.Millisecond
	c := connectAs(t, g, agentID, clusterID, serial)
	s := c.sess

	streamID := uuid.NewString()
	p, _ := s.addPending(streamID, c)
	fs := newFakeTunnelStream(peerCtxWithCert(cert), streamID)
	close(fs.sendRelease)
	defer close(fs.recvRelease)

	tunnelDone := make(chan error, 1)
	go func() { tunnelDone <- g.Tunnel(fs) }()
	ts := <-p.ch
	conn := newConn(ts.stream, streamID, clusterID.String(), ts.end)
	if !ts.attachConn(conn, func() {}) {
		t.Fatal("attachConn")
	}
	<-fs.recvEntered
	g.Disconnect(clusterID)

	select {
	case err := <-tunnelDone:
		if status.Code(err) != codes.Unavailable {
			t.Fatalf("err = %v, want Unavailable", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Gateway.Tunnel hung past streamCloseGrace")
	}
}

// TestConnConcurrentWriteClose verifies there is no race or deadlock when
// multiple writers, CloseWrite, Read, SetReadDeadline, and Close race.
func TestConnConcurrentWriteClose(t *testing.T) {
	fs := newFakeTunnelStream(context.Background(), "s1")
	close(fs.sendRelease)
	defer close(fs.recvRelease)
	c := newConn(fs, "s1", "c1", func() {})

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if _, err := c.Write([]byte("hello")); err != nil {
					return
				}
			}
		}()
	}
	wg.Add(3)
	go func() {
		defer wg.Done()
		_ = c.CloseWrite()
	}()
	go func() {
		defer wg.Done()
		_ = c.SetReadDeadline(time.Now().Add(10 * time.Millisecond))
		_, _ = c.Read(make([]byte, 8))
	}()
	go func() {
		defer wg.Done()
		time.Sleep(time.Millisecond)
		_ = c.Close()
	}()
	wg.Wait()
	<-c.writeDone
	if fs.sendOvlp.Load() {
		t.Fatal("concurrent stream.Send detected")
	}
}

// TestGatewayTunnelDBAmplification verifies ReconnectGrace short-circuiting,
// in-flight coalescing, DB-error backoff, token-bucket rate limiting, and
// immediate serial removal on revocation.
func TestGatewayTunnelDBAmplification(t *testing.T) {
	agentID, clusterID := uuid.New(), uuid.New()
	oldCert, oldSerial := issueTestClusterCert(t, agentID)
	_, newSerial := issueTestClusterCert(t, agentID)
	base := &mockStore{}
	st := &agentAwareStore{mockStore: base, agentID: agentID}
	g := New(st, nil, nil, nil, quiet(), Options{OpenTimeout: 200 * time.Millisecond, ReconnectGrace: time.Minute})
	g.identBurst = 3
	g.identRefill = 10 * time.Second
	g.identCooldown = 5 * time.Second
	now := time.Unix(1_700_000_000, 0)
	var nowMu sync.Mutex
	g.now = func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		now = now.Add(d)
		nowMu.Unlock()
	}

	c1 := connectAs(t, g, agentID, clusterID, oldSerial)
	s := c1.sess
	// Drop control stream into ReconnectGrace (no pending opens).
	g.unregister(c1, quiet())
	for i := 0; i < 20; i++ {
		fs := newFakeTunnelStream(peerCtxWithCert(oldCert), uuid.NewString())
		err := g.Tunnel(fs)
		if status.Code(err) != codes.NotFound {
			t.Fatalf("reconnect grace call %d: err = %v, want NotFound", i, err)
		}
	}
	if cc, ac := base.counts(); cc != 0 || ac != 0 {
		t.Fatalf("ReconnectGrace caused DB calls: cert=%d agent=%d", cc, ac)
	}

	// Reconnect with a renewed certificate so oldSerial is non-current, and add a pending open.
	c2 := connectAs(t, g, agentID, clusterID, newSerial)
	if _, ok := s.addPending("p1", c2); !ok {
		t.Fatal("addPending")
	}

	// 1) Coalescing: 15 concurrent checks execute only 1 DB lookup.
	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce sync.Once
	base.mu.Lock()
	base.certHook = func() {
		enterOnce.Do(func() { close(entered) })
		<-release
	}
	base.certErr = errors.New("db down")
	base.mu.Unlock()

	const n = 15
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		go func() {
			fs := newFakeTunnelStream(peerCtxWithCert(oldCert), "wrong-stream")
			errs <- g.Tunnel(fs)
		}()
	}
	<-entered
	time.Sleep(30 * time.Millisecond)
	close(release)
	for i := 0; i < n; i++ {
		if err := <-errs; status.Code(err) != codes.Unavailable {
			t.Fatalf("coalesced call %d: err = %v, want Unavailable", i, err)
		}
	}
	if cc, _ := base.counts(); cc != 1 {
		t.Fatalf("coalesced cert DB calls = %d, want 1", cc)
	}

	// 2) Error cooldown suppresses DB queries until cooldown expires.
	base.mu.Lock()
	base.certHook = nil
	base.mu.Unlock()
	for i := 0; i < 10; i++ {
		fs := newFakeTunnelStream(peerCtxWithCert(oldCert), "wrong-stream")
		if err := g.Tunnel(fs); status.Code(err) != codes.Unavailable {
			t.Fatalf("cooldown call %d: err = %v, want Unavailable", i, err)
		}
	}
	if cc, _ := base.counts(); cc != 1 {
		t.Fatalf("DB calls during cooldown = %d, want 1", cc)
	}

	// Advance past cooldown and let DB succeed; remaining burst tokens allow checks.
	advance(g.identCooldown)
	base.mu.Lock()
	base.certErr = nil
	base.mu.Unlock()

	// Consumed 1 of 3 burst tokens earlier; next 2 calls hit DB and reach claim (NotFound).
	for i := 0; i < 2; i++ {
		fs := newFakeTunnelStream(peerCtxWithCert(oldCert), "wrong-stream")
		if err := g.Tunnel(fs); status.Code(err) != codes.NotFound {
			t.Fatalf("burst call %d: err = %v, want NotFound", i, err)
		}
	}
	if cc, _ := base.counts(); cc != 3 {
		t.Fatalf("cert DB calls after burst = %d, want 3", cc)
	}

	// 3) Rate limit: burst exhausted -> ResourceExhausted without DB call.
	fs := newFakeTunnelStream(peerCtxWithCert(oldCert), "wrong-stream")
	if err := g.Tunnel(fs); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("rate-limited call: err = %v, want ResourceExhausted", err)
	}
	if cc, _ := base.counts(); cc != 3 {
		t.Fatalf("DB calls while rate limited = %d, want 3", cc)
	}

	// 4) Refill 1 token and revoke cert -> PermissionDenied, serial removed, zero further DB calls.
	advance(g.identRefill)
	base.mu.Lock()
	base.revoked = true
	base.mu.Unlock()
	fs = newFakeTunnelStream(peerCtxWithCert(oldCert), "wrong-stream")
	if err := g.Tunnel(fs); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("revoked call: err = %v, want PermissionDenied", err)
	}
	if cc, _ := base.counts(); cc != 4 {
		t.Fatalf("DB calls after revocation = %d, want 4", cc)
	}
	fs = newFakeTunnelStream(peerCtxWithCert(oldCert), "wrong-stream")
	if err := g.Tunnel(fs); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("post-revocation call: err = %v, want FailedPrecondition", err)
	}
	if cc, _ := base.counts(); cc != 4 {
		t.Fatalf("DB calls after serial removal = %d, want 4", cc)
	}
}

func TestStatusLocksCleanup(t *testing.T) {
	statusLockCount := func(g *Gateway) int {
		g.statusLocksMu.Lock()
		defer g.statusLocksMu.Unlock()
		return len(g.statusLocks)
	}

	g := New(nil, nil, nil, nil, quiet(), Options{OpenTimeout: time.Second, ReconnectGrace: time.Minute})

	// 1) Distinct clusters can hold their status locks simultaneously
	// (statusLocksMu is not held across entry locks).
	c1, c2 := uuid.New(), uuid.New()
	u1 := g.lockStatus(c1)
	u2 := g.lockStatus(c2)
	if got := statusLockCount(g); got != 2 {
		t.Fatalf("active statusLocks = %d, want 2", got)
	}
	u1()
	u2()
	if got := statusLockCount(g); got != 0 {
		t.Fatalf("statusLocks after unlock = %d, want 0", got)
	}

	// 2) Concurrent connect/unregister churn across many clusters shrinks
	// statusLocks back to empty with no per-cluster mutual exclusion violation.
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		clusterID := uuid.New()
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 5; j++ {
				conn := connectAs(t, g, uuid.New(), clusterID, uuid.NewString())
				g.unregister(conn, quiet())
			}
		}()
	}
	wg.Wait()
	if got := statusLockCount(g); got != 0 {
		t.Fatalf("statusLocks after cluster churn = %d, want 0", got)
	}

	// 3) Same-cluster contention keeps the entry alive until the last waiter
	// releases it, then removes it.
	shared := uuid.New()
	var (
		inLock   atomic.Int32
		overlap  atomic.Bool
		acquired = make(chan struct{})
		release  = make(chan struct{})
	)
	first := g.lockStatus(shared)
	inLock.Add(1)
	waiterDone := make(chan struct{})
	go func() {
		defer close(waiterDone)
		second := g.lockStatus(shared)
		if inLock.Add(1) > 1 {
			overlap.Store(true)
		}
		close(acquired)
		<-release
		inLock.Add(-1)
		second()
	}()
	// Wait until the waiter has registered its ref before releasing first.
	deadline := time.Now().Add(time.Second)
	for {
		g.statusLocksMu.Lock()
		e := g.statusLocks[shared]
		refs := 0
		if e != nil {
			refs = e.refs
		}
		g.statusLocksMu.Unlock()
		if refs == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("waiter did not increment status lock refcount")
		}
		time.Sleep(time.Millisecond)
	}
	inLock.Add(-1)
	first()
	if got := statusLockCount(g); got != 1 {
		t.Fatalf("statusLocks while waiter holds/waits = %d, want 1", got)
	}
	<-acquired
	close(release)
	<-waiterDone
	if overlap.Load() {
		t.Fatal("status lock failed to serialize same-cluster callers")
	}
	if got := statusLockCount(g); got != 0 {
		t.Fatalf("statusLocks after waiter unlocked = %d, want 0", got)
	}
}
