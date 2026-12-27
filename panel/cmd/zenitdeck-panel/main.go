// Command zenitdeck-panel runs the ZenitDeck panel and its administrative tasks.
//
// Usage:
//
//	zenitdeck-panel [--config FILE] serve
//	zenitdeck-panel [--config FILE] migrate [--run-as USER [--migration-env-file FILE]]
//	zenitdeck-panel [--config FILE] admin create --username NAME --role admin|operator|readonly [--display-name NAME] [--password-stdin]
//	zenitdeck-panel gen-master-key
//	zenitdeck-panel [--config FILE] audit verify
//	zenitdeck-panel [--config FILE] keys show
//	zenitdeck-panel [--config FILE] keys rotate --stage
//	zenitdeck-panel [--config FILE] keys rotate --activate [--confirm KEY_ID]
//	zenitdeck-panel [--config FILE] init --public-url URL [--behind-proxy | --tls-cert FILE --tls-key FILE]
//	zenitdeck-panel [--config FILE] check
//	zenitdeck-panel [--config FILE] healthcheck
//	zenitdeck-panel [--config FILE] releases import [--dir DIR] [--fingerprint sha256:HEX | --public-key FILE] [--rotate-key] [--replace] [--latest auto|keep|VERSION] SOURCE
//	zenitdeck-panel [--config FILE] releases status [--dir DIR]
//
// The configuration file is JSON (default /etc/zenitdeck/panel.json, optional);
// secrets and deployment specific values can be overridden with ZENITDECK_*
// environment variables.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/crypto"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/dbconn"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/server"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/version"
)

// defaultConfigPath is used when --config is not given; it may be absent.
const defaultConfigPath = "/etc/zenitdeck/panel.json"

// adminPasswordEnv provides the password for "admin create" non-interactively.
const adminPasswordEnv = "ZENITDECK_ADMIN_PASSWORD" // #nosec G101 -- name of an environment variable, not a credential

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr, os.Getenv)
	stop()
	os.Exit(code)
}

// env bundles the process environment so commands are testable.
// rotationClock is the time source of the key rotation steps (nil:
// time.Now); tests move it forward instead of sleeping.
var rotationClock func() time.Time

type env struct {
	stdin  *os.File
	stdout io.Writer
	stderr io.Writer
	getenv func(string) string

	configPath string
	configSet  bool
}

func usage(w io.Writer) {
	fmt.Fprint(w, `usage: zenitdeck-panel [--config FILE] <command> [flags]

commands:
  serve                          run the panel (applies migrations first)
  migrate [--run-as USER [--migration-env-file FILE]]
                                 apply database migrations (with the role of
                                 ZENITDECK_MIGRATION_DATABASE_URL if set)
  admin create --username NAME --role ROLE [--display-name NAME] [--password-stdin]
                                 create a local user with TOTP; the password is read
                                 from stdin (--password-stdin), ZENITDECK_ADMIN_PASSWORD
                                 or prompted for
  gen-master-key                 print a new random master key (ZENITDECK_MASTER_KEY)
  audit verify                   verify the audit log hash chain
  keys show                      print the active and the staged action signing key
  keys rotate --stage            create the next action signing key; the running panel
                                 sends it to connected agents (signed with the active key)
  keys rotate --activate [--confirm KEY_ID]
                                 make the staged key active and drop the old one; asks
                                 for the staged key id unless --confirm is given
  version                        print the build version
`+setupUsage+releasesUsage)
}

func run(ctx context.Context, args []string, stdin *os.File, stdout, stderr io.Writer, getenv func(string) string) int {
	e := &env{stdin: stdin, stdout: stdout, stderr: stderr, getenv: getenv, configPath: defaultConfigPath}
	global := flag.NewFlagSet("zenitdeck-panel", flag.ContinueOnError)
	global.SetOutput(stderr)
	global.Usage = func() { usage(stderr) }
	e.addConfigFlag(global)
	if err := global.Parse(args); err != nil {
		return 2
	}
	rest := global.Args()
	if len(rest) == 0 {
		usage(stderr)
		return 2
	}
	var err error
	switch rest[0] {
	case "serve":
		err = e.serve(ctx, rest[1:])
	case "migrate":
		err = e.migrate(ctx, rest[1:])
	case "admin":
		err = e.admin(ctx, rest[1:])
	case "gen-master-key":
		err = e.genMasterKey(rest[1:])
	case "audit":
		err = e.audit(ctx, rest[1:])
	case "keys":
		err = e.keys(ctx, rest[1:])
	case "init":
		err = e.initCmd(rest[1:])
	case "healthcheck":
		err = e.healthcheck(ctx, rest[1:])
	case "check":
		err = e.check(ctx, rest[1:])
	case "releases":
		err = e.releases(ctx, rest[1:])
	case "version", "--version":
		fmt.Fprintln(stdout, "zenitdeck-panel", version.String())
		return 0
	case "help", "-h", "--help":
		usage(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "unknown command %q\n", rest[0])
		usage(stderr)
		return 2
	}
	var ue usageError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &ue):
		fmt.Fprintln(stderr, "error:", err)
		return 2
	default:
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}
}

// usageError marks invalid invocations (exit code 2).
type usageError struct{ msg string }

func (u usageError) Error() string { return u.msg }

func (e *env) addConfigFlag(fs *flag.FlagSet) {
	fs.Func("config", "path to the JSON configuration file (default "+defaultConfigPath+", optional)", func(v string) error {
		e.configPath, e.configSet = v, true
		return nil
	})
}

// newFlagSet returns a subcommand flag set that also accepts --config.
func (e *env) newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	e.addConfigFlag(fs)
	return fs
}

func (e *env) parse(fs *flag.FlagSet, args []string) error {
	if err := fs.Parse(args); err != nil {
		return usageError{err.Error()}
	}
	if fs.NArg() > 0 {
		return usageError{fmt.Sprintf("unexpected arguments: %s", strings.Join(fs.Args(), " "))}
	}
	return nil
}

// loadConfig loads the configuration. The default path is optional; an
// explicitly given path must exist.
func (e *env) loadConfig() (config.Config, error) {
	path := e.configPath
	if !e.configSet {
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			path = ""
		}
	}
	return config.Load(path, e.getenv)
}

func (e *env) openDeps(ctx context.Context) (*server.Deps, error) {
	cfg, err := e.loadConfig()
	if err != nil {
		return nil, err
	}
	log, err := server.NewLogger(cfg.Log, e.stderr)
	if err != nil {
		return nil, err
	}
	d, err := server.OpenDeps(ctx, cfg, log)
	if err != nil {
		return nil, err
	}
	d.Now = rotationClock
	return d, nil
}

func (e *env) serve(ctx context.Context, args []string) error {
	if err := e.parse(e.newFlagSet("serve"), args); err != nil {
		return err
	}
	cfg, err := e.loadConfig()
	if err != nil {
		return err
	}
	log, err := server.NewLogger(cfg.Log, e.stderr)
	if err != nil {
		return err
	}
	if dbconn.Separate(cfg.DB) {
		// Migrations and TimescaleDB policies need the owner of the schema;
		// the panel itself then runs with the runtime role.
		if err := dbconn.Migrate(ctx, cfg, log); err != nil {
			return err
		}
	}
	app, err := server.New(ctx, cfg, log)
	if err != nil {
		return runtimeRoleHint(cfg, err)
	}
	defer app.Close()
	// SIGHUP reloads the action signing keys at once (after "keys rotate").
	hupCtx, hupCancel := context.WithCancel(ctx)
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	var hupWG sync.WaitGroup
	hupWG.Go(func() {
		for {
			select {
			case <-hupCtx.Done():
				return
			case <-hup:
				if err := app.ReloadSigningKeys(hupCtx); err != nil && hupCtx.Err() == nil {
					log.Error("signing key reload failed", "err", err)
				}
			}
		}
	})
	defer func() {
		signal.Stop(hup)
		hupCancel()
		hupWG.Wait()
	}()
	return app.Run(ctx)
}

func (e *env) migrate(ctx context.Context, args []string) error {
	fs := e.newFlagSet("migrate")
	migEnvPath := fs.String("migration-env-file", "", "with --run-as: root-only file with "+dbconn.MigrationEnv+" (default "+defaultMigrationEnvPath+" if present)")
	runAs := fs.String("run-as", "", "root only: read "+dbconn.MigrationEnv+" from --migration-env-file, then switch to this user")
	if err := e.parse(fs, args); err != nil {
		return err
	}
	if *migEnvPath != "" && *runAs == "" {
		return usageError{"--migration-env-file needs --run-as"}
	}
	if err := e.switchUser(*runAs, *migEnvPath); err != nil {
		return err
	}
	cfg, err := e.loadConfig()
	if err != nil {
		return err
	}
	log, err := server.NewLogger(cfg.Log, e.stderr)
	if err != nil {
		return err
	}
	if dbconn.Separate(cfg.DB) {
		if err := dbconn.Migrate(ctx, cfg, log); err != nil {
			return err
		}
		fmt.Fprintln(e.stdout, "migrations applied (migration role; runtime role granted DML privileges)")
		return nil
	}
	pool, err := server.OpenPool(ctx, cfg.DB)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := server.Migrate(ctx, pool, log); err != nil {
		return runtimeRoleHint(cfg, err)
	}
	fmt.Fprintln(e.stdout, "migrations applied")
	return nil
}

// runtimeRoleHint explains a permission error of a runtime role without DDL
// privileges: pending migrations or changed TimescaleDB policies (metrics
// retention) need the migration role.
func runtimeRoleHint(cfg config.Config, err error) error {
	if !dbconn.InsufficientPrivilege(err) || dbconn.Separate(cfg.DB) {
		return err
	}
	return fmt.Errorf("%w (the database role of ZENITDECK_DATABASE_URL may not change the schema: run \"zenitdeck-panel migrate\" with %s set to the owner role, e.g. zenitdeck-panelctl migrate; docs/INSTALL.md 3.3)", err, dbconn.MigrationEnv)
}

func (e *env) admin(ctx context.Context, args []string) error {
	if len(args) == 0 || args[0] != "create" {
		return usageError{"usage: zenitdeck-panel admin create --username NAME --role ROLE [--display-name NAME]"}
	}
	fs := e.newFlagSet("admin create")
	username := fs.String("username", "", "login name (required)")
	roleName := fs.String("role", "", "role: admin, operator or readonly (required)")
	displayName := fs.String("display-name", "", "display name")
	pwStdin := fs.Bool("password-stdin", false, "read the password from the first line of standard input (automation; keeps it out of argv and the environment)")
	if err := e.parse(fs, args[1:]); err != nil {
		return err
	}
	if *username == "" || *roleName == "" {
		return usageError{"--username and --role are required"}
	}
	role, err := auth.ParseRole(*roleName)
	if err != nil {
		return usageError{err.Error()}
	}
	password, err := e.readPassword(*pwStdin)
	if err != nil {
		return err
	}
	if err := auth.ValidateNewPassword(password); err != nil {
		return err
	}
	d, err := e.openDeps(ctx)
	if err != nil {
		return err
	}
	defer d.Close()
	res, err := d.CreateUser(ctx, *username, *displayName, password, role)
	if err != nil {
		return err
	}
	fmt.Fprintf(e.stdout, "user %q created (id %s, role %s)\n\n", res.User.Username, res.User.ID, role)
	fmt.Fprintln(e.stdout, "Add this account to your authenticator app (TOTP is mandatory):")
	fmt.Fprintln(e.stdout, "  otpauth URL: "+res.TOTPURL)
	fmt.Fprintln(e.stdout, "  secret:      "+res.TOTPSecret)
	return nil
}

// readPassword takes the password from the first line of stdin (fromStdin),
// the environment or prompts twice without echo.
func (e *env) readPassword(fromStdin bool) (string, error) {
	if fromStdin {
		line, err := bufio.NewReader(io.LimitReader(e.stdin, 4096)).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return "", fmt.Errorf("read password from stdin: %w", err)
		}
		pw := strings.TrimRight(line, "\r\n")
		if pw == "" {
			return "", errors.New("--password-stdin: no password on standard input")
		}
		return pw, nil
	}
	if pw := e.getenv(adminPasswordEnv); pw != "" {
		return pw, nil
	}
	fd := int(e.stdin.Fd())
	if !term.IsTerminal(fd) {
		return "", fmt.Errorf("no terminal for the password prompt; set %s", adminPasswordEnv)
	}
	prompt := func(label string) (string, error) {
		fmt.Fprint(e.stderr, label)
		b, err := term.ReadPassword(fd)
		fmt.Fprintln(e.stderr)
		return string(b), err
	}
	pw, err := prompt("Password: ")
	if err != nil {
		return "", err
	}
	again, err := prompt("Repeat password: ")
	if err != nil {
		return "", err
	}
	if pw != again {
		return "", errors.New("passwords do not match")
	}
	return pw, nil
}

func (e *env) genMasterKey(args []string) error {
	if err := e.parse(e.newFlagSet("gen-master-key"), args); err != nil {
		return err
	}
	key, err := crypto.GenerateKEKString()
	if err != nil {
		return err
	}
	w := bufio.NewWriter(e.stdout)
	fmt.Fprintln(w, key)
	return w.Flush()
}

func (e *env) audit(ctx context.Context, args []string) error {
	if len(args) == 0 || args[0] != "verify" {
		return usageError{"usage: zenitdeck-panel audit verify"}
	}
	if err := e.parse(e.newFlagSet("audit verify"), args[1:]); err != nil {
		return err
	}
	d, err := e.openDeps(ctx)
	if err != nil {
		return err
	}
	defer d.Close()
	broken, err := d.VerifyAudit(ctx)
	if err != nil {
		return err
	}
	if broken != 0 {
		return fmt.Errorf("audit chain broken at entry %d", broken)
	}
	fmt.Fprintln(e.stdout, "audit chain intact")
	return nil
}

const keysUsage = "usage: zenitdeck-panel keys show | keys rotate --stage | keys rotate --activate [--confirm KEY_ID]"

// keys implements the action signing key rotation (SECURITY.md 4.2, 5.1).
func (e *env) keys(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return usageError{keysUsage}
	}
	switch args[0] {
	case "show":
		if err := e.parse(e.newFlagSet("keys show"), args[1:]); err != nil {
			return err
		}
		d, err := e.openDeps(ctx)
		if err != nil {
			return err
		}
		defer d.Close()
		active, next, err := d.SigningKeyIDs(ctx)
		if err != nil {
			return err
		}
		fmt.Fprintln(e.stdout, "active key:", active)
		if next == "" {
			next = "-"
		}
		fmt.Fprintln(e.stdout, "staged key:", next)
		return nil
	case "rotate":
	default:
		return usageError{keysUsage}
	}
	fs := e.newFlagSet("keys rotate")
	stage := fs.Bool("stage", false, "create the next signing key")
	activate := fs.Bool("activate", false, "make the staged signing key active")
	confirm := fs.String("confirm", "", "staged key id (confirmation for --activate)")
	if err := e.parse(fs, args[1:]); err != nil {
		return err
	}
	if *stage == *activate {
		return usageError{"exactly one of --stage and --activate is required"}
	}
	d, err := e.openDeps(ctx)
	if err != nil {
		return err
	}
	defer d.Close()
	if *stage {
		rot, err := d.StageSigningKey(ctx)
		if err != nil {
			return err
		}
		wait := 2 * d.Cfg.Agent.SigningKeysReloadInterval.Duration
		fmt.Fprintf(e.stdout, "next signing key %s staged (active key %s)\n", rot.NextKeyID, rot.ActiveKeyID)
		fmt.Fprintf(e.stdout, "The running panel sends it to connected agents within %s (or at once on SIGHUP,\n", d.Cfg.Agent.SigningKeysReloadInterval.Duration)
		fmt.Fprintln(e.stdout, "e.g. \"systemctl reload zenitdeck-panel\"). Agents that are offline until activation must be re-enrolled.")
		fmt.Fprintf(e.stdout, "Activate it after %s with: zenitdeck-panel keys rotate --activate --confirm %s\n", wait, rot.NextKeyID)
		return nil
	}
	_, next, err := d.SigningKeyIDs(ctx)
	if err != nil {
		return err
	}
	if next == "" {
		return errors.New("no staged signing key: run \"zenitdeck-panel keys rotate --stage\" first")
	}
	if *confirm == "" {
		fmt.Fprintf(e.stderr, "Activating removes the current signing key. Agents that did not receive key %s\n", next)
		fmt.Fprintln(e.stderr, "(offline since it was staged) must be re-enrolled.")
		fmt.Fprint(e.stderr, "Type the staged key id to confirm: ")
		line, err := bufio.NewReader(e.stdin).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		*confirm = strings.TrimSpace(line)
	}
	rot, err := d.ActivateSigningKey(ctx, *confirm, 2*d.Cfg.Agent.SigningKeysReloadInterval.Duration)
	if err != nil {
		return err
	}
	fmt.Fprintf(e.stdout, "signing key %s active, key %s removed (staged %s)\n", rot.ActiveKeyID, rot.PreviousKeyID, rot.StagedAt.Format(time.RFC3339))
	fmt.Fprintln(e.stdout, "The running panel sends the new key set to connected agents with its next reload (SIGHUP for at once).")
	return nil
}
