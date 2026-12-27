package clustertools

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

type funcRunner func(ctx context.Context, c Cmd, maxOutput int) (RunResult, error)

func (f funcRunner) Run(ctx context.Context, c Cmd, maxOutput int) (RunResult, error) {
	return f(ctx, c, maxOutput)
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func newLoggedService(t *testing.T, cfg Config, r Runner, opts ...Option) (*Service, *lockedBuffer) {
	t.Helper()
	var lb lockedBuffer
	log := slog.New(slog.NewTextHandler(&lb, &slog.HandlerOptions{Level: slog.LevelDebug}))
	s, err := New(cfg, r, log, opts...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s, &lb
}

func assertNoSecrets(t *testing.T, label, text string, secrets ...string) {
	t.Helper()
	for _, sec := range secrets {
		if sec != "" && strings.Contains(text, sec) {
			t.Fatalf("%s leaked secret %q in %q", label, sec, text)
		}
	}
}

func TestRedactAndPatterns(t *testing.T) {
	secrets := []string{"sec", "secret123"}
	got := Redact("value=secret123 other=sec", secrets)
	if got != "value=[redacted] other=[redacted]" {
		t.Fatalf("Redact = %q", got)
	}
	if secrets[0] != "sec" || secrets[1] != "secret123" {
		t.Fatalf("Redact mutated caller slice: %v", secrets)
	}

	in := strings.Join([]string{
		"Authorization: Basic dXNlcjpwYXNz",
		"Authorization: Bearer eyJhbGci.sig",
		"auth_pass Xy7-?_aB",
		`auth_pass "qPass12"`,
		"password=pwVal1",
		"password: pwVal2",
		`{"password":"pwVal3","token":"tokVal1"}`,
		"auth_key=akVal1",
		"auth-key: akVal2",
		"REDISCLI_AUTH=redisPw1",
		"password:\nnextline_keep",
	}, "\n")
	out := RedactText(in, nil)
	assertNoSecrets(t, "RedactText", out,
		"dXNlcjpwYXNz", "eyJhbGci.sig", "Xy7-?_aB", "qPass12",
		"pwVal1", "pwVal2", "pwVal3", "tokVal1", "akVal1", "akVal2", "redisPw1",
	)
	if !strings.Contains(out, "nextline_keep") {
		t.Fatalf("pattern crossed newline: %q", out)
	}
	if !strings.Contains(out, `{"password":"[redacted]","token":"[redacted]"}`) {
		t.Fatalf("quotes not preserved in JSON: %q", out)
	}
	if again := RedactText(out, nil); again != out {
		t.Fatalf("RedactText not idempotent:\n1: %q\n2: %q", out, again)
	}

	conf := []byte("# auth_pass ignore_comment\n! auth_pass ignore_bang\n    auth_pass OldPw99!\n    auth_pass ********\n")
	gotPasses := extractKeepalivedAuthPasses(conf)
	if len(gotPasses) != 1 || gotPasses[0] != "OldPw99!" {
		t.Fatalf("extractKeepalivedAuthPasses = %v", gotPasses)
	}
}

func TestKeepalivedRenderSecretRedaction(t *testing.T) {
	newPass := "NewP@ss1"
	oldPass := "OldP@ss2"
	otherSecrets := []string{"OtherKa3", "leakedPW9", "leakedTok9", "leakedKey9", "eyJbearer9"}

	makeCfg := func(pass string) *agentv1.KeepalivedConfig {
		k := goldenConfig()
		k.Instances[0].AuthPass = pass
		return k
	}

	t.Run("success test output and logs", func(t *testing.T) {
		cfg, _ := keepalivedTestConfig(t, true)
		if err := os.MkdirAll(filepath.Dir(cfg.Keepalived.ConfigPath), 0o755); err != nil {
			t.Fatal(err)
		}
		oldContent, err := RenderKeepalived(makeCfg(oldPass), 16, false)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfg.Keepalived.ConfigPath, oldContent, 0o600); err != nil {
			t.Fatal(err)
		}
		r := funcRunner(func(_ context.Context, c Cmd, _ int) (RunResult, error) {
			if filepath.Base(c.Path) == "keepalived" {
				return RunResult{
					Stdout: []byte(fmt.Sprintf("ok %s old=%s auth_pass OtherKa3 password=leakedPW9", newPass, oldPass)),
					Stderr: []byte("warn token: leakedTok9 auth_key=leakedKey9 Authorization: Bearer eyJbearer9"),
				}, nil
			}
			return RunResult{}, nil
		})
		s, logs := newLoggedService(t, cfg, r)
		res, err := s.KeepalivedRender(context.Background(), &agentv1.KeepalivedRender{Config: makeCfg(newPass), Reload: true}, func(string) {})
		if err != nil {
			t.Fatalf("KeepalivedRender: %v", err)
		}
		all := append([]string{newPass, oldPass}, otherSecrets...)
		assertNoSecrets(t, "res.Config", res.Config, all...)
		assertNoSecrets(t, "res.TestOutput", res.TestOutput, all...)
		assertNoSecrets(t, "logs", logs.String(), all...)
	})

	tests := []struct {
		name     string
		runner   funcRunner
		wantCtx  error
	}{
		{
			name: "test exit nonzero stderr",
			runner: func(_ context.Context, c Cmd, _ int) (RunResult, error) {
				if filepath.Base(c.Path) == "keepalived" {
					return RunResult{ExitCode: 1, Stderr: []byte("(" + c.Args[2] + ": Line 9) bad " + newPass + " old " + oldPass + " auth_pass OtherKa3")}, nil
				}
				return RunResult{}, nil
			},
		},
		{
			name: "test exit nonzero stdout truncated boundary",
			runner: func(_ context.Context, c Cmd, _ int) (RunResult, error) {
				if filepath.Base(c.Path) == "keepalived" {
					// Place secret straddling the 512-byte lastLine truncation boundary.
					pad := strings.Repeat("a", 509)
					return RunResult{ExitCode: 1, Stdout: []byte(pad + newPass)}, nil
				}
				return RunResult{}, nil
			},
		},
		{
			name: "test runner error with canceled ctx",
			runner: func(_ context.Context, c Cmd, _ int) (RunResult, error) {
				if filepath.Base(c.Path) == "keepalived" {
					return RunResult{}, fmt.Errorf("exec failed for %s: %w", newPass, context.Canceled)
				}
				return RunResult{}, nil
			},
			wantCtx: context.Canceled,
		},
		{
			name: "reload failure and rollback reload failure",
			runner: func(_ context.Context, c Cmd, _ int) (RunResult, error) {
				if filepath.Base(c.Path) == "keepalived" {
					return RunResult{}, nil
				}
				return RunResult{ExitCode: 1, Stderr: []byte("reload failed: " + newPass + " / " + oldPass + " password=leakedPW9")}, nil
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, _ := keepalivedTestConfig(t, true)
			if err := os.MkdirAll(filepath.Dir(cfg.Keepalived.ConfigPath), 0o755); err != nil {
				t.Fatal(err)
			}
			oldContent, err := RenderKeepalived(makeCfg(oldPass), 16, false)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(cfg.Keepalived.ConfigPath, oldContent, 0o600); err != nil {
				t.Fatal(err)
			}
			s, logs := newLoggedService(t, cfg, tt.runner)
			_, err = s.KeepalivedRender(context.Background(), &agentv1.KeepalivedRender{Config: makeCfg(newPass), Reload: true}, func(string) {})
			if err == nil {
				t.Fatal("expected error")
			}
			if tt.wantCtx != nil && !errors.Is(err, tt.wantCtx) {
				t.Fatalf("err = %v, want errors.Is(%v)", err, tt.wantCtx)
			}
			all := append([]string{newPass, oldPass, "NewP", "OldP"}, otherSecrets...)
			assertNoSecrets(t, "err", err.Error(), all...)
			if u := errors.Unwrap(err); u != nil {
				assertNoSecrets(t, "unwrapped err", u.Error(), all...)
			}
			assertNoSecrets(t, "logs", logs.String(), all...)
		})
	}
}

func TestPveJoinSecretRedaction(t *testing.T) {
	pw := "SuperJoin$ecret99"
	other := []string{"pwFromKV", "tokFromKV", "keyFromKV", "keyDashKV"}
	op := &agentv1.PveJoin{PeerAddress: "pve1.example.org", Fingerprint: testFP, Password: pw}

	t.Run("success output and logs", func(t *testing.T) {
		r := funcRunner(func(_ context.Context, c Cmd, _ int) (RunResult, error) {
			if c.Args[0] == "status" {
				return notClusteredRes, nil
			}
			return RunResult{
				Stdout: []byte("joined with " + pw + " password=pwFromKV token: tokFromKV"),
				Stderr: []byte("auth_key=keyFromKV auth-key: keyDashKV"),
			}, nil
		})
		s, logs := newLoggedService(t, DefaultConfig(), r)
		res, err := s.PveJoin(context.Background(), op)
		if err != nil {
			t.Fatalf("PveJoin: %v", err)
		}
		all := append([]string{pw}, other...)
		assertNoSecrets(t, "res.Output", res.Output, all...)
		assertNoSecrets(t, "logs", logs.String(), all...)
	})

	tests := []struct {
		name    string
		runner  funcRunner
		wantCtx error
	}{
		{
			name: "join nonzero stderr",
			runner: func(_ context.Context, c Cmd, _ int) (RunResult, error) {
				if c.Args[0] == "status" {
					return notClusteredRes, nil
				}
				return RunResult{ExitCode: 1, Stderr: []byte("login failed for " + pw + " auth_key=keyFromKV")}, nil
			},
		},
		{
			name: "join nonzero stdout boundary",
			runner: func(_ context.Context, c Cmd, _ int) (RunResult, error) {
				if c.Args[0] == "status" {
					return notClusteredRes, nil
				}
				return RunResult{ExitCode: 1, Stdout: []byte(strings.Repeat("x", 505) + pw)}, nil
			},
		},
		{
			name: "join runner error with canceled ctx",
			runner: func(_ context.Context, c Cmd, _ int) (RunResult, error) {
				if c.Args[0] == "status" {
					return notClusteredRes, nil
				}
				return RunResult{}, fmt.Errorf("stdin echoed %s: %w", pw, context.Canceled)
			},
			wantCtx: context.Canceled,
		},
		{
			name: "status precondition error echoes password",
			runner: func(_ context.Context, c Cmd, _ int) (RunResult, error) {
				return RunResult{ExitCode: 2, Stderr: []byte("corrupt state containing " + pw)}, nil
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, logs := newLoggedService(t, DefaultConfig(), tt.runner)
			_, err := s.PveJoin(context.Background(), op)
			if err == nil {
				t.Fatal("expected error")
			}
			if tt.wantCtx != nil && !errors.Is(err, tt.wantCtx) {
				t.Fatalf("err = %v, want errors.Is(%v)", err, tt.wantCtx)
			}
			all := append([]string{pw, "SuperJoin"}, other...)
			assertNoSecrets(t, "err", err.Error(), all...)
			if u := errors.Unwrap(err); u != nil {
				assertNoSecrets(t, "unwrapped err", u.Error(), all...)
			}
			assertNoSecrets(t, "logs", logs.String(), all...)
		})
	}
}

func TestSentinelAndPatroniSecretRedaction(t *testing.T) {
	t.Run("sentinel password redacted", func(t *testing.T) {
		pw := "Sent1nelSecret!"
		pwFile := filepath.Join(t.TempDir(), "sentinel.pw")
		if err := os.WriteFile(pwFile, []byte(pw+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg := DefaultConfig()
		cfg.RedisSentinel.PasswordFile = pwFile

		r := funcRunner(func(_ context.Context, c Cmd, _ int) (RunResult, error) {
			switch strings.Join(c.Args[len(c.Args)-2:], " ") {
			case "SENTINEL MASTERS":
				return RunResult{Stdout: fixture(t, "sentinel_masters.txt")}, nil
			case "CKQUORUM mymaster":
				return RunResult{Stdout: []byte("OK 3 sentinels pw=" + pw + " token=tok123\n")}, nil
			case "CKQUORUM cache":
				return RunResult{ExitCode: 1, Stderr: []byte("NOQUORUM " + pw)}, nil
			case "FAILOVER mymaster":
				return RunResult{Stdout: []byte("OK\n"), Stderr: []byte("debug " + pw)}, nil
			case "FAILOVER bad":
				return RunResult{Stdout: []byte("WRONGPASS bad " + pw + "\n")}, nil
			default:
				return RunResult{ExitCode: 1, Stderr: []byte("err " + pw)}, nil
			}
		})
		s, logs := newLoggedService(t, cfg, r)
		st, err := s.RedisSentinelStatus(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range st.Masters {
			assertNoSecrets(t, "QuorumMessage", m.QuorumMessage, pw, "tok123")
		}
		res, err := s.RedisSentinelFailover(context.Background(), "mymaster")
		if err != nil {
			t.Fatal(err)
		}
		assertNoSecrets(t, "failover output", res.Output, pw)
		_, err = s.RedisSentinelFailover(context.Background(), "bad")
		if err == nil {
			t.Fatal("expected failover error")
		}
		assertNoSecrets(t, "failover error", err.Error(), pw)
		assertNoSecrets(t, "logs", logs.String(), pw)
	})

	t.Run("patroni basic auth and token redacted", func(t *testing.T) {
		pw := "PatroniRestPW!"
		basicTok := base64.StdEncoding.EncodeToString([]byte("patroni:" + pw))
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/cluster" {
				_, _ = w.Write(fixture(t, "patroni_cluster.json"))
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "ok "+pw+" "+basicTok+" token=pTok2")
		}))
		t.Cleanup(srv.Close)
		pwFile := filepath.Join(t.TempDir(), "patroni.pw")
		if err := os.WriteFile(pwFile, []byte(pw+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg := DefaultConfig()
		cfg.Patroni.AllowedURLs = []string{srv.URL}
		cfg.Patroni.Username = "patroni"
		cfg.Patroni.PasswordFile = pwFile
		s, logs := newLoggedService(t, cfg, newFake(nil))

		res, err := s.PatroniSwitchover(context.Background(), &agentv1.PatroniSwitchover{Leader: "pg-node1", Candidate: "pg-node2"})
		if err != nil {
			t.Fatalf("PatroniSwitchover: %v", err)
		}
		assertNoSecrets(t, "patroni output", res.Output, pw, basicTok, "pTok2")

		// POST error body from server.
		sPostErr := newTestService(t, cfg, newFake(nil), WithHTTPClient(&http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/cluster" {
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(bytes.NewReader(fixture(t, "patroni_cluster.json"))),
						Header:     make(http.Header),
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusInternalServerError,
					Body:       io.NopCloser(strings.NewReader("boom " + pw + " Authorization: Basic " + basicTok + " token=pTok1")),
					Header:     make(http.Header),
				}, nil
			}),
		}))
		_, err = sPostErr.PatroniSwitchover(context.Background(), &agentv1.PatroniSwitchover{Leader: "pg-node1", Candidate: "pg-node2"})
		if err == nil {
			t.Fatal("expected HTTP 500 error from POST")
		}
		assertNoSecrets(t, "patroni POST HTTP 500", err.Error(), pw, basicTok, "pTok1")
		sErr := newTestService(t, cfg, newFake(nil), WithHTTPClient(&http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/cluster" {
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(bytes.NewReader(fixture(t, "patroni_cluster.json"))),
						Header:     make(http.Header),
					}, nil
				}
				return nil, fmt.Errorf("dial failed %s Authorization: Basic %s", pw, basicTok)
			}),
		}))
		_, err = sErr.PatroniFailover(context.Background(), &agentv1.PatroniFailover{Candidate: "pg-node2"})
		if err == nil {
			t.Fatal("expected error")
		}
		assertNoSecrets(t, "patroni transport error", err.Error(), pw, basicTok)

		sHTTP := newTestService(t, cfg, newFake(nil), WithHTTPClient(&http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/cluster" {
					return &http.Response{
						StatusCode: http.StatusInternalServerError,
						Body:       io.NopCloser(strings.NewReader("fail " + pw + " " + basicTok + " password=pPass")),
						Header:     make(http.Header),
					}, nil
				}
				return nil, errors.New("unexpected")
			}),
		}))
		_, err = sHTTP.PatroniStatus(context.Background(), "")
		if err == nil {
			t.Fatal("expected HTTP 500 error")
		}
		assertNoSecrets(t, "patroni HTTP 500", err.Error(), pw, basicTok, "pPass")
		assertNoSecrets(t, "logs", logs.String(), pw, basicTok)
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestKeepalivedRollbackOnFailureAndCanceledCtx(t *testing.T) {
	oldCfg := goldenConfig()
	oldCfg.Instances[0].Priority = 100
	newCfg := goldenConfig()
	newCfg.Instances[0].Priority = 200
	oldBytes, err := RenderKeepalived(oldCfg, 16, false)
	if err != nil {
		t.Fatal(err)
	}
	oldState := []byte(`{"sha256":"old","config":{"routerId":"lb1"}}`)

	t.Run("canceled ctx during reload restores config state and reloads with uncanceled timeout", func(t *testing.T) {
		cfg, _ := keepalivedTestConfig(t, true)
		cfg.CommandTimeoutSeconds = 5
		if err := os.MkdirAll(filepath.Dir(cfg.Keepalived.ConfigPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(cfg.Keepalived.StatePath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfg.Keepalived.ConfigPath, oldBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfg.Keepalived.StatePath, oldState, 0o600); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		var mu sync.Mutex
		reloadCalls := 0
		var rbCtxErr error
		var rbHasDeadline bool
		var rbRemaining time.Duration
		var rbSawOldConfig bool

		r := funcRunner(func(callCtx context.Context, c Cmd, _ int) (RunResult, error) {
			if filepath.Base(c.Path) == "keepalived" {
				return RunResult{}, nil
			}
			mu.Lock()
			reloadCalls++
			n := reloadCalls
			mu.Unlock()
			if n == 1 {
				cancel()
				return RunResult{}, callCtx.Err()
			}
			rbCtxErr = callCtx.Err()
			dl, ok := callCtx.Deadline()
			rbHasDeadline = ok
			rbRemaining = time.Until(dl)
			cur, _ := os.ReadFile(cfg.Keepalived.ConfigPath)
			rbSawOldConfig = bytes.Equal(cur, oldBytes)
			return RunResult{}, nil
		})

		s := newTestService(t, cfg, r)
		_, err := s.KeepalivedRender(ctx, &agentv1.KeepalivedRender{Config: newCfg, Reload: true}, func(string) {})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if reloadCalls != 2 {
			t.Fatalf("reloadCalls = %d, want 2", reloadCalls)
		}
		if rbCtxErr != nil {
			t.Fatalf("rollback ctx was canceled: %v", rbCtxErr)
		}
		if !rbHasDeadline || rbRemaining <= 0 || rbRemaining > 5*time.Second {
			t.Fatalf("rollback deadline invalid: ok=%v remaining=%v", rbHasDeadline, rbRemaining)
		}
		if !rbSawOldConfig {
			t.Fatal("rollback reload ran before old config was restored")
		}
		gotCfg, err := os.ReadFile(cfg.Keepalived.ConfigPath)
		if err != nil || !bytes.Equal(gotCfg, oldBytes) {
			t.Fatalf("config not restored: err=%v got=%s", err, gotCfg)
		}
		if fi, err := os.Stat(cfg.Keepalived.ConfigPath); err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("restored config mode = %v err=%v", fi, err)
		}
		gotState, err := os.ReadFile(cfg.Keepalived.StatePath)
		if err != nil || !bytes.Equal(gotState, oldState) {
			t.Fatalf("state not restored: err=%v got=%s", err, gotState)
		}
		left, _ := filepath.Glob(filepath.Join(filepath.Dir(cfg.Keepalived.ConfigPath), ".keepalived.conf.zenitdeck-*"))
		if len(left) != 0 {
			t.Fatalf("leftover temp files: %v", left)
		}
	})

	t.Run("first write reload failure removes new config and state without rollback reload", func(t *testing.T) {
		cfg, _ := keepalivedTestConfig(t, true)
		ctx, cancel := context.WithCancel(context.Background())
		reloadCalls := 0
		r := funcRunner(func(callCtx context.Context, c Cmd, _ int) (RunResult, error) {
			if filepath.Base(c.Path) == "keepalived" {
				return RunResult{}, nil
			}
			reloadCalls++
			cancel()
			return RunResult{}, callCtx.Err()
		})
		s := newTestService(t, cfg, r)
		_, err := s.KeepalivedRender(ctx, &agentv1.KeepalivedRender{Config: newCfg, Reload: true}, func(string) {})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if reloadCalls != 1 {
			t.Fatalf("reloadCalls = %d, want 1 (no previous config to reload)", reloadCalls)
		}
		if fileExists(cfg.Keepalived.ConfigPath) {
			t.Fatal("new config should be removed on rollback")
		}
		if fileExists(cfg.Keepalived.StatePath) {
			t.Fatal("new state should be removed on rollback")
		}
	})

	t.Run("reload nonzero exit restores config and state and reloads", func(t *testing.T) {
		cfg, _ := keepalivedTestConfig(t, true)
		if err := os.MkdirAll(filepath.Dir(cfg.Keepalived.ConfigPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(cfg.Keepalived.StatePath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfg.Keepalived.ConfigPath, oldBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfg.Keepalived.StatePath, oldState, 0o600); err != nil {
			t.Fatal(err)
		}
		reloadCalls := 0
		r := funcRunner(func(_ context.Context, c Cmd, _ int) (RunResult, error) {
			if filepath.Base(c.Path) == "keepalived" {
				return RunResult{}, nil
			}
			reloadCalls++
			if reloadCalls == 1 {
				return RunResult{ExitCode: 1, Stderr: []byte("unit failed")}, nil
			}
			return RunResult{}, nil
		})
		s := newTestService(t, cfg, r)
		_, err := s.KeepalivedRender(context.Background(), &agentv1.KeepalivedRender{Config: newCfg, Reload: true}, func(string) {})
		if err == nil || !strings.Contains(err.Error(), "unit failed") {
			t.Fatalf("err = %v", err)
		}
		if reloadCalls != 2 {
			t.Fatalf("reloadCalls = %d, want 2", reloadCalls)
		}
		gotCfg, _ := os.ReadFile(cfg.Keepalived.ConfigPath)
		if !bytes.Equal(gotCfg, oldBytes) {
			t.Fatal("config not restored")
		}
		gotState, _ := os.ReadFile(cfg.Keepalived.StatePath)
		if !bytes.Equal(gotState, oldState) {
			t.Fatal("state not restored")
		}
	})

	t.Run("saveKeepalivedState failure restores config without reload", func(t *testing.T) {
		cfg, _ := keepalivedTestConfig(t, true)
		if err := os.MkdirAll(filepath.Dir(cfg.Keepalived.ConfigPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfg.Keepalived.ConfigPath, oldBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		reloadCalls := 0
		r := funcRunner(func(_ context.Context, c Cmd, _ int) (RunResult, error) {
			if filepath.Base(c.Path) == "keepalived" {
				// Force saveKeepalivedState to fail after oldState was checked as missing.
				if err := os.MkdirAll(cfg.Keepalived.StatePath, 0o700); err != nil {
					return RunResult{}, err
				}
				return RunResult{}, nil
			}
			reloadCalls++
			return RunResult{}, nil
		})
		s := newTestService(t, cfg, r)
		_, err := s.KeepalivedRender(context.Background(), &agentv1.KeepalivedRender{Config: newCfg, Reload: true}, func(string) {})
		if err == nil {
			t.Fatal("expected error from saveKeepalivedState")
		}
		if reloadCalls != 0 {
			t.Fatalf("reloadCalls = %d, want 0", reloadCalls)
		}
		gotCfg, _ := os.ReadFile(cfg.Keepalived.ConfigPath)
		if !bytes.Equal(gotCfg, oldBytes) {
			t.Fatal("config not restored after state save failure")
		}
	})
}

func TestConcurrentMutationsSerialized(t *testing.T) {
	track := func() (enter func(), leave func(), max func() int32) {
		var cur, peak atomic.Int32
		return func() {
				n := cur.Add(1)
				for {
					p := peak.Load()
					if n <= p || peak.CompareAndSwap(p, n) {
						break
					}
				}
				time.Sleep(15 * time.Millisecond)
			}, func() {
				cur.Add(-1)
			}, func() int32 {
				return peak.Load()
			}
	}

	t.Run("keepalived render", func(t *testing.T) {
		cfg, _ := keepalivedTestConfig(t, true)
		enter, leave, peak := track()
		r := funcRunner(func(_ context.Context, c Cmd, _ int) (RunResult, error) {
			if filepath.Base(c.Path) == "systemctl" {
				enter()
				defer leave()
			}
			return RunResult{}, nil
		})
		s := newTestService(t, cfg, r)
		var wg sync.WaitGroup
		errs := make(chan error, 4)
		for i := range 4 {
			wg.Add(1)
			go func(prio uint32) {
				defer wg.Done()
				k := goldenConfig()
				k.Instances[0].Priority = prio
				_, err := s.KeepalivedRender(context.Background(), &agentv1.KeepalivedRender{Config: k, Reload: true}, func(string) {})
				errs <- err
			}(uint32(100 + i))
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("KeepalivedRender: %v", err)
			}
		}
		if peak() != 1 {
			t.Fatalf("max concurrent keepalived mutations = %d, want 1", peak())
		}
		st, err := s.KeepalivedStatus(context.Background())
		if err != nil || !st.Managed {
			t.Fatalf("final keepalived state inconsistent: st=%v err=%v", st, err)
		}
	})

	t.Run("pve join and create and delnode", func(t *testing.T) {
		enter, leave, peak := track()
		r := funcRunner(func(_ context.Context, c Cmd, _ int) (RunResult, error) {
			switch c.Args[0] {
			case "status":
				return notClusteredRes, nil
			case "add", "create":
				enter()
				defer leave()
				return ok("ok"), nil
			default:
				return ok("ok"), nil
			}
		})
		s := newTestService(t, DefaultConfig(), r)
		var wg sync.WaitGroup
		errs := make(chan error, 4)
		for range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := s.PveJoin(context.Background(), &agentv1.PveJoin{PeerAddress: "10.0.0.1", UseSsh: true})
				errs <- err
			}()
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := s.PveCreate(context.Background(), &agentv1.PveCreate{ClusterName: "pve-prod"})
				errs <- err
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("pve op: %v", err)
			}
		}
		if peak() != 1 {
			t.Fatalf("max concurrent pve mutations = %d, want 1", peak())
		}
	})

	t.Run("ceph mark and purge", func(t *testing.T) {
		enter, leave, peak := track()
		tree := fixture(t, "ceph_osd_tree.json")
		r := funcRunner(func(_ context.Context, c Cmd, _ int) (RunResult, error) {
			joined := key(c)
			switch {
			case joined == "ceph osd tree --format json":
				return RunResult{Stdout: tree}, nil
			case joined == "ceph osd safe-to-destroy 2 --format json":
				return ok(`{"safe_to_destroy":[2]}`), nil
			case strings.HasPrefix(joined, "ceph osd out "), strings.HasPrefix(joined, "ceph osd in "), strings.HasPrefix(joined, "ceph osd purge "):
				enter()
				defer leave()
				return ok("ok"), nil
			default:
				return RunResult{ExitCode: 127, Stderr: []byte("unexpected " + joined)}, nil
			}
		})
		s := newTestService(t, DefaultConfig(), r)
		var wg sync.WaitGroup
		errs := make(chan error, 3)
		wg.Add(3)
		go func() {
			defer wg.Done()
			_, err := s.CephOsdMark(context.Background(), 2, false)
			errs <- err
		}()
		go func() {
			defer wg.Done()
			_, err := s.CephOsdMark(context.Background(), 2, true)
			errs <- err
		}()
		go func() {
			defer wg.Done()
			_, err := s.CephOsdPurge(context.Background(), &agentv1.CephOsdPurge{Id: 2, Confirm: "osd.2"}, func(string) {})
			errs <- err
		}()
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("ceph op: %v", err)
			}
		}
		if peak() != 1 {
			t.Fatalf("max concurrent ceph mutations = %d, want 1", peak())
		}
	})

	t.Run("patroni switchover and failover", func(t *testing.T) {
		enter, leave, peak := track()
		cluster := fixture(t, "patroni_cluster.json")
		cfg := DefaultConfig()
		cfg.Patroni.AllowedURLs = []string{"http://127.0.0.1:8008"}
		s := newTestService(t, cfg, newFake(nil), WithHTTPClient(&http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/cluster" {
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(bytes.NewReader(cluster)),
						Header:     make(http.Header),
					}, nil
				}
				enter()
				defer leave()
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader("ok")),
					Header:     make(http.Header),
				}, nil
			}),
		}))
		var wg sync.WaitGroup
		errs := make(chan error, 2)
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, err := s.PatroniSwitchover(context.Background(), &agentv1.PatroniSwitchover{Leader: "pg-node1", Candidate: "pg-node2"})
			errs <- err
		}()
		go func() {
			defer wg.Done()
			_, err := s.PatroniFailover(context.Background(), &agentv1.PatroniFailover{Candidate: "pg-node2"})
			errs <- err
		}()
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("patroni op: %v", err)
			}
		}
		if peak() != 1 {
			t.Fatalf("max concurrent patroni mutations = %d, want 1", peak())
		}
	})

	t.Run("redis sentinel failover", func(t *testing.T) {
		enter, leave, peak := track()
		r := funcRunner(func(_ context.Context, c Cmd, _ int) (RunResult, error) {
			enter()
			defer leave()
			return ok("OK\n"), nil
		})
		s := newTestService(t, DefaultConfig(), r)
		var wg sync.WaitGroup
		errs := make(chan error, 3)
		for range 3 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := s.RedisSentinelFailover(context.Background(), "mymaster")
				errs <- err
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("sentinel failover: %v", err)
			}
		}
		if peak() != 1 {
			t.Fatalf("max concurrent sentinel mutations = %d, want 1", peak())
		}
	})

	t.Run("canceled waiter does not block forever", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		r := funcRunner(func(_ context.Context, c Cmd, _ int) (RunResult, error) {
			if filepath.Base(c.Path) == "pvecm" {
				if c.Args[0] == "status" {
					return notClusteredRes, nil
				}
				close(started)
				<-release
				return ok("ok"), nil
			}
			return ok("OK\n"), nil
		})
		s := newTestService(t, DefaultConfig(), r)
		done := make(chan error, 1)
		go func() {
			_, err := s.PveJoin(context.Background(), &agentv1.PveJoin{PeerAddress: "10.0.0.1", UseSsh: true})
			done <- err
		}()
		<-started

		waitCtx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()
		_, err := s.PveJoin(waitCtx, &agentv1.PveJoin{PeerAddress: "10.0.0.2", UseSsh: true})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("waiter err = %v, want DeadlineExceeded", err)
		}

		// Unrelated tool is not blocked by pveMu.
		if _, err := s.RedisSentinelFailover(context.Background(), "mymaster"); err != nil {
			t.Fatalf("unrelated RedisSentinelFailover blocked or failed: %v", err)
		}
		close(release)
		if err := <-done; err != nil {
			t.Fatalf("first PveJoin: %v", err)
		}
	})
}

func TestOutputBounds(t *testing.T) {
	if got := clampOutputLimit(-10); got != 0 {
		t.Fatalf("clamp negative = %d", got)
	}
	if got := clampOutputLimit(maxOutputLimit + 100); got != maxOutputLimit {
		t.Fatalf("clamp huge = %d", got)
	}
	if got := clampOutputLimit(2048); got != 2048 {
		t.Fatalf("clamp normal = %d", got)
	}

	lb := &limitedBuffer{max: 16}
	if n, err := lb.Write(nil); n != 0 || err != nil || lb.Truncated() {
		t.Fatalf("empty write: n=%d err=%v trunc=%v", n, err, lb.Truncated())
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = lb.Write([]byte("0123456789"))
		}()
	}
	wg.Wait()
	if len(lb.Bytes()) != 16 || !lb.Truncated() {
		t.Fatalf("limitedBuffer len=%d trunc=%v", len(lb.Bytes()), lb.Truncated())
	}
	// Mutating returned slice must not mutate buffer.
	cp := lb.Bytes()
	cp[0] = 'Z'
	if lb.Bytes()[0] == 'Z' {
		t.Fatal("Bytes did not clone internal slice")
	}

	if _, err := os.Stat("/bin/sh"); err == nil {
		er := ExecRunner{}
		res, err := er.Run(context.Background(), Cmd{Path: "/bin/sh", Args: []string{"-c", "printf hello"}}, 0)
		if err != nil || len(res.Stdout) != 0 || !res.Truncated {
			t.Fatalf("max=0 non-empty: res=%+v err=%v", res, err)
		}
		res, err = er.Run(context.Background(), Cmd{Path: "/bin/sh", Args: []string{"-c", "true"}}, 0)
		if err != nil || len(res.Stdout) != 0 || res.Truncated {
			t.Fatalf("max=0 empty: res=%+v err=%v", res, err)
		}
		res, err = er.Run(context.Background(), Cmd{Path: "/bin/sh", Args: []string{"-c", "printf hello"}}, -5)
		if err != nil || len(res.Stdout) != 0 || !res.Truncated {
			t.Fatalf("max=-5: res=%+v err=%v", res, err)
		}
	}

	// Custom runner that ignores maxOutput: Service must still cap Output/TestOutput.
	cfg, _ := keepalivedTestConfig(t, true)
	cfg.MaxOutputBytes = 1024
	big := bytes.Repeat([]byte("A"), 2048)
	r := funcRunner(func(_ context.Context, c Cmd, _ int) (RunResult, error) {
		if filepath.Base(c.Path) == "pvecm" && c.Args[0] == "status" {
			return notClusteredRes, nil
		}
		return RunResult{Stdout: big, Stderr: big}, nil
	})
	s := newTestService(t, cfg, r)
	pveRes, err := s.PveJoin(context.Background(), &agentv1.PveJoin{PeerAddress: "10.0.0.1", UseSsh: true})
	if err != nil {
		t.Fatalf("PveJoin: %v", err)
	}
	if len(pveRes.Output) != 1024 || !pveRes.Truncated {
		t.Fatalf("PveJoin output len=%d trunc=%v", len(pveRes.Output), pveRes.Truncated)
	}
	kaRes, err := s.KeepalivedRender(context.Background(), &agentv1.KeepalivedRender{Config: goldenConfig(), DryRun: true}, func(string) {})
	if err != nil {
		t.Fatalf("KeepalivedRender: %v", err)
	}
	if len(kaRes.TestOutput) != 1024 {
		t.Fatalf("KeepalivedRender TestOutput len=%d, want 1024", len(kaRes.TestOutput))
	}
}
