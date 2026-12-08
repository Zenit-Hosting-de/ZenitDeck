package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"connectrpc.com/connect"
	"golang.org/x/term"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

func readSecretFromTerminal() (string, error) {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return "", errors.New("stdin is not a terminal")
	}
	fmt.Fprint(os.Stderr, "API token: ")
	b, err := term.ReadPassword(fd)
	fmt.Fprintln(os.Stderr)
	return strings.TrimSpace(string(b)), err
}

func runLogin(c *cmdCtx, args []string) error {
	fs := c.flags()
	caFile := fs.String("ca-file", "", "PEM file with the CA of the panel (replaces the system trust store)")
	caFP := fs.String("ca-fingerprint", "", "pin the panel CA: sha256:<hex>")
	fromStdin := fs.Bool("token-stdin", false, "read the token from stdin")
	noStore := fs.Bool("no-store-token", false, "do not store the token in the configuration file")
	if _, err := c.parse(fs, args, 0, 0); err != nil {
		return err
	}
	path, err := c.env.configPath(c.cfgPath)
	if err != nil {
		return err
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		return err
	}
	if c.panel != "" {
		cfg.PanelURL = strings.TrimRight(c.panel, "/")
	}
	if *caFile != "" {
		abs, err := filepath.Abs(*caFile)
		if err != nil {
			return err
		}
		cfg.CAFile = abs
	}
	if *caFP != "" {
		cfg.CAFingerprint = strings.ToLower(strings.TrimSpace(*caFP))
	}

	fromEnv := false
	var token string
	switch {
	case *fromStdin:
		if token, err = readLine(c.env.Stdin); err != nil {
			return fmt.Errorf("reading token from stdin: %w", err)
		}
	case strings.TrimSpace(c.env.Getenv(TokenEnv)) != "":
		token, fromEnv = strings.TrimSpace(c.env.Getenv(TokenEnv)), true
	default:
		if c.env.ReadSecret != nil {
			token, err = c.env.ReadSecret()
		}
		if c.env.ReadSecret == nil || err != nil {
			fmt.Fprint(c.env.Stderr, "API token: ")
			if token, err = readLine(c.env.Stdin); err != nil && !errors.Is(err, io.EOF) {
				return err
			}
		}
	}
	if !ValidToken(token) {
		return errors.New("not a ZenitDeck API token (expected zdp_...; create one in the web UI under API tokens)")
	}
	cfg.Token = token
	if err := cfg.Validate(); err != nil {
		return err
	}
	rt, err := c.transport(&cfg)
	if err != nil {
		return err
	}
	c.cfg = &cfg
	cl := newClients(cfg.PanelURL, token, rt)
	ctx, cancel := c.call()
	defer cancel()
	me, err := cl.Auth.Me(ctx, connect.NewRequest(&apiv1.MeRequest{}))
	if err != nil {
		return err
	}
	if *noStore || fromEnv {
		cfg.Token = ""
	}
	if err := SaveConfig(path, cfg); err != nil {
		return err
	}
	u := me.Msg.GetUser()
	c.printf("Logged in to %s as %s (%s).\nConfiguration: %s\n", cfg.PanelURL, safe(u.GetUsername()), roleName(u.GetRole()), path)
	if cfg.Token == "" {
		fmt.Fprintf(c.env.Stdout, "The token was not stored; set %s.\n", TokenEnv)
	}
	return nil
}

func runWhoami(c *cmdCtx, args []string) error {
	fs := c.flags()
	if _, err := c.parse(fs, args, 0, 0); err != nil {
		return err
	}
	cl, err := c.api()
	if err != nil {
		return err
	}
	ctx, cancel := c.call()
	defer cancel()
	me, err := cl.Auth.Me(ctx, connect.NewRequest(&apiv1.MeRequest{}))
	if err != nil {
		return err
	}
	return c.print(me.Msg, func(w io.Writer) {
		u := me.Msg.GetUser()
		fmt.Fprintf(w, "USER\tROLE\tPANEL\n%s\t%s\t%s\n", safe(u.GetUsername()), roleName(u.GetRole()), safe(c.cfg.PanelURL))
	})
}

func roleName(r apiv1.Role) string {
	return strings.ToLower(strings.TrimPrefix(r.String(), "ROLE_"))
}
