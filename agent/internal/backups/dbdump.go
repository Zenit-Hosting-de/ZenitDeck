package backups

import (
	"bytes"
	"context"
	"errors"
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

// newDBRestoreConn prepares credentials for loadDatabase. For TCP MySQL/MariaDB
// restores (host != ""), it avoids creating an option file inside the 0700
// staging directory so the client can drop privileges to nobody.
func newDBRestoreConn(d *agentv1.BackupDatabaseSource, stagingDir string) (*dbConn, bool, error) {
	if !isPostgres(d) && d.GetHost() != "" {
		c := &dbConn{redactor: NewRedactor(d.GetPassword())}
		c.preArgs = []string{"--no-defaults", "--protocol=TCP", "--host=" + d.GetHost()}
		if d.GetPort() != 0 {
			c.preArgs = append(c.preArgs, "--port="+strconv.Itoa(int(d.GetPort())))
		}
		if d.GetUsername() != "" {
			c.preArgs = append(c.preArgs, "--user="+d.GetUsername())
		}
		if d.GetPassword() != "" {
			c.env = append(c.env, "MYSQL_PWD="+d.GetPassword())
		}
		return c, true, nil
	}
	c, err := newDBConn(d, stagingDir)
	if err != nil {
		return nil, false, err
	}
	return c, d.GetHost() != "", nil
}

// restoreArgs returns the client arguments that read SQL from stdin into
// database name.
func restoreArgs(d *agentv1.BackupDatabaseSource, conn *dbConn, name string) []string {
	if isPostgres(d) {
		return []string{"--no-password", "--quiet", "--no-psqlrc", "--set=ON_ERROR_STOP=1", "--single-transaction", "--dbname=" + name}
	}
	args := append([]string{}, conn.preArgs...)
	if d.GetKind() == agentv1.BackupDatabaseKind_BACKUP_DATABASE_KIND_MARIADB {
		args = append(args, "--sandbox")
	}
	return append(args, "--batch", name)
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
	if isPostgres(d) || d.GetHost() == "" {
		if err := s.ensureStaging(); err != nil {
			return err
		}
	}
	conn, unpriv, err := newDBRestoreConn(d, s.staging())
	if err != nil {
		return err
	}
	defer conn.cleanup()
	sr := newSQLFilterReader(d.GetKind(), r)
	err = runCapture(ctx, s.run, Cmd{
		Path:         bin,
		Args:         restoreArgs(d, conn, name),
		Env:          conn.env,
		Stdin:        sr,
		Stdout:       io.Discard,
		Unprivileged: unpriv,
	}, conn.redactor, DefaultMaxStderrBytes)
	if ferr := sr.Err(); ferr != nil {
		return ferr
	}
	return err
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

// safeSQLRestoreReader wraps r in a streaming lexer that rejects client-side
// meta-commands outside SQL strings, comments, and Postgres COPY data blocks.
func safeSQLRestoreReader(kind agentv1.BackupDatabaseKind, r io.Reader) io.Reader {
	return newSQLFilterReader(kind, r)
}

type sqlState int

const (
	pgNormal sqlState = iota
	pgLineComment
	pgBlockComment
	pgSingleQuote
	pgDoubleQuote
	pgDollarQuote
	pgPendingCopy
	pgCopyData

	myNormal
	myLineComment
	myBlockComment
	mySingleQuote
	myDoubleQuote
	myBacktick
)

const (
	sqlFilterBufSize = 32 << 10
	maxDollarTagLen  = 128
	maxPGWordLen     = 64
	maxMyWordLen     = 16
	maxLitCaptureLen = 512
)

type pgSetConfigFrame struct {
	depth  int
	arg    int
	sawLit bool
}

type sqlFilterReader struct {
	src        io.Reader
	isPostgres bool
	in         []byte
	inPos      int
	inEnd      int
	eof        bool
	out        []byte
	outPos     int
	err        error
	filterErr  error

	state sqlState

	// Shared lexer state.
	escapeStr    bool
	escaped      bool
	trailingBS   int
	litBuf       []byte
	litTruncated bool

	// Postgres state.
	pgPrevIdentChar     bool
	pgPrevAmp           bool
	pgInLongIdent       bool
	pgParenDepth        int
	pgStmtFirst         bool
	pgStmtIsCopy        bool
	pgPrevFrom          bool
	pgCopyFromStdin     bool
	pgCopyLineStart     bool
	pgBlockDepth        int
	pgReturnPendingCopy bool
	pgDollarTag         []byte
	pgStdStringsOK      bool
	pgSetState          int
	pgSetIsLocal        bool
	pgSetSawU           bool
	pgPrevU             bool
	pgPrevUAmp          bool
	pgInUIdent          bool
	pgLastIdent         string
	pgSetConfigStack    []pgSetConfigFrame
	pgLitForSetStd      bool
	pgLitForSetCfg      bool
	pgLitBadCfg         bool

	// MySQL/MariaDB state.
	myLineStart         bool
	myStmtFirst         bool
	myStmtIsSet         bool
	mySetPhase          int // 0=LHS, 1=saw sql_mode wait '=', 2=expect single literal, 3=after literal, 4=other LHS
	mySetSawColon       bool
	myParenDepth        int
	myInCondVersion     bool
	myPrevIdentChar     bool
	myInLongIdent       bool
	myLitForSQLMode     bool
	mySawANSIQuotes     bool
	mySawNoBackslashEsc bool
}

func newSQLFilterReader(kind agentv1.BackupDatabaseKind, r io.Reader) *sqlFilterReader {
	f := &sqlFilterReader{
		src:        r,
		isPostgres: kind == agentv1.BackupDatabaseKind_BACKUP_DATABASE_KIND_POSTGRES,
		in:         make([]byte, sqlFilterBufSize),
		out:        make([]byte, 0, sqlFilterBufSize),
	}
	if f.isPostgres {
		f.state = pgNormal
		f.pgStmtFirst = true
	} else {
		f.state = myNormal
		f.myLineStart = true
		f.myStmtFirst = true
	}
	return f
}

func (f *sqlFilterReader) Err() error { return f.filterErr }

func (f *sqlFilterReader) fail(err error) {
	f.filterErr = err
	f.err = err
}

func (f *sqlFilterReader) Read(p []byte) (int, error) {
	for {
		if f.outPos < len(f.out) {
			n := copy(p, f.out[f.outPos:])
			f.outPos += n
			return n, nil
		}
		if f.err != nil {
			return 0, f.err
		}
		f.out = f.out[:0]
		f.outPos = 0

		if f.inPos < f.inEnd && !f.eof {
			if err := f.process(); err != nil {
				f.fail(err)
				return 0, err
			}
			if len(f.out) > 0 {
				continue
			}
		}

		if f.eof {
			if f.inPos < f.inEnd {
				if err := f.process(); err != nil {
					f.fail(err)
					return 0, err
				}
				if len(f.out) > 0 {
					continue
				}
			}
			f.err = io.EOF
			return 0, io.EOF
		}

		if f.inPos > 0 {
			remaining := copy(f.in, f.in[f.inPos:f.inEnd])
			f.inPos = 0
			f.inEnd = remaining
		}
		n, rerr := f.src.Read(f.in[f.inEnd:])
		if n > 0 {
			f.inEnd += n
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				f.eof = true
			} else {
				f.err = rerr
				if f.inPos == f.inEnd {
					return 0, rerr
				}
			}
		}
	}
}

func (f *sqlFilterReader) process() error {
	if f.isPostgres {
		return f.processPG()
	}
	return f.processMySQL()
}

func (f *sqlFilterReader) emit(b byte) {
	f.out = append(f.out, b)
	f.inPos++
}

func (f *sqlFilterReader) emitN(n int) {
	f.out = append(f.out, f.in[f.inPos:f.inPos+n]...)
	f.inPos += n
}

func isPGIdentStart(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || b == '_' || b >= 0x80
}

func isPGIdentCont(b byte) bool {
	return isPGIdentStart(b) || (b >= '0' && b <= '9') || b == '$'
}

func isMyIdentStart(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || b == '_'
}

func isMyIdentCont(b byte) bool {
	return isMyIdentStart(b) || (b >= '0' && b <= '9') || b == '$'
}

func isMySpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n' || b == '\f' || b == '\v'
}

func (f *sqlFilterReader) captureLit(b byte) {
	if len(f.litBuf) < maxLitCaptureLen {
		f.litBuf = append(f.litBuf, b)
	} else {
		f.litTruncated = true
	}
}

func (f *sqlFilterReader) inPGSetConfigArg0() bool {
	if n := len(f.pgSetConfigStack); n > 0 {
		top := f.pgSetConfigStack[n-1]
		return top.arg == 0 && f.pgParenDepth == top.depth
	}
	return false
}

func (f *sqlFilterReader) onPGWord(word string) error {
	lw := strings.ToLower(word)
	if f.pgStmtFirst {
		f.pgStmtFirst = false
		f.pgStmtIsCopy = lw == "copy"
		f.pgPrevFrom = false
		f.pgCopyFromStdin = false
		f.pgSetIsLocal = false
		f.pgSetSawU = false
		switch lw {
		case "set":
			f.pgSetState = 1
		case "reset", "discard", "rollback", "abort":
			f.pgStdStringsOK = false
			f.pgSetState = 0
		case "do", "execute", "prepare":
			return fmt.Errorf("SQL restore rejected: %s statement is not allowed", strings.ToUpper(lw))
		default:
			f.pgSetState = 0
		}
	} else {
		if f.pgStmtIsCopy && f.pgParenDepth == 0 {
			if f.pgPrevFrom && lw == "stdin" {
				f.pgCopyFromStdin = true
				f.pgPrevFrom = false
			} else {
				f.pgPrevFrom = lw == "from"
			}
		}
		switch f.pgSetState {
		case 1:
			if f.pgSetSawU {
				f.pgSetSawU = false
				f.pgSetState = 0
			} else if lw == "local" {
				f.pgSetIsLocal = true
			} else if lw == "session" {
				// stay in state 1
			} else if lw == "standard_conforming_strings" {
				f.pgSetState = 2
			} else if lw == "u" {
				f.pgSetSawU = true
			} else {
				f.pgSetState = 0
			}
		case 2:
			if lw == "to" {
				f.pgSetState = 3
			} else {
				f.pgSetState = 0
			}
		case 3:
			if lw == "on" || lw == "true" {
				if !f.pgSetIsLocal {
					f.pgStdStringsOK = true
				}
				f.pgSetState = 4
			} else {
				return errors.New("SQL restore rejected: standard_conforming_strings must remain on")
			}
		case 4:
			return errors.New("SQL restore rejected: unexpected token after standard_conforming_strings value")
		}
	}
	f.pgLastIdent = lw
	f.pgPrevU = lw == "u"
	f.pgPrevUAmp = false
	return nil
}

func (f *sqlFilterReader) processPG() error {
	for f.inPos < f.inEnd && len(f.out) < sqlFilterBufSize {
		avail := f.in[f.inPos:f.inEnd]
		switch f.state {
		case pgNormal:
			b := avail[0]
			if f.pgInLongIdent {
				if isPGIdentCont(b) {
					f.emit(b)
					continue
				}
				f.pgInLongIdent = false
				f.pgPrevIdentChar = true
				f.pgPrevAmp = false
			}
			switch b {
			case '\\':
				return errors.New("SQL restore rejected: psql meta-command is not allowed")
			case '\'':
				if f.pgSetState == 4 {
					return errors.New("SQL restore rejected: unexpected token after standard_conforming_strings value")
				}
				f.escapeStr = false
				f.escaped = false
				f.trailingBS = 0
				f.litBuf = f.litBuf[:0]
				f.litTruncated = false
				f.pgLitForSetStd = f.pgSetState == 3
				f.pgLitForSetCfg = f.inPGSetConfigArg0()
				if f.pgLitForSetCfg {
					top := &f.pgSetConfigStack[len(f.pgSetConfigStack)-1]
					if top.sawLit {
						return errors.New("SQL restore rejected: set_config first argument must be a single string literal")
					}
					top.sawLit = true
				}
				f.pgLitBadCfg = f.pgLitForSetCfg && f.pgPrevAmp
				f.pgStmtFirst = false
				f.pgPrevFrom = false
				f.pgLastIdent = ""
				f.pgPrevIdentChar = false
				f.pgPrevAmp = false
				f.pgSetSawU = false
				f.pgPrevU = false
				f.pgPrevUAmp = false
				f.state = pgSingleQuote
				f.emit(b)
			case '"':
				if f.inPGSetConfigArg0() {
					return errors.New("SQL restore rejected: dynamic set_config first argument is not allowed")
				}
				if f.pgSetState == 1 {
					f.pgStdStringsOK = false
					f.pgSetState = 0
				} else if f.pgSetState == 3 || f.pgSetState == 4 {
					return errors.New("SQL restore rejected: invalid standard_conforming_strings value")
				}
				f.pgInUIdent = f.pgPrevUAmp
				f.pgStmtFirst = false
				f.pgPrevFrom = false
				f.pgLastIdent = ""
				f.pgPrevIdentChar = false
				f.pgPrevAmp = false
				f.pgSetSawU = false
				f.pgPrevU = false
				f.pgPrevUAmp = false
				f.litBuf = f.litBuf[:0]
				f.litTruncated = false
				f.state = pgDoubleQuote
				f.emit(b)
			case '-':
				if len(avail) < 2 && !f.eof {
					return nil
				}
				if len(avail) >= 2 && avail[1] == '-' {
					f.pgPrevIdentChar = false
					f.pgPrevAmp = false
					f.pgPrevU = false
					f.pgPrevUAmp = false
					f.pgReturnPendingCopy = false
					f.state = pgLineComment
					f.emitN(2)
					continue
				}
				if f.inPGSetConfigArg0() {
					return errors.New("SQL restore rejected: dynamic set_config first argument is not allowed")
				}
				if f.pgSetState == 3 || f.pgSetState == 4 {
					return errors.New("SQL restore rejected: invalid standard_conforming_strings value")
				}
				f.pgStmtFirst = false
				f.pgPrevFrom = false
				f.pgLastIdent = ""
				f.pgPrevIdentChar = false
				f.pgPrevAmp = false
				f.pgSetSawU = false
				f.pgPrevU = false
				f.pgPrevUAmp = false
				f.emit(b)
			case '/':
				if len(avail) < 2 && !f.eof {
					return nil
				}
				if len(avail) >= 2 && avail[1] == '*' {
					f.pgPrevIdentChar = false
					f.pgPrevAmp = false
					f.pgPrevU = false
					f.pgPrevUAmp = false
					f.pgBlockDepth = 1
					f.pgReturnPendingCopy = false
					f.state = pgBlockComment
					f.emitN(2)
					continue
				}
				if f.inPGSetConfigArg0() {
					return errors.New("SQL restore rejected: dynamic set_config first argument is not allowed")
				}
				if f.pgSetState == 3 || f.pgSetState == 4 {
					return errors.New("SQL restore rejected: invalid standard_conforming_strings value")
				}
				f.pgStmtFirst = false
				f.pgPrevFrom = false
				f.pgLastIdent = ""
				f.pgPrevIdentChar = false
				f.pgPrevAmp = false
				f.pgSetSawU = false
				f.pgPrevU = false
				f.pgPrevUAmp = false
				f.emit(b)
			case '$':
				if f.inPGSetConfigArg0() {
					return errors.New("SQL restore rejected: dynamic set_config first argument is not allowed")
				}
				if f.pgSetState == 3 || f.pgSetState == 4 {
					return errors.New("SQL restore rejected: invalid standard_conforming_strings value")
				}
				if !f.pgPrevIdentChar {
					tagLen, needMore := matchDollarTag(avail)
					if needMore && !f.eof {
						return nil
					}
					if tagLen > 0 {
						f.pgDollarTag = append(f.pgDollarTag[:0], avail[:tagLen]...)
						f.pgStmtFirst = false
						f.pgPrevFrom = false
						f.pgLastIdent = ""
						f.pgPrevIdentChar = false
						f.pgPrevAmp = false
						f.pgSetSawU = false
						f.pgPrevU = false
						f.pgPrevUAmp = false
						f.state = pgDollarQuote
						f.emitN(tagLen)
						continue
					}
				}
				f.pgStmtFirst = false
				f.pgPrevFrom = false
				f.pgLastIdent = ""
				f.pgPrevIdentChar = true
				f.pgPrevAmp = false
				f.pgSetSawU = false
				f.pgPrevU = false
				f.pgPrevUAmp = false
				f.emit(b)
			case '(':
				if f.inPGSetConfigArg0() {
					return errors.New("SQL restore rejected: dynamic set_config first argument is not allowed")
				}
				if f.pgSetState == 3 || f.pgSetState == 4 {
					return errors.New("SQL restore rejected: invalid standard_conforming_strings value")
				}
				f.pgParenDepth++
				if f.pgLastIdent == "set_config" {
					f.pgSetConfigStack = append(f.pgSetConfigStack, pgSetConfigFrame{depth: f.pgParenDepth})
				}
				f.pgStmtFirst = false
				f.pgPrevFrom = false
				f.pgLastIdent = ""
				f.pgPrevIdentChar = false
				f.pgPrevAmp = false
				f.pgSetSawU = false
				f.pgPrevU = false
				f.pgPrevUAmp = false
				f.emit(b)
			case ')':
				if f.pgSetState == 3 || f.pgSetState == 4 {
					return errors.New("SQL restore rejected: invalid standard_conforming_strings value")
				}
				if n := len(f.pgSetConfigStack); n > 0 && f.pgParenDepth == f.pgSetConfigStack[n-1].depth {
					if f.pgSetConfigStack[n-1].arg == 0 && !f.pgSetConfigStack[n-1].sawLit {
						return errors.New("SQL restore rejected: set_config first argument must be a string literal")
					}
					f.pgSetConfigStack = f.pgSetConfigStack[:n-1]
				}
				if f.pgParenDepth > 0 {
					f.pgParenDepth--
				}
				f.pgStmtFirst = false
				f.pgPrevFrom = false
				f.pgLastIdent = ""
				f.pgPrevIdentChar = false
				f.pgPrevAmp = false
				f.pgSetSawU = false
				f.pgPrevU = false
				f.pgPrevUAmp = false
				f.emit(b)
			case ',':
				if f.pgSetState == 3 || f.pgSetState == 4 {
					return errors.New("SQL restore rejected: invalid standard_conforming_strings value")
				}
				if n := len(f.pgSetConfigStack); n > 0 && f.pgParenDepth == f.pgSetConfigStack[n-1].depth {
					if f.pgSetConfigStack[n-1].arg == 0 && !f.pgSetConfigStack[n-1].sawLit {
						return errors.New("SQL restore rejected: set_config first argument must be a string literal")
					}
					f.pgSetConfigStack[n-1].arg++
				}
				f.pgStmtFirst = false
				f.pgPrevFrom = false
				f.pgLastIdent = ""
				f.pgPrevIdentChar = false
				f.pgPrevAmp = false
				f.pgSetSawU = false
				f.pgPrevU = false
				f.pgPrevUAmp = false
				f.emit(b)
			case '=':
				if f.inPGSetConfigArg0() {
					return errors.New("SQL restore rejected: dynamic set_config first argument is not allowed")
				}
				if f.pgSetState == 3 || f.pgSetState == 4 {
					return errors.New("SQL restore rejected: invalid standard_conforming_strings value")
				}
				if f.pgSetState == 2 {
					f.pgSetState = 3
				} else if f.pgSetState != 0 {
					f.pgSetState = 0
				}
				f.pgStmtFirst = false
				f.pgPrevFrom = false
				f.pgLastIdent = ""
				f.pgPrevIdentChar = false
				f.pgPrevAmp = false
				f.pgSetSawU = false
				f.pgPrevU = false
				f.pgPrevUAmp = false
				f.emit(b)
			case ';':
				if f.inPGSetConfigArg0() {
					return errors.New("SQL restore rejected: dynamic set_config first argument is not allowed")
				}
				if f.pgSetState == 3 {
					return errors.New("SQL restore rejected: invalid standard_conforming_strings value")
				}
				enterCopy := f.pgParenDepth == 0 && f.pgStmtIsCopy && f.pgCopyFromStdin
				if f.pgParenDepth == 0 {
					f.pgStmtFirst = true
					f.pgStmtIsCopy = false
					f.pgPrevFrom = false
					f.pgCopyFromStdin = false
					f.pgSetState = 0
					f.pgSetIsLocal = false
					f.pgSetSawU = false
					f.pgSetConfigStack = f.pgSetConfigStack[:0]
				}
				f.pgLastIdent = ""
				f.pgPrevIdentChar = false
				f.pgPrevAmp = false
				f.pgPrevU = false
				f.pgPrevUAmp = false
				if enterCopy {
					f.state = pgPendingCopy
				}
				f.emit(b)
			case ' ', '\t', '\r', '\n', '\f', '\v':
				f.pgPrevIdentChar = false
				f.pgPrevAmp = false
				f.pgPrevU = false
				f.pgPrevUAmp = false
				f.emit(b)
			case '&':
				if f.inPGSetConfigArg0() {
					return errors.New("SQL restore rejected: dynamic set_config first argument is not allowed")
				}
				if f.pgSetState == 3 || f.pgSetState == 4 {
					return errors.New("SQL restore rejected: invalid standard_conforming_strings value")
				}
				if f.pgSetSawU {
					f.pgStdStringsOK = false
					f.pgSetState = 0
					f.pgSetSawU = false
				}
				f.pgPrevUAmp = f.pgPrevU
				f.pgPrevU = false
				f.pgStmtFirst = false
				f.pgPrevFrom = false
				f.pgLastIdent = ""
				f.pgPrevIdentChar = false
				f.pgPrevAmp = true
				f.emit(b)
			default:
				if f.inPGSetConfigArg0() {
					return errors.New("SQL restore rejected: dynamic set_config first argument is not allowed")
				}
				if f.pgSetState == 4 {
					return errors.New("SQL restore rejected: unexpected token after standard_conforming_strings value")
				}
				if !f.pgPrevIdentChar && isPGIdentStart(b) {
					if b == 'E' || b == 'e' {
						if len(avail) < 2 && !f.eof {
							return nil
						}
						if len(avail) >= 2 && avail[1] == '\'' {
							if f.pgSetState == 3 {
								return errors.New("SQL restore rejected: invalid standard_conforming_strings value")
							}
							f.escapeStr = true
							f.escaped = false
							f.trailingBS = 0
							f.litBuf = f.litBuf[:0]
							f.litTruncated = false
							f.pgLitForSetStd = false
							f.pgLitForSetCfg = false
							f.pgLitBadCfg = false
							f.pgStmtFirst = false
							f.pgPrevFrom = false
							f.pgLastIdent = ""
							f.pgPrevIdentChar = false
							f.pgPrevAmp = false
							f.pgSetSawU = false
							f.pgPrevU = false
							f.pgPrevUAmp = false
							f.state = pgSingleQuote
							f.emitN(2)
							continue
						}
					}
					n := 1
					for n < len(avail) && n < maxPGWordLen && isPGIdentCont(avail[n]) {
						n++
					}
					if n == len(avail) && n < maxPGWordLen && !f.eof {
						return nil
					}
					if n == maxPGWordLen && n < len(avail) && isPGIdentCont(avail[n]) {
						if f.pgSetState == 3 {
							return errors.New("SQL restore rejected: invalid standard_conforming_strings value")
						}
						f.pgStmtFirst = false
						f.pgPrevFrom = false
						f.pgLastIdent = ""
						f.pgSetState = 0
						f.pgSetSawU = false
						f.pgPrevU = false
						f.pgPrevUAmp = false
						f.pgInLongIdent = true
						f.pgPrevAmp = false
						f.emitN(n)
						continue
					}
					word := string(avail[:n])
					if err := f.onPGWord(word); err != nil {
						return err
					}
					f.pgPrevIdentChar = true
					f.pgPrevAmp = false
					f.emitN(n)
					continue
				}
				if f.pgSetState == 3 {
					return errors.New("SQL restore rejected: invalid standard_conforming_strings value")
				}
				f.pgStmtFirst = false
				f.pgPrevFrom = false
				f.pgLastIdent = ""
				f.pgPrevIdentChar = isPGIdentCont(b)
				f.pgPrevAmp = false
				f.pgSetSawU = false
				f.pgPrevU = false
				f.pgPrevUAmp = false
				f.emit(b)
			}

		case pgLineComment:
			i := bytes.IndexByte(avail, '\n')
			if i >= 0 {
				f.emitN(i + 1)
				if f.pgReturnPendingCopy {
					f.pgReturnPendingCopy = false
					f.state = pgCopyData
					f.pgCopyLineStart = true
				} else {
					f.state = pgNormal
				}
				continue
			}
			f.emitN(len(avail))

		case pgBlockComment:
			b := avail[0]
			if b == '/' || b == '*' {
				if len(avail) < 2 && !f.eof {
					return nil
				}
				if len(avail) >= 2 && avail[0] == '/' && avail[1] == '*' {
					f.pgBlockDepth++
					f.emitN(2)
					continue
				}
				if len(avail) >= 2 && avail[0] == '*' && avail[1] == '/' {
					f.pgBlockDepth--
					f.emitN(2)
					if f.pgBlockDepth == 0 {
						if f.pgReturnPendingCopy {
							f.pgReturnPendingCopy = false
							f.state = pgPendingCopy
						} else {
							f.state = pgNormal
						}
					}
					continue
				}
			}
			f.emit(b)

		case pgSingleQuote:
			b := avail[0]
			if f.escapeStr {
				if f.escaped {
					f.escaped = false
					f.captureLit(b)
					f.emit(b)
					continue
				}
				if b == '\\' {
					f.escaped = true
					f.captureLit(b)
					f.emit(b)
					continue
				}
			}
			if b == '\'' {
				if !f.escapeStr && !f.pgStdStringsOK && f.trailingBS%2 == 1 {
					return errors.New("SQL restore rejected: ambiguous backslash-quote before standard_conforming_strings is confirmed on")
				}
				if len(avail) < 2 && !f.eof {
					return nil
				}
				if len(avail) >= 2 && avail[1] == '\'' {
					f.trailingBS = 0
					f.captureLit('\'')
					f.emitN(2)
					continue
				}
				if f.pgLitForSetStd {
					if !f.litTruncated {
						lit := string(f.litBuf)
						if strings.EqualFold(lit, "on") || strings.EqualFold(lit, "true") {
							if !f.pgSetIsLocal {
								f.pgStdStringsOK = true
							}
							f.pgSetState = 4
						} else {
							return errors.New("SQL restore rejected: standard_conforming_strings must remain on")
						}
					} else {
						return errors.New("SQL restore rejected: standard_conforming_strings must remain on")
					}
				}
				if f.pgLitForSetCfg {
					if f.pgLitBadCfg || f.litTruncated || strings.EqualFold(string(f.litBuf), "standard_conforming_strings") {
						return errors.New("SQL restore rejected: modifying standard_conforming_strings via set_config is not allowed")
					}
				}
				f.pgLitForSetStd = false
				f.pgLitForSetCfg = false
				f.pgLitBadCfg = false
				f.state = pgNormal
				f.emit(b)
				continue
			}
			if b == '\\' {
				f.trailingBS++
			} else {
				f.trailingBS = 0
			}
			f.captureLit(b)
			f.emit(b)

		case pgDoubleQuote:
			b := avail[0]
			if b == '"' {
				if len(avail) < 2 && !f.eof {
					return nil
				}
				if len(avail) >= 2 && avail[1] == '"' {
					f.captureLit('"')
					f.emitN(2)
					continue
				}
				if f.pgInUIdent || (!f.litTruncated && strings.EqualFold(string(f.litBuf), "set_config")) {
					f.pgLastIdent = "set_config"
				}
				f.pgInUIdent = false
				f.state = pgNormal
				f.emit(b)
				continue
			}
			f.captureLit(b)
			f.emit(b)

		case pgDollarQuote:
			tag := f.pgDollarTag
			if i := bytes.Index(avail, tag); i >= 0 {
				f.emitN(i + len(tag))
				f.state = pgNormal
				continue
			}
			if f.eof {
				f.emitN(len(avail))
				continue
			}
			if len(avail) >= len(tag) {
				f.emitN(len(avail) - (len(tag) - 1))
			} else {
				return nil
			}

		case pgPendingCopy:
			b := avail[0]
			switch b {
			case ' ', '\t', '\r':
				f.emit(b)
			case '\n':
				f.emit(b)
				f.state = pgCopyData
				f.pgCopyLineStart = true
			case '-':
				if len(avail) < 2 && !f.eof {
					return nil
				}
				if len(avail) >= 2 && avail[1] == '-' {
					f.pgReturnPendingCopy = true
					f.state = pgLineComment
					f.emitN(2)
					continue
				}
				return errors.New("SQL restore rejected: unexpected trailing token after COPY FROM stdin")
			case '/':
				if len(avail) < 2 && !f.eof {
					return nil
				}
				if len(avail) >= 2 && avail[1] == '*' {
					f.pgBlockDepth = 1
					f.pgReturnPendingCopy = true
					f.state = pgBlockComment
					f.emitN(2)
					continue
				}
				return errors.New("SQL restore rejected: unexpected trailing token after COPY FROM stdin")
			case '\\':
				return errors.New("SQL restore rejected: psql meta-command is not allowed")
			default:
				return errors.New("SQL restore rejected: unexpected trailing token after COPY FROM stdin")
			}

		case pgCopyData:
			if f.pgCopyLineStart {
				if avail[0] == '\\' {
					if len(avail) < 2 {
						if !f.eof {
							return nil
						}
						f.pgCopyLineStart = false
						f.emit(avail[0])
						continue
					}
					if avail[1] == '.' {
						if len(avail) < 3 {
							if !f.eof {
								return nil
							}
							f.emitN(2)
							f.resetPGAfterCopy()
							continue
						}
						switch avail[2] {
						case '\n':
							f.emitN(3)
							f.resetPGAfterCopy()
							continue
						case '\r':
							if len(avail) < 4 {
								if !f.eof {
									return nil
								}
								f.emitN(3)
								f.resetPGAfterCopy()
								continue
							}
							if avail[3] == '\n' {
								f.emitN(4)
								f.resetPGAfterCopy()
								continue
							}
							return errors.New("SQL restore rejected: invalid COPY terminator line")
						default:
							return errors.New("SQL restore rejected: invalid COPY terminator line")
						}
					}
					f.pgCopyLineStart = false
					f.emit(avail[0])
					continue
				}
				f.pgCopyLineStart = false
			}
			i := bytes.IndexByte(avail, '\n')
			if i >= 0 {
				f.emitN(i + 1)
				f.pgCopyLineStart = true
				continue
			}
			f.emitN(len(avail))
		}
	}
	return nil
}

func (f *sqlFilterReader) resetPGAfterCopy() {
	f.state = pgNormal
	f.pgCopyLineStart = false
	f.pgStmtFirst = true
	f.pgStmtIsCopy = false
	f.pgPrevFrom = false
	f.pgCopyFromStdin = false
	f.pgParenDepth = 0
	f.pgSetState = 0
	f.pgSetIsLocal = false
	f.pgSetSawU = false
	f.pgPrevU = false
	f.pgPrevUAmp = false
	f.pgInUIdent = false
	f.pgSetConfigStack = f.pgSetConfigStack[:0]
	f.pgPrevIdentChar = false
	f.pgPrevAmp = false
	f.pgLastIdent = ""
}

// matchDollarTag checks whether avail begins with a valid PostgreSQL
// dollar-quote tag ($tag$). It returns (tagLen, needMore).
func matchDollarTag(avail []byte) (int, bool) {
	if len(avail) < 2 {
		return 0, true
	}
	if avail[1] == '$' {
		return 2, false
	}
	if !isPGIdentStart(avail[1]) {
		return 0, false
	}
	limit := min(len(avail), maxDollarTagLen)
	for i := 2; i < limit; i++ {
		if avail[i] == '$' {
			return i + 1, false
		}
		if !isPGIdentStart(avail[i]) && !(avail[i] >= '0' && avail[i] <= '9') {
			return 0, false
		}
	}
	if len(avail) < maxDollarTagLen {
		return 0, true
	}
	return 0, false
}

func isForbiddenMySQLCommand(word string) bool {
	switch strings.ToLower(word) {
	case "system", "source", "tee", "pager", "edit":
		return true
	default:
		return false
	}
}

func (f *sqlFilterReader) onMyWord(word string) error {
	lw := strings.ToLower(word)
	if f.myStmtFirst {
		f.myStmtFirst = false
		f.myStmtIsSet = lw == "set"
		f.mySetPhase = 0
		f.mySetSawColon = false
		switch lw {
		case "prepare", "execute":
			return fmt.Errorf("SQL restore rejected: %s statement is not allowed", strings.ToUpper(lw))
		}
		return nil
	}
	if !f.myStmtIsSet {
		return nil
	}
	switch f.mySetPhase {
	case 0:
		switch lw {
		case "session", "global", "local", "persist", "persist_only":
			// stay in phase 0
		case "sql_mode":
			f.mySetPhase = 1
			f.mySetSawColon = false
		default:
			f.mySetPhase = 4
		}
	case 1:
		return errors.New("SQL restore rejected: invalid sql_mode assignment")
	case 2:
		return errors.New("SQL restore rejected: dynamic sql_mode assignment is not allowed")
	case 3:
		return errors.New("SQL restore rejected: unexpected token after sql_mode literal")
	}
	return nil
}

func (f *sqlFilterReader) checkMySetNonLiteral() error {
	if !f.myStmtIsSet {
		return nil
	}
	if f.mySetSawColon {
		return errors.New("SQL restore rejected: invalid sql_mode assignment")
	}
	switch f.mySetPhase {
	case 0:
		f.mySetPhase = 4
	case 1:
		return errors.New("SQL restore rejected: invalid sql_mode assignment")
	case 2:
		return errors.New("SQL restore rejected: dynamic sql_mode assignment is not allowed")
	case 3:
		return errors.New("SQL restore rejected: unexpected token after sql_mode literal")
	}
	return nil
}

func (f *sqlFilterReader) noteMySQLLiteralModes() {
	if f.litTruncated {
		f.mySawANSIQuotes = true
		f.mySawNoBackslashEsc = true
		return
	}
	if len(f.litBuf) == 0 {
		return
	}
	upper := bytes.ToUpper(f.litBuf)
	if bytes.Contains(upper, []byte("ANSI_QUOTES")) {
		f.mySawANSIQuotes = true
	}
	if bytes.Contains(upper, []byte("NO_BACKSLASH_ESCAPES")) {
		f.mySawNoBackslashEsc = true
	}
}

func (f *sqlFilterReader) processMySQL() error {
	for f.inPos < f.inEnd && len(f.out) < sqlFilterBufSize {
		avail := f.in[f.inPos:f.inEnd]
		switch f.state {
		case myNormal:
			b := avail[0]
			if f.myInLongIdent {
				if isMyIdentCont(b) {
					f.emit(b)
					continue
				}
				f.myInLongIdent = false
				f.myPrevIdentChar = true
			}
			switch b {
			case '\\':
				if len(avail) < 2 && !f.eof {
					return nil
				}
				if len(avail) >= 2 {
					return fmt.Errorf("SQL restore rejected: mysql client command \\%c is not allowed", avail[1])
				}
				return errors.New("SQL restore rejected: mysql client command is not allowed")
			case '\'':
				if f.myStmtIsSet {
					if f.mySetSawColon || f.mySetPhase == 1 {
						return errors.New("SQL restore rejected: invalid sql_mode assignment")
					}
					if f.mySetPhase == 3 {
						return errors.New("SQL restore rejected: unexpected token after sql_mode literal")
					}
					if f.mySetPhase == 0 {
						f.mySetPhase = 4
					}
				}
				f.escaped = false
				f.trailingBS = 0
				f.litBuf = f.litBuf[:0]
				f.litTruncated = false
				f.myLitForSQLMode = f.myStmtIsSet && f.mySetPhase == 2
				f.myLineStart = false
				f.myStmtFirst = false
				f.myInCondVersion = false
				f.myPrevIdentChar = false
				f.state = mySingleQuote
				f.emit(b)
			case '"':
				if f.myStmtIsSet {
					if f.mySetSawColon || f.mySetPhase == 1 {
						return errors.New("SQL restore rejected: invalid sql_mode assignment")
					}
					if f.mySetPhase == 3 {
						return errors.New("SQL restore rejected: unexpected token after sql_mode literal")
					}
					if f.mySetPhase == 0 {
						f.mySetPhase = 4
					}
				}
				f.escaped = false
				f.trailingBS = 0
				f.litBuf = f.litBuf[:0]
				f.litTruncated = false
				f.myLitForSQLMode = f.myStmtIsSet && f.mySetPhase == 2
				f.myLineStart = false
				f.myStmtFirst = false
				f.myInCondVersion = false
				f.myPrevIdentChar = false
				f.state = myDoubleQuote
				f.emit(b)
			case '`':
				if f.myStmtIsSet && f.mySetPhase != 0 && f.mySetPhase != 4 {
					return errors.New("SQL restore rejected: invalid sql_mode assignment")
				}
				f.litBuf = f.litBuf[:0]
				f.litTruncated = false
				f.myLineStart = false
				f.myStmtFirst = false
				f.myInCondVersion = false
				f.myPrevIdentChar = false
				f.state = myBacktick
				f.emit(b)
			case '#':
				if f.mySetSawColon {
					return errors.New("SQL restore rejected: invalid sql_mode assignment")
				}
				f.myLineStart = false
				f.myInCondVersion = false
				f.myPrevIdentChar = false
				f.state = myLineComment
				f.emit(b)
			case '-':
				if len(avail) < 3 && !f.eof {
					return nil
				}
				if len(avail) >= 2 && avail[1] == '-' && (len(avail) == 2 || isMySpace(avail[2])) {
					if f.mySetSawColon {
						return errors.New("SQL restore rejected: invalid sql_mode assignment")
					}
					f.myLineStart = false
					f.myInCondVersion = false
					f.myPrevIdentChar = false
					f.state = myLineComment
					f.emitN(2)
					continue
				}
				if err := f.checkMySetNonLiteral(); err != nil {
					return err
				}
				f.myLineStart = false
				f.myStmtFirst = false
				f.myInCondVersion = false
				f.myPrevIdentChar = false
				f.emit(b)
			case '/':
				if len(avail) < 4 && !f.eof {
					return nil
				}
				if len(avail) >= 2 && avail[1] == '*' {
					if f.mySetSawColon {
						return errors.New("SQL restore rejected: invalid sql_mode assignment")
					}
					if len(avail) >= 3 && avail[2] == '!' {
						f.myLineStart = false
						f.myInCondVersion = true
						f.myPrevIdentChar = false
						f.emitN(3)
						continue
					}
					if len(avail) >= 4 && avail[2] == 'M' && avail[3] == '!' {
						f.myLineStart = false
						f.myInCondVersion = true
						f.myPrevIdentChar = false
						f.emitN(4)
						continue
					}
					f.myInCondVersion = false
					f.myPrevIdentChar = false
					f.state = myBlockComment
					f.emitN(2)
					continue
				}
				if err := f.checkMySetNonLiteral(); err != nil {
					return err
				}
				f.myLineStart = false
				f.myStmtFirst = false
				f.myInCondVersion = false
				f.myPrevIdentChar = false
				f.emit(b)
			case ' ', '\t', '\f', '\v':
				if f.mySetSawColon {
					return errors.New("SQL restore rejected: invalid sql_mode assignment")
				}
				f.myInCondVersion = false
				f.myPrevIdentChar = false
				f.emit(b)
			case '\r', '\n':
				if f.mySetSawColon {
					return errors.New("SQL restore rejected: invalid sql_mode assignment")
				}
				f.myLineStart = true
				f.myInCondVersion = false
				f.myPrevIdentChar = false
				f.emit(b)
			case '(':
				if err := f.checkMySetNonLiteral(); err != nil {
					return err
				}
				f.myParenDepth++
				f.myLineStart = false
				f.myStmtFirst = false
				f.myInCondVersion = false
				f.myPrevIdentChar = false
				f.emit(b)
			case ')':
				if err := f.checkMySetNonLiteral(); err != nil {
					return err
				}
				if f.myParenDepth > 0 {
					f.myParenDepth--
				}
				f.myLineStart = false
				f.myStmtFirst = false
				f.myInCondVersion = false
				f.myPrevIdentChar = false
				f.emit(b)
			case ',':
				if f.myStmtIsSet && f.myParenDepth == 0 {
					if f.mySetSawColon || f.mySetPhase == 1 || f.mySetPhase == 2 {
						return errors.New("SQL restore rejected: invalid sql_mode assignment")
					}
					f.mySetPhase = 0
					f.mySetSawColon = false
				}
				f.myLineStart = false
				f.myStmtFirst = false
				f.myInCondVersion = false
				f.myPrevIdentChar = false
				f.emit(b)
			case '=':
				if f.myStmtIsSet {
					switch f.mySetPhase {
					case 0:
						f.mySetPhase = 4
					case 1:
						f.mySetPhase = 2
						f.mySetSawColon = false
					case 2:
						return errors.New("SQL restore rejected: dynamic sql_mode assignment is not allowed")
					case 3:
						return errors.New("SQL restore rejected: unexpected token after sql_mode literal")
					}
				}
				f.myLineStart = false
				f.myStmtFirst = false
				f.myInCondVersion = false
				f.myPrevIdentChar = false
				f.emit(b)
			case ':':
				if f.myStmtIsSet {
					if f.mySetPhase == 1 && !f.mySetSawColon {
						f.mySetSawColon = true
					} else if err := f.checkMySetNonLiteral(); err != nil {
						return err
					}
				}
				f.myLineStart = false
				f.myStmtFirst = false
				f.myInCondVersion = false
				f.myPrevIdentChar = false
				f.emit(b)
			case '@':
				if f.myStmtIsSet && f.mySetPhase == 2 {
					const oldMode = "@OLD_SQL_MODE"
					if len(avail) < len(oldMode)+1 && !f.eof {
						return nil
					}
					if len(avail) >= len(oldMode) && strings.EqualFold(string(avail[:len(oldMode)]), oldMode) &&
						(len(avail) == len(oldMode) || !isMyIdentCont(avail[len(oldMode)])) {
						f.mySawANSIQuotes = true
						f.mySawNoBackslashEsc = true
						f.mySetPhase = 3
						f.myLineStart = false
						f.myStmtFirst = false
						f.myInCondVersion = false
						f.myPrevIdentChar = false
						f.emitN(len(oldMode))
						continue
					}
				}
				if f.myStmtIsSet && f.mySetPhase == 0 {
					if len(avail) < 2 && !f.eof {
						return nil
					}
					if len(avail) >= 2 && avail[1] == '@' {
						f.myLineStart = false
						f.myStmtFirst = false
						f.myInCondVersion = false
						f.myPrevIdentChar = false
						f.emitN(2)
						continue
					}
				}
				if err := f.checkMySetNonLiteral(); err != nil {
					return err
				}
				f.myLineStart = false
				f.myStmtFirst = false
				f.myInCondVersion = false
				f.myPrevIdentChar = false
				f.emit(b)
			case '.':
				if f.myStmtIsSet && f.mySetPhase != 0 && f.mySetPhase != 4 {
					return errors.New("SQL restore rejected: invalid sql_mode assignment")
				}
				f.myLineStart = false
				f.myStmtFirst = false
				f.myInCondVersion = false
				f.myPrevIdentChar = false
				f.emit(b)
			case '*':
				if f.myStmtIsSet && f.mySetPhase == 3 {
					if len(avail) < 2 && !f.eof {
						return nil
					}
					if len(avail) >= 2 && avail[1] == '/' {
						f.myLineStart = false
						f.myStmtFirst = false
						f.myInCondVersion = false
						f.myPrevIdentChar = false
						f.emitN(2)
						continue
					}
				}
				if err := f.checkMySetNonLiteral(); err != nil {
					return err
				}
				f.myLineStart = false
				f.myStmtFirst = false
				f.myInCondVersion = false
				f.myPrevIdentChar = false
				f.emit(b)
			case ';':
				if f.myStmtIsSet && (f.mySetSawColon || f.mySetPhase == 1 || f.mySetPhase == 2) {
					return errors.New("SQL restore rejected: invalid sql_mode assignment")
				}
				f.myLineStart = true
				f.myStmtFirst = true
				f.myStmtIsSet = false
				f.mySetPhase = 0
				f.mySetSawColon = false
				f.myParenDepth = 0
				f.myInCondVersion = false
				f.myPrevIdentChar = false
				f.emit(b)
			default:
				if (f.myLineStart || f.myStmtFirst || f.myStmtIsSet) && !f.myPrevIdentChar && isMyIdentStart(b) {
					if f.mySetSawColon {
						return errors.New("SQL restore rejected: invalid sql_mode assignment")
					}
					n := 1
					for n < len(avail) && n < maxMyWordLen && isMyIdentCont(avail[n]) {
						n++
					}
					if n == len(avail) && !f.eof {
						return nil
					}
					if n == maxMyWordLen && n < len(avail) && isMyIdentCont(avail[n]) {
						if err := f.checkMySetNonLiteral(); err != nil {
							return err
						}
						f.myLineStart = false
						f.myStmtFirst = false
						f.myInCondVersion = false
						f.myInLongIdent = true
						f.emitN(n)
						continue
					}
					word := string(avail[:n])
					if f.myLineStart && isForbiddenMySQLCommand(word) {
						if n == len(avail) {
							return fmt.Errorf("SQL restore rejected: mysql client command %q is not allowed", strings.ToLower(word))
						}
						next := avail[n]
						if isMySpace(next) || next == ';' {
							return fmt.Errorf("SQL restore rejected: mysql client command %q is not allowed", strings.ToLower(word))
						}
					}
					if err := f.onMyWord(word); err != nil {
						return err
					}
					f.myLineStart = false
					f.myInCondVersion = false
					f.myPrevIdentChar = true
					f.emitN(n)
					continue
				}
				if f.myInCondVersion && b >= '0' && b <= '9' {
					f.myLineStart = false
					f.myPrevIdentChar = false
					f.emit(b)
					continue
				}
				if err := f.checkMySetNonLiteral(); err != nil {
					return err
				}
				f.myLineStart = false
				f.myStmtFirst = false
				f.myInCondVersion = false
				f.myPrevIdentChar = isMyIdentCont(b)
				f.emit(b)
			}

		case myLineComment:
			i := bytes.IndexByte(avail, '\n')
			if i >= 0 {
				f.emitN(i + 1)
				f.state = myNormal
				f.myLineStart = true
				continue
			}
			f.emitN(len(avail))

		case myBlockComment:
			i := bytes.Index(avail, []byte("*/"))
			if i >= 0 {
				f.emitN(i + 2)
				f.state = myNormal
				continue
			}
			if f.eof {
				f.emitN(len(avail))
				continue
			}
			if len(avail) >= 2 {
				f.emitN(len(avail) - 1)
			} else {
				return nil
			}

		case mySingleQuote:
			b := avail[0]
			if f.escaped {
				f.escaped = false
				if b == '\\' {
					f.trailingBS++
				} else {
					f.trailingBS = 0
				}
				if f.myLitForSQLMode {
					f.captureLit(b)
				}
				f.emit(b)
				continue
			}
			if b == '\\' {
				f.trailingBS++
				f.escaped = !f.mySawNoBackslashEsc
				if f.myLitForSQLMode && !f.escaped {
					f.captureLit(b)
				}
				f.emit(b)
				continue
			}
			if b == '\'' {
				if f.mySawNoBackslashEsc && f.trailingBS%2 == 1 {
					return errors.New("SQL restore rejected: ambiguous backslash-quote under NO_BACKSLASH_ESCAPES")
				}
				if len(avail) < 2 && !f.eof {
					return nil
				}
				if len(avail) >= 2 && avail[1] == '\'' {
					f.trailingBS = 0
					if f.myLitForSQLMode {
						f.captureLit('\'')
					}
					f.emitN(2)
					continue
				}
				if f.myLitForSQLMode {
					f.noteMySQLLiteralModes()
					f.myLitForSQLMode = false
					f.mySetPhase = 3
				}
				f.state = myNormal
				f.emit(b)
				continue
			}
			f.trailingBS = 0
			if f.myLitForSQLMode {
				f.captureLit(b)
			}
			f.emit(b)

		case myDoubleQuote:
			b := avail[0]
			if f.escaped {
				f.escaped = false
				if b == '\\' {
					f.trailingBS++
				} else {
					f.trailingBS = 0
				}
				if f.myLitForSQLMode {
					f.captureLit(b)
				}
				f.emit(b)
				continue
			}
			if b == '\\' {
				f.trailingBS++
				f.escaped = !f.mySawANSIQuotes && !f.mySawNoBackslashEsc
				if f.myLitForSQLMode && !f.escaped {
					f.captureLit(b)
				}
				f.emit(b)
				continue
			}
			if b == '"' {
				if (f.mySawANSIQuotes || f.mySawNoBackslashEsc) && f.trailingBS%2 == 1 {
					return errors.New("SQL restore rejected: ambiguous backslash-quote in double-quoted string")
				}
				if len(avail) < 2 && !f.eof {
					return nil
				}
				if len(avail) >= 2 && avail[1] == '"' {
					f.trailingBS = 0
					if f.myLitForSQLMode {
						f.captureLit('"')
					}
					f.emitN(2)
					continue
				}
				if f.myLitForSQLMode {
					f.noteMySQLLiteralModes()
					f.myLitForSQLMode = false
					f.mySetPhase = 3
				}
				f.state = myNormal
				f.emit(b)
				continue
			}
			f.trailingBS = 0
			if f.myLitForSQLMode {
				f.captureLit(b)
			}
			f.emit(b)

		case myBacktick:
			b := avail[0]
			if b == '`' {
				if len(avail) < 2 && !f.eof {
					return nil
				}
				if len(avail) >= 2 && avail[1] == '`' {
					if f.myStmtIsSet {
						f.captureLit('`')
					}
					f.emitN(2)
					continue
				}
				if f.myStmtIsSet && f.mySetPhase == 0 {
					if !f.litTruncated && strings.EqualFold(string(f.litBuf), "sql_mode") {
						f.mySetPhase = 1
						f.mySetSawColon = false
					} else {
						f.mySetPhase = 4
					}
				}
				f.state = myNormal
				f.emit(b)
				continue
			}
			if f.myStmtIsSet {
				f.captureLit(b)
			}
			f.emit(b)
		}
	}
	return nil
}
