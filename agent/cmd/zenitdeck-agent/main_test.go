package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/identity"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/pkgmgr"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/systemd"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/testpki"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1/agentv1connect"
)

type panel struct {
	t   *testing.T
	ca  *testpki.CA
	pub ed25519.PublicKey
}

func (p *panel) Register(_ context.Context, req *connect.Request[agentv1.RegisterRequest]) (*connect.Response[agentv1.RegisterResponse], error) {
	const id = "0193a1b2-0000-7000-8000-0000000000aa"
	return connect.NewResponse(&agentv1.RegisterResponse{
		AgentId:           id,
		CertificatePem:    p.ca.SignCSR(p.t, req.Msg.GetCsrPem(), id, time.Now().Add(-time.Minute), 90*24*time.Hour),
		CaBundlePem:       p.ca.PEM(),
		GatewayEndpoint:   "deck.example.org:8443",
		SignedSigningKeys: p.ca.SignKeySet(p.t, id, &agentv1.SigningKey{KeyId: "k1", PublicKey: p.pub}),
	}), nil
}

func TestCommands(t *testing.T) {
	ca := testpki.NewCA(t, "ZenitDeck Internal CA")
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	path, h := agentv1connect.NewEnrollmentServiceHandler(&panel{t: t, ca: ca, pub: pub})
	mux := http.NewServeMux()
	mux.Handle(path, h)
	srv := httptest.NewUnstartedServer(mux)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{ca.ServerCert(t)}}
	srv.StartTLS()
	defer srv.Close()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "etc", "agent.json")
	stateDir := filepath.Join(dir, "state")
	// Pre-seeded restrictive policy must survive enrollment.
	_ = os.MkdirAll(filepath.Dir(cfgPath), 0o755)
	_ = os.WriteFile(cfgPath, []byte(`{"policy": {"terminal": false}}`), 0o644)

	enrollArgs := []string{"enroll", "--panel", srv.URL, "--token", "zdt_x", "--ca", ca.Fingerprint(), "--config", cfgPath, "--state-dir", stateDir}
	tests := []struct {
		name    string
		args    []string
		wantErr string
		wantOut string
	}{
		{name: "no command", args: nil, wantErr: "missing command"},
		{name: "unknown command", args: []string{"bogus"}, wantErr: "unknown command"},
		{name: "version", args: []string{"version"}, wantOut: "zenitdeck-agent dev"},
		{name: "enroll missing flags", args: []string{"enroll", "--panel", srv.URL}, wantErr: "required"},
		{name: "enroll bad ca", args: []string{"enroll", "--panel", srv.URL, "--token", "t", "--ca", "md5:1"}, wantErr: "--ca"},
		{name: "enroll http", args: []string{"enroll", "--panel", "http://x", "--token", "t", "--ca", ca.Fingerprint()}, wantErr: "https"},
		{name: "run not enrolled", args: []string{"run", "--config", writeValidConfig(t, dir), "--state-dir", filepath.Join(dir, "empty")}, wantErr: "not enrolled"},
		{name: "run missing config", args: []string{"run", "--config", filepath.Join(dir, "nope.json"), "--state-dir", stateDir}, wantErr: "read config"},
		{name: "firewall-rollback missing apply id", args: []string{"firewall-rollback", "--config", writeValidConfig(t, dir)}, wantErr: "--apply-id"},
		{name: "firewall-rollback bad apply id", args: []string{"firewall-rollback", "--apply-id", "../x", "--config", writeValidConfig(t, dir)}, wantErr: "--apply-id"},
		{name: "firewall-rollback extra args", args: []string{"firewall-rollback", "--apply-id", "0193a1b2-0000-7000", "x"}, wantErr: "unexpected arguments"},
		{name: "firewall-rollback missing config", args: []string{"firewall-rollback", "--apply-id", "0193a1b2-0000-7000", "--config", filepath.Join(dir, "nope.json")}, wantErr: "read config"},
		{name: "firewall-rollback nothing pending", args: []string{"firewall-rollback", "--apply-id", "0193a1b2-0000-7000", "--config", writeValidConfig(t, dir), "--state-dir", filepath.Join(dir, "fwstate")}},
		{name: "enroll", args: enrollArgs, wantOut: "enrolled as 0193a1b2-0000-7000-8000-0000000000aa"},
		{name: "enroll again refused", args: enrollArgs, wantErr: "already enrolled"},
		{name: "enroll again forced", args: append(append([]string{}, enrollArgs...), "--force"), wantOut: "enrolled as"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			err := run(context.Background(), tt.args, &out, io.Discard)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out.String(), tt.wantOut) {
				t.Fatalf("output %q does not contain %q", out.String(), tt.wantOut)
			}
		})
	}

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Panel.AgentEndpoint != "deck.example.org:8443" || cfg.Panel.EnrollURL != srv.URL || cfg.Policy.Terminal {
		t.Fatalf("config after enroll: %+v", cfg)
	}
	store, _ := identity.NewStore(stateDir)
	if !store.Enrolled() {
		t.Fatal("not enrolled")
	}
}

func TestRunStopsOnCancel(t *testing.T) {
	dir := t.TempDir()
	ca := testpki.NewCA(t, "ca")
	stateDir := filepath.Join(dir, "state")
	store, _ := identity.NewStore(stateDir)
	key, _ := store.GenerateKey()
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	_ = store.SaveCertificate(ca.Issue(t, key.Public(), "a", time.Now(), time.Hour))
	_ = store.SaveCABundle(ca.PEM())
	_ = store.SaveIdentity(identity.Identity{AgentID: "a", SigningKeys: []identity.SigningKey{{KeyID: "k", PublicKey: pub}}})
	cfg := config.Default()
	// Nothing listens here; the agent keeps retrying until canceled.
	cfg.Panel = config.Panel{EnrollURL: "https://127.0.0.1", AgentEndpoint: "127.0.0.1:1", CAFingerprint: ca.Fingerprint()}
	cfgPath := filepath.Join(dir, "agent.json")
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if err := run(ctx, []string{"run", "--config", cfgPath, "--state-dir", stateDir}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
}

func writeValidConfig(t *testing.T, dir string) string {
	t.Helper()
	cfg := config.Default()
	cfg.Panel = config.Panel{EnrollURL: "https://deck", AgentEndpoint: "deck:8443", CAFingerprint: testpki.NewCA(t, "x").Fingerprint()}
	p := filepath.Join(dir, "valid.json")
	if err := config.Save(p, cfg); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestUnitEvent(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name    string
		ev      systemd.UnitEvent
		kind    string
		message string
		attrs   map[string]string
	}{
		{name: "failed", ev: systemd.UnitEvent{Kind: systemd.UnitFailed, Unit: "nginx.service", Description: "nginx", SubState: "failed"},
			kind: "unit_failed", message: "nginx.service entered the failed state (nginx)",
			attrs: map[string]string{"unit": "nginx.service", "sub_state": "failed"}},
		{name: "recovered", ev: systemd.UnitEvent{Kind: systemd.UnitRecovered, Unit: "nginx.service"},
			kind: "unit_recovered", message: "nginx.service is no longer failed",
			attrs: map[string]string{"unit": "nginx.service"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ev := unitEvent(tt.ev, now)
			if ev.GetKind() != tt.kind || ev.GetMessage() != tt.message || !ev.GetTime().AsTime().Equal(now) {
				t.Fatalf("event = %v", ev)
			}
			if len(ev.GetAttributes()) != len(tt.attrs) {
				t.Fatalf("attributes = %v", ev.GetAttributes())
			}
			for k, v := range tt.attrs {
				if ev.GetAttributes()[k] != v {
					t.Fatalf("attributes = %v", ev.GetAttributes())
				}
			}
		})
	}
}

func TestRebootEvent(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name    string
		ev      pkgmgr.RebootEvent
		kind    string
		message string
		attrs   map[string]string
	}{
		{name: "required", ev: pkgmgr.RebootEvent{Kind: pkgmgr.EventRebootRequired, Reasons: []string{"kernel", "libc6"}, Time: now},
			kind: "reboot_required", message: "a reboot is required (kernel; libc6)",
			attrs: map[string]string{"reasons": "kernel\nlibc6", "truncated": "false"}},
		{name: "required truncated", ev: pkgmgr.RebootEvent{Kind: pkgmgr.EventRebootRequired, Reasons: []string{"kernel"}, Truncated: true, Time: now},
			kind: "reboot_required", message: "a reboot is required (kernel)",
			attrs: map[string]string{"reasons": "kernel", "truncated": "true"}},
		{name: "required without reasons", ev: pkgmgr.RebootEvent{Kind: pkgmgr.EventRebootRequired, Time: now},
			kind: "reboot_required", message: "a reboot is required",
			attrs: map[string]string{"reasons": "", "truncated": "false"}},
		{name: "not required", ev: pkgmgr.RebootEvent{Kind: pkgmgr.EventRebootNotRequired, Time: now},
			kind: "reboot_not_required", message: "no reboot is required", attrs: map[string]string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ev := rebootEvent(tt.ev)
			if ev.GetKind() != tt.kind || ev.GetMessage() != tt.message || !ev.GetTime().AsTime().Equal(now) {
				t.Fatalf("event = %v", ev)
			}
			if !maps.Equal(ev.GetAttributes(), tt.attrs) {
				t.Fatalf("attributes = %v", ev.GetAttributes())
			}
		})
	}
}
