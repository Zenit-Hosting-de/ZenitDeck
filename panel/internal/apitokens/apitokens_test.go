package apitokens

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
)

type fakeUser struct {
	name        string
	role        string
	disabled    bool
	lockedUntil *time.Time
}

// fakeQueries is an in-memory api_tokens table.
type fakeQueries struct {
	mu      sync.Mutex
	tokens  map[uuid.UUID]*sqlc.ApiToken
	users   map[uuid.UUID]*fakeUser
	touches int
}

func newFake() *fakeQueries {
	return &fakeQueries{tokens: map[uuid.UUID]*sqlc.ApiToken{}, users: map[uuid.UUID]*fakeUser{}}
}

func (f *fakeQueries) CreateAPIToken(_ context.Context, a sqlc.CreateAPITokenParams) (sqlc.ApiToken, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t := sqlc.ApiToken{ID: a.ID, UserID: a.UserID, Name: a.Name, TokenHash: a.TokenHash, Prefix: a.Prefix,
		Role: a.Role, Dangerous: a.Dangerous, ExpiresAt: a.ExpiresAt, CreatedAt: time.Now()}
	f.tokens[a.ID] = &t
	return t, nil
}

func (f *fakeQueries) GetAPITokenAuth(_ context.Context, h []byte) (sqlc.GetAPITokenAuthRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, t := range f.tokens {
		if string(t.TokenHash) != string(h) {
			continue
		}
		u, ok := f.users[t.UserID]
		if !ok {
			break // deleted user: rows are gone with ON DELETE CASCADE
		}
		return sqlc.GetAPITokenAuthRow{ID: t.ID, UserID: t.UserID, TokenHash: t.TokenHash, Role: t.Role,
			Dangerous: t.Dangerous, ExpiresAt: t.ExpiresAt, RevokedAt: t.RevokedAt, LastUsedAt: t.LastUsedAt,
			LastUsedIp: t.LastUsedIp, Username: u.name, UserRole: u.role, Disabled: u.disabled, LockedUntil: u.lockedUntil}, nil
	}
	return sqlc.GetAPITokenAuthRow{}, pgx.ErrNoRows
}

func (f *fakeQueries) TouchAPIToken(_ context.Context, a sqlc.TouchAPITokenParams) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.touches++
	if t, ok := f.tokens[a.ID]; ok {
		t.LastUsedAt, t.LastUsedIp = a.UsedAt, a.Ip
	}
	return nil
}

func (f *fakeQueries) GetAPIToken(_ context.Context, id uuid.UUID) (sqlc.GetAPITokenRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.tokens[id]
	if !ok {
		return sqlc.GetAPITokenRow{}, pgx.ErrNoRows
	}
	return sqlc.GetAPITokenRow{ID: t.ID, UserID: t.UserID, Name: t.Name, Role: t.Role, ExpiresAt: t.ExpiresAt, RevokedAt: t.RevokedAt}, nil
}

func (f *fakeQueries) ListAPITokens(_ context.Context, a sqlc.ListAPITokensParams) ([]sqlc.ListAPITokensRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []sqlc.ListAPITokensRow
	for _, t := range f.tokens {
		if a.UserID.Valid && t.UserID != a.UserID.UUID {
			continue
		}
		if !a.IncludeEnded && (t.RevokedAt != nil || !t.ExpiresAt.After(a.Now)) {
			continue
		}
		out = append(out, sqlc.ListAPITokensRow{ID: t.ID, UserID: t.UserID, Name: t.Name, Role: t.Role})
	}
	return out, nil
}

func (f *fakeQueries) RevokeAPIToken(_ context.Context, a sqlc.RevokeAPITokenParams) (sqlc.ApiToken, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.tokens[a.ID]
	if !ok || t.RevokedAt != nil {
		return sqlc.ApiToken{}, pgx.ErrNoRows
	}
	now := a.Now
	t.RevokedAt, t.RevokedBy = &now, a.RevokedBy
	return *t, nil
}

func (f *fakeQueries) DeleteEndedAPITokens(_ context.Context, before time.Time) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var n int64
	for id, t := range f.tokens {
		if t.RevokedAt != nil && t.RevokedAt.Before(before) || t.ExpiresAt.Before(before) {
			delete(f.tokens, id)
			n++
		}
	}
	return n, nil
}

var t0 = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

func newService(t *testing.T, f *fakeQueries, cfg Config) *Service {
	t.Helper()
	s, err := New(f, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return t0 }
	return s
}

func TestSecretFormat(t *testing.T) {
	secret, hash, prefix, err := GenerateSecret()
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		in   string
		want bool
	}{
		{"generated", secret, true},
		{"empty", "", false},
		{"wrong prefix", "zdk_" + secret[4:], false},
		{"too short", secret[:len(secret)-1], false},
		{"too long", secret + "A", false},
		{"bad character", secret[:10] + "+" + secret[11:], false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ValidSecretFormat(tt.in); got != tt.want {
				t.Fatalf("ValidSecretFormat(%q) = %v", tt.in, got)
			}
		})
	}
	if string(hash) != string(HashSecret(secret)) || prefix != secret[:10] {
		t.Fatal("hash or prefix mismatch")
	}
}

func TestAuthenticate(t *testing.T) {
	past := t0.Add(-time.Minute)
	future := t0.Add(time.Hour)
	tests := []struct {
		name      string
		user      *fakeUser // nil: deleted
		role      string
		dangerous bool
		expires   time.Time
		revoked   bool
		mangle    bool
		wantErr   bool
		wantRole  auth.Role
	}{
		{name: "valid", user: &fakeUser{role: "operator"}, role: "operator", expires: future, wantRole: auth.RoleOperator},
		{name: "role capped by user role", user: &fakeUser{role: "readonly"}, role: "admin", expires: future, wantRole: auth.RoleReadonly},
		{name: "token role below user role", user: &fakeUser{role: "admin"}, role: "readonly", expires: future, wantRole: auth.RoleReadonly},
		{name: "expired", user: &fakeUser{role: "admin"}, role: "admin", expires: t0, wantErr: true},
		{name: "revoked", user: &fakeUser{role: "admin"}, role: "admin", expires: future, revoked: true, wantErr: true},
		{name: "user disabled", user: &fakeUser{role: "admin", disabled: true}, role: "admin", expires: future, wantErr: true},
		{name: "user locked still authenticates", user: &fakeUser{role: "admin", lockedUntil: &future}, role: "admin", expires: future, wantRole: auth.RoleAdmin},
		{name: "lock over", user: &fakeUser{role: "admin", lockedUntil: &past}, role: "admin", expires: future, wantRole: auth.RoleAdmin},
		{name: "user deleted", user: nil, role: "admin", expires: future, wantErr: true},
		{name: "unknown secret", user: &fakeUser{role: "admin"}, role: "admin", expires: future, mangle: true, wantErr: true},
		{name: "dangerous", user: &fakeUser{role: "admin"}, role: "admin", dangerous: true, expires: future, wantRole: auth.RoleAdmin},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFake()
			s := newService(t, f, Config{})
			uid := uuid.New()
			if tt.user != nil {
				tt.user.name = "alice"
				f.users[uid] = tt.user
			}
			secret, hash, prefix, _ := GenerateSecret()
			id := uuid.New()
			tok := &sqlc.ApiToken{ID: id, UserID: uid, Name: "ci", TokenHash: hash, Prefix: prefix, Role: tt.role,
				Dangerous: tt.dangerous, ExpiresAt: tt.expires}
			if tt.revoked {
				tok.RevokedAt = &past
			}
			f.tokens[id] = tok
			if tt.mangle {
				secret = secret[:len(secret)-2] + "AA"
			}
			p, info, err := s.AuthenticateAPIToken(context.Background(), secret, "192.0.2.1")
			if tt.wantErr {
				if !errors.Is(err, ErrInvalidToken) {
					t.Fatalf("err = %v, want ErrInvalidToken", err)
				}
				if _, err := s.RevalidateAPIToken(context.Background(), secret); err == nil {
					t.Fatal("revalidate accepted an invalid token")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if p.Role != tt.wantRole || p.UserID != uid || p.Username != "alice" || !p.MFA || info.ID != id {
				t.Fatalf("principal %+v info %+v", p, info)
			}
			fresh := p.FreshMFA(t0, 10*time.Minute)
			if fresh != tt.dangerous || info.Dangerous != tt.dangerous {
				t.Fatalf("fresh MFA = %v, want %v", fresh, tt.dangerous)
			}
			if f.tokens[id].LastUsedIp != "192.0.2.1" || f.tokens[id].LastUsedAt == nil {
				t.Fatal("use not recorded")
			}
		})
	}
}

func TestTouchInterval(t *testing.T) {
	f := newFake()
	s := newService(t, f, Config{})
	uid := uuid.New()
	f.users[uid] = &fakeUser{name: "bob", role: "admin"}
	c, err := s.Create(context.Background(), CreateParams{Owner: auth.Principal{UserID: uid, Role: auth.RoleAdmin}, Name: "ci"})
	if err != nil {
		t.Fatal(err)
	}
	steps := []struct {
		after time.Duration
		ip    string
		want  int
	}{
		{0, "192.0.2.1", 1},
		{10 * time.Second, "192.0.2.1", 1},
		{20 * time.Second, "192.0.2.2", 2}, // ip changed
		{2 * time.Minute, "192.0.2.2", 3},
	}
	for _, st := range steps {
		s.now = func() time.Time { return t0.Add(st.after) }
		if _, _, err := s.AuthenticateAPIToken(context.Background(), c.Secret, st.ip); err != nil {
			t.Fatal(err)
		}
		if f.touches != st.want {
			t.Fatalf("after %s: touches = %d, want %d", st.after, f.touches, st.want)
		}
	}
}

func TestRateLimit(t *testing.T) {
	f := newFake()
	s := newService(t, f, Config{RateLimit: RateLimit{Every: Duration{Duration: time.Hour}, Burst: 3}})
	uid := uuid.New()
	f.users[uid] = &fakeUser{name: "bob", role: "admin"}
	owner := auth.Principal{UserID: uid, Role: auth.RoleAdmin}
	a, _ := s.Create(context.Background(), CreateParams{Owner: owner, Name: "a"})
	b, _ := s.Create(context.Background(), CreateParams{Owner: owner, Name: "b"})
	for i := range 3 {
		if _, _, err := s.AuthenticateAPIToken(context.Background(), a.Secret, ""); err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
	}
	if _, _, err := s.AuthenticateAPIToken(context.Background(), a.Secret, ""); !errors.Is(err, auth.ErrAPITokenRateLimited) {
		t.Fatalf("err = %v, want rate limited", err)
	}
	// Revalidation does not consume budget, other tokens have their own bucket.
	if _, err := s.RevalidateAPIToken(context.Background(), a.Secret); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AuthenticateAPIToken(context.Background(), b.Secret, ""); err != nil {
		t.Fatal(err)
	}
}

func TestCreate(t *testing.T) {
	uid := uuid.New()
	op := auth.Principal{UserID: uid, Role: auth.RoleOperator}
	tests := []struct {
		name     string
		p        CreateParams
		wantErr  bool
		wantRole string
		wantExp  time.Time
	}{
		{name: "defaults", p: CreateParams{Owner: op, Name: "ci"}, wantRole: "operator", wantExp: t0.Add(30 * 24 * time.Hour)},
		{name: "lower role", p: CreateParams{Owner: op, Name: "ci", Role: auth.RoleReadonly}, wantRole: "readonly", wantExp: t0.Add(30 * 24 * time.Hour)},
		{name: "role above user", p: CreateParams{Owner: op, Name: "ci", Role: auth.RoleAdmin}, wantErr: true},
		{name: "explicit expiry", p: CreateParams{Owner: op, Name: "ci", ExpiresAt: t0.Add(48 * time.Hour)}, wantRole: "operator", wantExp: t0.Add(48 * time.Hour)},
		{name: "expiry in the past", p: CreateParams{Owner: op, Name: "ci", ExpiresAt: t0.Add(-time.Hour)}, wantErr: true},
		{name: "expiry beyond max", p: CreateParams{Owner: op, Name: "ci", ExpiresAt: t0.Add(400 * 24 * time.Hour)}, wantErr: true},
		{name: "dangerous default expiry capped", p: CreateParams{Owner: op, Name: "ci", Dangerous: true}, wantRole: "operator", wantExp: t0.Add(24 * time.Hour)},
		{name: "dangerous beyond max", p: CreateParams{Owner: op, Name: "ci", Dangerous: true, ExpiresAt: t0.Add(48 * time.Hour)}, wantErr: true},
		{name: "empty name", p: CreateParams{Owner: op}, wantErr: true},
		{name: "name with newline", p: CreateParams{Owner: op, Name: "a\nb"}, wantErr: true},
		{name: "name too long", p: CreateParams{Owner: op, Name: string(make([]byte, 65))}, wantErr: true},
		{name: "no owner", p: CreateParams{Name: "ci"}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newService(t, newFake(), Config{})
			c, err := s.Create(context.Background(), tt.p)
			if tt.wantErr {
				var ie *InvalidError
				if !errors.As(err, &ie) {
					t.Fatalf("err = %v, want InvalidError", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if c.Token.Role != tt.wantRole || !c.Token.ExpiresAt.Equal(tt.wantExp) || !ValidSecretFormat(c.Secret) ||
				string(c.Token.TokenHash) != string(HashSecret(c.Secret)) || c.Token.Dangerous != tt.p.Dangerous {
				t.Fatalf("token %+v", c.Token)
			}
		})
	}
}

func TestRevokeAndCleanup(t *testing.T) {
	f := newFake()
	s := newService(t, f, Config{})
	uid := uuid.New()
	f.users[uid] = &fakeUser{name: "bob", role: "admin"}
	c, _ := s.Create(context.Background(), CreateParams{Owner: auth.Principal{UserID: uid, Role: auth.RoleAdmin}, Name: "ci"})
	if _, err := s.Revoke(context.Background(), c.Token.ID, "bob"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Revoke(context.Background(), c.Token.ID, "bob"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second revoke: %v", err)
	}
	if _, _, err := s.AuthenticateAPIToken(context.Background(), c.Secret, ""); !errors.Is(err, ErrInvalidToken) {
		t.Fatal("revoked token accepted")
	}
	if l, _ := s.List(context.Background(), uid, false); len(l) != 0 {
		t.Fatalf("revoked token listed: %v", l)
	}
	if l, _ := s.List(context.Background(), uid, true); len(l) != 1 {
		t.Fatalf("include_ended: %v", l)
	}
	s.now = func() time.Time { return t0.Add(31 * 24 * time.Hour) }
	if n, err := s.Cleanup(context.Background()); err != nil || n != 1 {
		t.Fatalf("cleanup = %d, %v", n, err)
	}
}

func TestConfigValidate(t *testing.T) {
	d := func(v time.Duration) Duration { return Duration{Duration: v} }
	tests := []struct {
		name    string
		cfg     Config
		wantErr bool
	}{
		{"defaults", Config{}, false},
		{"default above max", Config{DefaultTTL: d(48 * time.Hour), MaxTTL: d(24 * time.Hour), DangerousMaxTTL: d(time.Hour)}, true},
		{"dangerous above max", Config{MaxTTL: d(24 * time.Hour), DefaultTTL: d(time.Hour), DangerousMaxTTL: d(48 * time.Hour)}, true},
		{"negative", Config{TouchInterval: d(-time.Second)}, true},
		{"max too large", Config{MaxTTL: d(10 * 365 * 24 * time.Hour)}, true},
		{"burst too large", Config{RateLimit: RateLimit{Burst: 1 << 20}}, true},
		{"failed auth burst too large", Config{FailedAuthRateLimit: RateLimit{Burst: 1 << 20}}, true},
		{"failed auth negative interval", Config{FailedAuthRateLimit: RateLimit{Every: d(-time.Second)}}, true},
		{"failed auth max keys too large", Config{FailedAuthRateLimit: RateLimit{MaxKeys: 1 << 30}}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.cfg.WithDefaults().Validate()
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

// flakyQueries fails the token lookup like a database outage and counts
// lookups.
type flakyQueries struct {
	*fakeQueries
	down    bool
	lookups int
}

func (f *flakyQueries) GetAPITokenAuth(ctx context.Context, h []byte) (sqlc.GetAPITokenAuthRow, error) {
	f.lookups++
	if f.down {
		return sqlc.GetAPITokenAuthRow{}, errors.New("dial tcp: connection refused")
	}
	return f.fakeQueries.GetAPITokenAuth(ctx, h)
}

// TestAuthenticationResults covers every result of AuthenticateAPIToken:
// the error, the metric and whether the database was queried.
func TestAuthenticationResults(t *testing.T) {
	const burst = 3
	tests := []struct {
		name string
		// run performs the scenario and returns the error of its last call.
		run         func(t *testing.T, s *Service, f *flakyQueries, good string) error
		wantErr     error // nil: success
		wantResult  string
		wantCount   float64
		wantLookups int // database lookups of the scenario
	}{
		{name: "valid token", run: func(_ *testing.T, s *Service, _ *flakyQueries, good string) error {
			_, _, err := s.AuthenticateAPIToken(context.Background(), good, "192.0.2.1")
			return err
		}, wantResult: ResultOK, wantCount: 1, wantLookups: 1},
		{name: "unknown token", run: func(_ *testing.T, s *Service, _ *flakyQueries, _ string) error {
			_, _, err := s.AuthenticateAPIToken(context.Background(), Prefix+strings.Repeat("A", 43), "192.0.2.1")
			return err
		}, wantErr: ErrInvalidToken, wantResult: ResultInvalid, wantCount: 1, wantLookups: 1},
		{name: "database outage is not an invalid token", run: func(_ *testing.T, s *Service, f *flakyQueries, good string) error {
			f.down = true
			_, _, err := s.AuthenticateAPIToken(context.Background(), good, "192.0.2.1")
			return err
		}, wantErr: auth.ErrAPITokenUnavailable, wantResult: ResultUnavailable, wantCount: 1, wantLookups: 1},
		{name: "outages do not consume the ip budget", run: func(_ *testing.T, s *Service, f *flakyQueries, good string) error {
			f.down = true
			for range burst + 2 {
				_, _, _ = s.AuthenticateAPIToken(context.Background(), good, "192.0.2.1")
			}
			f.down = false
			_, _, err := s.AuthenticateAPIToken(context.Background(), good, "192.0.2.1")
			return err
		}, wantResult: ResultUnavailable, wantCount: burst + 2, wantLookups: burst + 3},
		{name: "bad tokens from one ip are throttled without db lookups", run: func(_ *testing.T, s *Service, _ *flakyQueries, _ string) error {
			var err error
			for range burst + 3 {
				_, _, err = s.AuthenticateAPIToken(context.Background(), Prefix+strings.Repeat("B", 43), "2001:db8::1")
			}
			return err
		}, wantErr: auth.ErrAPITokenRateLimited, wantResult: ResultIPLimited, wantCount: 3, wantLookups: burst},
		{name: "ipv6 neighbors share the /64 bucket", run: func(_ *testing.T, s *Service, _ *flakyQueries, good string) error {
			for range burst {
				_, _, _ = s.AuthenticateAPIToken(context.Background(), "zdp_bad", "2001:db8::1")
			}
			_, _, err := s.AuthenticateAPIToken(context.Background(), good, "2001:db8::ffff")
			return err
		}, wantErr: auth.ErrAPITokenRateLimited, wantResult: ResultIPLimited, wantCount: 1, wantLookups: 0},
		{name: "valid token from another ip is unaffected", run: func(_ *testing.T, s *Service, _ *flakyQueries, good string) error {
			for range burst + 1 {
				_, _, _ = s.AuthenticateAPIToken(context.Background(), "zdp_bad", "198.51.100.7")
			}
			_, _, err := s.AuthenticateAPIToken(context.Background(), good, "192.0.2.1")
			return err
		}, wantResult: ResultOK, wantCount: 1, wantLookups: 1},
		{name: "per token rate limit", run: func(_ *testing.T, s *Service, _ *flakyQueries, good string) error {
			var err error
			for range 4 {
				_, _, err = s.AuthenticateAPIToken(context.Background(), good, "192.0.2.1")
			}
			return err
		}, wantErr: auth.ErrAPITokenRateLimited, wantResult: ResultRateLimited, wantCount: 1, wantLookups: 4},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &flakyQueries{fakeQueries: newFake()}
			s, err := New(f, Config{
				RateLimit:           RateLimit{Every: Duration{Duration: time.Hour}, Burst: 3},
				FailedAuthRateLimit: RateLimit{Every: Duration{Duration: time.Hour}, Burst: burst},
			}, nil)
			if err != nil {
				t.Fatal(err)
			}
			uid := uuid.New()
			f.users[uid] = &fakeUser{name: "bob", role: "admin"}
			tok, err := s.Create(context.Background(), CreateParams{Owner: auth.Principal{UserID: uid, Role: auth.RoleAdmin}, Name: "ci"})
			if err != nil {
				t.Fatal(err)
			}
			err = tt.run(t, s, f, tok.Secret)
			if tt.wantErr == nil && err != nil || tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if tt.wantErr != nil && errors.Is(err, ErrInvalidToken) && errors.Is(err, auth.ErrAPITokenUnavailable) {
				t.Fatal("error is both invalid and unavailable")
			}
			if got := testutil.ToFloat64(s.auths.WithLabelValues(tt.wantResult)); got != tt.wantCount {
				t.Fatalf("%s = %v, want %v", tt.wantResult, got, tt.wantCount)
			}
			if f.lookups != tt.wantLookups {
				t.Fatalf("lookups = %d, want %d", f.lookups, tt.wantLookups)
			}
		})
	}
}

func TestAuthenticationMetricsPreinitialised(t *testing.T) {
	s := newService(t, newFake(), Config{})
	reg := prometheus.NewRegistry()
	reg.MustRegister(s.Collectors()...)
	if n := testutil.CollectAndCount(s.auths); n != 5 {
		t.Fatalf("series = %d, want 5", n)
	}
}
