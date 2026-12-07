package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

const (
	goodToken    = "zdp_good"
	readToken    = "zdp_readonly"
	limitedToken = "zdp_limited"
	dangerToken  = "zdp_dangerous"
	ipLimitToken = "zdp_ip_limited"
	outageToken  = "zdp_db_down"
)

type fakeTokens struct{}

func (fakeTokens) AuthenticateAPIToken(_ context.Context, secret, _ string) (Principal, APITokenInfo, error) {
	switch secret {
	case goodToken:
		return Principal{UserID: uuid.New(), Username: "ci", Role: RoleOperator, MFA: true}, APITokenInfo{ID: uuid.New()}, nil
	case readToken:
		return Principal{UserID: uuid.New(), Username: "ro", Role: RoleReadonly, MFA: true}, APITokenInfo{ID: uuid.New()}, nil
	case dangerToken:
		return Principal{UserID: uuid.New(), Username: "ci", Role: RoleAdmin, MFA: true, MFAAt: time.Now()}, APITokenInfo{ID: uuid.New(), Dangerous: true}, nil
	case limitedToken:
		return Principal{}, APITokenInfo{}, ErrAPITokenRateLimited
	case ipLimitToken:
		return Principal{}, APITokenInfo{}, fmt.Errorf("%w: too many failed authentications", ErrAPITokenRateLimited)
	case outageToken:
		return Principal{}, APITokenInfo{}, fmt.Errorf("%w: connection refused", ErrAPITokenUnavailable)
	}
	return Principal{}, APITokenInfo{}, errors.New("invalid")
}

func (f fakeTokens) RevalidateAPIToken(ctx context.Context, secret string) (Principal, error) {
	p, _, err := f.AuthenticateAPIToken(ctx, secret, "")
	return p, err
}

type fakeCookieSessions struct{}

func (fakeCookieSessions) Authenticate(_ context.Context, token string) (Principal, error) {
	if token == "session-ok" {
		return Principal{UserID: uuid.New(), Username: "web", Role: RoleAdmin, MFA: true, MFAAt: time.Now()}, nil
	}
	return Principal{}, ErrUnauthenticated
}

func (s fakeCookieSessions) Revalidate(ctx context.Context, token string) (Principal, error) {
	return s.Authenticate(ctx, token)
}

// tokenSvc reports what the handler saw.
type tokenSvc struct {
	apiv1connect.UnimplementedAPITokenServiceHandler
}

func (tokenSvc) ListTokens(ctx context.Context, _ *connect.Request[apiv1.ListAPITokensRequest]) (*connect.Response[apiv1.ListAPITokensResponse], error) {
	p, _ := PrincipalFrom(ctx)
	info, isToken := APITokenFrom(ctx)
	name := p.Username
	if isToken {
		name += "/token"
		if info.Dangerous {
			name += "/dangerous"
		}
	}
	return connect.NewResponse(&apiv1.ListAPITokensResponse{Tokens: []*apiv1.APIToken{{Username: name}}}), nil
}

func (tokenSvc) RevokeToken(context.Context, *connect.Request[apiv1.RevokeAPITokenRequest]) (*connect.Response[apiv1.RevokeAPITokenResponse], error) {
	return connect.NewResponse(&apiv1.RevokeAPITokenResponse{}), nil
}

func TestInterceptorWithAPITokens(t *testing.T) {
	policy := map[string]Access{
		apiv1connect.APITokenServiceListTokensProcedure:  {MinRole: RoleReadonly},
		apiv1connect.APITokenServiceRevokeTokenProcedure: {MinRole: RoleOperator},
		apiv1connect.APITokenServiceCreateTokenProcedure: {Public: true}, // stands in for Login
	}
	var deniedCalls int
	inner := newInterceptor(fakeCookieSessions{}, policy, WithDeniedHook(func(context.Context, string, Principal, error) { deniedCalls++ }))
	ic := newTokenInterceptor(inner, fakeTokens{}, APITokenOptions{Denied: map[string]bool{
		apiv1connect.APITokenServiceCreateTokenProcedure: true,
	}})
	mux := http.NewServeMux()
	mux.Handle(apiv1connect.NewAPITokenServiceHandler(tokenSvc{}, connect.WithInterceptors(ic)))
	srv := httptest.NewServer(mux)
	defer srv.Close()
	client := apiv1connect.NewAPITokenServiceClient(srv.Client(), srv.URL)

	tests := []struct {
		name       string
		call       string // list, revoke, create
		authz      string
		cookie     string
		want       connect.Code // 0 = ok
		wantUser   string
		wantDenied int
	}{
		{name: "no credentials", call: "list", want: connect.CodeUnauthenticated},
		{name: "session still works", call: "list", cookie: "session-ok", wantUser: "web"},
		{name: "valid token", call: "list", authz: "Bearer " + goodToken, wantUser: "ci/token"},
		{name: "scheme case insensitive", call: "list", authz: "bearer " + goodToken, wantUser: "ci/token"},
		{name: "dangerous token", call: "list", authz: "Bearer " + dangerToken, wantUser: "ci/token/dangerous"},
		{name: "invalid token", call: "list", authz: "Bearer zdp_nope", want: connect.CodeUnauthenticated},
		{name: "invalid token no cookie fallback", call: "list", authz: "Bearer zdp_nope", cookie: "session-ok", want: connect.CodeUnauthenticated},
		{name: "foreign bearer", call: "list", authz: "Bearer abc", want: connect.CodeUnauthenticated},
		{name: "basic auth", call: "list", authz: "Basic Zm9vOmJhcg==", want: connect.CodeUnauthenticated},
		{name: "rate limited", call: "list", authz: "Bearer " + limitedToken, want: connect.CodeResourceExhausted},
		{name: "failed authentications from the ip limited", call: "list", authz: "Bearer " + ipLimitToken, want: connect.CodeResourceExhausted},
		{name: "database outage is unavailable, not unauthenticated", call: "list", authz: "Bearer " + outageToken, want: connect.CodeUnavailable},
		{name: "role insufficient", call: "revoke", authz: "Bearer " + readToken, want: connect.CodePermissionDenied, wantDenied: 1},
		{name: "role sufficient", call: "revoke", authz: "Bearer " + goodToken},
		{name: "denied for tokens", call: "create", authz: "Bearer " + goodToken, want: connect.CodePermissionDenied},
		{name: "denied procedure still public for sessions", call: "create", want: connect.CodeUnimplemented},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deniedCalls = 0
			set := func(h http.Header) {
				if tt.authz != "" {
					h.Set("Authorization", tt.authz)
				}
				if tt.cookie != "" {
					h.Set("Cookie", SessionCookie+"="+tt.cookie)
				}
			}
			var err error
			var user string
			switch tt.call {
			case "list":
				req := connect.NewRequest(&apiv1.ListAPITokensRequest{})
				set(req.Header())
				var res *connect.Response[apiv1.ListAPITokensResponse]
				if res, err = client.ListTokens(context.Background(), req); err == nil {
					user = res.Msg.Tokens[0].Username
				}
			case "revoke":
				req := connect.NewRequest(&apiv1.RevokeAPITokenRequest{})
				set(req.Header())
				_, err = client.RevokeToken(context.Background(), req)
			case "create":
				req := connect.NewRequest(&apiv1.CreateAPITokenRequest{})
				set(req.Header())
				_, err = client.CreateToken(context.Background(), req)
			}
			if tt.want == 0 {
				if err != nil {
					t.Fatalf("unexpected error %v", err)
				}
			} else if connect.CodeOf(err) != tt.want {
				t.Fatalf("code = %v (%v), want %v", connect.CodeOf(err), err, tt.want)
			}
			if user != tt.wantUser {
				t.Fatalf("user = %q, want %q", user, tt.wantUser)
			}
			if deniedCalls != tt.wantDenied {
				t.Fatalf("denied hook calls = %d, want %d", deniedCalls, tt.wantDenied)
			}
		})
	}
}

func TestBearerAPIToken(t *testing.T) {
	tests := []struct {
		header    string
		wantToken string
		wantOK    bool
	}{
		{"", "", false},
		{"Bearer zdp_x", "zdp_x", true},
		{"Bearer  zdp_x ", "zdp_x", true},
		{"Bearer zdk_x", "", true},
		{"Bearer", "", true},
		{"Token zdp_x", "", true},
	}
	for _, tt := range tests {
		h := http.Header{}
		if tt.header != "" {
			h.Set("Authorization", tt.header)
		}
		tok, ok := BearerAPIToken(h)
		if tok != tt.wantToken || ok != tt.wantOK {
			t.Errorf("%q: got (%q, %v)", tt.header, tok, ok)
		}
	}
}
