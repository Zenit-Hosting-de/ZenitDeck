package backups

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Database dumps are plain SQL (pg_dump --format=plain, mysqldump) so they
// can be restored into a database with a different name. Credentials:
//   - postgres: PGHOST, PGPORT, PGUSER, PGPASSWORD in the child environment
//   - mysql/mariadb: a temporary option file (mode 0600, removed after the
//     command) passed with --defaults-extra-file as first argument
// The database name is a validated argument; temporary/created database
// names are plain identifiers (dbIdentRe) and need no quoting.

// dbTool names per kind.
type dbTools struct {
	dump, client, create, drop string
}

func toolsFor(kind agentv1.BackupDatabaseKind) dbTools {
	switch kind {
	case agentv1.BackupDatabaseKind_BACKUP_DATABASE_KIND_POSTGRES:
		return dbTools{dump: "pg_dump", client: "psql", create: "createdb", drop: "dropdb"}
	case agentv1.BackupDatabaseKind_BACKUP_DATABASE_KIND_MARIADB:
		return dbTools{dump: "mariadb-dump", client: "mariadb"}
	default:
		return dbTools{dump: "mysqldump", client: "mysql"}
	}
}

func isPostgres(d *agentv1.BackupDatabaseSource) bool {
	return d.GetKind() == agentv1.BackupDatabaseKind_BACKUP_DATABASE_KIND_POSTGRES
}

// dbConn prepares credentials for one database client invocation.
type dbConn struct {
	env      []string
	preArgs  []string
	optFile  string
	redactor *Redactor
}

func (c *dbConn) cleanup() {
	if c.optFile != "" {
		_ = os.Remove(c.optFile)
	}
}

// mysqlQuote quotes an option file value.
func mysqlQuote(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return `"` + s + `"`
}

// newDBConn returns the environment / option file for d. stagingDir must
// exist with mode 0700.
func newDBConn(d *agentv1.BackupDatabaseSource, stagingDir string) (*dbConn, error) {
	c := &dbConn{redactor: NewRedactor(d.GetPassword())}
	if isPostgres(d) {
		if d.GetHost() != "" {
			c.env = append(c.env, "PGHOST="+d.GetHost())
		}
		if d.GetPort() != 0 {
			c.env = append(c.env, "PGPORT="+strconv.Itoa(int(d.GetPort())))
		}
		if d.GetUsername() != "" {
			c.env = append(c.env, "PGUSER="+d.GetUsername())
		}
		if d.GetPassword() != "" {
			c.env = append(c.env, "PGPASSWORD="+d.GetPassword())
		}
		c.env = append(c.env, "PGCONNECT_TIMEOUT=30")
		return c, nil
	}
	var b strings.Builder
	b.WriteString("[client]\n")
	if d.GetHost() != "" {
		b.WriteString("host=" + mysqlQuote(d.GetHost()) + "\n")
		b.WriteString("protocol=TCP\n")
	}
	if d.GetPort() != 0 {
		b.WriteString("port=" + strconv.Itoa(int(d.GetPort())) + "\n")
	}
	if d.GetUsername() != "" {
		b.WriteString("user=" + mysqlQuote(d.GetUsername()) + "\n")
	}
	if d.GetPassword() != "" {
		b.WriteString("password=" + mysqlQuote(d.GetPassword()) + "\n")
	}
	f, err := os.CreateTemp(stagingDir, "zd-mycnf-*")
	if err != nil {
		return nil, err
	}
	c.optFile = f.Name()
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		c.cleanup()
		return nil, err
	}
	if _, err := f.WriteString(b.String()); err != nil {
		f.Close()
		c.cleanup()
		return nil, err
	}
	if err := f.Close(); err != nil {
		c.cleanup()
		return nil, err
	}
	c.preArgs = []string{"--defaults-extra-file=" + c.optFile}
	return c, nil
}

// dumpArgs returns the dump arguments for database name.
func dumpArgs(d *agentv1.BackupDatabaseSource, conn *dbConn) []string {
	if isPostgres(d) {
		return []string{"--no-password", "--format=plain", "--no-owner", "--no-acl", "--dbname=" + d.GetName()}
	}
	return append(append([]string{}, conn.preArgs...),
		"--single-transaction", "--quick", "--routines", "--triggers", "--events", "--hex-blob", d.GetName())
}

// restoreArgs returns the client arguments that read SQL from stdin into
// database name.
func restoreArgs(d *agentv1.BackupDatabaseSource, conn *dbConn, name string) []string {
	if isPostgres(d) {
		return []string{"--no-password", "--quiet", "--no-psqlrc", "--set=ON_ERROR_STOP=1", "--single-transaction", "--dbname=" + name}
	}
	return append(append([]string{}, conn.preArgs...), "--batch", name)
}

// createArgs / dropArgs create and drop database name (validated identifier).
func createArgs(d *agentv1.BackupDatabaseSource, conn *dbConn, name string) (tool string, args []string) {
	if isPostgres(d) {
		return toolsFor(d.GetKind()).create, []string{"--no-password", "--", name}
	}
	return toolsFor(d.GetKind()).client, append(append([]string{}, conn.preArgs...), "--batch", "--execute=CREATE DATABASE `"+name+"`")
}

func dropArgs(d *agentv1.BackupDatabaseSource, conn *dbConn, name string) (tool string, args []string) {
	if isPostgres(d) {
		return toolsFor(d.GetKind()).drop, []string{"--no-password", "--if-exists", "--", name}
	}
	return toolsFor(d.GetKind()).client, append(append([]string{}, conn.preArgs...), "--batch", "--execute=DROP DATABASE IF EXISTS `"+name+"`")
}

// tool resolves a database tool (configured path or PATH lookup).
func (s *Service) tool(name string) (string, error) {
	if p, ok := s.cfg.Tools[name]; ok {
		return p, nil
	}
	p, err := s.run.LookPath(name)
	if err != nil {
		return "", fmt.Errorf("%s is not installed (configure agent.json backups.tools)", name)
	}
	return p, nil
}

// dumpDatabase streams the dump of d into w.
func (s *Service) dumpDatabase(ctx context.Context, d *agentv1.BackupDatabaseSource, w io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.databaseTimeout())
	defer cancel()
	bin, err := s.tool(toolsFor(d.GetKind()).dump)
	if err != nil {
		return err
	}
	if err := s.ensureStaging(); err != nil {
		return err
	}
	conn, err := newDBConn(d, s.staging())
	if err != nil {
		return err
	}
	defer conn.cleanup()
	return runCapture(ctx, s.run, Cmd{Path: bin, Args: dumpArgs(d, conn), Env: conn.env, Stdout: w}, conn.redactor, DefaultMaxStderrBytes)
}

// loadDatabase feeds SQL from r into database name using the connection of d.
func (s *Service) loadDatabase(ctx context.Context, d *agentv1.BackupDatabaseSource, name string, r io.Reader) error {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.databaseTimeout())
	defer cancel()
	bin, err := s.tool(toolsFor(d.GetKind()).client)
	if err != nil {
		return err
	}
	if err := s.ensureStaging(); err != nil {
		return err
	}
	conn, err := newDBConn(d, s.staging())
	if err != nil {
		return err
	}
	defer conn.cleanup()
	return runCapture(ctx, s.run, Cmd{Path: bin, Args: restoreArgs(d, conn, name), Env: conn.env, Stdin: r, Stdout: io.Discard}, conn.redactor, DefaultMaxStderrBytes)
}

func (s *Service) createDatabase(ctx context.Context, d *agentv1.BackupDatabaseSource, name string) error {
	return s.dbAdmin(ctx, d, name, createArgs)
}

func (s *Service) dropDatabase(ctx context.Context, d *agentv1.BackupDatabaseSource, name string) error {
	return s.dbAdmin(ctx, d, name, dropArgs)
}

func (s *Service) dbAdmin(ctx context.Context, d *agentv1.BackupDatabaseSource, name string, build func(*agentv1.BackupDatabaseSource, *dbConn, string) (string, []string)) error {
	if !dbIdentRe.MatchString(name) {
		return invalidf("invalid database identifier %q", name)
	}
	ctx, cancel := context.WithTimeout(ctx, s.cfg.requestTimeout())
	defer cancel()
	if err := s.ensureStaging(); err != nil {
		return err
	}
	conn, err := newDBConn(d, s.staging())
	if err != nil {
		return err
	}
	defer conn.cleanup()
	toolName, args := build(d, conn, name)
	bin, err := s.tool(toolName)
	if err != nil {
		return err
	}
	return runCapture(ctx, s.run, Cmd{Path: bin, Args: args, Env: conn.env, Stdout: io.Discard}, conn.redactor, DefaultMaxStderrBytes)
}

// staging returns the staging directory (created 0700 on first use by
// ensureStaging).
func (s *Service) staging() string { return s.cfg.StagingDir }

func (s *Service) ensureStaging() error {
	if err := os.MkdirAll(s.cfg.StagingDir, 0o700); err != nil {
		return err
	}
	return os.Chmod(s.cfg.StagingDir, 0o700) //nolint:gosec // G302: directory, owner only
}

// tempDir creates a private directory below the staging directory.
func (s *Service) tempDir(prefix string) (string, error) {
	if err := s.ensureStaging(); err != nil {
		return "", err
	}
	return os.MkdirTemp(s.cfg.StagingDir, prefix)
}

func dbLabelFile(label string) string {
	r := strings.NewReplacer("/", "_", ":", "_", "@", "_")
	return filepath.Base(r.Replace(label))
}
