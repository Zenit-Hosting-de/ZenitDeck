package helmapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"helm.sh/helm/v3/pkg/release"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/helm"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/tunnel"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

type fakeAuditor struct {
	entries []audit.Entry
	err     error
}

func (a *fakeAuditor) Write(_ context.Context, e audit.Entry) error {
	a.entries = append(a.entries, e)
	return a.err
}

func (a *fakeAuditor) WriteTx(ctx context.Context, _ pgx.Tx, e audit.Entry) error {
	return a.Write(ctx, e)
}

func TestPolicyCoversService(t *testing.T) {
	sd := apiv1.File_zenitdeck_api_v1_helm_proto.Services().ByName("HelmService")
	p := Policy()
	if sd.Methods().Len() != len(p) {
		t.Fatalf("policy has %d entries, service %d methods", len(p), sd.Methods().Len())
	}
	want := map[string]auth.Role{
		"ListRepositories": auth.RoleReadonly, "SearchCharts": auth.RoleReadonly, "GetChart": auth.RoleReadonly,
		"ListReleases": auth.RoleReadonly, "GetRelease": auth.RoleReadonly,
		"AddRepository": auth.RoleAdmin, "UpdateRepository": auth.RoleAdmin, "DeleteRepository": auth.RoleAdmin, "RefreshRepository": auth.RoleAdmin,
		"PlanInstall": auth.RoleOperator, "PlanUpgrade": auth.RoleOperator, "InstallRelease": auth.RoleOperator,
		"UpgradeRelease": auth.RoleOperator, "RollbackRelease": auth.RoleOperator, "UninstallRelease": auth.RoleOperator,
	}
	for i := range sd.Methods().Len() {
		m := sd.Methods().Get(i)
		proc := fmt.Sprintf("/%s/%s", sd.FullName(), m.Name())
		a, ok := p[proc]
		if !ok {
			t.Errorf("%s has no policy entry", proc)
			continue
		}
		if a.Public || a.AllowPending {
			t.Errorf("%s must require a full session", proc)
		}
		if w, ok := want[string(m.Name())]; !ok || a.MinRole != w {
			t.Errorf("%s: role %v, want %v", proc, a.MinRole, w)
		}
	}
}

func TestToConnect(t *testing.T) {
	s := &Service{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, "", errors.New("no"))
	dialErr := fmt.Errorf("download https://internal.corp:8443/index.yaml: %w", &net.OpError{
		Op: "dial", Net: "tcp", Addr: &net.TCPAddr{IP: net.ParseIP("10.0.0.5"), Port: 8443}, Err: errors.New("connection refused"),
	})
	dnsErr := fmt.Errorf("list tags of demo: %w", &net.DNSError{Name: "secret.internal", Err: "no such host"})
	tests := []struct {
		name      string
		err       error
		want      connect.Code
		forbidden []string
	}{
		{"invalid", fmt.Errorf("wrap: %w", helm.ErrInvalid), connect.CodeInvalidArgument, nil},
		{"plan changed", helm.ErrPlanChanged, connect.CodeFailedPrecondition, nil},
		{"oci disabled", helm.ErrOCIDisabled, connect.CodeFailedPrecondition, nil},
		{"no index", helm.ErrNoIndex, connect.CodeFailedPrecondition, nil},
		{"too large", fmt.Errorf("x: %w", helm.ErrTooLarge), connect.CodeResourceExhausted, nil},
		{"name taken", helm.ErrNameTaken, connect.CodeAlreadyExists, nil},
		{"duplicate job", &jobs.DuplicateError{ExistingID: uuid.New()}, connect.CodeAlreadyExists, nil},
		{"not connected", fmt.Errorf("get: %w", tunnel.ErrNotConnected), connect.CodeUnavailable, nil},
		{"forbidden", fmt.Errorf("list: %w", forbidden), connect.CodePermissionDenied, nil},
		{"not found", helm.ErrNotFound, connect.CodeNotFound, nil},
		{"release not found", errors.New("release: not found"), connect.CodeNotFound, nil},
		{"name in use", errors.New("cannot re-use a name that is still in use"), connect.CodeFailedPrecondition, nil},
		{"template", errors.New("template: demo/templates/x.yaml:3: function \"foo\" not defined"), connect.CodeFailedPrecondition, nil},
		{"deadline", context.DeadlineExceeded, connect.CodeDeadlineExceeded, nil},
		{"dial error sanitized", dialErr, connect.CodeUnavailable, []string{"10.0.0.5", "internal.corp", "8443", "connection refused"}},
		{"dns error sanitized", dnsErr, connect.CodeUnavailable, []string{"secret.internal", "no such host"}},
		{"download error sanitized", errors.New("download https://internal.corp/chart.tgz: HTTP 500"), connect.CodeUnavailable, []string{"internal.corp", "HTTP 500"}},
		{"other sanitized", errors.New("secret-db-host:5432 boom"), connect.CodeInternal, []string{"secret-db-host", "5432", "boom"}},
		{"connect passthrough", connect.NewError(connect.CodeAborted, errors.New("x")), connect.CodeAborted, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := s.toConnect("op", tt.err)
			if got := code(err); got != tt.want {
				t.Fatalf("got %v, want %v (%v)", got, tt.want, err)
			}
			for _, f := range tt.forbidden {
				if strings.Contains(err.Error(), f) {
					t.Errorf("error leaked %q: %v", f, err)
				}
			}
		})
	}
}

func TestGetReleaseIncludeValuesAuth(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	baseCtx := context.Background()
	tests := []struct {
		name    string
		ctx     context.Context
		wantErr string
	}{
		{
			name:    "readonly denied",
			ctx:     auth.WithPrincipal(baseCtx, auth.Principal{UserID: uuid.New(), Username: "r", Role: auth.RoleReadonly, MFA: true, MFAAt: now}),
			wantErr: "admin role",
		},
		{
			name:    "operator denied",
			ctx:     auth.WithPrincipal(baseCtx, auth.Principal{UserID: uuid.New(), Username: "o", Role: auth.RoleOperator, MFA: true, MFAAt: now}),
			wantErr: "admin role",
		},
		{
			name:    "admin without MFA denied",
			ctx:     auth.WithPrincipal(baseCtx, auth.Principal{UserID: uuid.New(), Username: "a", Role: auth.RoleAdmin}),
			wantErr: auth.FreshMFAMessage,
		},
		{
			name:    "admin with stale MFA denied",
			ctx:     auth.WithPrincipal(baseCtx, auth.Principal{UserID: uuid.New(), Username: "a", Role: auth.RoleAdmin, MFA: true, MFAAt: now.Add(-11 * time.Minute)}),
			wantErr: auth.FreshMFAMessage,
		},
		{
			name: "non-dangerous admin API token denied even with fresh MFAAt",
			ctx: auth.WithAPIToken(
				auth.WithPrincipal(baseCtx, auth.Principal{UserID: uuid.New(), Username: "ci", Role: auth.RoleAdmin, MFA: true, MFAAt: now}),
				auth.APITokenInfo{ID: uuid.New(), Dangerous: false},
			),
			wantErr: auth.FreshMFAMessage,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			aud := &fakeAuditor{}
			s := &Service{
				d:              Deps{Audit: aud},
				freshMFAWindow: 10 * time.Minute,
				now:            func() time.Time { return now },
				log:            slog.New(slog.NewTextHandler(io.Discard, nil)),
			}
			_, err := s.GetRelease(tt.ctx, connect.NewRequest(&apiv1.GetHelmReleaseRequest{
				ClusterId:     uuid.New().String(),
				Namespace:     "apps",
				Name:          "web",
				IncludeValues: true,
			}))
			if code(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want PermissionDenied containing %q", err, tt.wantErr)
			}
			if len(aud.entries) != 1 || aud.entries[0].Action != ActionValuesRead || aud.entries[0].Result != audit.ResultDenied {
				t.Fatalf("unexpected audit entries: %+v", aud.entries)
			}
		})
	}
}

func TestAttachReleaseValuesFailClosedAudit(t *testing.T) {
	rel := &release.Release{Version: 3, Config: map[string]any{"password": "topsecret-value"}}
	cfg := helm.DefaultConfig()
	entry := audit.Entry{Action: ActionValuesRead, Details: map[string]any{}, Result: audit.ResultOK}

	t.Run("audit failure returns CodeInternal and omits values", func(t *testing.T) {
		aud := &fakeAuditor{err: errors.New("audit db down")}
		s := &Service{d: Deps{Audit: aud}, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
		out := &apiv1.GetHelmReleaseResponse{}
		err := s.attachReleaseValues(context.Background(), entry, rel, cfg, out)
		if code(err) != connect.CodeInternal {
			t.Fatalf("err = %v, want CodeInternal", err)
		}
		if out.ValuesYaml != "" {
			t.Fatalf("values returned despite audit failure: %q", out.ValuesYaml)
		}
	})

	t.Run("audit success returns values", func(t *testing.T) {
		aud := &fakeAuditor{}
		s := &Service{d: Deps{Audit: aud}, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
		out := &apiv1.GetHelmReleaseResponse{}
		if err := s.attachReleaseValues(context.Background(), entry, rel, cfg, out); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.ValuesYaml, "topsecret-value") {
			t.Fatalf("expected values yaml, got %q", out.ValuesYaml)
		}
		if len(aud.entries) != 1 || aud.entries[0].Result != audit.ResultOK {
			t.Fatalf("unexpected audit entries: %+v", aud.entries)
		}
	})
}

func TestHTTPSURL(t *testing.T) {
	tests := map[string]string{
		"https://example.com/x": "https://example.com/x",
		"http://example.com":    "",
		"javascript:alert(1)":   "",
		"HTTPS://EXAMPLE.COM":   "HTTPS://EXAMPLE.COM",
	}
	for in, want := range tests {
		if got := httpsURL(in); got != want {
			t.Errorf("httpsURL(%q) = %q, want %q", in, got, want)
		}
	}
}
