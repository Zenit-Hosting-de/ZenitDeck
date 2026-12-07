package helm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
)

// Sealer is the envelope encryption of the panel (*crypto.Sealer).
type Sealer interface {
	Seal(plaintext, aad []byte) ([]byte, error)
	Open(sealed, aad []byte) ([]byte, error)
}

// Associated data of the encrypted columns.
func credentialsAAD(id uuid.UUID) []byte {
	return []byte("helm_repositories.credentials_enc:" + id.String())
}

func valuesAAD(jobID uuid.UUID) []byte {
	return []byte("helm_operation_values.values_enc:" + jobID.String())
}

// Repository is a stored repository (credentials decrypted on demand).
type Repository struct {
	ID   uuid.UUID
	Name string
	URL  string
	OCI  bool
	// Row is the database row (credentials_enc still encrypted).
	Row sqlc.HelmRepository
}

func repoFromRow(r sqlc.HelmRepository) Repository {
	return Repository{ID: r.ID, Name: r.Name, URL: r.Url, OCI: r.Oci, Row: r}
}

// Maximum lengths of credentials.
const (
	maxUsernameLen = 256
	maxPasswordLen = 4096
)

// validateCredentials checks credentials (nil: none).
func validateCredentials(c *Credentials) error {
	if c == nil {
		return nil
	}
	if len(c.Username) > maxUsernameLen || len(c.Password) > maxPasswordLen {
		return invalidf("credentials are too long")
	}
	if strings.ContainsAny(c.Username, ":\r\n\x00") || strings.ContainsAny(c.Password, "\r\n\x00") {
		return invalidf("credentials contain invalid characters")
	}
	if c.Empty() {
		return invalidf("credentials need a username or password")
	}
	return nil
}

// SealCredentials encrypts credentials for a repository (nil: none).
func SealCredentials(s Sealer, id uuid.UUID, c *Credentials) ([]byte, error) {
	if c.Empty() {
		return nil, nil
	}
	b, err := json.Marshal(c) //nolint:gosec // G117: sealed right below, never stored or logged in clear
	if err != nil {
		return nil, err
	}
	return s.Seal(b, credentialsAAD(id))
}

// OpenCredentials decrypts the credentials of a repository row (nil: none).
func OpenCredentials(s Sealer, r sqlc.HelmRepository) (*Credentials, error) {
	if len(r.CredentialsEnc) == 0 {
		return nil, nil
	}
	b, err := s.Open(r.CredentialsEnc, credentialsAAD(r.ID))
	if err != nil {
		return nil, fmt.Errorf("decrypt credentials of repository %s: %w", r.Name, err)
	}
	var c Credentials
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("decode credentials of repository %s: %w", r.Name, err)
	}
	return &c, nil
}

// Errors of repository changes.
var (
	ErrNameTaken = errors.New("a repository with this name exists")
	ErrConfirm   = errors.New("confirm_name does not match")
)

// AddRepositoryRequest are the parameters of AddRepository.
type AddRepositoryRequest struct {
	Name        string
	URL         string
	OCI         bool
	Credentials *Credentials
	CreatedBy   uuid.UUID
}

// AddRepository validates and stores a repository using q (in the caller's
// transaction).
func (s *Service) AddRepository(ctx context.Context, q *sqlc.Queries, r AddRepositoryRequest) (Repository, error) {
	if err := ValidateRepositoryName(r.Name); err != nil {
		return Repository{}, err
	}
	u, err := s.cfg.NormalizeRepositoryURL(r.URL, r.OCI)
	if err != nil {
		return Repository{}, err
	}
	if err := validateCredentials(r.Credentials); err != nil {
		return Repository{}, err
	}
	id, err := uuid.NewV7()
	if err != nil {
		return Repository{}, err
	}
	enc, err := SealCredentials(s.sealer, id, r.Credentials)
	if err != nil {
		return Repository{}, err
	}
	row, err := q.CreateHelmRepository(ctx, sqlc.CreateHelmRepositoryParams{
		ID: id, Name: r.Name, Url: u, CredentialsEnc: enc, Oci: r.OCI,
		CreatedBy: uuid.NullUUID{UUID: r.CreatedBy, Valid: r.CreatedBy != uuid.Nil},
	})
	if err != nil {
		if isUniqueViolation(err) {
			return Repository{}, ErrNameTaken
		}
		return Repository{}, err
	}
	return repoFromRow(row), nil
}

// UpdateRepositoryRequest are the parameters of UpdateRepository.
type UpdateRepositoryRequest struct {
	ID   uuid.UUID
	Name string
	URL  string
	// Credentials replace the stored ones (nil: keep, see ClearCredentials).
	Credentials      *Credentials
	ClearCredentials bool
}

// UpdateResult tells what UpdateRepository did.
type UpdateResult struct {
	Repository Repository
	Before     Repository
	// URLChanged: the index must be refreshed.
	URLChanged bool
	// CredentialsDropped: the origin changed and no new credentials were
	// given, so the stored ones were removed.
	CredentialsDropped bool
}

// UpdateRepository changes a repository (the OCI flag cannot change). If the
// URL's origin (scheme, host, port) changes, stored credentials are dropped
// unless new ones are given: they could otherwise be sent to another server
// (SECURITY.md 1).
func (s *Service) UpdateRepository(ctx context.Context, q *sqlc.Queries, r UpdateRepositoryRequest) (UpdateResult, error) {
	if r.Credentials != nil && r.ClearCredentials {
		return UpdateResult{}, invalidf("credentials and clear_credentials are exclusive")
	}
	cur, err := q.GetHelmRepository(ctx, r.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return UpdateResult{}, ErrNotFound
	} else if err != nil {
		return UpdateResult{}, err
	}
	res := UpdateResult{Before: repoFromRow(cur)}
	name, rawURL := r.Name, r.URL
	if name == "" {
		name = cur.Name
	}
	if rawURL == "" {
		rawURL = cur.Url
	}
	if err := ValidateRepositoryName(name); err != nil {
		return UpdateResult{}, err
	}
	u, err := s.cfg.NormalizeRepositoryURL(rawURL, cur.Oci)
	if err != nil {
		return UpdateResult{}, err
	}
	if err := validateCredentials(r.Credentials); err != nil {
		return UpdateResult{}, err
	}
	enc := cur.CredentialsEnc
	switch {
	case r.Credentials != nil:
		if enc, err = SealCredentials(s.sealer, cur.ID, r.Credentials); err != nil {
			return UpdateResult{}, err
		}
	case r.ClearCredentials:
		enc = nil
	case len(enc) > 0 && !sameOrigin(u, cur.Url):
		enc, res.CredentialsDropped = nil, true
	}
	res.URLChanged = u != cur.Url
	row, err := q.UpdateHelmRepository(ctx, sqlc.UpdateHelmRepositoryParams{ID: cur.ID, Name: name, Url: u, CredentialsEnc: enc})
	if err != nil {
		if isUniqueViolation(err) {
			return UpdateResult{}, ErrNameTaken
		}
		return UpdateResult{}, err
	}
	if res.URLChanged {
		if err := q.ClearHelmRepositoryIndex(ctx, cur.ID); err != nil {
			return UpdateResult{}, err
		}
		s.indexes.drop(cur.ID)
		s.charts.drop(cur.ID.String() + "/")
	}
	res.Repository = repoFromRow(row)
	return res, nil
}

// DeleteRepository deletes a repository after checking confirmName.
func (s *Service) DeleteRepository(ctx context.Context, q *sqlc.Queries, id uuid.UUID, confirmName string) (Repository, error) {
	cur, err := q.GetHelmRepository(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Repository{}, ErrNotFound
	} else if err != nil {
		return Repository{}, err
	}
	if confirmName != cur.Name {
		return repoFromRow(cur), ErrConfirm
	}
	row, err := q.DeleteHelmRepository(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Repository{}, ErrNotFound
	} else if err != nil {
		return Repository{}, err
	}
	s.indexes.drop(id)
	s.charts.drop(id.String() + "/")
	return repoFromRow(row), nil
}

// GetRepository loads a repository.
func (s *Service) GetRepository(ctx context.Context, id uuid.UUID) (Repository, error) {
	row, err := s.q().GetHelmRepository(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Repository{}, ErrNotFound
	} else if err != nil {
		return Repository{}, err
	}
	return repoFromRow(row), nil
}

// Username returns the stored user name of a repository ("" if none or not
// decryptable).
func (s *Service) Username(r sqlc.HelmRepository) string {
	c, err := OpenCredentials(s.sealer, r)
	if err != nil || c == nil {
		return ""
	}
	return c.Username
}
