package tunnelauth

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/cluster-agent/internal/clock"
	"github.com/zenit-hosting-de/zenitdeck/proto/security"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	clusteragentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/clusteragent/v1"
)

const (
	agentID   = "0190a1b2-0000-7000-8000-000000000001"
	clusterID = "0190a1b2-0000-7000-8000-0000000000c1"
	streamID  = "s-1"
)

type fixture struct {
	priv  ed25519.PrivateKey
	other ed25519.PrivateKey
	now   time.Time
	start time.Time
	auth  *Authorizer
}

func newFixture(t *testing.T, nonceMax int) *fixture {
	t.Helper()
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	_, other, _ := ed25519.GenerateKey(rand.Reader)
	v, err := security.NewVerifier([]*agentv1.SigningKey{{KeyId: "k1", PublicKey: pub}})
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{priv: priv, other: other, now: time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)}
	f.start = f.now.Add(-time.Hour)
	clk := clock.New(10*time.Minute, func() time.Time { return f.now })
	f.auth, err = New(Options{
		AgentID: agentID, ClusterID: clusterID, Verifier: v, Clock: clk, Start: f.start,
		Skew: 30 * time.Second, MaxTTL: 60 * time.Second, NonceMax: nonceMax,
	})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fixture) header(mod func(h *clusteragentv1.TunnelHeader)) *clusteragentv1.TunnelHeader {
	nonce := make([]byte, NonceSize)
	_, _ = rand.Read(nonce)
	h := &clusteragentv1.TunnelHeader{
		ClusterId: clusterID, AgentId: agentID, StreamId: streamID,
		ImpersonateUser:   "zenitdeck:user:alice",
		ImpersonateGroups: []string{"zenitdeck:role:operator", "zenitdeck:authenticated"},
		IssuedAt:          timestamppb.New(f.now.Add(-time.Second)),
		ExpiresAt:         timestamppb.New(f.now.Add(59 * time.Second)),
		Nonce:             nonce,
	}
	if mod != nil {
		mod(h)
	}
	return h
}

func (f *fixture) sign(t *testing.T, key ed25519.PrivateKey, keyID string, h *clusteragentv1.TunnelHeader) *clusteragentv1.SignedTunnelHeader {
	t.Helper()
	sh, err := security.SignTunnelHeader(key, keyID, h)
	if err != nil {
		t.Fatal(err)
	}
	return sh
}

func TestAuthorize(t *testing.T) {
	f := newFixture(t, 1000)
	ts := func(d time.Duration) *timestamppb.Timestamp { return timestamppb.New(f.now.Add(d)) }
	tests := []struct {
		name    string
		key     ed25519.PrivateKey
		keyID   string
		mod     func(h *clusteragentv1.TunnelHeader)
		stream  string
		wantErr error
	}{
		{name: "valid user", wantErr: nil},
		{name: "valid background", mod: func(h *clusteragentv1.TunnelHeader) {
			h.ReadOnlyBackground, h.ImpersonateUser, h.ImpersonateGroups = true, "", nil
		}},
		{name: "forged signature", key: f.other, wantErr: ErrSignature},
		{name: "unknown key id", keyID: "k9", wantErr: ErrSignature},
		{name: "wrong cluster", mod: func(h *clusteragentv1.TunnelHeader) { h.ClusterId = "0190a1b2-0000-7000-8000-0000000000c2" }, wantErr: ErrTarget},
		{name: "wrong agent", mod: func(h *clusteragentv1.TunnelHeader) { h.AgentId = "other" }, wantErr: ErrTarget},
		{name: "wrong stream", stream: "s-2", wantErr: ErrTarget},
		{name: "expired", mod: func(h *clusteragentv1.TunnelHeader) {
			h.IssuedAt, h.ExpiresAt = ts(-2*time.Minute), ts(-61*time.Second)
		}, wantErr: ErrExpired},
		{name: "expired within skew is accepted", mod: func(h *clusteragentv1.TunnelHeader) {
			h.IssuedAt, h.ExpiresAt = ts(-50*time.Second), ts(-10*time.Second)
		}},
		{name: "issued in the future", mod: func(h *clusteragentv1.TunnelHeader) { h.IssuedAt, h.ExpiresAt = ts(2*time.Minute), ts(150*time.Second) }, wantErr: ErrExpired},
		{name: "lifetime too long", mod: func(h *clusteragentv1.TunnelHeader) { h.ExpiresAt = ts(10 * time.Minute) }, wantErr: ErrExpired},
		{name: "expires before issued", mod: func(h *clusteragentv1.TunnelHeader) { h.ExpiresAt = ts(-2 * time.Second) }, wantErr: ErrExpired},
		{name: "missing times", mod: func(h *clusteragentv1.TunnelHeader) { h.IssuedAt = nil }, wantErr: ErrExpired},
		{name: "short nonce", mod: func(h *clusteragentv1.TunnelHeader) { h.Nonce = h.Nonce[:8] }, wantErr: ErrReplay},
		{name: "system user", mod: func(h *clusteragentv1.TunnelHeader) { h.ImpersonateUser = "system:admin" }, wantErr: ErrImpersonation},
		{name: "empty user", mod: func(h *clusteragentv1.TunnelHeader) { h.ImpersonateUser = "" }, wantErr: ErrImpersonation},
		{name: "system group", mod: func(h *clusteragentv1.TunnelHeader) { h.ImpersonateGroups = []string{"system:masters"} }, wantErr: ErrImpersonation},
		{name: "duplicate group", mod: func(h *clusteragentv1.TunnelHeader) {
			h.ImpersonateGroups = []string{"zenitdeck:role:admin", "zenitdeck:role:admin"}
		}, wantErr: ErrImpersonation},
		{name: "user with newline", mod: func(h *clusteragentv1.TunnelHeader) { h.ImpersonateUser = "zenitdeck:user:a\nb" }, wantErr: ErrImpersonation},
		{name: "too many groups", mod: func(h *clusteragentv1.TunnelHeader) {
			h.ImpersonateGroups = nil
			for i := range MaxGroups + 1 {
				h.ImpersonateGroups = append(h.ImpersonateGroups, fmt.Sprintf("zenitdeck:g%d", i))
			}
		}, wantErr: ErrImpersonation},
		{name: "background with impersonation", mod: func(h *clusteragentv1.TunnelHeader) { h.ReadOnlyBackground = true }, wantErr: ErrImpersonation},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			key, keyID, stream := f.priv, "k1", streamID
			if tt.key != nil {
				key = tt.key
			}
			if tt.keyID != "" {
				keyID = tt.keyID
			}
			if tt.stream != "" {
				stream = tt.stream
			}
			g, err := f.auth.Authorize(f.sign(t, key, keyID, f.header(tt.mod)), stream)
			if tt.wantErr == nil {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if g.StreamID != streamID {
					t.Fatalf("grant %+v", g)
				}
				return
			}
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestAuthorizeReplayAndStart(t *testing.T) {
	f := newFixture(t, 1000)
	sh := f.sign(t, f.priv, "k1", f.header(nil))
	if _, err := f.auth.Authorize(sh, streamID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.auth.Authorize(sh, streamID); !errors.Is(err, ErrReplay) {
		t.Fatalf("replay: err = %v", err)
	}
	// Header issued before the process started (could be a replay of a header
	// accepted before a restart, whose nonce the in-memory cache forgot).
	f.auth.opts.Start = f.now
	old := f.sign(t, f.priv, "k1", f.header(nil))
	if _, err := f.auth.Authorize(old, streamID); !errors.Is(err, ErrExpired) {
		t.Fatalf("before start: err = %v", err)
	}
}

func TestAuthorizeRejectsBackwardPanelTimeReplay(t *testing.T) {
	f := newFixture(t, 1000)
	// Simulate an agent restarted at f.now (empty nonce cache).
	f.auth.opts.Start = f.now

	// Pre-restart header captured 5m before start (already expired at real time).
	preRestart := f.sign(t, f.priv, "k1", f.header(func(h *clusteragentv1.TunnelHeader) {
		h.IssuedAt = timestamppb.New(f.now.Add(-5 * time.Minute))
		h.ExpiresAt = timestamppb.New(f.now.Add(-4 * time.Minute))
	}))

	// Malicious Welcome.panel_time shifts the apparent clock back by 5m (within
	// maxCorrection = 10m).
	if !f.auth.opts.Clock.Observe(f.now.Add(-5*time.Minute), f.now) {
		t.Fatal("expected bounded negative offset to be observed")
	}
	if _, err := f.auth.Authorize(preRestart, streamID); !errors.Is(err, ErrExpired) {
		t.Fatalf("pre-restart replay accepted with backward panel_time: err = %v", err)
	}

	// Even a header issued 1s before start (within skew) must be rejected.
	justBefore := f.sign(t, f.priv, "k1", f.header(func(h *clusteragentv1.TunnelHeader) {
		h.IssuedAt = timestamppb.New(f.now.Add(-time.Second))
		h.ExpiresAt = timestamppb.New(f.now.Add(59 * time.Second))
	}))
	if _, err := f.auth.Authorize(justBefore, streamID); !errors.Is(err, ErrExpired) {
		t.Fatalf("just-before-start replay accepted with backward panel_time: err = %v", err)
	}

	// Post-start header that expired 4m ago cannot be revived by a backward
	// Welcome.panel_time either.
	issuedAt := f.now
	postStartExpired := f.sign(t, f.priv, "k1", f.header(func(h *clusteragentv1.TunnelHeader) {
		h.IssuedAt = timestamppb.New(issuedAt)
		h.ExpiresAt = timestamppb.New(issuedAt.Add(time.Minute))
	}))
	f.now = issuedAt.Add(6 * time.Minute)
	if !f.auth.opts.Clock.Observe(issuedAt, f.now) {
		t.Fatal("expected -6m offset to be observed")
	}
	if _, err := f.auth.Authorize(postStartExpired, streamID); !errors.Is(err, ErrExpired) {
		t.Fatalf("expired post-start header accepted with backward panel_time: err = %v", err)
	}

	// A valid current header is still accepted.
	fresh := f.sign(t, f.priv, "k1", f.header(func(h *clusteragentv1.TunnelHeader) {
		h.IssuedAt = timestamppb.New(f.now)
		h.ExpiresAt = timestamppb.New(f.now.Add(30 * time.Second))
	}))
	if _, err := f.auth.Authorize(fresh, streamID); err != nil {
		t.Fatalf("fresh header rejected: %v", err)
	}
}

func TestNonceCacheBounds(t *testing.T) {
	f := newFixture(t, 2)
	for i := range 2 {
		if _, err := f.auth.Authorize(f.sign(t, f.priv, "k1", f.header(nil)), streamID); err != nil {
			t.Fatalf("%d: %v", i, err)
		}
	}
	if _, err := f.auth.Authorize(f.sign(t, f.priv, "k1", f.header(nil)), streamID); !errors.Is(err, ErrCacheFull) {
		t.Fatalf("full cache: err = %v", err)
	}
	// After expiry the entries are pruned and the floor rejects headers that
	// expire before the pruned ones.
	f.now = f.now.Add(5 * time.Minute)
	f.auth.Prune()
	if _, err := f.auth.Authorize(f.sign(t, f.priv, "k1", f.header(nil)), streamID); err != nil {
		t.Fatalf("after prune: %v", err)
	}
	f.now = f.now.Add(-5 * time.Minute) // time base jumps back
	if _, err := f.auth.Authorize(f.sign(t, f.priv, "k1", f.header(nil)), streamID); !errors.Is(err, ErrReplay) {
		t.Fatalf("below floor: err = %v", err)
	}
}

func TestGrantContext(t *testing.T) {
	if GrantFrom(context.Background()) != nil {
		t.Fatal("grant in empty context")
	}
	g := &Grant{User: "zenitdeck:user:a"}
	if GrantFrom(WithGrant(context.Background(), g)) != g {
		t.Fatal("grant lost")
	}
}
