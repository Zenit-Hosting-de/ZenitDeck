package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// Exit codes.
const (
	exitOK     = 0
	exitError  = 1
	exitUsage  = 2
	exitFailed = 3 // the watched job or operation finished unsuccessfully
)

// Env is the process environment of the CLI (replaced in tests).
type Env struct {
	Stdin     io.Reader
	Stdout    io.Writer
	Stderr    io.Writer
	Getenv    func(string) string
	ConfigDir func() (string, error)
	CacheDir  func() (string, error)
	Now       func() time.Time
	// Transport overrides the HTTPS transport built from the configuration.
	Transport http.RoundTripper
	// Executable returns the path of the running binary (kubeconfig --exec).
	Executable func() (string, error)
	// ReadSecret reads a secret from a terminal without echo; nil or an error
	// falls back to reading a line from Stdin.
	ReadSecret func() (string, error)
}

// DefaultEnv returns the environment of the real process.
func DefaultEnv() *Env {
	return &Env{
		Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr, Getenv: os.Getenv,
		ConfigDir: os.UserConfigDir, CacheDir: os.UserCacheDir, Now: time.Now,
		Executable: os.Executable, ReadSecret: readSecretFromTerminal,
	}
}

// usageError is a wrong invocation (exit code 2).
type usageError struct{ msg string }

func (e *usageError) Error() string { return e.msg }

func usagef(format string, args ...any) error { return &usageError{msg: fmt.Sprintf(format, args...)} }

// failedError is an operation that finished unsuccessfully (exit code 3).
type failedError struct{ msg string }

func (e *failedError) Error() string { return e.msg }

// command is a node of the command tree.
type command struct {
	name    string
	summary string
	usage   string // arguments after the command path
	run     func(c *cmdCtx, args []string) error
	sub     []*command
}

// cmdCtx is the state of one invocation.
type cmdCtx struct {
	ctx     context.Context
	env     *Env
	path    string // e.g. "servers list"
	output  string // table or json
	cfgPath string
	panel   string // --panel override
	timeout time.Duration

	cfg     *Config
	clients *Clients
}

func commands() []*command {
	return []*command{
		{name: "login", summary: "store the panel URL and an API token", usage: "--panel URL [--ca-file PATH] [--ca-fingerprint sha256:...] [--token-stdin] [--no-store-token]", run: runLogin},
		{name: "whoami", summary: "show the user of the token", run: runWhoami},
		{name: "servers", summary: "managed servers", sub: []*command{
			{name: "list", summary: "list servers", usage: "[--label key=value]... [--cluster ID]", run: runServersList},
			{name: "get", summary: "show a server", usage: "SERVER", run: runServersGet},
			{name: "ping", summary: "measure the round trip to the agent", usage: "SERVER", run: runServersPing},
			{name: "agent-update", summary: "update the agent of servers to a signed release (self-update)",
				usage: "[SERVER]... [--label key=value]... [--version VERSION] [--allow-downgrade] [--wait]", run: runServersAgentUpdate},
		}},
		{name: "services", summary: "systemd units of a server", sub: []*command{
			{name: "list", summary: "list units", usage: "SERVER [--pattern GLOB]... [--state STATE]...", run: runServicesList},
			{name: "restart", summary: "restart a unit", usage: "SERVER UNIT", run: runServicesRestart},
		}},
		{name: "updates", summary: "package updates", sub: []*command{
			{name: "plan", summary: "show pending updates", usage: "[--server SERVER]... [--label key=value]... [--packages]", run: runUpdatesPlan},
			{name: "apply", summary: "install updates on a server", usage: "SERVER [--mode all|security|names] [--package NAME]... [--reboot never|if-required|always] [--autoremove] [--wait]", run: runUpdatesApply},
		}},
		{name: "clusters", summary: "logical clusters", sub: []*command{
			{name: "list", summary: "list logical clusters", run: runClustersList},
		}},
		{name: "rollouts", summary: "staged rollouts", sub: []*command{
			{name: "status", summary: "list rollouts or show one", usage: "[ROLLOUT-ID] [--cluster ID] [--active]", run: runRolloutsStatus},
		}},
		{name: "alerts", summary: "alerts", sub: []*command{
			{name: "list", summary: "list alerts", usage: "[--state pending|firing|resolved]... [--server SERVER] [--limit N]", run: runAlertsList},
			{name: "ack", summary: "acknowledge an alert", usage: "ALERT-ID [--comment TEXT]", run: runAlertsAck},
		}},
		{name: "jobs", summary: "panel jobs", sub: []*command{
			{name: "watch", summary: "follow a job until it ends", usage: "JOB-ID", run: runJobsWatch},
		}},
		{name: "k8s", summary: "Kubernetes clusters", sub: []*command{
			{name: "clusters", summary: "Kubernetes clusters", sub: []*command{
				{name: "list", summary: "list Kubernetes clusters", run: runK8sClustersList},
			}},
		}},
		{name: "kubeconfig", summary: "kubeconfig files for the kubeconfig proxy", sub: []*command{
			{name: "get", summary: "write a kubeconfig for a cluster", usage: "CLUSTER [--file PATH|-] [--ttl DURATION] [--name NAME] [--exec]", run: runKubeconfigGet},
		}},
		{name: "kube-credential", summary: "kubectl exec credential plugin (client.authentication.k8s.io/v1)", usage: "--cluster ID [--ttl DURATION]", run: runKubeCredential},
		{name: "playbooks", summary: "playbooks (typed, staged procedures)", sub: []*command{
			{name: "list", summary: "list playbooks", run: runPlaybooksList},
			{name: "show", summary: "show a playbook with its parameters and steps", usage: "PLAYBOOK [--definition]", run: runPlaybooksShow},
			{name: "create", summary: "create a playbook from a YAML or JSON definition (admin)", usage: "--file PATH|-", run: runPlaybooksCreate},
			{name: "update", summary: "replace the definition of a playbook (admin; not built-in ones)", usage: "PLAYBOOK --file PATH|- [--allow-rename]", run: runPlaybooksUpdate},
			{name: "delete", summary: "delete a playbook (admin; not built-in ones)", usage: "PLAYBOOK --confirm-name NAME", run: runPlaybooksDelete},
			{name: "plan", summary: "plan a playbook (dry run, stored as a run in state planned)", usage: "PLAYBOOK (--server SERVER... | --label key=value... | --cluster ID [--role ROLE]...) [--param name=value]... [--include-maintenance]", run: runPlaybooksPlan},
			{name: "run", summary: "start a planned run as staged rollout", usage: "RUN-ID [--confirm-name NAME] [--batch-size N] [--max-failures N] [--pause DURATION] [--dry-run | --wait | --follow] [--poll-interval DURATION]", run: runPlaybooksRun},
			{name: "runs", summary: "playbook runs", sub: []*command{
				{name: "list", summary: "list runs (newest first)", usage: "[--playbook PLAYBOOK] [--limit N]", run: runPlaybookRunsList},
				{name: "get", summary: "show a run with its plan or step results", usage: "RUN-ID", run: runPlaybookRunsGet},
				{name: "status", summary: "show the state of a run per server", usage: "RUN-ID", run: runPlaybookRunsStatus},
				{name: "log", summary: "print the step results of a run in order (--follow: until it ends)", usage: "RUN-ID [--follow] [--poll-interval DURATION]", run: runPlaybookRunsLog},
			}},
		}},
		{name: "tokens", summary: "personal API tokens", sub: []*command{
			{name: "list", summary: "list API tokens", usage: "[--all] [--include-ended]", run: runTokensList},
			{name: "create", summary: "create an API token (the secret is shown once)", usage: "--name NAME [--role readonly|operator|admin] [--expires DURATION|RFC3339]", run: runTokensCreate},
			{name: "revoke", summary: "revoke an API token", usage: "TOKEN-ID", run: runTokensRevoke},
		}},
	}
}

// Run executes the CLI and returns the exit code.
func Run(ctx context.Context, args []string, env *Env) int {
	c := &cmdCtx{ctx: ctx, env: env, output: "table"}
	gfs := flag.NewFlagSet("zenitdeck", flag.ContinueOnError)
	gfs.SetOutput(io.Discard)
	c.globalFlags(gfs)
	if err := gfs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printHelp(env.Stdout, "", commands())
			return exitOK
		}
		fmt.Fprintf(env.Stderr, "zenitdeck: %v\n", err)
		return exitUsage
	}
	args = gfs.Args()
	if len(args) == 0 || args[0] == "help" {
		printHelp(env.Stdout, "", commands())
		if len(args) == 0 {
			return exitUsage
		}
		return exitOK
	}
	cmds := commands()
	var path []string
	for {
		var found *command
		for _, cmd := range cmds {
			if len(args) > 0 && cmd.name == args[0] {
				found = cmd
			}
		}
		if found == nil {
			if len(args) > 0 && (args[0] == "-h" || args[0] == "--help") {
				printHelp(env.Stdout, strings.Join(path, " "), cmds)
				return exitOK
			}
			if len(args) == 0 {
				fmt.Fprintf(env.Stderr, "zenitdeck %s: subcommand required\n", strings.Join(path, " "))
			} else {
				fmt.Fprintf(env.Stderr, "zenitdeck: unknown command %q\n", strings.Join(append(path, args[0]), " "))
			}
			printHelp(env.Stderr, strings.Join(path, " "), cmds)
			return exitUsage
		}
		path = append(path, found.name)
		args = args[1:]
		if found.run != nil {
			c.path = strings.Join(path, " ")
			err := found.run(c, args)
			return c.report(err, found)
		}
		cmds = found.sub
	}
}

func (c *cmdCtx) globalFlags(fs *flag.FlagSet) {
	fs.StringVar(&c.output, "o", c.output, "output format: table or json")
	fs.StringVar(&c.output, "output", c.output, "output format: table or json")
	fs.StringVar(&c.cfgPath, "config", c.cfgPath, "configuration file")
	fs.StringVar(&c.panel, "panel", c.panel, "panel URL (overrides the configuration)")
	fs.DurationVar(&c.timeout, "timeout", c.timeout, "request timeout")
}

func (c *cmdCtx) report(err error, cmd *command) int {
	if err == nil {
		return exitOK
	}
	var ue *usageError
	var fe *failedError
	switch {
	case errors.Is(err, flag.ErrHelp):
		fmt.Fprintf(c.env.Stdout, "usage: zenitdeck %s %s\n\n%s\n", c.path, cmd.usage, cmd.summary)
		return exitOK
	case errors.As(err, &ue):
		fmt.Fprintf(c.env.Stderr, "zenitdeck %s: %s\nusage: zenitdeck %s %s\n", c.path, safe(ue.msg), c.path, cmd.usage)
		return exitUsage
	case errors.As(err, &fe):
		fmt.Fprintf(c.env.Stderr, "zenitdeck %s: %s\n", c.path, safe(fe.msg))
		return exitFailed
	}
	var ce *connect.Error
	if errors.As(err, &ce) {
		// The message comes from the panel (and may quote agent output).
		fmt.Fprintf(c.env.Stderr, "zenitdeck %s: %s: %s\n", c.path, ce.Code(), safe(ce.Message()))
		switch ce.Code() {
		case connect.CodeUnauthenticated:
			fmt.Fprintf(c.env.Stderr, "hint: the API token is missing, invalid, expired or revoked (set %s or run \"zenitdeck login\")\n", TokenEnv)
		case connect.CodePermissionDenied:
			if strings.Contains(ce.Message(), "fresh second factor") {
				fmt.Fprintln(c.env.Stderr, "hint: this action needs a token created with the \"dangerous\" flag in the web UI")
			}
		}
		return exitError
	}
	fmt.Fprintf(c.env.Stderr, "zenitdeck %s: %s\n", c.path, safe(err.Error()))
	return exitError
}

func printHelp(w io.Writer, prefix string, cmds []*command) {
	if prefix == "" {
		fmt.Fprint(w, `zenitdeck - command line client for the ZenitDeck panel

usage: zenitdeck [--config PATH] [--panel URL] [-o table|json] [--timeout D] COMMAND ...

The API token is read from $ZENITDECK_TOKEN or the configuration file
(~/.config/zenitdeck/config.json, mode 0600, written by "zenitdeck login").

commands:
`)
	} else {
		fmt.Fprintf(w, "zenitdeck %s commands:\n", prefix)
	}
	var walk func(p string, cs []*command)
	walk = func(p string, cs []*command) {
		for _, cmd := range cs {
			full := strings.TrimSpace(p + " " + cmd.name)
			if cmd.run != nil {
				fmt.Fprintf(w, "  %s\n      %s\n", strings.TrimSpace(full+" "+cmd.usage), cmd.summary)
			}
			walk(full, cmd.sub)
		}
	}
	walk(prefix, cmds)
}

// flags returns a flag set for a command with the global flags registered,
// so that they may also follow the command.
func (c *cmdCtx) flags() *flag.FlagSet {
	fs := flag.NewFlagSet("zenitdeck "+c.path, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	c.globalFlags(fs)
	return fs
}

// parse parses flags and positional arguments in any order ("--" ends flag
// parsing) and checks the number of positional arguments.
func (c *cmdCtx) parse(fs *flag.FlagSet, args []string, minPos, maxPos int) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil, err
			}
			return nil, usagef("%v", err)
		}
		rest := fs.Args()
		// fs.Parse stops at the first non-flag or after "--".
		consumed := len(args) - len(rest)
		if consumed > 0 && args[consumed-1] == "--" {
			pos = append(pos, rest...)
			break
		}
		if len(rest) == 0 {
			break
		}
		pos = append(pos, rest[0])
		args = rest[1:]
	}
	if c.output != "table" && c.output != "json" {
		return nil, usagef("-o must be table or json")
	}
	if len(pos) < minPos || maxPos >= 0 && len(pos) > maxPos {
		switch {
		case maxPos == 0:
			return nil, usagef("unexpected arguments %q", pos)
		case len(pos) < minPos:
			return nil, usagef("missing arguments")
		default:
			return nil, usagef("too many arguments")
		}
	}
	return pos, nil
}

// config loads and validates the configuration (once).
func (c *cmdCtx) config() (*Config, error) {
	if c.cfg != nil {
		return c.cfg, nil
	}
	path, err := c.env.configPath(c.cfgPath)
	if err != nil {
		return nil, err
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		return nil, err
	}
	if c.panel != "" {
		cfg.PanelURL = c.panel
	}
	if t := strings.TrimSpace(c.env.Getenv(TokenEnv)); t != "" {
		cfg.Token = t
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	c.cfg = &cfg
	return c.cfg, nil
}

// api returns the Connect clients (requires a token).
func (c *cmdCtx) api() (*Clients, error) {
	if c.clients != nil {
		return c.clients, nil
	}
	cfg, err := c.config()
	if err != nil {
		return nil, err
	}
	if cfg.Token == "" {
		return nil, fmt.Errorf("no API token: set %s or run \"zenitdeck login\"", TokenEnv)
	}
	rt, err := c.transport(cfg)
	if err != nil {
		return nil, err
	}
	c.clients = newClients(cfg.PanelURL, cfg.Token, rt)
	return c.clients, nil
}

func (c *cmdCtx) transport(cfg *Config) (http.RoundTripper, error) {
	if c.env.Transport != nil {
		return c.env.Transport, nil
	}
	return newTransport(*cfg)
}

// call returns a context with the request timeout.
func (c *cmdCtx) call() (context.Context, context.CancelFunc) {
	d := c.timeout
	if d <= 0 && c.cfg != nil {
		d = c.cfg.TimeoutDuration()
	}
	if d <= 0 {
		d = 30 * time.Second
	}
	return context.WithTimeout(c.ctx, d)
}

// jsonOpts is the protojson encoding of -o json; the output is re-indented
// with encoding/json because protojson deliberately varies its whitespace.
var jsonOpts = protojson.MarshalOptions{UseProtoNames: true}

// marshalJSON returns msg as stable JSON (indent "" = one line).
func marshalJSON(msg proto.Message, indent string) ([]byte, error) {
	b, err := jsonOpts.Marshal(msg)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if indent == "" {
		err = json.Compact(&buf, b)
	} else {
		err = json.Indent(&buf, b, "", indent)
	}
	return buf.Bytes(), err
}

// print writes msg as JSON (-o json) or calls table with a tab writer.
func (c *cmdCtx) print(msg proto.Message, table func(w io.Writer)) error {
	if c.output == "json" {
		b, err := marshalJSON(msg, "  ")
		if err != nil {
			return err
		}
		return c.writeJSON(b)
	}
	return c.writeTable(table)
}

// writeJSON writes marshaled JSON and a newline. protojson escapes only C0
// controls; DEL, C1 (U+009B, the 8-bit CSI) and bidi controls would reach the
// terminal raw, so they are written as \uXXXX escapes (same JSON value).
func (c *cmdCtx) writeJSON(b []byte) error {
	_, err := io.WriteString(c.env.Stdout, escapeJSONText(string(b))+"\n")
	return err
}

// writeTable renders table with a tab writer and writes it through safeBlock
// (the safety net for server-provided text; fields are cleaned with safe).
func (c *cmdCtx) writeTable(table func(w io.Writer)) error {
	var buf bytes.Buffer
	tw := tabwriter.NewWriter(&buf, 2, 4, 2, ' ', 0)
	table(tw)
	if err := tw.Flush(); err != nil {
		return err
	}
	_, err := io.WriteString(c.env.Stdout, safeBlock(buf.String()))
	return err
}

// printf writes a line of text output (not JSON) through safeBlock.
func (c *cmdCtx) printf(format string, args ...any) {
	_, _ = io.WriteString(c.env.Stdout, safeBlock(fmt.Sprintf(format, args...)))
}

// stringList is a repeatable string flag.
type stringList []string

func (s *stringList) String() string     { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error { *s = append(*s, v); return nil }

// labelMap is a repeatable key=value flag.
type labelMap map[string]string

func (m labelMap) String() string {
	keys := make([]string, 0, len(m))
	for k, v := range m {
		keys = append(keys, k+"="+v)
	}
	sort.Strings(keys)
	return strings.Join(keys, ",")
}

func (m labelMap) Set(v string) error {
	k, val, ok := strings.Cut(v, "=")
	if !ok || k == "" || len(k) > 63 || len(val) > 63 || strings.ContainsAny(v, "\x00\n\r\t") {
		return errors.New("label must be key=value")
	}
	m[k] = val
	return nil
}

// readLine reads one line from r.
func readLine(r io.Reader) (string, error) {
	s := bufio.NewScanner(io.LimitReader(r, 4096))
	if s.Scan() {
		return strings.TrimSpace(s.Text()), nil
	}
	if err := s.Err(); err != nil {
		return "", err
	}
	return "", io.EOF
}
