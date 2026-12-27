package backups

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

func filterAll(t *testing.T, kind agentv1.BackupDatabaseKind, sql string, oneByte bool) (string, error) {
	t.Helper()
	var r io.Reader = strings.NewReader(sql)
	if oneByte {
		r = iotest.OneByteReader(r)
	}
	b, err := io.ReadAll(safeSQLRestoreReader(kind, r))
	return string(b), err
}

func TestSafeSQLRestoreReaderPostgres(t *testing.T) {
	pgKind := agentv1.BackupDatabaseKind_BACKUP_DATABASE_KIND_POSTGRES
	valid := []struct {
		name string
		sql  string
	}{
		{
			"plain pg_dump",
			"SET standard_conforming_strings = on;\n" +
				"SELECT pg_catalog.set_config('search_path', '', false);\n" +
				"CREATE TABLE t (a text, b text);\n" +
				"INSERT INTO t VALUES ('a''b', E'c\\'d\\\\e\\!notcmd');\n" +
				"INSERT INTO t VALUES ('\\! also safe');\n" +
				"INSERT INTO t VALUES ('trailing\\');\n",
		},
		{
			"copy data with meta-like lines",
			"COPY public.t (\"from\", stdin) FROM stdin;\n" +
				"1\t\\N\t\\\\.\n" +
				"\\! id\n" +
				"\\copy foo FROM '/etc/passwd'\n" +
				"\\.\n" +
				"SELECT 1;\n",
		},
		{
			"copy with crlf and comment",
			"COPY t FROM stdin; -- comment\r\n" +
				"\\! id\r\n" +
				"\\.\r\n" +
				"SELECT 2;\r\n",
		},
		{
			"copy terminated at eof",
			"COPY t FROM stdin;\n\\! id\n\\.",
		},
		{
			"copy with options",
			"COPY t FROM stdin WITH (FORMAT text, DELIMITER ';');\n\\! id\n\\.\nSELECT 1;\n",
		},
		{
			"dollar quote variants",
			"CREATE FUNCTION f() RETURNS text LANGUAGE sql AS $$\n" +
				"SELECT '\\! id';\n" +
				"$$;\n" +
				"SELECT $tag$ \\! id $other$ \\copy x FROM PROGRAM 'id' $tag$;\n",
		},
		{
			"comments and double quotes",
			"-- \\! id\n" +
				"/* outer /* inner */ still comment \\! id */\n" +
				"SELECT \"col\\name\", \"a\"\"b\" FROM t;\n",
		},
		{
			"copy to stdout without meta command",
			"COPY t TO stdout;\nSELECT 1;\n",
		},
		{
			"set session standard_conforming_strings quoted on",
			"SET SESSION standard_conforming_strings TO 'on';\nSELECT 'a\\';\n",
		},
		{
			"nested harmless set_config",
			"SELECT set_config('search_path', set_config('client_encoding', 'UTF8', false), false);\n",
		},
	}
	for _, tc := range valid {
		t.Run("allow/"+tc.name, func(t *testing.T) {
			for _, oneByte := range []bool{false, true} {
				got, err := filterAll(t, pgKind, tc.sql, oneByte)
				if err != nil {
					t.Fatalf("oneByte=%v unexpected error: %v", oneByte, err)
				}
				if got != tc.sql {
					t.Fatalf("oneByte=%v sql modified:\n got %q\nwant %q", oneByte, got, tc.sql)
				}
			}
		})
	}

	rejected := []struct {
		name string
		sql  string
	}{
		{"bang command", "\\! id\n"},
		{"copy program", "\\copy t FROM PROGRAM 'id'\n"},
		{"include", "\\i /etc/passwd\n"},
		{"include relative", "\\ir /etc/passwd\n"},
		{"output", "\\o /tmp/x\n"},
		{"gexec pipe", "SELECT 1 \\g |id\n"},
		{"write", "SELECT 1 \\w /tmp/x\n"},
		{"setenv", "\\setenv FOO bar\n"},
		{"mid-line bang", "SELECT 1; \\! id\n"},
		{"after copy terminator", "COPY t FROM stdin;\n1\n\\.\n\\! id\n"},
		{"same line after copy semicolon", "COPY t FROM stdin; \\! id\n"},
		{"trailing sql after copy semicolon", "COPY t FROM stdin; SELECT 1;\n"},
		{"invalid copy terminator", "COPY t FROM stdin;\n1\n\\. \\! id\n"},
		{"copy from program then bang", "COPY t FROM PROGRAM 'id';\n\\! id\n"},
		{"copy to stdout then bang", "COPY t TO stdout;\n\\! id\n"},
		{"fake copy in string", "SELECT 'COPY t FROM stdin;\n'; \\! id\n"},
		{"positional param not dollar quote", "SELECT $1; \\! id\n"},
		{"after dollar quote", "SELECT $tag$ ok $tag$; \\! id\n"},
		{"after nested block comment", "SELECT /* outer /* inner */ */ \\! id;\n"},
		{"after escaped backslash in E string", "SELECT E'a\\\\'; \\! id\n"},
		{"double quote does not escape backslash", "SELECT \"a\\\"; \\! id\n"},
		{"ambiguous quote before std strings on", "SELECT 'a\\'; SELECT '\n\\! id\n';\n"},
		{"disable std strings", "SET standard_conforming_strings = off;\n"},
		{"disable std strings quoted", "SET standard_conforming_strings = 'off';\n"},
		{"set_config std strings", "SELECT set_config('standard_conforming_strings', 'off', false);\n"},
		{"nested set_config std strings", "SELECT set_config('search_path', set_config('standard_conforming_strings', 'off', false), false);\n"},
		{"nested subquery set_config std strings", "SELECT set_config('search_path', (SELECT set_config('standard_conforming_strings', 'off', false)), false);\n"},
		{"set_config escaped std strings", "SELECT set_config(E'standard_\\x63onforming_strings', 'off', false);\n"},
		{"quoted set_config std strings", "SELECT \"set_config\"('standard_conforming_strings', 'off', false);\n"},
		{"quoted SET std strings invalidates", "SET standard_conforming_strings = on;\nSET \"standard_conforming_strings\" = off;\nSELECT 'a\\';\n"},
		{"reset invalidates std strings", "SET standard_conforming_strings = on;\nRESET ALL;\nSELECT 'a\\';\n"},
		{"rollback invalidates std strings", "SET standard_conforming_strings = on;\nROLLBACK;\nSELECT 'a\\';\n"},
		{"set local does not enable std strings", "SET LOCAL standard_conforming_strings TO 'on';\nSELECT 'a\\';\n"},
		{"set_config dollar quoted", "SELECT set_config($$standard_conforming_strings$$, 'off', false);\n"},
		{"set_config concatenated", "SELECT set_config('standard_conforming' || '_strings', 'off', false);\n"},
		{"set_config adjacent literals", "SELECT set_config('standard_conforming'\n'_strings', 'off', false);\n"},
		{"set_config named args", "SELECT set_config(new_value => 'off', setting_name => 'standard_conforming_strings', is_local => false);\n"},
		{"set_config expression", "SELECT set_config(lower('STANDARD_CONFORMING_STRINGS'), 'off', false);\n"},
		{"set_config unicode ident", "SELECT U&\"\\0073et_config\"($$standard_conforming_strings$$, 'off', false);\n"},
		{"set_config oversized arg", "SELECT set_config('" + strings.Repeat("a", 520) + "', 'off', false);\n"},
		{"set unicode ident invalidates std strings", "SET standard_conforming_strings = on;\nSET U&\"standard_conforming_strings\" = off;\nSELECT 'a\\';\n"},
		{"set std strings non-literal", "SET standard_conforming_strings = $$on$$;\n"},
		{"do execute set std strings off", "DO $$ BEGIN EXECUTE 'SET standard_conforming_strings = off'; END $$;\n"},
		{"execute statement", "EXECUTE change_mode;\n"},
		{"prepare statement", "PREPARE change_mode AS SELECT 1;\n"},
		{"bare backslash at eof", "SELECT 1; \\"},
	}
	for _, tc := range rejected {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			for _, oneByte := range []bool{false, true} {
				out, err := filterAll(t, pgKind, tc.sql, oneByte)
				if err == nil {
					t.Fatalf("oneByte=%v expected error for %q", oneByte, tc.sql)
				}
				if strings.Contains(out, "\\! id") && !strings.Contains(tc.name, "fake copy") && !strings.Contains(tc.name, "ambiguous") && !strings.Contains(tc.name, "after copy terminator") {
					t.Fatalf("oneByte=%v forbidden command leaked to output: %q", oneByte, out)
				}
			}
		})
	}
}

func TestSafeSQLRestoreReaderMySQL(t *testing.T) {
	for _, kind := range []agentv1.BackupDatabaseKind{
		agentv1.BackupDatabaseKind_BACKUP_DATABASE_KIND_MYSQL,
		agentv1.BackupDatabaseKind_BACKUP_DATABASE_KIND_MARIADB,
	} {
		valid := []struct {
			name string
			sql  string
		}{
			{
				"mysqldump header and data",
				"/*!40101 SET @OLD_SQL_MODE=@@SQL_MODE, SQL_MODE='NO_AUTO_VALUE_ON_ZERO' */;\n" +
					"/*M!100100 SET @OLD_MODE=1 */;\n" +
					"-- comment with \\! id\n" +
					"# hash comment with system id\n" +
					"/* block comment\nsystem id\n\\! id\n*/\n" +
					"CREATE TABLE `system` (`source` int, system_flag int, source_id int, tee_time int);\n" +
					"INSERT INTO `system` VALUES ('system id', 'a\\'b\\\\', \"c\\\"d\\\"\" , '\\! notcmd');\n" +
					"SELECT\n  `tee`\nFROM `system`;\n",
			},
			{
				"insert literal NO_BACKSLASH_ESCAPES does not affect escaping",
				"INSERT INTO notes VALUES ('NO_BACKSLASH_ESCAPES'); INSERT INTO notes VALUES ('it\\'s fine');",
			},
			{
				"insert literal ANSI_QUOTES does not affect quotes",
				"INSERT INTO notes VALUES ('ANSI_QUOTES'); SELECT \"col\" FROM t WHERE a = 'it\\'s';",
			},
			{
				"insert literal ANSI_QUOTES leaves double quote escaping intact",
				"INSERT INTO notes VALUES ('ANSI_QUOTES'); SELECT \"a\\\"b\";",
			},
			{
				"update set and sql_mode column do not activate modes",
				"UPDATE notes SET body = 'NO_BACKSLASH_ESCAPES', sql_mode = 'ANSI_QUOTES'; SELECT 'it\\'s', \"a\\\"b\";",
			},
			{
				"insert into sql_mode column does not activate modes",
				"INSERT INTO settings (sql_mode) VALUES ('NO_BACKSLASH_ESCAPES'); SELECT 'it\\'s';",
			},
			{
				"set unrelated user variable does not activate modes",
				"SET @note = 'NO_BACKSLASH_ESCAPES'; SELECT 'it\\'s';",
			},
			{
				"conditional comment ANSI_QUOTES allows single quote escaping",
				"/*!50000 SET @@sql_mode='ANSI_QUOTES' */; SELECT 'x\\'';",
			},
			{
				"long insert literal containing mode name",
				"INSERT INTO notes VALUES ('" + strings.Repeat("a", 600) + "NO_BACKSLASH_ESCAPES'); SELECT 'it\\'s';",
			},
			{
				"long identifier ending with sql_mode in set",
				"SET a_very_long_var_sql_mode = 'NO_BACKSLASH_ESCAPES'; SELECT 'it\\'s';",
			},
			{
				"mysqldump footer restores OLD_SQL_MODE and client charset",
				"/*!40101 SET @OLD_SQL_MODE=@@SQL_MODE, SQL_MODE='NO_AUTO_VALUE_ON_ZERO' */;\n" +
					"INSERT INTO t VALUES ('ok');\n" +
					"/*!40101 SET SQL_MODE=@OLD_SQL_MODE */;\n" +
					"/*!40101 SET CHARACTER_SET_CLIENT=@OLD_CHARACTER_SET_CLIENT */;\n",
			},
		}
		for _, tc := range valid {
			t.Run(kind.String()+"/allow/"+tc.name, func(t *testing.T) {
				for _, oneByte := range []bool{false, true} {
					got, err := filterAll(t, kind, tc.sql, oneByte)
					if err != nil {
						t.Fatalf("oneByte=%v unexpected error: %v", oneByte, err)
					}
					if got != tc.sql {
						t.Fatalf("oneByte=%v sql modified:\n got %q\nwant %q", oneByte, got, tc.sql)
					}
				}
			})
		}

		rejected := []struct {
			name string
			sql  string
		}{
			{"bang", "\\! id\n"},
			{"tee short", "\\T /tmp/out\n"},
			{"source short", "\\. /etc/passwd\n"},
			{"pager short", "\\P /bin/sh\n"},
			{"edit short", "\\e\n"},
			{"trailing backslash", "SELECT 1; \\"},
			{"system cmd", "system id\n"},
			{"SYSTEM upper", "SYSTEM id\n"},
			{"indented system", "  \tsystem id\n"},
			{"source cmd", "source /etc/passwd\n"},
			{"tee cmd", "tee /tmp/out\n"},
			{"pager cmd", "pager /bin/sh\n"},
			{"edit cmd", "edit\n"},
			{"comment before system", "/* c */ system id\n"},
			{"after semicolon", "SELECT 1; system id\n"},
			{"command at eof", "SELECT 1;\nsystem"},
			{"conditional comment bang", "/*!40101 \\! id */\n"},
			{"conditional comment system newline", "/*!40101\nsystem id\n*/\n"},
			{"ansi quotes backslash quote", "SET sql_mode='ANSI_QUOTES';\nSELECT \"a\\\";\n"},
			{"no backslash escapes quote", "SET sql_mode='NO_BACKSLASH_ESCAPES';\nSELECT 'a\\';\n"},
			{"no backslash escapes insert quote", "SET sql_mode='NO_BACKSLASH_ESCAPES'; INSERT INTO t VALUES ('x\\'');"},
			{"set session concat no backslash escapes", "SET SESSION sql_mode = CONCAT(@@sql_mode, ',NO_BACKSLASH_ESCAPES'); INSERT INTO t VALUES ('x\\'');"},
			{"conditional comment ansi quotes double quote", "/*!50000 SET @@sql_mode='ANSI_QUOTES' */; SELECT \"x\\\";"},
			{"mariadb conditional comment no backslash escapes", "/*M!100100 SET @@sql_mode='NO_BACKSLASH_ESCAPES' */; SELECT 'x\\'';"},
			{"conditional comment no space before set", "/*!50000SET @@sql_mode='NO_BACKSLASH_ESCAPES' */; SELECT 'x\\'';"},
			{"double quoted sql_mode value", "SET sql_mode=\"NO_BACKSLASH_ESCAPES\"; SELECT 'x\\'';"},
			{"backticked sql_mode identifier", "SET `sql_mode`='NO_BACKSLASH_ESCAPES'; SELECT 'x\\'';"},
			{"escaped chars in sql_mode value", "SET sql_mode='\\N\\O\\_\\B\\A\\C\\K\\S\\L\\A\\S\\H\\_\\E\\S\\C\\A\\P\\E\\S'; SELECT 'x\\'';"},
			{"truncated sql_mode value fails closed", "SET sql_mode='" + strings.Repeat(" ", 520) + "NO_BACKSLASH_ESCAPES'; SELECT 'x\\'';"},
			{"set multi assign ansi quotes", "SET @OLD_SQL_MODE=@@SQL_MODE, SQL_MODE='ANSI_QUOTES'; SELECT \"x\\\";"},
			{"set sql_mode user var", "SET @m = 'NO_BACKSLASH_ESCAPES'; SET sql_mode = @m;"},
			{"set sql_mode old_sql_mode fails closed on trailing backslash quote", "SET @OLD_SQL_MODE='NO_BACKSLASH_ESCAPES'; SET SQL_MODE=@OLD_SQL_MODE; SELECT 'a\\'\n\\! id\n-- ';"},
			{"set sql_mode old_sql_mode expression rejected", "SET SQL_MODE=@OLD_SQL_MODE + 1;"},
			{"set sql_mode old_sql_mode prefix rejected", "SET SQL_MODE=@OLD_SQL_MODE_2;"},
			{"set sql_mode concat", "SET sql_mode = CONCAT('NO_BACKSLASH', '_ESCAPES');"},
			{"set sql_mode numeric bitmask", "SET sql_mode = 524288;"},
			{"set sql_mode hex bitmask", "SET sql_mode = 0x80000;"},
			{"set sql_mode sysvar", "SET sql_mode = @@global.sql_mode;"},
			{"set sql_mode colon assign var", "SET @@session.sql_mode := @m;"},
			{"set sql_mode charset prefix", "SET sql_mode = _utf8mb4'NO_BACKSLASH_ESCAPES';"},
			{"set sql_mode adjacent literals", "SET sql_mode = 'NO_AUTO_VALUE_ON_ZERO' 'NO_BACKSLASH_ESCAPES';"},
			{"set sql_mode after paren var", "SET @a = func(1, 2), sql_mode = @m;"},
			{"prepare statement", "PREPARE stmt FROM @s;"},
			{"execute statement", "EXECUTE stmt;"},
			{"conditional comment prepare", "/*!40101 PREPARE stmt FROM @s */;"},
			{"comment before set sql_mode", "/* c */ SET sql_mode='NO_BACKSLASH_ESCAPES'; SELECT 'x\\'';"},
			{"system on newline inside set", "SET\nsystem id;\n"},
		}
		for _, tc := range rejected {
			t.Run(kind.String()+"/reject/"+tc.name, func(t *testing.T) {
				for _, oneByte := range []bool{false, true} {
					if _, err := filterAll(t, kind, tc.sql, oneByte); err == nil {
						t.Fatalf("oneByte=%v expected error for %q", oneByte, tc.sql)
					}
				}
			})
		}
	}
}

func TestDBRestoreConnAndSandbox(t *testing.T) {
	dir := t.TempDir()
	// MariaDB TCP restore: no option file, --no-defaults first, --sandbox, MYSQL_PWD in env.
	mdTCP := &agentv1.BackupDatabaseSource{
		Kind: agentv1.BackupDatabaseKind_BACKUP_DATABASE_KIND_MARIADB,
		Name: "shop", Host: "127.0.0.1", Port: 3307, Username: "bk", Password: "secret-mysql-pw",
	}
	conn, unpriv, err := newDBRestoreConn(mdTCP, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.cleanup()
	if !unpriv || conn.optFile != "" {
		t.Fatalf("expected unpriv=true and no optFile, got unpriv=%v optFile=%q", unpriv, conn.optFile)
	}
	if !contains(conn.env, "MYSQL_PWD=secret-mysql-pw") {
		t.Fatalf("MYSQL_PWD missing from env: %v", conn.env)
	}
	args := restoreArgs(mdTCP, conn, "shop")
	if args[0] != "--no-defaults" || !contains(args, "--protocol=TCP") || !contains(args, "--host=127.0.0.1") ||
		!contains(args, "--port=3307") || !contains(args, "--user=bk") || !contains(args, "--sandbox") {
		t.Fatalf("unexpected mariadb TCP restore args: %v", args)
	}
	if strings.Contains(strings.Join(args, " "), "secret-mysql-pw") {
		t.Fatalf("password leaked into args: %v", args)
	}
	if got := conn.redactor.String("failed with secret-mysql-pw"); strings.Contains(got, "secret-mysql-pw") {
		t.Fatalf("redactor failed: %q", got)
	}

	// MySQL TCP restore: no --sandbox, still --no-defaults + MYSQL_PWD + unpriv.
	myTCP := cloneDB(mdTCP)
	myTCP.Kind = agentv1.BackupDatabaseKind_BACKUP_DATABASE_KIND_MYSQL
	myConn, myUnpriv, err := newDBRestoreConn(myTCP, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer myConn.cleanup()
	myArgs := restoreArgs(myTCP, myConn, "shop")
	if !myUnpriv || myArgs[0] != "--no-defaults" || contains(myArgs, "--sandbox") {
		t.Fatalf("unexpected mysql TCP restore args=%v unpriv=%v", myArgs, myUnpriv)
	}

	// Local MariaDB socket restore: keeps option file, unpriv=false, still passes --sandbox.
	mdLocal := &agentv1.BackupDatabaseSource{
		Kind: agentv1.BackupDatabaseKind_BACKUP_DATABASE_KIND_MARIADB,
		Name: "shop", Username: "bk",
	}
	lconn, lunpriv, err := newDBRestoreConn(mdLocal, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lconn.cleanup()
	if lunpriv || lconn.optFile == "" {
		t.Fatalf("expected local restore unpriv=false with optFile, got unpriv=%v optFile=%q", lunpriv, lconn.optFile)
	}
	largs := restoreArgs(mdLocal, lconn, "shop")
	if !strings.HasPrefix(largs[0], "--defaults-extra-file=") || !contains(largs, "--sandbox") {
		t.Fatalf("unexpected local mariadb restore args: %v", largs)
	}

	// loadDatabase rejects malicious SQL even when runner ignores stdin error, and sets Unprivileged.
	r := newFakeRunner()
	r.paths["psql"] = "/usr/bin/psql"
	r.handlers["psql"] = func(c Cmd) error { return nil }
	s := testService(t, Config{AllowedRoots: []string{dir}, StagingDir: filepath.Join(dir, "staging")}, Options{Runner: r})
	err = s.loadDatabase(context.Background(), pg("app"), "app", strings.NewReader("SELECT 1;\n\\! id\n"))
	if err == nil {
		t.Fatal("expected loadDatabase to reject psql meta-command")
	}
	calls := r.callsOf("psql")
	if len(calls) != 1 || !calls[0].Unprivileged {
		t.Fatalf("expected psql call with Unprivileged=true, got %+v", calls)
	}

	// Unprivileged env and credential helpers.
	env := buildCmdEnv(baseEnv, []string{"MYSQL_PWD=x"}, true)
	if !contains(env, "HOME=/nonexistent") || contains(env, "HOME=/root") || !contains(env, "MYSQL_PWD=x") {
		t.Fatalf("unexpected unprivileged env: %v", env)
	}
	cred := unprivilegedCredential()
	if cred.Uid == 0 || cred.Gid == 0 || len(cred.Groups) != 0 {
		t.Fatalf("unexpected unprivileged credential: %+v", cred)
	}
}

func TestDeniedPathsValidationAndWalks(t *testing.T) {
	base := t.TempDir()
	staging := filepath.Join(base, "staging")
	s := testService(t, Config{
		AllowedRoots: []string{"/etc", "/var/lib", base},
		RestoreRoots: []string{"/etc", "/var/lib", base},
		StagingDir:   staging,
	}, Options{})

	// Allowed parent dirs and public SSH key remain valid.
	for _, okPath := range []string{"/etc", "/var/lib", "/etc/ssh/ssh_host_ed25519_key.pub", filepath.Join(base, "app")} {
		if err := s.ValidateAction(runAction(validRepo(), dirSource("ok", okPath, nil, nil))); err != nil {
			t.Fatalf("expected %q to be allowed, got %v", okPath, err)
		}
	}
	// Denied sensitive paths are rejected for both backup sources and restore targets.
	for _, bad := range []string{
		"/var/lib/zenitdeck",
		"/var/lib/zenitdeck/agent.key",
		"/etc/shadow",
		"/etc/shadow-",
		"/etc/gshadow",
		"/etc/gshadow-",
		"/etc/ssh/ssh_host_ed25519_key",
		"/etc/ssh/ssh_host_rsa_key",
		staging,
		filepath.Join(staging, "sub"),
	} {
		if err := s.ValidateAction(runAction(validRepo(), dirSource("bad", bad, nil, nil))); err == nil {
			t.Fatalf("expected source %q to be denied", bad)
		}
		restoreAct := &agentv1.BackupAction{Op: &agentv1.BackupAction_Restore{Restore: &agentv1.RestoreBackup{
			Repository: validRepo(), SnapshotId: testSnap, TargetPath: bad,
		}}}
		if err := s.ValidateAction(restoreAct); err == nil {
			t.Fatalf("expected restore target %q to be denied", bad)
		}
	}

	// Symlink inside allowed root pointing to denied path is rejected by resolveUnderDenied.
	etcRoot := filepath.Join(base, "root")
	secretDir := filepath.Join(etcRoot, "zenitdeck")
	secretFile := filepath.Join(etcRoot, "shadow")
	sshDir := filepath.Join(etcRoot, "ssh")
	os.MkdirAll(secretDir, 0o700)
	os.MkdirAll(sshDir, 0o700)
	os.WriteFile(secretFile, []byte("secret"), 0o600)
	os.WriteFile(filepath.Join(secretDir, "agent.key"), []byte("privkey"), 0o600)
	os.WriteFile(filepath.Join(sshDir, "ssh_host_ed25519_key"), []byte("hostpriv"), 0o600)
	os.WriteFile(filepath.Join(sshDir, "ssh_host_ed25519_key.pub"), []byte("hostpub"), 0o644)
	os.WriteFile(filepath.Join(etcRoot, "normal.conf"), []byte("ok"), 0o644)

	linkToSecret := filepath.Join(etcRoot, "link_zd")
	os.Symlink(secretDir, linkToSecret)
	linkToRealZD := filepath.Join(etcRoot, "link_real_zd")
	os.Symlink("/var/lib/zenitdeck", linkToRealZD)

	denied := []string{secretDir, secretFile, filepath.Join(sshDir, "ssh_host_*_key")}
	if _, err := resolveUnderDenied(linkToSecret, []string{etcRoot}, denied); err == nil {
		t.Fatal("symlink into denied dir was accepted")
	}
	if _, err := resolveUnderDenied(linkToRealZD, []string{etcRoot}, DefaultDeniedPaths); err == nil {
		t.Fatal("symlink into /var/lib/zenitdeck was accepted")
	}

	// writeTarWithDenied skips denied dir, file, and glob-matched key when walking parent root.
	var buf bytes.Buffer
	_, sums, err := writeTarWithDenied(context.Background(), &buf, etcRoot, nil, nil, denied, 100, nil)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, sm := range sums {
		seen[sm.Path] = true
	}
	if !seen["normal.conf"] || !seen["ssh/ssh_host_ed25519_key.pub"] {
		t.Fatalf("expected allowed files in archive, got %v", seen)
	}
	if seen["shadow"] || seen["zenitdeck/agent.key"] || seen["ssh/ssh_host_ed25519_key"] {
		t.Fatalf("denied secret included in archive: %v", seen)
	}

	// resticEngine passes --exclude for denied paths and skips denied files in fileList.
	r := newFakeRunner()
	fr := &fakeRestic{}
	r.paths["restic"] = "/usr/bin/restic"
	r.handlers["restic"] = fr.handle
	rs := testService(t, Config{AllowedRoots: []string{etcRoot}, StagingDir: staging}, Options{Runner: r, Hostname: func() string { return "web1" }})
	repo := validRepo()
	repo.Engine = agentv1.BackupEngine_BACKUP_ENGINE_RESTIC
	if _, err := rs.Run(context.Background(), &agentv1.RunBackup{
		Repository: repo, SnapshotId: testSnap,
		Sources: []*agentv1.BackupSource{dirSource("etc", etcRoot, nil, nil)},
	}, noProgress); err != nil {
		t.Fatal(err)
	}
	var backupArgs []string
	for _, c := range r.callsOf("restic") {
		if contains(c.Args, "backup") {
			backupArgs = c.Args
		}
	}
	excludes := argValue(backupArgs, "--exclude")
	for _, want := range []string{"/var/lib/zenitdeck", "/etc/shadow", "/etc/gshadow", "/etc/ssh/ssh_host_*_key", staging} {
		if !contains(excludes, want) {
			t.Fatalf("restic missing --exclude %q (got %v)", want, excludes)
		}
	}
	re, err := rs.restic(context.Background(), repo, "/usr/bin/restic")
	if err != nil {
		t.Fatal(err)
	}
	re.s = testService(t, Config{AllowedRoots: []string{etcRoot}, StagingDir: secretDir}, Options{Runner: r})
	listPath, count, err := re.fileList(context.Background(), etcRoot, []string{"*.key", "*.conf"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(listPath)
	rawList, _ := os.ReadFile(listPath)
	if count != 1 || !strings.Contains(string(rawList), "normal.conf") || strings.Contains(string(rawList), "agent.key") {
		t.Fatalf("fileList leaked denied file: count=%d list=%q", count, rawList)
	}
}

func TestPrepareTargetStrictAndSafeLabel(t *testing.T) {
	base := t.TempDir()
	restoreRoot := filepath.Join(base, "restore")
	os.MkdirAll(restoreRoot, 0o755)
	os.Symlink(restoreRoot, filepath.Join(restoreRoot, "self"))

	if r, _, err := prepareTarget(filepath.Join(restoreRoot, "self"), []string{restoreRoot}, true); err == nil {
		r.Close()
		t.Fatal("symlink resolving to restore root itself must be rejected")
	}

	// safeLabel must avoid collisions across distinct valid labels and bound length.
	labels := []string{"dir:app", "dir/app", "dir@app", "dir_app", "a", "a.", "a..", strings.Repeat("a:", 64)}
	seen := map[string]string{}
	for _, l := range labels {
		got := safeLabel(l)
		if strings.ContainsAny(got, "/:") || strings.HasPrefix(got, ".") || len(got) > 255 {
			t.Fatalf("unsafe safeLabel(%q) = %q", l, got)
		}
		if prev, dup := seen[got]; dup {
			t.Fatalf("safeLabel collision: %q and %q both mapped to %q", prev, l, got)
		}
		seen[got] = l
	}
}

func TestResticArgSeparatorAndSnapshotValidation(t *testing.T) {
	r := newFakeRunner()
	fr := &fakeRestic{}
	r.paths["restic"] = "/usr/bin/restic"
	r.paths["psql"] = "/usr/bin/psql"
	r.handlers["restic"] = fr.handle
	r.handlers["psql"] = func(c Cmd) error { return nil }
	base := t.TempDir()
	src := filepath.Join(base, "srv")
	os.MkdirAll(filepath.Join(src, "app"), 0o755)
	os.WriteFile(filepath.Join(src, "app", "a.txt"), []byte("x"), 0o600)
	restoreRoot := filepath.Join(base, "restore")
	os.MkdirAll(restoreRoot, 0o755)
	s := testService(t, Config{
		AllowedRoots: []string{src}, RestoreRoots: []string{restoreRoot}, StagingDir: filepath.Join(base, "staging"),
	}, Options{Runner: r, Hostname: func() string { return "web1" }})
	repo := validRepo()
	repo.Engine = agentv1.BackupEngine_BACKUP_ENGINE_RESTIC
	re, err := s.restic(context.Background(), repo, "/usr/bin/restic")
	if err != nil {
		t.Fatal(err)
	}
	goodID := fmt.Sprintf("%064x", 42)
	// Include a malicious snapshot ID starting with "--": snapshots() must drop it.
	fr.snaps = []resticSnapshot{
		{ID: "--evil", Time: time.Now(), Hostname: "web1", Tags: []string{"zd-job:" + testJob, "zd-snap:" + testSnap, "zd-src:evil", "zd-path:/x"}},
		{ID: goodID, Time: time.Now(), Hostname: "web1", Tags: []string{"zd-job:" + testJob, "zd-snap:" + testSnap, "zd-src:db"}, Paths: []string{"/db.sql"}},
		{ID: fmt.Sprintf("%064x", 43), Time: time.Now(), Hostname: "web1", Tags: []string{"zd-job:" + testJob, "zd-snap:" + testSnap, "zd-src:app", "zd-path:" + filepath.Join(src, "app")}},
	}
	snaps, err := re.snapshots(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(snaps) != 1 || len(snaps[0].Parts) != 2 {
		t.Fatalf("malicious snapshot ID was not filtered: %+v", snaps)
	}
	// RestoreTest must pass "--" before snapshot IDs for both restore and dump.
	if _, err := s.RestoreTest(context.Background(), &agentv1.BackupRestoreTest{Repository: repo, SnapshotId: testSnap}, noProgress); err != nil {
		t.Fatal(err)
	}
	// loadDB must pass "--" before snapshot ID for dump.
	if err := re.loadDB(context.Background(), fr.snaps[1], pg("app"), "app"); err != nil {
		t.Fatal(err)
	}
	var sawRestoreSep, sawDumpSep bool
	for _, c := range r.callsOf("restic") {
		joined := strings.Join(c.Args, " ")
		if strings.Contains(joined, "restore ") && strings.Contains(joined, " -- "+fr.snaps[2].ID+":") {
			sawRestoreSep = true
		}
		if strings.Contains(joined, "dump -- "+goodID+" ") {
			sawDumpSep = true
		}
	}
	if !sawRestoreSep || !sawDumpSep {
		t.Fatalf("missing -- separator in restic calls: restore=%v dump=%v", sawRestoreSep, sawDumpSep)
	}
	// Rollback forget on failure must include "--".
	r2 := newFakeRunner()
	fr2 := &fakeRestic{}
	r2.paths["restic"] = "/usr/bin/restic"
	callCount := 0
	r2.handlers["restic"] = func(c Cmd) error {
		if contains(c.Args, "backup") {
			callCount++
			if callCount == 2 {
				return &ExitError{Code: 1}
			}
		}
		return fr2.handle(c)
	}
	s2 := testService(t, Config{AllowedRoots: []string{src}, StagingDir: filepath.Join(base, "staging2")}, Options{Runner: r2})
	if _, err := s2.Run(context.Background(), &agentv1.RunBackup{
		Repository: repo, SnapshotId: testSnap,
		Sources: []*agentv1.BackupSource{
			dirSource("one", filepath.Join(src, "app"), nil, nil),
			dirSource("two", filepath.Join(src, "app"), nil, nil),
		},
	}, noProgress); err == nil {
		t.Fatal("expected rollback error")
	}
	var sawForgetSep bool
	for _, c := range r2.callsOf("restic") {
		if contains(c.Args, "forget") && contains(c.Args, "--") {
			sawForgetSep = true
		}
	}
	if !sawForgetSep {
		t.Fatal("rollback forget call missing --")
	}

	// Multi-dir restic restore must refuse a planted symlink at safeLabel(label).
	outside := filepath.Join(base, "outside")
	os.MkdirAll(outside, 0o700)
	multiTarget := filepath.Join(restoreRoot, "multi")
	os.MkdirAll(multiTarget, 0o700)
	os.Symlink(outside, filepath.Join(multiTarget, safeLabel("app1")))
	fr.snaps = append(fr.snaps, resticSnapshot{
		ID: fmt.Sprintf("%064x", 44), Time: time.Now(), Hostname: "web1",
		Tags: []string{"zd-job:" + testJob, "zd-snap:" + testSnap, "zd-src:app1", "zd-path:" + filepath.Join(src, "app")},
	})
	if _, err := s.Restore(context.Background(), &agentv1.RestoreBackup{
		Repository: repo, SnapshotId: testSnap, TargetPath: multiTarget, Overwrite: true,
	}, noProgress); err == nil {
		t.Fatal("expected multi-dir restic restore to reject planted symlink")
	}
}

func TestS3CheckRedirect(t *testing.T) {
	// Direct checks on HTTPS->HTTP downgrade, cross-origin stripping, unsupported scheme, and hop cap.
	httpsReq, _ := http.NewRequest(http.MethodGet, "https://s3.example.com/bucket/key", nil)
	httpsReq.Header.Set("Authorization", "AWS4-HMAC-SHA256 secret")
	httpsReq.Header.Set("X-Amz-Date", "20261201T000000Z")
	httpsReq.Header.Set("X-Amz-Content-Sha256", emptySHA256)

	downgradeReq, _ := http.NewRequest(http.MethodGet, "http://s3.example.com/bucket/key", nil)
	downgradeReq.Header = httpsReq.Header.Clone()
	if err := s3CheckRedirect(downgradeReq, []*http.Request{httpsReq}); err == nil {
		t.Fatal("HTTPS->HTTP downgrade must be rejected")
	}
	if downgradeReq.Header.Get("Authorization") != "" || downgradeReq.Header.Get("X-Amz-Date") != "" {
		t.Fatalf("auth headers not stripped on downgrade: %v", downgradeReq.Header)
	}

	crossReq, _ := http.NewRequest(http.MethodGet, "https://evil.example.com/bucket/key", nil)
	crossReq.Header = httpsReq.Header.Clone()
	if err := s3CheckRedirect(crossReq, []*http.Request{httpsReq}); err == nil {
		t.Fatal("cross-origin redirect must be rejected")
	}
	if crossReq.Header.Get("Authorization") != "" || crossReq.Header.Get("X-Amz-Content-Sha256") != "" {
		t.Fatalf("auth headers not stripped on cross-origin redirect: %v", crossReq.Header)
	}

	fileReq, _ := http.NewRequest(http.MethodGet, "file:///etc/passwd", nil)
	fileReq.Header = httpsReq.Header.Clone()
	if err := s3CheckRedirect(fileReq, []*http.Request{httpsReq}); err == nil {
		t.Fatal("unsupported scheme redirect must be rejected")
	}

	sameReq, _ := http.NewRequest(http.MethodGet, "https://s3.example.com/bucket/new", nil)
	if err := s3CheckRedirect(sameReq, []*http.Request{httpsReq}); err != nil {
		t.Fatalf("same-origin redirect should be allowed under cap: %v", err)
	}
	via5 := make([]*http.Request, maxS3Redirects)
	for i := range via5 {
		via5[i] = httpsReq
	}
	if err := s3CheckRedirect(sameReq, via5); err == nil {
		t.Fatal("redirect cap must reject >= maxS3Redirects hops")
	}

	// End-to-end check with httptest servers: cross-origin target is never hit.
	hitCross := false
	crossSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitCross = true
		w.WriteHeader(http.StatusOK)
	}))
	defer crossSrv.Close()
	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, crossSrv.URL+"/steal", http.StatusFound)
	}))
	defer redirSrv.Close()

	ep, err := url.Parse(redirSrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	custom := &http.Client{}
	c := NewS3Client(ep, "b", "", "AKID", "SECRET", true, custom)
	if custom.CheckRedirect != nil {
		t.Fatal("NewS3Client must not mutate caller HTTPClient")
	}
	if _, err := c.GetSmall(context.Background(), "k", 10); err == nil {
		t.Fatal("expected cross-origin redirect error")
	}
	if hitCross {
		t.Fatal("cross-origin redirect target was contacted")
	}
	s := testService(t, Config{}, Options{})
	if s.hc.CheckRedirect == nil {
		t.Fatal("Service default HTTPClient missing CheckRedirect")
	}
}

func TestWriteZeroPadAndSummaryWriter(t *testing.T) {
	// Stream 1 MiB of zero padding and verify exact length and SHA-256 without a single huge allocation.
	const padLen = 1 << 20
	h := sha256.New()
	if err := writeZeroPad(context.Background(), h, padLen); err != nil {
		t.Fatal(err)
	}
	want := sha256.Sum256(make([]byte, padLen))
	if !bytes.Equal(h.Sum(nil), want[:]) {
		t.Fatal("writeZeroPad digest mismatch")
	}

	// Ensure writeZeroPad respects context cancellation.
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := writeZeroPad(cctx, io.Discard, padLen); err == nil {
		t.Fatal("writeZeroPad ignored canceled context")
	}

	// Ensure writeTar header padding with a real file works end-to-end and summaryWriter stays bounded.
	var sw summaryWriter
	// Oversized line split across two writes whose tail contains "summary" must be dropped completely.
	sw.Write(bytes.Repeat([]byte("a"), maxSummaryLineBytes+10))
	sw.Write([]byte(`{"message_type":"summary","snapshot_id":"bad"}` + "\n"))
	if sw.keep.Len() != 0 {
		t.Fatalf("oversized line tail leaked into keep: %q", sw.keep.String())
	}
	if sw.buf.Len() != 0 {
		t.Fatalf("buf not reset after oversized line: %d", sw.buf.Len())
	}
	// Flood with > maxSummaryKeepBytes of summary lines, then emit the final valid summary.
	flood := `{"message_type":"summary","snapshot_id":"` + strings.Repeat("x", 1000) + `"}` + "\n"
	for i := 0; i < (maxSummaryKeepBytes/len(flood))+50; i++ {
		sw.Write([]byte(flood))
		if sw.keep.Len() > maxSummaryKeepBytes {
			t.Fatalf("summaryWriter.keep exceeded cap: %d > %d", sw.keep.Len(), maxSummaryKeepBytes)
		}
	}
	final := `{"message_type":"summary","snapshot_id":"good","total_files_processed":3}` + "\n"
	sw.Write([]byte(final))
	sum, err := parseSummary(sw.keep.Bytes())
	if err != nil || sum.SnapshotID != "good" || sum.Files != 3 {
		t.Fatalf("parseSummary after flood = %+v, %v", sum, err)
	}
}

func TestWriteTarPaddingMatchesTarFormat(t *testing.T) {
	// Verify tar writer stays valid when zero-padded via writeZeroPad.
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	hdr := &tar.Header{Name: "shrunk.bin", Typeflag: tar.TypeReg, Mode: 0o600, Size: 100_000}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte("abc")); err != nil {
		t.Fatal(err)
	}
	if err := writeZeroPad(context.Background(), tw, hdr.Size-3); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(&buf)
	gotHdr, err := tr.Next()
	if err != nil || gotHdr.Size != 100_000 {
		t.Fatalf("tar header %+v err=%v", gotHdr, err)
	}
	data, err := io.ReadAll(tr)
	if err != nil || len(data) != 100_000 || string(data[:3]) != "abc" || data[99_999] != 0 {
		t.Fatalf("tar body len=%d err=%v", len(data), err)
	}
}
