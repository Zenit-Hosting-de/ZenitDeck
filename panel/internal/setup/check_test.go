package setup

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/crypto"
)

// findingFor returns the findings of one check.
func findingsFor(fs []Finding, check string) []Finding {
	var out []Finding
	for _, f := range fs {
		if f.Check == check {
			out = append(out, f)
		}
	}
	return out
}

func hasFinding(fs []Finding, check string, level Level, substr string) bool {
	for _, f := range findingsFor(fs, check) {
		if f.Level == level && strings.Contains(f.Message, substr) {
			return true
		}
	}
	return false
}

func writeReleases(t *testing.T, dir, version string) {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "agent", version), 0o750); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"release.pub":                      string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})),
		"agent/latest":                     version + "\n",
		"agent/" + version + "/SHA256SUMS": strings.Repeat("0", 64) + "  zenitdeck-agent-linux-amd64\n",
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(name)), []byte(data), 0o640); err != nil {
			t.Fatal(err)
		}
	}
}

func writeCert(t *testing.T, dir, host string, notAfter time.Time) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: host}, DNSNames: []string{host},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: notAfter}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kder, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	cert, keyFile := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	if err := os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kder}), 0o640); err != nil {
		t.Fatal(err)
	}
	return cert, keyFile
}

func TestCheckFiles(t *testing.T) {
	key, err := crypto.GenerateKEKString()
	if err != nil {
		t.Fatal(err)
	}
	type fixture struct {
		dir string
		cfg config.Config
		o   CheckOptions
	}
	base := func(t *testing.T) fixture {
		dir := t.TempDir()
		cfg := config.Default()
		cfg.PublicURL = "https://deck.example.org"
		cfg.ReleasesDir = filepath.Join(dir, "releases")
		cfg.Secrets.MasterKeyFile = filepath.Join(dir, "master.key")
		if err := os.WriteFile(cfg.Secrets.MasterKeyFile, []byte(key+"\n"), 0o640); err != nil {
			t.Fatal(err)
		}
		writeReleases(t, cfg.ReleasesDir, "v1.2.3")
		cert, keyFile := writeCert(t, dir, "deck.example.org", time.Now().Add(90*24*time.Hour))
		cfg.HTTP.TLSCertFile, cfg.HTTP.TLSKeyFile = cert, keyFile
		return fixture{dir: dir, cfg: cfg}
	}
	tests := []struct {
		name   string
		modify func(t *testing.T, f *fixture)
		check  string
		level  Level
		substr string
	}{
		{"master key ok", nil, "master key", LevelOK, "mode 0640"},
		{"master key world readable", func(t *testing.T, f *fixture) {
			_ = os.Chmod(f.cfg.Secrets.MasterKeyFile, 0o644)
		}, "master key", LevelError, "all users"},
		{"master key invalid", func(t *testing.T, f *fixture) {
			_ = os.WriteFile(f.cfg.Secrets.MasterKeyFile, []byte("short"), 0o600)
		}, "master key", LevelError, "master key"},
		{"master key from env", func(t *testing.T, f *fixture) {
			f.cfg.Secrets.MasterKey = key
		}, "master key", LevelWarn, "prefer secrets.master_key_file"},
		{"no master key", func(t *testing.T, f *fixture) {
			f.cfg.Secrets.MasterKeyFile = ""
		}, "master key", LevelError, "no master key"},
		{"env file group writable", func(t *testing.T, f *fixture) {
			f.o.EnvPath = filepath.Join(f.dir, "panel.env")
			_ = os.WriteFile(f.o.EnvPath, []byte("X=1\n"), 0o660)
			_ = os.Chmod(f.o.EnvPath, 0o660)
		}, "environment file", LevelError, "group write"},
		{"migration env root only", func(t *testing.T, f *fixture) {
			f.o.MigrationEnvPath = filepath.Join(f.dir, "migrate.env")
			_ = os.WriteFile(f.o.MigrationEnvPath, []byte("X=1\n"), 0o600)
		}, "migration env", LevelOK, "migrate.env"},
		{"migration env group readable", func(t *testing.T, f *fixture) {
			f.o.MigrationEnvPath = filepath.Join(f.dir, "migrate.env")
			_ = os.WriteFile(f.o.MigrationEnvPath, []byte("X=1\n"), 0o640)
			_ = os.Chmod(f.o.MigrationEnvPath, 0o640)
		}, "migration env", LevelError, "expected 0600"},
		{"owner url in panel.env", func(t *testing.T, f *fixture) {
			f.o.EnvPath = filepath.Join(f.dir, "panel.env")
			_ = os.WriteFile(f.o.EnvPath, []byte("ZENITDECK_DATABASE_URL=postgres://app@h/db\nZENITDECK_MIGRATION_DATABASE_URL=postgres://owner:pw@h/db\n"), 0o640)
		}, "environment file", LevelWarn, "readable by the panel user"},
		{"migration env missing", func(t *testing.T, f *fixture) {
			f.o.MigrationEnvPath = filepath.Join(f.dir, "nope.env")
		}, "migration env", LevelError, "no such file"},
		{"config world writable", func(t *testing.T, f *fixture) {
			f.o.ConfigPath = filepath.Join(f.dir, "panel.json")
			_ = os.WriteFile(f.o.ConfigPath, []byte("{}"), 0o600)
			_ = os.Chmod(f.o.ConfigPath, 0o666)
		}, "config", LevelError, "writable by all"},
		{"releases ok", nil, "releases", LevelOK, "agent v1.2.3"},
		{"releases missing", func(t *testing.T, f *fixture) {
			f.cfg.ReleasesDir = filepath.Join(f.dir, "empty")
		}, "releases", LevelError, "releases import"},
		{"pinned version missing", func(t *testing.T, f *fixture) {
			f.cfg.AgentVersion = "v9.9.9"
		}, "releases", LevelError, "not present"},
		{"certificate ok", nil, "tls", LevelOK, "valid until"},
		{"certificate wrong host", func(t *testing.T, f *fixture) {
			f.cfg.PublicURL = "https://other.example.org"
		}, "tls", LevelError, "does not cover other.example.org"},
		{"certificate expiring", func(t *testing.T, f *fixture) {
			f.cfg.HTTP.TLSCertFile, f.cfg.HTTP.TLSKeyFile = writeCert(t, f.dir, "deck.example.org", time.Now().Add(5*24*time.Hour))
		}, "tls", LevelWarn, "expires"},
		{"internal certificate", func(t *testing.T, f *fixture) {
			f.cfg.HTTP.TLSCertFile, f.cfg.HTTP.TLSKeyFile = "", ""
		}, "tls", LevelWarn, "internal CA"},
		{"insecure on all interfaces", func(t *testing.T, f *fixture) {
			f.cfg.HTTP.Insecure, f.cfg.HTTP.Listen = true, ":8080"
		}, "tls", LevelWarn, "plain HTTP"},
		{"insecure without trusted proxies", func(t *testing.T, f *fixture) {
			f.cfg.HTTP.Insecure, f.cfg.HTTP.Listen = true, "127.0.0.1:8080"
		}, "tls", LevelWarn, "trusted_proxies"},
		{"public url with trailing slash and port", func(t *testing.T, f *fixture) {
			f.cfg.PublicURL = "https://deck.example.org:8443/"
		}, "tls", LevelOK, "valid until"},
		{"public url http scrubs credentials", func(t *testing.T, f *fixture) {
			f.cfg.PublicURL = "http://admin:supersecret@deck.example.org"
		}, "public url", LevelWarn, "[redacted]@deck.example.org"},
		{"certificate not yet valid", func(t *testing.T, f *fixture) {
			f.o.Now = func() time.Time { return time.Now().Add(-24 * time.Hour) }
		}, "tls", LevelError, "not valid until"},
		{"config symlink refused", func(t *testing.T, f *fixture) {
			target := filepath.Join(f.dir, "real.json")
			_ = os.WriteFile(target, []byte("{}"), 0o640)
			f.o.ConfigPath = filepath.Join(f.dir, "link.json")
			_ = os.Symlink(target, f.o.ConfigPath)
		}, "config", LevelError, "symlink"},
		{"env symlink refused", func(t *testing.T, f *fixture) {
			target := filepath.Join(f.dir, "real.env")
			_ = os.WriteFile(target, []byte("X=1\n"), 0o640)
			f.o.EnvPath = filepath.Join(f.dir, "link.env")
			_ = os.Symlink(target, f.o.EnvPath)
		}, "environment file", LevelError, "symlink"},
		{"migration env symlink refused", func(t *testing.T, f *fixture) {
			target := filepath.Join(f.dir, "real-mig.env")
			_ = os.WriteFile(target, []byte("X=1\n"), 0o600)
			f.o.MigrationEnvPath = filepath.Join(f.dir, "link-mig.env")
			_ = os.Symlink(target, f.o.MigrationEnvPath)
		}, "migration env", LevelError, "symlink"},
		{"master key symlink refused", func(t *testing.T, f *fixture) {
			link := filepath.Join(f.dir, "link.key")
			_ = os.Symlink(f.cfg.Secrets.MasterKeyFile, link)
			f.cfg.Secrets.MasterKeyFile = link
		}, "master key", LevelError, "symlink"},
		{"releases SHA256SUMS symlink refused", func(t *testing.T, f *fixture) {
			sums := filepath.Join(f.cfg.ReleasesDir, "agent", "v1.2.3", "SHA256SUMS")
			orig := filepath.Join(f.dir, "orig-sums")
			_ = os.Rename(sums, orig)
			_ = os.Symlink(orig, sums)
		}, "releases", LevelError, "not a regular file"},
		{"master key fifo refused", func(t *testing.T, f *fixture) {
			fifo := filepath.Join(f.dir, "fifo.key")
			if err := syscall.Mkfifo(fifo, 0o600); err != nil {
				t.Skipf("mkfifo: %v", err)
			}
			f.cfg.Secrets.MasterKeyFile = fifo
		}, "master key", LevelError, "not a regular file"},
		{"certbot style tls key symlink accepted", func(t *testing.T, f *fixture) {
			link := filepath.Join(f.dir, "live-privkey.pem")
			_ = os.Symlink(f.cfg.HTTP.TLSKeyFile, link)
			f.cfg.HTTP.TLSKeyFile = link
		}, "tls", LevelOK, "valid until"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := base(t)
			if tt.modify != nil {
				tt.modify(t, &f)
			}
			got := CheckFiles(f.cfg, f.o)
			if !hasFinding(got, tt.check, tt.level, tt.substr) {
				t.Fatalf("no %s finding %q for %q in %+v", tt.level, tt.substr, tt.check, findingsFor(got, tt.check))
			}
			if tt.modify == nil && Failed(got) {
				t.Fatalf("baseline has errors: %+v", got)
			}
		})
	}
}

func TestEmbeddedSchemaVersion(t *testing.T) {
	v, err := EmbeddedSchemaVersion()
	if err != nil || v < 20 {
		t.Fatalf("EmbeddedSchemaVersion = %d, %v", v, err)
	}
}

type staticErrRow struct{ err error }

func (r staticErrRow) QueryRow(context.Context, string, ...any) pgx.Row {
	return errScanRow{err: r.err}
}

type errScanRow struct{ err error }

func (r errScanRow) Scan(...any) error { return r.err }

func TestCheckDatabaseAndRolesScrubSecrets(t *testing.T) {
	ctx := context.Background()
	rawErrs := []string{
		"failed connecting to postgres://owner:s3cr3tPass@db.internal:5432/zenitdeck?sslmode=disable",
		"cannot parse postgresql://owner:p@ssword!@db/zenitdeck",
		"bad url postgres://owner:truncpass",
		"dsn failed: host=db user=owner password=mySuperSecretPassword dbname=zenitdeck",
		"env ZENITDECK_MIGRATION_DATABASE_URL='postgres://owner:envPass@db/zenitdeck'",
		"PGPASSWORD=\"pgEnvSecret\" connection refused",
	}
	secrets := []string{"s3cr3tPass", "p@ssword!", "truncpass", "mySuperSecretPassword", "envPass", "pgEnvSecret"}
	for _, msg := range rawErrs {
		row := staticErrRow{err: errors.New(msg)}
		dbFindings := CheckDatabase(ctx, row)
		roleRuntime := CheckRoles(ctx, row, nil)
		for _, f := range append(dbFindings, roleRuntime...) {
			for _, sec := range secrets {
				if strings.Contains(f.Message, sec) {
					t.Fatalf("finding leaked secret %q in %q", sec, f.Message)
				}
			}
		}
	}
	// Migration role error path.
	okRow := okRoleRow{}
	for _, msg := range rawErrs {
		findings := CheckRoles(ctx, okRow, staticErrRow{err: errors.New(msg)})
		for _, f := range findings {
			for _, sec := range secrets {
				if strings.Contains(f.Message, sec) {
					t.Fatalf("migration role finding leaked secret %q in %q", sec, f.Message)
				}
			}
		}
	}
}

type okRoleRow struct{}

func (okRoleRow) QueryRow(context.Context, string, ...any) pgx.Row { return okRoleScan{} }

type okRoleScan struct{}

func (okRoleScan) Scan(dest ...any) error {
	*(dest[0].(*string)) = "app"
	*(dest[1].(*bool)) = false
	*(dest[2].(*bool)) = false
	*(dest[3].(*bool)) = false
	*(dest[4].(*int)) = 0
	return nil
}

func TestScrubSecretsAndURL(t *testing.T) {
	if got := scrubURL("https://admin:topsecret@deck.example.org/login?token=abc&next=/"); strings.Contains(got, "topsecret") || strings.Contains(got, "abc") {
		t.Fatalf("scrubURL leaked secret: %q", got)
	}
	if got := scrubURL("postgres://owner:pw@db/zenitdeck"); got != "postgres://[redacted]" {
		t.Fatalf("scrubURL postgres = %q", got)
	}
	if got := scrubSecrets("api_key: \"key123\" sslpassword='tlssecret'"); strings.Contains(got, "key123") || strings.Contains(got, "tlssecret") {
		t.Fatalf("scrubSecrets leaked secret: %q", got)
	}
	if got := scrubSecrets("plain harmless error"); got != "plain harmless error" {
		t.Fatalf("scrubSecrets modified harmless text: %q", got)
	}
}

// TestCheckDatabase runs against TimescaleDB (the supported database).
func TestCheckDatabase(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test (docker) skipped in -short mode")
	}
	testcontainers.SkipIfProviderIsNotHealthy(t)
	ctx := context.Background()
	ctr, err := postgres.Run(ctx, "timescale/timescaledb:2.17.2-pg16",
		postgres.WithDatabase("zenitdeck"), postgres.WithUsername("zenitdeck"), postgres.WithPassword("zenitdeck"),
		postgres.BasicWaitStrategies())
	testcontainers.CleanupContainer(t, ctr)
	if err != nil {
		t.Skipf("start timescaledb (image not available?): %v", err)
	}
	dsn, err := ctr.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	want, err := EmbeddedSchemaVersion()
	if err != nil {
		t.Fatal(err)
	}
	exec := func(sql string) {
		t.Helper()
		if _, err := conn.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	// The image's init script creates the extension in the default
	// database; start from a state without it.
	exec("DROP EXTENSION IF EXISTS timescaledb CASCADE")
	steps := []struct {
		name   string
		setup  string
		check  string
		level  Level
		substr string
	}{
		{"server version", "", "database", LevelOK, "PostgreSQL 16"},
		{"extension available", "", "timescaledb", LevelWarn, "CREATE EXTENSION"},
		{"empty schema", "", "schema", LevelWarn, "empty database"},
		{"extension created", "CREATE EXTENSION timescaledb", "timescaledb", LevelOK, "installed"},
		{"pending migrations", "CREATE TABLE goose_db_version (id serial, version_id bigint, is_applied boolean); INSERT INTO goose_db_version (version_id, is_applied) VALUES (0, true), (1, true)",
			"schema", LevelWarn, "applies migrations"},
		{"current", fmt.Sprintf("INSERT INTO goose_db_version (version_id, is_applied) VALUES (%d, true)", want), "schema", LevelOK, "schema version"},
		{"newer than binary", fmt.Sprintf("INSERT INTO goose_db_version (version_id, is_applied) VALUES (%d, true)", want+1), "schema", LevelError, "newer than this binary"},
	}
	for _, s := range steps {
		t.Run(s.name, func(t *testing.T) {
			if s.setup != "" {
				exec(s.setup)
			}
			got := CheckDatabase(ctx, conn)
			if !hasFinding(got, s.check, s.level, s.substr) {
				t.Fatalf("no %s finding %q for %q in %+v", s.level, s.substr, s.check, got)
			}
		})
	}
}
