package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/releases"
)

// releasesUsage documents the "releases" subcommands (docs/INSTALL-AGENT.md).
const releasesUsage = `  releases import [--dir DIR] [--fingerprint sha256:HEX | --public-key FILE]
                  [--rotate-key] [--replace] [--latest auto|keep|VERSION] SOURCE
                                 verify a signed agent release (directory, .tar.gz or
                                 https URL of zenitdeck-agent-releases-<version>.tar.gz)
                                 and install it into releases_dir
  releases status [--dir DIR]    verify releases_dir and show key, latest and versions
`

// releases implements "zenitdeck-panel releases import|status". Neither
// command needs the database or the master key, only releases_dir.
func (e *env) releases(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return usageError{"releases: missing subcommand (import, status)"}
	}
	switch args[0] {
	case "import":
		return e.releasesImport(ctx, args[1:])
	case "status":
		return e.releasesStatus(args[1:])
	default:
		return usageError{fmt.Sprintf("releases: unknown subcommand %q (import, status)", args[0])}
	}
}

func (e *env) releasesImport(ctx context.Context, args []string) error {
	flags := e.newFlagSet("releases import")
	dir := flags.String("dir", "", "releases directory (default: releases_dir from the configuration)")
	fp := flags.String("fingerprint", "", "fingerprint of the trusted release key (sha256:<hex>, see install.sh --show-key)")
	pubFile := flags.String("public-key", "", "PEM file of the trusted release key (alternative to --fingerprint)")
	rotate := flags.Bool("rotate-key", false, "accept a release key that differs from the pinned release.pub")
	replace := flags.Bool("replace", false, "replace an installed version whose content differs")
	latest := flags.String("latest", releases.LatestAuto, "agent/latest: auto (from the source), keep, or a version")
	if err := flags.Parse(args); err != nil {
		return usageError{err.Error()}
	}
	if flags.NArg() != 1 {
		return usageError{"releases import: exactly one SOURCE (directory, .tar.gz file or https URL) expected"}
	}
	if *rotate && *fp == "" && *pubFile == "" {
		return usageError{"releases import: --rotate-key requires --fingerprint or --public-key"}
	}
	dest, err := e.releasesDir(*dir)
	if err != nil {
		return err
	}
	opts := releases.ImportOptions{Dest: dest, Fingerprint: *fp, RotateKey: *rotate, Replace: *replace, Latest: *latest}
	if *pubFile != "" {
		b, err := os.ReadFile(*pubFile)
		if err != nil {
			return fmt.Errorf("read public key: %w", err)
		}
		opts.PublicKeyPEM = b
	}
	src, cleanup, err := releases.PrepareSource(ctx, flags.Arg(0), "", releases.FetchOptions{})
	defer cleanup()
	if err != nil {
		return err
	}
	res, err := releases.Import(src, opts)
	if err != nil {
		return err
	}
	fmt.Fprintf(e.stdout, "release key: %s\n", res.Fingerprint)
	if res.KeyInstalled {
		fmt.Fprintf(e.stdout, "installed %s/%s\n", dest, releases.PublicKeyFile)
	}
	for _, v := range res.Imported {
		fmt.Fprintf(e.stdout, "imported agent %s\n", v)
	}
	for _, v := range res.Unchanged {
		fmt.Fprintf(e.stdout, "agent %s already installed (unchanged)\n", v)
	}
	switch {
	case res.LatestSet:
		fmt.Fprintf(e.stdout, "agent/latest -> %s\n", res.Latest)
	case res.Latest != "":
		fmt.Fprintf(e.stdout, "agent/latest unchanged (%s)\n", res.Latest)
	default:
		fmt.Fprintln(e.stdout, "warning: agent/latest is not set; install.sh is unavailable unless agent_version names a version")
	}
	return nil
}

func (e *env) releasesStatus(args []string) error {
	flags := e.newFlagSet("releases status")
	dir := flags.String("dir", "", "releases directory (default: releases_dir from the configuration)")
	if err := e.parse(flags, args); err != nil {
		return err
	}
	dest, err := e.releasesDir(*dir)
	if err != nil {
		return err
	}
	st, err := releases.Inspect(dest)
	if err != nil {
		return err
	}
	fmt.Fprintf(e.stdout, "releases_dir: %s\n%s", dest, st)
	if !st.OK() {
		return errors.New("releases directory is incomplete or does not verify")
	}
	return nil
}

// releasesDir resolves releases_dir like config.Load (flag, then
// ZENITDECK_RELEASES_DIR, then the configuration file, then the default)
// without requiring the rest of the configuration (database URL, master
// key), so release maintenance works without panel secrets.
func (e *env) releasesDir(flagValue string) (string, error) {
	if flagValue != "" {
		return flagValue, nil
	}
	if v := e.getenv("ZENITDECK_RELEASES_DIR"); v != "" {
		return v, nil
	}
	dir := config.Default().ReleasesDir
	data, err := os.ReadFile(e.configPath)
	switch {
	case errors.Is(err, fs.ErrNotExist) && !e.configSet:
		return dir, nil
	case err != nil:
		return "", fmt.Errorf("read config: %w", err)
	}
	var partial struct {
		ReleasesDir string `json:"releases_dir"`
	}
	if err := json.NewDecoder(strings.NewReader(string(data))).Decode(&partial); err != nil {
		return "", fmt.Errorf("parse config %s: %w", e.configPath, err)
	}
	if partial.ReleasesDir != "" {
		dir = partial.ReleasesDir
	}
	return dir, nil
}
