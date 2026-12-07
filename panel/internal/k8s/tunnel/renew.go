package tunnel

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/pki"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// CertRenewer renews cluster agent certificates with the same policy as the
// node agent gateway (SECURITY.md 4.1): same public key as the connected
// certificate, renewal window reached, minimum interval since the last
// certificate of the agent. Issue and audit commit in one transaction.
type CertRenewer struct {
	Pool  *pgxpool.Pool
	CA    *pki.CA
	Audit *audit.Logger
	// Validity of issued certificates (agent.cert_validity).
	Validity time.Duration
	// Fraction of the lifetime after which a renewal is issued (default 2/3),
	// minus Slack (default 1 h); MinInterval between two certificates
	// (default 1 h).
	Fraction    float64
	Slack       time.Duration
	MinInterval time.Duration
	Now         func() time.Time
}

var _ Renewer = (*CertRenewer)(nil)

func (r *CertRenewer) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// Decide checks the renewal policy.
func (r *CertRenewer) Decide(now time.Time, cert *x509.Certificate, csr *x509.CertificateRequest, lastIssued time.Time) error {
	fraction, slack, minInterval := r.Fraction, r.Slack, r.MinInterval
	if fraction <= 0 || fraction >= 1 {
		fraction = 2.0 / 3.0
	}
	if slack <= 0 {
		slack = time.Hour
	}
	if minInterval <= 0 {
		minInterval = time.Hour
	}
	if cert == nil {
		return errors.New("no authenticated certificate on the connection")
	}
	if !pki.SamePublicKey(cert.PublicKey, csr.PublicKey) {
		return errors.New("CSR key differs from the key of the authenticated certificate")
	}
	lifetime := cert.NotAfter.Sub(cert.NotBefore)
	due := cert.NotBefore.Add(time.Duration(float64(lifetime) * fraction)).Add(-slack)
	if now.Before(due) {
		return fmt.Errorf("certificate not due for renewal before %s", due.UTC().Format(time.RFC3339))
	}
	if !lastIssued.IsZero() && now.Sub(lastIssued) < minInterval {
		return fmt.Errorf("a certificate was issued to this agent at %s", lastIssued.UTC().Format(time.RFC3339))
	}
	return nil
}

// Renew implements Renewer.
func (r *CertRenewer) Renew(ctx context.Context, agentID uuid.UUID, cert *x509.Certificate, csrPEM []byte) (*agentv1.CertificateRenewal, error) {
	csr, err := pki.ParseCSR(csrPEM)
	if err != nil {
		return nil, err
	}
	q := sqlc.New(r.Pool)
	last, err := q.LatestAgentCertIssuedAt(ctx, agentID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	if err := r.Decide(r.now(), cert, csr, last); err != nil {
		return nil, err
	}
	validity := r.Validity
	if validity <= 0 {
		validity = 90 * 24 * time.Hour
	}
	issued, err := r.CA.SignAgentCSR(csrPEM, agentID, pki.KindCluster, validity)
	if err != nil {
		return nil, err
	}
	err = pgx.BeginFunc(ctx, r.Pool, func(tx pgx.Tx) error {
		if err := sqlc.New(tx).InsertAgentCert(ctx, sqlc.InsertAgentCertParams{Serial: issued.Serial, AgentID: agentID,
			AgentKind: pki.KindCluster, NotAfter: issued.NotAfter}); err != nil {
			return err
		}
		return r.Audit.WriteTx(ctx, tx, audit.Entry{Actor: "agent:" + agentID.String(), Action: "cluster_agent.cert_renew",
			TargetKind: "cluster_agent", TargetID: agentID.String(), Result: audit.ResultOK,
			Details: map[string]any{"old_serial": pki.SerialString(cert.SerialNumber), "new_serial": issued.Serial,
				"old_not_after": cert.NotAfter.UTC().Format(time.RFC3339), "new_not_after": issued.NotAfter.UTC().Format(time.RFC3339)}})
	})
	if err != nil {
		return nil, err
	}
	return &agentv1.CertificateRenewal{CertificatePem: issued.PEM, CaBundlePem: r.CA.CertPEM()}, nil
}

// RetirePredecessors implements Renewer: once an agent connects with a
// certificate, older certificates of the same agent are revoked.
func (r *CertRenewer) RetirePredecessors(ctx context.Context, agentID uuid.UUID, serial string) error {
	return pgx.BeginFunc(ctx, r.Pool, func(tx pgx.Tx) error {
		retired, err := sqlc.New(tx).RevokePredecessorCerts(ctx, sqlc.RevokePredecessorCertsParams{AgentID: agentID, Serial: serial})
		if err != nil || len(retired) == 0 {
			return err
		}
		return r.Audit.WriteTx(ctx, tx, audit.Entry{Actor: "agent:" + agentID.String(), Action: "cluster_agent.cert_retire",
			TargetKind: "cluster_agent", TargetID: agentID.String(), Result: audit.ResultOK,
			Details: map[string]any{"cert_serial": serial, "retired_serials": retired}})
	})
}
