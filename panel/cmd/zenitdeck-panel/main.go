// Command zenitdeck-panel runs the ZenitDeck panel and its administrative tasks.
//
// Usage:
//
//	zenitdeck-panel [--config FILE] serve
//	zenitdeck-panel [--config FILE] migrate
//	zenitdeck-panel [--config FILE] admin create --username NAME --role admin|operator|readonly [--display-name NAME]
//	zenitdeck-panel gen-master-key
//	zenitdeck-panel [--config FILE] audit verify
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
	"syscall"

	"golang.org/x/term"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/crypto"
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
  migrate                        apply database migrations
  admin create --username NAME --role ROLE [--display-name NAME]
                                 create a local user with TOTP; the password is read
                                 from ZENITDECK_ADMIN_PASSWORD or prompted for
  gen-master-key                 print a new random master key (ZENITDECK_MASTER_KEY)
  audit verify                   verify the audit log hash chain
  version                        print the build version
`)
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
	return server.OpenDeps(ctx, cfg, log)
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
	app, err := server.New(ctx, cfg, log)
	if err != nil {
		return err
	}
	defer app.Close()
	return app.Run(ctx)
}

func (e *env) migrate(ctx context.Context, args []string) error {
	if err := e.parse(e.newFlagSet("migrate"), args); err != nil {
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
	pool, err := server.OpenPool(ctx, cfg.DB)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := server.Migrate(ctx, pool, log); err != nil {
		return err
	}
	fmt.Fprintln(e.stdout, "migrations applied")
	return nil
}

func (e *env) admin(ctx context.Context, args []string) error {
	if len(args) == 0 || args[0] != "create" {
		return usageError{"usage: zenitdeck-panel admin create --username NAME --role ROLE [--display-name NAME]"}
	}
	fs := e.newFlagSet("admin create")
	username := fs.String("username", "", "login name (required)")
	roleName := fs.String("role", "", "role: admin, operator or readonly (required)")
	displayName := fs.String("display-name", "", "display name")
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
	password, err := e.readPassword()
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

// readPassword takes the password from the environment or prompts twice without echo.
func (e *env) readPassword() (string, error) {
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
