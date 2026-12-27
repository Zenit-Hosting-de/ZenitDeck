package dbconn

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	neturl "net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/config"
)

// startMockPG starts a TCP listener that speaks just enough of the PostgreSQL
// v3 startup handshake to reply with an ErrorResponse (or hang / close).
func startMockPG(t *testing.T, handle func(net.Conn)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				handle(c)
			}()
		}
	}()
	return ln.Addr().String()
}

func readPGStartup(c net.Conn) error {
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	var hdr [8]byte
	if _, err := io.ReadFull(c, hdr[:]); err != nil {
		return err
	}
	length := int(binary.BigEndian.Uint32(hdr[:4]))
	code := binary.BigEndian.Uint32(hdr[4:8])
	if code == 80877103 { // SSLRequest
		if _, err := c.Write([]byte{'N'}); err != nil {
			return err
		}
		if _, err := io.ReadFull(c, hdr[:]); err != nil {
			return err
		}
		length = int(binary.BigEndian.Uint32(hdr[:4]))
	}
	if length < 8 || length > 64*1024 {
		return fmt.Errorf("unexpected startup length %d", length)
	}
	rest := make([]byte, length-8)
	_, err := io.ReadFull(c, rest)
	return err
}

func writePGError(c net.Conn, sqlState, message, detail string) {
	var body []byte
	field := func(kind byte, val string) {
		body = append(body, kind)
		body = append(body, val...)
		body = append(body, 0)
	}
	field('S', "FATAL")
	field('V', "FATAL")
	field('C', sqlState)
	field('M', message)
	if detail != "" {
		field('D', detail)
	}
	body = append(body, 0)
	var msg []byte
	msg = append(msg, 'E')
	msg = binary.BigEndian.AppendUint32(msg, uint32(len(body)+4))
	msg = append(msg, body...)
	_, _ = c.Write(msg)
}

func TestOpenScrubsParseError(t *testing.T) {
	secret := "UltraSecretPass99"
	rawURL := "postgres://alice:" + secret + "@127.0.0.1:notaport/zd"
	_, err := Open(context.Background(), rawURL, 2)
	if err == nil {
		t.Fatal("expected parse error")
	}
	if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), rawURL) {
		t.Fatalf("parse error leaked secret: %q", err.Error())
	}
}

func TestOpenCanceledContext(t *testing.T) {
	secret := "CancelSecretPass42"
	rawURL := "postgres://alice:" + secret + "@127.0.0.1:1/zd?sslmode=disable"
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := Open(ctx, rawURL, 2)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), rawURL) {
		t.Fatalf("canceled error leaked secret: %q", err.Error())
	}
}

func TestOpenUnreachableScrubsAndStripsConnectError(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	secret := "RefusedSecretPass77"
	rawURL := fmt.Sprintf("postgres://alice:%s@%s/zd?sslmode=disable", secret, addr)
	_, err = Open(context.Background(), rawURL, 2)
	if err == nil {
		t.Fatal("expected connect error")
	}
	if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), rawURL) {
		t.Fatalf("error leaked secret: %q", err.Error())
	}
	var ce *pgconn.ConnectError
	if errors.As(err, &ce) {
		t.Fatal("returned error retained *pgconn.ConnectError containing Config.Password")
	}
}

func TestOpenPingErrorScrubsPostgresResponse(t *testing.T) {
	secret := "PingSecret!Pass88"
	encoded := neturl.QueryEscape(secret)
	addr := startMockPG(t, func(c net.Conn) {
		if err := readPGStartup(c); err != nil {
			return
		}
		writePGError(c, "42501",
			"auth failed for "+secret+" at postgres://alice:"+encoded+"@db/zd",
			"dsn password='"+secret+"' sslpassword=KeyPass123")
	})

	rawURL := fmt.Sprintf("postgres://alice:%s@%s/zd?sslmode=disable", encoded, addr)
	_, err := Open(context.Background(), rawURL, 2)
	if err == nil {
		t.Fatal("expected ping error")
	}
	for _, leak := range []string{secret, encoded, rawURL, "KeyPass123"} {
		if strings.Contains(err.Error(), leak) {
			t.Fatalf("error leaked %q: %q", leak, err.Error())
		}
	}
	var ce *pgconn.ConnectError
	if errors.As(err, &ce) {
		t.Fatal("returned error retained *pgconn.ConnectError")
	}
	if !InsufficientPrivilege(err) {
		t.Fatalf("expected InsufficientPrivilege (42501) to be preserved: %v", err)
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		t.Fatalf("expected scrubbed *pgconn.PgError: %v", err)
	}
	for _, leak := range []string{secret, encoded, "KeyPass123"} {
		if strings.Contains(pgErr.Message, leak) || strings.Contains(pgErr.Detail, leak) {
			t.Fatalf("PgError leaked %q: msg=%q detail=%q", leak, pgErr.Message, pgErr.Detail)
		}
	}
}

func TestOpenPingTimeoutAndCleanup(t *testing.T) {
	t.Run("hanging server respects context deadline", func(t *testing.T) {
		done := make(chan struct{})
		t.Cleanup(func() { close(done) })
		addr := startMockPG(t, func(c net.Conn) {
			<-done
		})
		secret := "TimeoutSecret123"
		rawURL := fmt.Sprintf("postgres://alice:%s@%s/zd?sslmode=disable", secret, addr)
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, err := Open(ctx, rawURL, 2)
		if err == nil {
			t.Fatal("expected timeout error")
		}
		if time.Since(start) > 2*time.Second {
			t.Fatalf("Open took too long: %v", time.Since(start))
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want context.DeadlineExceeded", err)
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("timeout error leaked secret: %q", err.Error())
		}
	})

	t.Run("immediate close cleans up pool cleanly", func(t *testing.T) {
		addr := startMockPG(t, func(c net.Conn) {})
		rawURL := fmt.Sprintf("postgres://alice:ClosedSecret12@%s/zd?sslmode=disable", addr)
		pool, err := Open(context.Background(), rawURL, 2)
		if err == nil || pool != nil {
			t.Fatalf("expected nil pool and error, got %v, %v", pool, err)
		}
		if strings.Contains(err.Error(), "ClosedSecret12") {
			t.Fatalf("error leaked secret: %q", err.Error())
		}
	})
}

func TestTimeoutBoundHelpers(t *testing.T) {
	cc := &pgx.ConnConfig{}
	cc.ConnectTimeout = 0
	applyConnectTimeoutBounds(cc)
	if cc.ConnectTimeout != defaultConnectTimeout {
		t.Fatalf("zero timeout = %v, want %v", cc.ConnectTimeout, defaultConnectTimeout)
	}
	cc.ConnectTimeout = 10 * time.Hour
	applyConnectTimeoutBounds(cc)
	if cc.ConnectTimeout != maxConnectTimeout {
		t.Fatalf("huge timeout = %v, want %v", cc.ConnectTimeout, maxConnectTimeout)
	}
	cc.ConnectTimeout = 3 * time.Second
	applyConnectTimeoutBounds(cc)
	if cc.ConnectTimeout != 3*time.Second {
		t.Fatalf("valid timeout modified: %v", cc.ConnectTimeout)
	}

	ctx, cancel := withDefaultTimeout(context.Background(), time.Second)
	defer cancel()
	if _, ok := ctx.Deadline(); !ok {
		t.Fatal("expected default deadline")
	}

	existing := time.Now().Add(50 * time.Millisecond)
	parent, pcancel := context.WithDeadline(context.Background(), existing)
	defer pcancel()
	gotCtx, gcancel := withDefaultTimeout(parent, time.Minute)
	defer gcancel()
	got, ok := gotCtx.Deadline()
	if !ok || !got.Equal(existing) {
		t.Fatalf("deadline = %v (%v), want %v", got, ok, existing)
	}
}

func TestRuntimeRole(t *testing.T) {
	tests := []struct {
		name    string
		url     string
		want    string
		wantErr bool
		secret  string
	}{
		{name: "valid", url: "postgres://zd_app:pw@127.0.0.1:5432/zd", want: "zd_app"},
		{name: "invalid url scrubs password", url: "postgres://zd_app:SecretRolePW@127.0.0.1:badport/zd", wantErr: true, secret: "SecretRolePW"},
		{name: "missing user", url: "host=/nonexistent dbname=zd", want: "", wantErr: false}, // libpq may supply OS user
		{name: "nul user", url: "postgres://zd%00app:pw@127.0.0.1:5432/zd", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := RuntimeRole(tt.url)
			if tt.name == "missing user" {
				// On environments without USER, RuntimeRole errors cleanly.
				if err != nil && !strings.Contains(err.Error(), "no user") {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr = %v", err, tt.wantErr)
			}
			if tt.wantErr && tt.secret != "" && strings.Contains(err.Error(), tt.secret) {
				t.Fatalf("error leaked secret: %q", err.Error())
			}
			if !tt.wantErr && got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestMigrateErrorPathsScrubSecrets(t *testing.T) {
	migSecret := "MigrationSecret99"
	appSecret := "RuntimeAppSecret88"

	t.Run("no migration url", func(t *testing.T) {
		err := Migrate(context.Background(), config.Config{DB: config.DBConfig{URL: "postgres://app:" + appSecret + "@127.0.0.1/zd"}}, nil)
		if err == nil || strings.Contains(err.Error(), appSecret) {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("invalid runtime url", func(t *testing.T) {
		err := Migrate(context.Background(), config.Config{DB: config.DBConfig{
			URL:          "postgres://app:" + appSecret + "@127.0.0.1:badport/zd",
			MigrationURL: "postgres://owner:" + migSecret + "@127.0.0.1:5432/zd",
		}}, nil)
		if err == nil || strings.Contains(err.Error(), appSecret) || strings.Contains(err.Error(), migSecret) {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("mock server echoes both passwords", func(t *testing.T) {
		addr := startMockPG(t, func(c net.Conn) {
			if err := readPGStartup(c); err != nil {
				return
			}
			writePGError(c, "28P01", "bad creds "+migSecret+" and "+appSecret, "")
		})
		err := Migrate(context.Background(), config.Config{DB: config.DBConfig{
			URL:          fmt.Sprintf("postgres://app:%s@%s/zd?sslmode=disable", appSecret, addr),
			MigrationURL: fmt.Sprintf("postgres://owner:%s@%s/zd?sslmode=disable", migSecret, addr),
		}}, nil)
		if err == nil {
			t.Fatal("expected error")
		}
		if strings.Contains(err.Error(), migSecret) || strings.Contains(err.Error(), appSecret) {
			t.Fatalf("Migrate leaked secret: %q", err.Error())
		}
		var ce *pgconn.ConnectError
		if errors.As(err, &ce) {
			t.Fatal("Migrate retained *pgconn.ConnectError")
		}
	})
}

func TestApplyMigrationsNilPool(t *testing.T) {
	if err := ApplyMigrations(context.Background(), nil, nil); err == nil {
		t.Fatal("expected error for nil pool")
	}
}

type fakeTxBeginner struct {
	begin func(ctx context.Context) (pgx.Tx, error)
}

func (f fakeTxBeginner) Begin(ctx context.Context) (pgx.Tx, error) {
	return f.begin(ctx)
}

func TestGrantRuntimeValidationAndScrubbing(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := GrantRuntime(context.Background(), nil, "zd_app", log); err == nil {
		t.Fatal("expected error for nil db")
	}
	if err := GrantRuntime(context.Background(), fakeTxBeginner{}, "", log); err == nil {
		t.Fatal("expected error for empty role")
	}
	if err := GrantRuntime(context.Background(), fakeTxBeginner{}, "zd\x00app", log); err == nil {
		t.Fatal("expected error for NUL role")
	}

	var sawDeadline bool
	db := fakeTxBeginner{begin: func(ctx context.Context) (pgx.Tx, error) {
		_, sawDeadline = ctx.Deadline()
		return nil, fmt.Errorf("begin failed: postgres://owner:TopSecretPW@db/zd password='AnotherSecret' %w",
			&pgconn.PgError{Code: "42501", Message: "denied for password=InlinePW"})
	}}
	err := GrantRuntime(context.Background(), db, "zd_app", nil)
	if err == nil {
		t.Fatal("expected error")
	}
	if !sawDeadline {
		t.Fatal("expected GrantRuntime to apply a default deadline")
	}
	for _, leak := range []string{"TopSecretPW", "AnotherSecret", "InlinePW"} {
		if strings.Contains(err.Error(), leak) {
			t.Fatalf("GrantRuntime leaked %q: %q", leak, err.Error())
		}
	}
	if !InsufficientPrivilege(err) {
		t.Fatalf("expected InsufficientPrivilege to be preserved: %v", err)
	}
}

func TestScrubErrorURLAndKVForms(t *testing.T) {
	cases := []struct {
		name   string
		rawURL string
		input  error
		leaks  []string
	}{
		{
			name:   "uri password with special chars",
			rawURL: "postgresql://user:p%40ss%2Fword@db:5432/zd?sslpassword=keySecret",
			input:  errors.New("dial postgresql://user:p%40ss%2Fword@db:5432/zd failed: p@ss/word keySecret"),
			leaks:  []string{"p%40ss%2Fword", "p@ss/word", "keySecret"},
		},
		{
			name:   "empty user short password in uri",
			rawURL: "postgres://:xy@db:5432/zd",
			input:  errors.New("connect postgres://:xy@db:5432/zd failed"),
			leaks:  []string{":xy@"},
		},
		{
			name:   "dsn quoted password",
			rawURL: `user=alice password="it\"s secret" host=db`,
			input:  errors.New(`bad dsn password="it\"s secret" or it"s secret`),
			leaks:  []string{`it\"s secret`, `it"s secret`},
		},
		{
			name:   "url.Error stripped",
			rawURL: "postgres://alice:URLErrSecret@db/zd",
			input:  &neturl.Error{Op: "parse", URL: "postgres://alice:URLErrSecret@db/zd", Err: context.DeadlineExceeded},
			leaks:  []string{"URLErrSecret"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sc := secretsFromURL(tc.rawURL)
			got := scrubError(tc.input, sc)
			for _, leak := range tc.leaks {
				if strings.Contains(got.Error(), leak) {
					t.Fatalf("scrubError leaked %q: %q", leak, got.Error())
				}
			}
			var ue *neturl.Error
			if errors.As(got, &ue) {
				t.Fatal("scrubError retained *net/url.Error")
			}
			if tc.name == "url.Error stripped" && !errors.Is(got, context.DeadlineExceeded) {
				t.Fatalf("expected context.DeadlineExceeded to be preserved: %v", got)
			}
		})
	}

	// Short bare password (<4 chars) should not corrupt unrelated text.
	sc := secretsFromURL("postgres://alice:ab@db/zd")
	err := errors.New("database unreachable")
	if got := scrubError(err, sc); !errors.Is(got, err) {
		t.Fatalf("short bare secret unexpectedly altered clean error: %v", got)
	}
}

func TestScrubDelimiterBearingPasswords(t *testing.T) {
	cases := []struct {
		name  string
		pw    string
		input string
	}{
		{
			name:  "password with @ in URL",
			pw:    "p@ss@word9",
			input: "connect postgres://alice:p@ss@word9@otherhost:5432/zd failed: p@ss@word9",
		},
		{
			name:  "password with & in DSN",
			pw:    "pa&ss&word9",
			input: "connect user=alice password=pa&ss&word9 host=db failed",
		},
		{
			name:  "password with ; in DSN",
			pw:    "pa;ss;word9",
			input: "connect user=alice password=pa;ss;word9 host=db failed",
		},
		{
			name:  "password with ) in DSN",
			pw:    "pa)ss)word9",
			input: "connect (password=pa)ss)word9) failed",
		},
		{
			name:  "password with , in DSN",
			pw:    "pa,ss,word9",
			input: "connect password=pa,ss,word9,host=db failed",
		},
		{
			name:  "urlCredRe stops at path/query/fragment/quote",
			pw:    "notconfigured",
			input: `dial postgres://alice:InlineSecret@db/zd?next=foo@bar`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var sc secretSet
			if tc.name == "urlCredRe stops at path/query/fragment/quote" {
				got := sc.scrub(tc.input)
				if strings.Contains(got, "InlineSecret") {
					t.Fatalf("urlCredRe leaked InlineSecret: %q", got)
				}
				if !strings.Contains(got, "next=foo@bar") {
					t.Fatalf("urlCredRe over-matched past query delimiter: %q", got)
				}
				return
			}
			sc.addPassword(tc.pw)
			sc = sc.finalize()
			got := sc.scrub(tc.input)
			if strings.Contains(got, tc.pw) {
				t.Fatalf("scrub leaked %q: %q", tc.pw, got)
			}
			if strings.Contains(got, "ss&word9") || strings.Contains(got, "ss;word9") ||
				strings.Contains(got, "ss)word9") || strings.Contains(got, "ss,word9") ||
				strings.Contains(got, "ss@word9") {
				t.Fatalf("scrub left trailing password fragment: %q", got)
			}
		})
	}
}
