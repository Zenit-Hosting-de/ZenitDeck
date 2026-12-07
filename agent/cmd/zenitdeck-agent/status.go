package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"path/filepath"
	"strings"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/conn"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/identity"
)

// statusReport is the output of "zenitdeck-agent status". It is read from
// the configuration and the state directory only: no network calls, no
// changes.
type statusReport struct {
	AgentID       string `json:"agent_id"`
	Endpoint      string `json:"endpoint"`
	CAFingerprint string `json:"ca_fingerprint"`

	Certificate *certStatus `json:"certificate"`

	SigningKeyIDs       []string   `json:"signing_key_ids"`
	SigningKeysIssuedAt *time.Time `json:"signing_keys_issued_at,omitempty"`

	Outbox conn.OutboxStats `json:"outbox"`

	Capabilities []string `json:"capabilities"`
	FileRoots    []string `json:"file_roots,omitempty"`

	// Problems lists why the command exits non-zero (empty when healthy).
	Problems []string `json:"problems"`
}

type certStatus struct {
	Serial       string    `json:"serial"`
	NotBefore    time.Time `json:"not_before"`
	NotAfter     time.Time `json:"not_after"`
	RenewalDueAt time.Time `json:"renewal_due_at"`
	RenewalDue   bool      `json:"renewal_due"`
	Expired      bool      `json:"expired"`
}

// errUnhealthy makes the status command exit non-zero after printing.
var errUnhealthy = errors.New("status: agent is not operational")

func cmdStatus(args []string, stdout, stderr io.Writer, now func() time.Time) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", config.DefaultPath, "path of agent.json")
	stateDir := fs.String("state-dir", config.DefaultStateDir, "state directory")
	asJSON := fs.Bool("json", false, "print the status as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("status: unexpected arguments %v", fs.Args())
	}
	// LoadForUpdate does not validate: the status of a half-configured agent
	// is still worth showing. A missing file yields the defaults.
	cfg, err := config.LoadForUpdate(*cfgPath)
	if err != nil {
		return err
	}
	rep := buildStatus(cfg, *stateDir, now())
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(rep); err != nil {
			return err
		}
	} else {
		writeStatus(stdout, rep)
	}
	if len(rep.Problems) > 0 {
		return fmt.Errorf("%w: %s", errUnhealthy, strings.Join(rep.Problems, "; "))
	}
	return nil
}

// buildStatus collects the report. Missing or unreadable state is recorded
// in Problems instead of aborting, so that everything readable is shown.
func buildStatus(cfg config.Config, stateDir string, now time.Time) statusReport {
	rep := statusReport{
		Endpoint:      cfg.Panel.AgentEndpoint,
		CAFingerprint: cfg.Panel.CAFingerprint,
		SigningKeyIDs: []string{},
		Problems:      []string{},
	}
	// Not identity.NewStore: it would create a missing state directory.
	store := &identity.Store{Dir: stateDir}
	id, err := store.LoadIdentity()
	switch {
	case errors.Is(err, identity.ErrNotEnrolled):
		rep.Problems = append(rep.Problems, "not enrolled (no identity in "+stateDir+")")
	case err != nil:
		rep.Problems = append(rep.Problems, "identity: "+err.Error())
	default:
		rep.AgentID = id.AgentID
		for _, k := range id.SigningKeys {
			rep.SigningKeyIDs = append(rep.SigningKeyIDs, k.KeyID)
		}
		if !id.SigningKeysIssuedAt.IsZero() {
			t := id.SigningKeysIssuedAt
			rep.SigningKeysIssuedAt = &t
		}
	}
	cert, err := store.LoadCertificate()
	switch {
	case errors.Is(err, identity.ErrNotEnrolled):
		rep.Problems = append(rep.Problems, "no client certificate")
	case err != nil:
		rep.Problems = append(rep.Problems, "client certificate: "+err.Error())
	default:
		rep.Certificate = &certStatus{
			Serial:       serialHex(cert.SerialNumber),
			NotBefore:    cert.NotBefore.UTC(),
			NotAfter:     cert.NotAfter.UTC(),
			RenewalDueAt: identity.RenewalTime(cert.NotBefore, cert.NotAfter).UTC(),
			RenewalDue:   identity.RenewalDue(cert.NotBefore, cert.NotAfter, now),
			Expired:      now.After(cert.NotAfter),
		}
		if rep.Certificate.Expired {
			rep.Problems = append(rep.Problems, "client certificate expired at "+cert.NotAfter.UTC().Format(time.RFC3339)+"; re-enroll the agent")
		}
	}
	if rep.Outbox, err = conn.InspectOutbox(filepath.Join(stateDir, conn.OutboxDir)); err != nil {
		rep.Problems = append(rep.Problems, err.Error())
	}
	caps := conn.CapabilitiesFromPolicy(cfg.Policy)
	for _, c := range []struct {
		name string
		on   bool
	}{
		{"terminal", caps.GetTerminal()}, {"files", caps.GetFiles()}, {"firewall", caps.GetFirewall()},
		{"packages", caps.GetPackages()}, {"users", caps.GetUsers()}, {"kubernetes", caps.GetKubernetes()},
		{"services", caps.GetServices()}, {"system", caps.GetSystem()}, {"containers", caps.GetContainers()},
		{"gameservers", caps.GetGameservers()}, {"backups", caps.GetBackups()}, {"clustertools", caps.GetClustertools()},
	} {
		if c.on {
			rep.Capabilities = append(rep.Capabilities, c.name)
		}
	}
	if rep.Capabilities == nil {
		rep.Capabilities = []string{}
	}
	rep.FileRoots = caps.GetFileRoots()
	return rep
}

// serialHex formats a certificate serial like the panel (lower-case hex).
func serialHex(n *big.Int) string {
	if n == nil {
		return ""
	}
	return n.Text(16)
}

func writeStatus(w io.Writer, r statusReport) {
	or := func(s, def string) string {
		if s == "" {
			return def
		}
		return s
	}
	fmt.Fprintf(w, "agent_id:        %s\n", or(r.AgentID, "-"))
	fmt.Fprintf(w, "endpoint:        %s\n", or(r.Endpoint, "-"))
	fmt.Fprintf(w, "ca_fingerprint:  %s\n", or(r.CAFingerprint, "-"))
	if c := r.Certificate; c != nil {
		fmt.Fprintf(w, "cert_serial:     %s\n", c.Serial)
		fmt.Fprintf(w, "cert_not_after:  %s\n", c.NotAfter.Format(time.RFC3339))
		fmt.Fprintf(w, "renewal_due_at:  %s (due: %t)\n", c.RenewalDueAt.Format(time.RFC3339), c.RenewalDue)
		fmt.Fprintf(w, "cert_expired:    %t\n", c.Expired)
	} else {
		fmt.Fprintf(w, "cert_serial:     -\n")
	}
	fmt.Fprintf(w, "signing_keys:    %s\n", or(strings.Join(r.SigningKeyIDs, ", "), "-"))
	if r.SigningKeysIssuedAt != nil {
		fmt.Fprintf(w, "signing_keys_issued_at: %s\n", r.SigningKeysIssuedAt.UTC().Format(time.RFC3339))
	}
	fmt.Fprintf(w, "outbox:          %d entries, %d bytes, %d quarantined\n", r.Outbox.Entries, r.Outbox.Bytes, r.Outbox.Quarantined)
	fmt.Fprintf(w, "capabilities:    %s\n", or(strings.Join(r.Capabilities, ", "), "-"))
	if len(r.FileRoots) > 0 {
		fmt.Fprintf(w, "file_roots:      %s\n", strings.Join(r.FileRoots, ", "))
	}
	for _, p := range r.Problems {
		fmt.Fprintf(w, "problem:         %s\n", p)
	}
}
