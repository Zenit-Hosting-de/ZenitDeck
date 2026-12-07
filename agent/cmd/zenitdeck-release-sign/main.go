// Command zenitdeck-release-sign creates the release signing key and signs
// release artifacts with raw Ed25519 signatures (<file>.sig, 64 bytes).
//
// Usage:
//
//	zenitdeck-release-sign keygen [--private release.key] [--public release.pub]
//	zenitdeck-release-sign sign [--key-file release.key] <files...>
//	zenitdeck-release-sign verify [--public release.pub] <files...>
//
// The signing key is read from the environment variable ZENITDECK_RELEASE_KEY
// (base64 encoded 32 byte seed; GitHub Actions secret) or from --key-file.
// Signatures verify with:
//
//	openssl pkeyutl -verify -pubin -inkey release.pub -rawin -in FILE -sigfile FILE.sig
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/release"
)

// EnvKey is the environment variable holding the base64 encoded release key seed.
const EnvKey = "ZENITDECK_RELEASE_KEY"

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Getenv); err != nil {
		fmt.Fprintln(os.Stderr, "zenitdeck-release-sign:", err)
		os.Exit(1)
	}
}

func usage(w io.Writer) {
	fmt.Fprint(w, `usage:
  zenitdeck-release-sign keygen [--private release.key] [--public release.pub] [--force]
  zenitdeck-release-sign sign [--key-file FILE] <files...>     (key from $`+EnvKey+` if --key-file is not given)
  zenitdeck-release-sign verify [--public release.pub] <files...>
`)
}

func run(args []string, stdout io.Writer, getenv func(string) string) error {
	if len(args) == 0 {
		usage(stdout)
		return errors.New("missing command")
	}
	switch args[0] {
	case "keygen":
		return keygen(args[1:], stdout)
	case "sign":
		return sign(args[1:], stdout, getenv)
	case "verify":
		return verify(args[1:], stdout)
	case "help", "-h", "--help":
		usage(stdout)
		return nil
	}
	usage(stdout)
	return fmt.Errorf("unknown command %q", args[0])
}

func keygen(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("keygen", flag.ContinueOnError)
	privPath := fs.String("private", "release.key", "output file for the base64 encoded private key seed (mode 0600)")
	pubPath := fs.String("public", "release.pub", "output file for the PEM encoded public key")
	force := fs.Bool("force", false, "overwrite existing files")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if !*force {
		for _, p := range []string{*privPath, *pubPath} {
			if _, err := os.Stat(p); err == nil {
				return fmt.Errorf("%s exists (use --force to overwrite)", p)
			}
		}
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	pubPEM, err := release.MarshalPublicKeyPEM(pub)
	if err != nil {
		return err
	}
	if err := os.WriteFile(*privPath, []byte(release.EncodePrivateKey(priv)+"\n"), 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(*pubPath, pubPEM, 0o644); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "private key seed written to %s (store it as the %s secret, then delete the file)\npublic key written to %s\n", *privPath, EnvKey, *pubPath)
	return nil
}

func sign(args []string, stdout io.Writer, getenv func(string) string) error {
	fs := flag.NewFlagSet("sign", flag.ContinueOnError)
	keyFile := fs.String("key-file", "", "file with the base64 encoded private key seed (default: $"+EnvKey+")")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() == 0 {
		return errors.New("sign: no files given")
	}
	var encoded string
	switch {
	case *keyFile != "":
		b, err := os.ReadFile(*keyFile)
		if err != nil {
			return err
		}
		encoded = string(b)
	case getenv(EnvKey) != "":
		encoded = getenv(EnvKey)
	default:
		return fmt.Errorf("sign: no key (set %s or use --key-file)", EnvKey)
	}
	priv, err := release.ParsePrivateKey(encoded)
	if err != nil {
		return err
	}
	pub := priv.Public().(ed25519.PublicKey)
	for _, f := range fs.Args() {
		sigPath, err := release.SignFile(priv, f)
		if err != nil {
			return fmt.Errorf("sign %s: %w", f, err)
		}
		// Self-check: never publish a signature that does not verify.
		if err := release.VerifyFile(f, sigPath, pub); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "signed %s -> %s\n", f, sigPath)
	}
	return nil
}

func verify(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	pubPath := fs.String("public", "", "PEM public key (default: the key embedded in this binary)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() == 0 {
		return errors.New("verify: no files given")
	}
	var (
		pub ed25519.PublicKey
		err error
	)
	if *pubPath != "" {
		data, rerr := os.ReadFile(*pubPath)
		if rerr != nil {
			return rerr
		}
		pub, err = release.ParsePublicKeyPEM(data)
	} else {
		pub, err = release.PublicKey()
	}
	if err != nil {
		return err
	}
	for _, f := range fs.Args() {
		if err := release.VerifyFile(f, f+release.SignatureSuffix, pub); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "OK %s\n", f)
	}
	return nil
}
