// Command zenitdeck-release-sign creates the release signing key and signs
// release artifacts with raw Ed25519 signatures (<file>.sig, 64 bytes).
//
// Usage:
//
//	zenitdeck-release-sign keygen [--private release.key] [--public release.pub]
//	zenitdeck-release-sign pubkey [--key-file release.key] [--out release.pub] [--fingerprint]
//	zenitdeck-release-sign sign [--key-file release.key] <files...>
//	zenitdeck-release-sign verify [--public release.pub] <files...>
//
// The signing key is read from the environment variable ZENITDECK_RELEASE_KEY
// (base64 encoded 32 byte seed; GitHub Actions secret) or from --key-file.
// pubkey derives the public key from it, so the release workflow needs only
// the one secret. The key fingerprint is "sha256:<hex>" over the DER (PKIX)
// encoding of the public key, the same value as
//
//	openssl pkey -pubin -in release.pub -outform DER | sha256sum
//
// Signatures verify with:
//
//	openssl pkeyutl -verify -pubin -inkey release.pub -rawin -in FILE -sigfile FILE.sig
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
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
  zenitdeck-release-sign pubkey [--key-file FILE] [--out release.pub] [--fingerprint]
                                                             (key from $`+EnvKey+` if --key-file is not given)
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
	case "pubkey":
		return pubkey(args[1:], stdout, getenv)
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
	fp, err := Fingerprint(pub)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "private key seed written to %s (content of the RELEASE_SIGNING_KEY repository secret)\npublic key written to %s\nfingerprint: %s\n", *privPath, *pubPath, fp)
	return nil
}

// Fingerprint returns "sha256:<hex>" over the DER (PKIX) encoding of pub,
// the fingerprint install-panel.sh, verify-release.sh and
// "zenitdeck-panel releases import" pin.
func Fingerprint(pub ed25519.PublicKey) (string, error) {
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(der)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// loadPrivateKey reads the base64 key seed from keyFile or, if keyFile is
// empty, from $ZENITDECK_RELEASE_KEY.
func loadPrivateKey(cmd, keyFile string, getenv func(string) string) (ed25519.PrivateKey, error) {
	var encoded string
	switch {
	case keyFile != "":
		b, err := os.ReadFile(keyFile)
		if err != nil {
			return nil, err
		}
		encoded = string(b)
	case getenv(EnvKey) != "":
		encoded = getenv(EnvKey)
	default:
		return nil, fmt.Errorf("%s: no key (set %s or use --key-file)", cmd, EnvKey)
	}
	return release.ParsePrivateKey(encoded)
}

// pubkey derives the public key from the private key seed. It writes the PEM
// to --out (or stdout); with --fingerprint it prints only the fingerprint
// (after writing --out, if given).
func pubkey(args []string, stdout io.Writer, getenv func(string) string) error {
	fs := flag.NewFlagSet("pubkey", flag.ContinueOnError)
	keyFile := fs.String("key-file", "", "file with the base64 encoded private key seed (default: $"+EnvKey+")")
	out := fs.String("out", "", "output file for the PEM encoded public key (default: stdout)")
	printFP := fs.Bool("fingerprint", false, "print the key fingerprint (sha256:<hex>) instead of the PEM")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("pubkey: unexpected arguments %q", fs.Args())
	}
	priv, err := loadPrivateKey("pubkey", *keyFile, getenv)
	if err != nil {
		return err
	}
	pub := priv.Public().(ed25519.PublicKey)
	pubPEM, err := release.MarshalPublicKeyPEM(pub)
	if err != nil {
		return err
	}
	if *out != "" {
		if err := os.WriteFile(*out, pubPEM, 0o644); err != nil {
			return err
		}
	}
	if *printFP {
		fp, err := Fingerprint(pub)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(stdout, fp)
		return err
	}
	if *out == "" {
		_, err = stdout.Write(pubPEM)
	}
	return err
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
	priv, err := loadPrivateKey("sign", *keyFile, getenv)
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
