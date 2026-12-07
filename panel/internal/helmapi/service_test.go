package helmapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/helm"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/tunnel"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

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
	tests := []struct {
		name string
		err  error
		want connect.Code
	}{
		{"invalid", fmt.Errorf("wrap: %w", helm.ErrInvalid), connect.CodeInvalidArgument},
		{"plan changed", helm.ErrPlanChanged, connect.CodeFailedPrecondition},
		{"oci disabled", helm.ErrOCIDisabled, connect.CodeFailedPrecondition},
		{"no index", helm.ErrNoIndex, connect.CodeFailedPrecondition},
		{"too large", fmt.Errorf("x: %w", helm.ErrTooLarge), connect.CodeResourceExhausted},
		{"name taken", helm.ErrNameTaken, connect.CodeAlreadyExists},
		{"duplicate job", &jobs.DuplicateError{ExistingID: uuid.New()}, connect.CodeAlreadyExists},
		{"not connected", fmt.Errorf("get: %w", tunnel.ErrNotConnected), connect.CodeUnavailable},
		{"forbidden", fmt.Errorf("list: %w", forbidden), connect.CodePermissionDenied},
		{"not found", helm.ErrNotFound, connect.CodeNotFound},
		{"release not found", errors.New("release: not found"), connect.CodeNotFound},
		{"name in use", errors.New("cannot re-use a name that is still in use"), connect.CodeFailedPrecondition},
		{"template", errors.New("template: demo/templates/x.yaml:3: function \"foo\" not defined"), connect.CodeFailedPrecondition},
		{"deadline", context.DeadlineExceeded, connect.CodeDeadlineExceeded},
		{"other", errors.New("boom"), connect.CodeInternal},
		{"connect passthrough", connect.NewError(connect.CodeAborted, errors.New("x")), connect.CodeAborted},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := code(s.toConnect("op", tt.err)); got != tt.want {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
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
