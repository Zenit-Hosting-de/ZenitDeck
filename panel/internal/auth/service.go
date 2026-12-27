package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pquerna/otp"
	"github.com/pquerna/otp/totp"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/crypto"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
)

// Errors returned by the service. ErrInvalidCredentials is deliberately generic.
var (
	ErrInvalidCredentials = errors.New("invalid credentials")
	ErrUnauthenticated    = errors.New("not authenticated")
	ErrMFARequired        = errors.New("second factor required")
)

// FreshMFAMessage is the exact message the web UI recognizes (together with
// PermissionDenied) to start the step-up flow (verify the TOTP code again).
// Do not change it without updating the frontend step-up handler.
const FreshMFAMessage = "fresh second factor required: verify your TOTP code again"

// ErrFreshMFARequired is returned when an operation needs a recent second
// factor (Principal.FreshMFA) and the session's verification is too old.
var ErrFreshMFARequired = errors.New(FreshMFAMessage)

// FreshMFAError returns the PermissionDenied connect error that triggers the
// web UI's step-up flow. A new error is returned on every call so callers
// may attach metadata without affecting each other.
func FreshMFAError() *connect.Error {
	return connect.NewError(connect.CodePermissionDenied, ErrFreshMFARequired)
}

// MaxMFAClockSkew is how far in the future an MFA verification timestamp may
// lie (clock skew between panel replicas) and still count as fresh.
const MaxMFAClockSkew = time.Minute

// Principal is the authenticated user of a request.
type Principal struct {
	UserID      uuid.UUID
	Username    string
	DisplayName string
	Role        Role
	// MFA is true once the second factor has been verified for the session.
	MFA   bool
	MFAAt time.Time
}

// FreshMFA reports whether the second factor was verified within window
// before now (step-up for destructive operations, auth.fresh_mfa_window).
// A verification timestamp more than MaxMFAClockSkew in the future is not
// trusted (corrupted state or a skewed clock would otherwise extend the
// window indefinitely).
func (p Principal) FreshMFA(now time.Time, window time.Duration) bool {
	if !p.MFA || p.MFAAt.IsZero() {
		return false
	}
	age := now.Sub(p.MFAAt)
	return age >= -MaxMFAClockSkew && age <= window
}

// TxBeginner starts transactions (*pgxpool.Pool).
type TxBeginner interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Options configures the service.
type Options struct {
	IdleTimeout       time.Duration
	MaxAge            time.Duration
	PendingMFATimeout time.Duration
	MaxFailedLogins   int
	LockoutBase       time.Duration
	Argon2            Argon2Params
	Issuer            string // shown in authenticator apps
	// DB starts transactions for multi-statement operations such as CreateUser
	// (*pgxpool.Pool). When nil, CreateUser writes directly through q.
	DB TxBeginner
}

// Lockout stages: the factor whose failure locked the account.
const (
	LockoutStagePassword = "password"
	LockoutStageTOTP     = "totp"
)

// LockoutEvent describes an account that has just been locked after too
// many failed logins (auth.max_failed_logins).
type LockoutEvent struct {
	UserID       uuid.UUID
	Username     string
	IP           string
	Stage        string
	FailedLogins int
	LockedUntil  time.Time
}

// LockoutNotifier is told about every account lockout (admin notification,
// SECURITY.md 4.8). NotifyLockout must not block; it is called once per
// transition from unlocked to locked, never for failures while locked.
type LockoutNotifier interface {
	NotifyLockout(ev LockoutEvent)
}

// Service implements login, second factor and sessions.
type Service struct {
	q      *sqlc.Queries
	sealer *crypto.Sealer
	opts   Options
	now    func() time.Time
	dummy  string

	lockoutMu sync.RWMutex
	lockout   LockoutNotifier
}

// SetLockoutNotifier sets the receiver of account lockout events (nil turns
// the notification off).
func (s *Service) SetLockoutNotifier(n LockoutNotifier) {
	s.lockoutMu.Lock()
	defer s.lockoutMu.Unlock()
	s.lockout = n
}

func (s *Service) lockoutNotifier() LockoutNotifier {
	s.lockoutMu.RLock()
	defer s.lockoutMu.RUnlock()
	return s.lockout
}

// NewService returns a service.
func NewService(q *sqlc.Queries, sealer *crypto.Sealer, opts Options) (*Service, error) {
	if opts.Issuer == "" {
		opts.Issuer = "ZenitDeck"
	}
	if opts.Argon2 == (Argon2Params{}) {
		opts.Argon2 = DefaultArgon2
	}
	dummy, err := HashPassword("dummy-password-for-timing", opts.Argon2)
	if err != nil {
		return nil, err
	}
	return &Service{q: q, sealer: sealer, opts: opts, now: time.Now, dummy: dummy}, nil
}

// CreateUserResult is returned by CreateUser.
type CreateUserResult struct {
	User       sqlc.User
	TOTPURL    string
	TOTPSecret string
}

// CreateUser creates a user with a fresh TOTP secret. Every local account has TOTP.
func (s *Service) CreateUser(ctx context.Context, username, displayName, password string, role Role) (CreateUserResult, error) {
	username = strings.TrimSpace(username)
	if username == "" || len(username) > 64 {
		return CreateUserResult{}, errors.New("invalid username")
	}
	if err := ValidateNewPassword(password); err != nil {
		return CreateUserResult{}, err
	}
	if role == RoleNone {
		return CreateUserResult{}, errors.New("role required")
	}
	hash, err := HashPassword(password, s.opts.Argon2)
	if err != nil {
		return CreateUserResult{}, err
	}
	id, err := uuid.NewV7()
	if err != nil {
		return CreateUserResult{}, err
	}
	key, err := totp.Generate(totp.GenerateOpts{Issuer: s.opts.Issuer, AccountName: username})
	if err != nil {
		return CreateUserResult{}, err
	}
	sealed, err := s.sealer.Seal([]byte(key.Secret()), totpAAD(id))
	if err != nil {
		return CreateUserResult{}, err
	}
	now := s.now()
	var u sqlc.User
	insert := func(q *sqlc.Queries) error {
		var err error
		u, err = q.CreateUser(ctx, sqlc.CreateUserParams{ID: id, Username: username, DisplayName: displayName, PasswordHash: hash, Role: role.String()})
		if err != nil {
			return fmt.Errorf("create user: %w", err)
		}
		return q.UpsertUserTOTP(ctx, sqlc.UpsertUserTOTPParams{UserID: id, SecretEnc: sealed, ConfirmedAt: &now})
	}
	if s.opts.DB != nil {
		tx, err := s.opts.DB.Begin(ctx)
		if err != nil {
			return CreateUserResult{}, fmt.Errorf("begin create user tx: %w", err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if err := insert(s.q.WithTx(tx)); err != nil {
			return CreateUserResult{}, err
		}
		if err := tx.Commit(ctx); err != nil {
			return CreateUserResult{}, fmt.Errorf("commit create user tx: %w", err)
		}
	} else if err := insert(s.q); err != nil {
		return CreateUserResult{}, err
	}
	return CreateUserResult{User: u, TOTPURL: key.URL(), TOTPSecret: key.Secret()}, nil
}

func totpAAD(id uuid.UUID) []byte { return []byte("user_totp:" + id.String()) }

// Login verifies username and password and returns a new session token whose
// session still needs the second factor.
func (s *Service) Login(ctx context.Context, username, password, ip, userAgent string) (string, sqlc.User, error) {
	if !textutil.IsClean(username) {
		// PostgreSQL rejects NUL and invalid UTF-8; no user has such a name.
		_, _ = VerifyPassword(password, s.dummy)
		return "", sqlc.User{}, ErrInvalidCredentials
	}
	u, err := s.q.GetUserByUsername(ctx, username)
	if errors.Is(err, pgx.ErrNoRows) {
		_, _ = VerifyPassword(password, s.dummy) // equalize timing
		return "", sqlc.User{}, ErrInvalidCredentials
	}
	if err != nil {
		return "", sqlc.User{}, err
	}
	now := s.now()
	if u.Disabled || (u.LockedUntil != nil && u.LockedUntil.After(now)) {
		_, _ = VerifyPassword(password, s.dummy)
		return "", u, ErrInvalidCredentials
	}
	ok, err := VerifyPassword(password, u.PasswordHash)
	if err != nil {
		return "", u, err
	}
	if !ok {
		if err := s.recordFailure(ctx, u.ID, u.Username, ip, LockoutStagePassword); err != nil {
			return "", u, err
		}
		return "", u, ErrInvalidCredentials
	}
	token, hash, err := newToken()
	if err != nil {
		return "", u, err
	}
	if err := s.q.CreateSession(ctx, sqlc.CreateSessionParams{
		IDHash: hash, UserID: u.ID, ExpiresAt: now.Add(s.opts.PendingMFATimeout), Ip: ip, UserAgent: textutil.Clean(userAgent, maxUserAgentLen),
	}); err != nil {
		return "", u, err
	}
	return token, u, nil
}

// recordFailure counts a failed password or second factor attempt. The lockout
// decision is made atomically in the database. Once the account is locked, all
// sessions still waiting for the second factor are dropped so that pending
// sessions opened earlier cannot keep guessing codes. The failure that locks
// the account (and only that one) is reported to the LockoutNotifier; ip is
// the client address of the attempt (for a second factor attempt the address
// the session was opened from).
func (s *Service) recordFailure(ctx context.Context, id uuid.UUID, username, ip, stage string) error {
	now := s.now()
	row, err := s.q.RecordLoginFailure(ctx, sqlc.RecordLoginFailureParams{
		ID:                 id,
		MaxFailed:          int32(min(max(s.opts.MaxFailedLogins, 0), math.MaxInt32)), // #nosec G115 -- clamped
		Now:                now,
		LockoutBaseSeconds: s.opts.LockoutBase.Seconds(),
	})
	if err != nil {
		return fmt.Errorf("record login failure: %w", err)
	}
	if row.LockedUntil != nil && row.LockedUntil.After(now) {
		if !row.WasLocked.Bool {
			if n := s.lockoutNotifier(); n != nil {
				n.NotifyLockout(LockoutEvent{UserID: id, Username: username, IP: ip, Stage: stage,
					FailedLogins: int(row.FailedLogins), LockedUntil: *row.LockedUntil})
			}
		}
		if _, err := s.q.DeletePendingUserSessions(ctx, id); err != nil {
			return fmt.Errorf("drop pending sessions: %w", err)
		}
	}
	return nil
}

// VerifyTOTP completes the login of a pending session. On an already verified
// session it refreshes the time of the last second factor verification.
func (s *Service) VerifyTOTP(ctx context.Context, token, code string) (Principal, error) {
	hash := hashToken(token)
	sess, err := s.q.GetSession(ctx, hash)
	if err != nil {
		return Principal{}, ErrUnauthenticated
	}
	now := s.now()
	if sess.ExpiresAt.Before(now) || sess.Disabled {
		return Principal{}, ErrUnauthenticated
	}
	// A locked account accepts no second factor, also not from pending
	// sessions that were opened before the lock.
	if sess.LockedUntil != nil && sess.LockedUntil.After(now) {
		return Principal{}, ErrInvalidCredentials
	}
	rec, err := s.q.GetUserTOTP(ctx, sess.UserID)
	if err != nil {
		return Principal{}, ErrInvalidCredentials
	}
	secret, err := s.sealer.Open(rec.SecretEnc, totpAAD(sess.UserID))
	if err != nil {
		return Principal{}, err
	}
	step, ok := validateTOTP(string(secret), strings.TrimSpace(code), now)
	if !ok {
		if err := s.recordFailure(ctx, sess.UserID, sess.Username, sess.Ip, LockoutStageTOTP); err != nil {
			return Principal{}, err
		}
		return Principal{}, ErrInvalidCredentials
	}
	// Reject reuse of the same or an older time step (replay).
	n, err := s.q.MarkTOTPStepUsed(ctx, sqlc.MarkTOTPStepUsedParams{UserID: sess.UserID, LastUsedStep: step})
	if err != nil {
		return Principal{}, err
	}
	if n == 0 {
		return Principal{}, ErrInvalidCredentials
	}
	if sess.MfaAt != nil {
		// Re-verification of a full session (fresh second factor for dangerous
		// actions) must not extend the absolute session lifetime.
		if err := s.q.RefreshSessionMFA(ctx, hash); err != nil {
			return Principal{}, err
		}
	} else if err := s.q.MarkSessionMFA(ctx, sqlc.MarkSessionMFAParams{IDHash: hash, ExpiresAt: now.Add(s.opts.MaxAge)}); err != nil {
		return Principal{}, err
	}
	if err := s.q.RecordLoginSuccess(ctx, sess.UserID); err != nil {
		return Principal{}, err
	}
	return s.Authenticate(ctx, token)
}

// validateTOTP accepts the current step and one step of skew and returns the matched step.
func validateTOTP(secret, code string, now time.Time) (int64, bool) {
	for _, skew := range []int64{0, -1, 1} {
		t := now.Add(time.Duration(skew*30) * time.Second)
		want, err := totp.GenerateCodeCustom(secret, t, totp.ValidateOpts{Period: 30, Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1})
		if err == nil && len(code) == 6 && constantTimeEqual(want, code) {
			return t.Unix() / 30, true
		}
	}
	return 0, false
}

// Authenticate resolves a session token. Pending sessions return a principal with MFA=false.
// It records the activity of the session (idle timeout).
func (s *Service) Authenticate(ctx context.Context, token string) (Principal, error) {
	return s.authenticate(ctx, token, true)
}

// Revalidate checks that a session is still valid (not logged out, user not
// disabled, not expired or idle) without recording activity. It is used for
// long-lived streams, which must not keep an idle session alive.
func (s *Service) Revalidate(ctx context.Context, token string) (Principal, error) {
	return s.authenticate(ctx, token, false)
}

func (s *Service) authenticate(ctx context.Context, token string, touch bool) (Principal, error) {
	if token == "" {
		return Principal{}, ErrUnauthenticated
	}
	hash := hashToken(token)
	sess, err := s.q.GetSession(ctx, hash)
	if err != nil {
		return Principal{}, ErrUnauthenticated
	}
	now := s.now()
	if sess.Disabled || sess.ExpiresAt.Before(now) {
		_ = s.q.DeleteSession(ctx, hash)
		return Principal{}, ErrUnauthenticated
	}
	if sess.MfaAt != nil && sess.LastSeenAt.Add(s.opts.IdleTimeout).Before(now) {
		_ = s.q.DeleteSession(ctx, hash)
		return Principal{}, ErrUnauthenticated
	}
	role, err := ParseRole(sess.Role)
	if err != nil {
		return Principal{}, err
	}
	p := Principal{UserID: sess.UserID, Username: sess.Username, DisplayName: sess.DisplayName, Role: role}
	if sess.MfaAt != nil {
		p.MFA = true
		p.MFAAt = *sess.MfaAt
		if touch && sess.LastSeenAt.Add(time.Minute).Before(now) {
			_ = s.q.TouchSession(ctx, hash)
		}
	}
	return p, nil
}

// Logout deletes the session.
func (s *Service) Logout(ctx context.Context, token string) error {
	return s.q.DeleteSession(ctx, hashToken(token))
}

func newToken() (string, []byte, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", nil, err
	}
	t := base64.RawURLEncoding.EncodeToString(b)
	return t, hashToken(t), nil
}

func hashToken(t string) []byte {
	sum := sha256.Sum256([]byte(t))
	return sum[:]
}

func constantTimeEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	var v byte
	for i := 0; i < len(a); i++ {
		v |= a[i] ^ b[i]
	}
	return v == 0
}

// maxUserAgentLen bounds the stored User-Agent of a session.
const maxUserAgentLen = 256
