package apitokensapi

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/apitokens"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

var now = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

type fakeTokens struct {
	tokens  map[uuid.UUID]*sqlc.ApiToken
	created []apitokens.CreateParams
	listFor []uuid.UUID
}

func (f *fakeTokens) Create(_ context.Context, p apitokens.CreateParams) (apitokens.Created, error) {
	if p.Role > p.Owner.Role {
		return apitokens.Created{}, &apitokens.InvalidError{Msg: "role too high"}
	}
	f.created = append(f.created, p)
	t := sqlc.ApiToken{ID: uuid.New(), UserID: p.Owner.UserID, Name: p.Name, Role: max(p.Role, auth.RoleReadonly).String(),
		Dangerous: p.Dangerous, Prefix: "zdp_abcdef", ExpiresAt: now.Add(time.Hour)}
	f.tokens[t.ID] = &t
	return apitokens.Created{Token: t, Secret: "zdp_secret"}, nil
}

func (f *fakeTokens) Get(_ context.Context, id uuid.UUID) (sqlc.GetAPITokenRow, error) {
	t, ok := f.tokens[id]
	if !ok {
		return sqlc.GetAPITokenRow{}, apitokens.ErrNotFound
	}
	return sqlc.GetAPITokenRow{ID: t.ID, UserID: t.UserID, Name: t.Name, Username: "owner"}, nil
}

func (f *fakeTokens) List(_ context.Context, user uuid.UUID, _ bool) ([]sqlc.ListAPITokensRow, error) {
	f.listFor = append(f.listFor, user)
	return []sqlc.ListAPITokensRow{{ID: uuid.New(), Role: "readonly", Username: "x"}}, nil
}

func (f *fakeTokens) Revoke(_ context.Context, id uuid.UUID, by string) (sqlc.ApiToken, error) {
	t, ok := f.tokens[id]
	if !ok || t.RevokedAt != nil {
		return sqlc.ApiToken{}, apitokens.ErrNotFound
	}
	t.RevokedAt, t.RevokedBy = &now, by
	return *t, nil
}

type fakeAudit struct{ entries []audit.Entry }

func (a *fakeAudit) Write(_ context.Context, e audit.Entry) error {
	a.entries = append(a.entries, e)
	return nil
}

func TestPolicyCoversService(t *testing.T) {
	sd := apiv1.File_zenitdeck_api_v1_tokens_proto.Services().ByName("APITokenService")
	p := Policy()
	for i := range sd.Methods().Len() {
		proc := "/" + string(sd.FullName()) + "/" + string(sd.Methods().Get(i).Name())
		if _, ok := p[proc]; !ok {
			t.Errorf("no policy for %s", proc)
		}
	}
	if len(p) != sd.Methods().Len() {
		t.Errorf("policy has extra entries")
	}
	_ = apiv1connect.APITokenServiceListTokensProcedure
}

func TestHandler(t *testing.T) {
	self := uuid.New()
	other := uuid.New()
	type ctxOpt struct {
		role     auth.Role
		freshMFA bool
		viaToken bool
	}
	tests := []struct {
		name       string
		as         ctxOpt
		call       func(h *Handler, ctx context.Context, f *fakeTokens) error
		want       connect.Code
		wantAudit  string // "" = no audit entry
		wantResult string
	}{
		{name: "list own", as: ctxOpt{role: auth.RoleReadonly}, call: func(h *Handler, ctx context.Context, f *fakeTokens) error {
			_, err := h.ListTokens(ctx, connect.NewRequest(&apiv1.ListAPITokensRequest{}))
			if err == nil && f.listFor[0] != self {
				t.Error("listed foreign tokens")
			}
			return err
		}},
		{name: "list all as operator", as: ctxOpt{role: auth.RoleOperator}, want: connect.CodePermissionDenied, call: func(h *Handler, ctx context.Context, f *fakeTokens) error {
			_, err := h.ListTokens(ctx, connect.NewRequest(&apiv1.ListAPITokensRequest{AllUsers: true}))
			return err
		}},
		{name: "list all as admin", as: ctxOpt{role: auth.RoleAdmin}, call: func(h *Handler, ctx context.Context, f *fakeTokens) error {
			_, err := h.ListTokens(ctx, connect.NewRequest(&apiv1.ListAPITokensRequest{AllUsers: true}))
			if err == nil && f.listFor[0] != uuid.Nil {
				t.Error("all_users not applied")
			}
			return err
		}},
		{name: "create", as: ctxOpt{role: auth.RoleOperator}, wantAudit: ActionCreate, wantResult: audit.ResultOK, call: func(h *Handler, ctx context.Context, f *fakeTokens) error {
			res, err := h.CreateToken(ctx, connect.NewRequest(&apiv1.CreateAPITokenRequest{Name: "ci", Role: apiv1.Role_ROLE_READONLY}))
			if err == nil && (res.Msg.Secret != "zdp_secret" || f.created[0].Owner.UserID != self || f.created[0].Role != auth.RoleReadonly) {
				t.Errorf("create: %+v %+v", res.Msg, f.created)
			}
			return err
		}},
		{name: "create via token", as: ctxOpt{role: auth.RoleOperator, viaToken: true}, wantAudit: ActionCreate, wantResult: audit.ResultOK, call: func(h *Handler, ctx context.Context, f *fakeTokens) error {
			_, err := h.CreateToken(ctx, connect.NewRequest(&apiv1.CreateAPITokenRequest{Name: "ci"}))
			return err
		}},
		{name: "create role above own", as: ctxOpt{role: auth.RoleOperator}, want: connect.CodeInvalidArgument, wantAudit: ActionCreate, wantResult: audit.ResultError, call: func(h *Handler, ctx context.Context, f *fakeTokens) error {
			_, err := h.CreateToken(ctx, connect.NewRequest(&apiv1.CreateAPITokenRequest{Name: "ci", Role: apiv1.Role_ROLE_ADMIN}))
			return err
		}},
		{name: "create unknown role", as: ctxOpt{role: auth.RoleAdmin}, want: connect.CodeInvalidArgument, wantAudit: ActionCreate, wantResult: audit.ResultError, call: func(h *Handler, ctx context.Context, f *fakeTokens) error {
			_, err := h.CreateToken(ctx, connect.NewRequest(&apiv1.CreateAPITokenRequest{Name: "ci", Role: 42}))
			return err
		}},
		{name: "dangerous without fresh MFA", as: ctxOpt{role: auth.RoleAdmin}, want: connect.CodePermissionDenied, wantAudit: ActionCreate, wantResult: audit.ResultDenied, call: func(h *Handler, ctx context.Context, f *fakeTokens) error {
			_, err := h.CreateToken(ctx, connect.NewRequest(&apiv1.CreateAPITokenRequest{Name: "ci", Dangerous: true}))
			return err
		}},
		{name: "dangerous via token", as: ctxOpt{role: auth.RoleAdmin, freshMFA: true, viaToken: true}, want: connect.CodePermissionDenied, wantAudit: ActionCreate, wantResult: audit.ResultDenied, call: func(h *Handler, ctx context.Context, f *fakeTokens) error {
			_, err := h.CreateToken(ctx, connect.NewRequest(&apiv1.CreateAPITokenRequest{Name: "ci", Dangerous: true}))
			return err
		}},
		{name: "dangerous with fresh MFA", as: ctxOpt{role: auth.RoleAdmin, freshMFA: true}, wantAudit: ActionCreate, wantResult: audit.ResultOK, call: func(h *Handler, ctx context.Context, f *fakeTokens) error {
			res, err := h.CreateToken(ctx, connect.NewRequest(&apiv1.CreateAPITokenRequest{Name: "ci", Dangerous: true}))
			if err == nil && !res.Msg.Token.Dangerous {
				t.Error("not dangerous")
			}
			return err
		}},
		{name: "admin without fresh MFA", as: ctxOpt{role: auth.RoleAdmin}, want: connect.CodePermissionDenied, wantAudit: ActionCreate, wantResult: audit.ResultDenied, call: func(h *Handler, ctx context.Context, f *fakeTokens) error {
			_, err := h.CreateToken(ctx, connect.NewRequest(&apiv1.CreateAPITokenRequest{Name: "ci", Role: apiv1.Role_ROLE_ADMIN}))
			return err
		}},
		{name: "implicit admin without fresh MFA", as: ctxOpt{role: auth.RoleAdmin}, want: connect.CodePermissionDenied, wantAudit: ActionCreate, wantResult: audit.ResultDenied, call: func(h *Handler, ctx context.Context, f *fakeTokens) error {
			_, err := h.CreateToken(ctx, connect.NewRequest(&apiv1.CreateAPITokenRequest{Name: "ci"}))
			return err
		}},
		{name: "admin via token", as: ctxOpt{role: auth.RoleAdmin, freshMFA: true, viaToken: true}, want: connect.CodePermissionDenied, wantAudit: ActionCreate, wantResult: audit.ResultDenied, call: func(h *Handler, ctx context.Context, f *fakeTokens) error {
			_, err := h.CreateToken(ctx, connect.NewRequest(&apiv1.CreateAPITokenRequest{Name: "ci", Role: apiv1.Role_ROLE_ADMIN}))
			return err
		}},
		{name: "implicit admin via token", as: ctxOpt{role: auth.RoleAdmin, freshMFA: true, viaToken: true}, want: connect.CodePermissionDenied, wantAudit: ActionCreate, wantResult: audit.ResultDenied, call: func(h *Handler, ctx context.Context, f *fakeTokens) error {
			_, err := h.CreateToken(ctx, connect.NewRequest(&apiv1.CreateAPITokenRequest{Name: "ci"}))
			return err
		}},
		{name: "admin with fresh MFA", as: ctxOpt{role: auth.RoleAdmin, freshMFA: true}, wantAudit: ActionCreate, wantResult: audit.ResultOK, call: func(h *Handler, ctx context.Context, f *fakeTokens) error {
			res, err := h.CreateToken(ctx, connect.NewRequest(&apiv1.CreateAPITokenRequest{Name: "ci", Role: apiv1.Role_ROLE_ADMIN}))
			if err == nil && res.Msg.Token.Role != apiv1.Role_ROLE_ADMIN {
				t.Errorf("role = %v, want admin", res.Msg.Token.Role)
			}
			return err
		}},
		{name: "implicit admin with fresh MFA", as: ctxOpt{role: auth.RoleAdmin, freshMFA: true}, wantAudit: ActionCreate, wantResult: audit.ResultOK, call: func(h *Handler, ctx context.Context, f *fakeTokens) error {
			_, err := h.CreateToken(ctx, connect.NewRequest(&apiv1.CreateAPITokenRequest{Name: "ci"}))
			return err
		}},
		{name: "lower privilege via admin token", as: ctxOpt{role: auth.RoleAdmin, viaToken: true}, wantAudit: ActionCreate, wantResult: audit.ResultOK, call: func(h *Handler, ctx context.Context, f *fakeTokens) error {
			_, err := h.CreateToken(ctx, connect.NewRequest(&apiv1.CreateAPITokenRequest{Name: "ci", Role: apiv1.Role_ROLE_OPERATOR}))
			return err
		}},
		{name: "revoke own", as: ctxOpt{role: auth.RoleReadonly}, wantAudit: ActionRevoke, wantResult: audit.ResultOK, call: func(h *Handler, ctx context.Context, f *fakeTokens) error {
			_, err := h.RevokeToken(ctx, connect.NewRequest(&apiv1.RevokeAPITokenRequest{Id: seed(f, self).String()}))
			return err
		}},
		{name: "revoke twice", as: ctxOpt{role: auth.RoleReadonly}, want: connect.CodeFailedPrecondition, wantAudit: ActionRevoke, wantResult: audit.ResultError, call: func(h *Handler, ctx context.Context, f *fakeTokens) error {
			id := seed(f, self).String()
			f.tokens[uuid.MustParse(id)].RevokedAt = &now
			_, err := h.RevokeToken(ctx, connect.NewRequest(&apiv1.RevokeAPITokenRequest{Id: id}))
			return err
		}},
		{name: "revoke foreign as operator", as: ctxOpt{role: auth.RoleOperator}, want: connect.CodeNotFound, wantAudit: ActionRevoke, wantResult: audit.ResultDenied, call: func(h *Handler, ctx context.Context, f *fakeTokens) error {
			_, err := h.RevokeToken(ctx, connect.NewRequest(&apiv1.RevokeAPITokenRequest{Id: seed(f, other).String()}))
			return err
		}},
		{name: "revoke foreign as admin", as: ctxOpt{role: auth.RoleAdmin}, wantAudit: ActionRevoke, wantResult: audit.ResultOK, call: func(h *Handler, ctx context.Context, f *fakeTokens) error {
			res, err := h.RevokeToken(ctx, connect.NewRequest(&apiv1.RevokeAPITokenRequest{Id: seed(f, other).String()}))
			if err == nil && res.Msg.Token.RevokedBy != "me" {
				t.Errorf("revoked_by = %q", res.Msg.Token.RevokedBy)
			}
			return err
		}},
		{name: "revoke bad id", as: ctxOpt{role: auth.RoleAdmin}, want: connect.CodeInvalidArgument, wantAudit: ActionRevoke, wantResult: audit.ResultError, call: func(h *Handler, ctx context.Context, f *fakeTokens) error {
			_, err := h.RevokeToken(ctx, connect.NewRequest(&apiv1.RevokeAPITokenRequest{Id: "x"}))
			return err
		}},
		{name: "revoke unknown", as: ctxOpt{role: auth.RoleAdmin}, want: connect.CodeNotFound, wantAudit: ActionRevoke, wantResult: audit.ResultDenied, call: func(h *Handler, ctx context.Context, f *fakeTokens) error {
			_, err := h.RevokeToken(ctx, connect.NewRequest(&apiv1.RevokeAPITokenRequest{Id: uuid.NewString()}))
			return err
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeTokens{tokens: map[uuid.UUID]*sqlc.ApiToken{}}
			a := &fakeAudit{}
			h, err := New(Deps{Tokens: f, Audit: a, FreshMFAWindow: 10 * time.Minute, Now: func() time.Time { return now }})
			if err != nil {
				t.Fatal(err)
			}
			p := auth.Principal{UserID: self, Username: "me", Role: tt.as.role, MFA: true}
			if tt.as.freshMFA {
				p.MFAAt = now.Add(-time.Minute)
			}
			ctx := auth.WithPrincipal(context.Background(), p)
			if tt.as.viaToken {
				ctx = auth.WithAPIToken(ctx, auth.APITokenInfo{ID: uuid.New()})
			}
			err = tt.call(h, ctx, f)
			if tt.want == 0 && err != nil || tt.want != 0 && connect.CodeOf(err) != tt.want {
				t.Fatalf("err = %v, want %v", err, tt.want)
			}
			if tt.wantAudit == "" {
				if len(a.entries) != 0 {
					t.Fatalf("unexpected audit %+v", a.entries)
				}
				return
			}
			if len(a.entries) != 1 || a.entries[0].Action != tt.wantAudit || a.entries[0].Result != tt.wantResult {
				t.Fatalf("audit = %+v", a.entries)
			}
			if tt.as.viaToken && a.entries[0].Details["via_api_token"] == nil {
				t.Fatal("token use not audited")
			}
			for k, v := range a.entries[0].Details {
				if s, ok := v.(string); ok && s == "zdp_secret" {
					t.Fatalf("secret in audit detail %s", k)
				}
			}
		})
	}
}

func seed(f *fakeTokens, owner uuid.UUID) uuid.UUID {
	id := uuid.New()
	f.tokens[id] = &sqlc.ApiToken{ID: id, UserID: owner, Name: "t", Role: "readonly"}
	return id
}
