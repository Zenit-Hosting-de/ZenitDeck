package rpclog

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"connectrpc.com/connect"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/telemetry"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

func TestProcedures(t *testing.T) {
	got := Procedures(apiv1.File_zenitdeck_api_v1_auth_proto.Services().Get(0))
	for _, want := range []string{apiv1connect.AuthServiceMeProcedure, apiv1connect.AuthServiceLoginProcedure} {
		if !slices.Contains(got, want) {
			t.Errorf("Procedures() = %v, missing %s", got, want)
		}
	}
	if len(Procedures()) != 0 {
		t.Error("no services must give no procedures")
	}
}

func TestMetricsInterceptor(t *testing.T) {
	tests := []struct {
		name       string
		known      []string
		err        error
		wantLabel  string
		wantCode   string
		otherLabel string
	}{
		{"ok", []string{apiv1connect.AuthServiceMeProcedure}, nil, apiv1connect.AuthServiceMeProcedure, "ok", ""},
		{"error code", []string{apiv1connect.AuthServiceMeProcedure},
			connect.NewError(connect.CodePermissionDenied, errors.New("no")), apiv1connect.AuthServiceMeProcedure, "permission_denied", ""},
		{"unknown procedure is other", nil, nil, telemetry.ProcedureOther, "ok", apiv1connect.AuthServiceMeProcedure},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tm := telemetry.New()
			path, h := apiv1connect.NewAuthServiceHandler(&fakeAuth{err: tt.err},
				connect.WithInterceptors(Metrics(tm, tt.known)))
			mux := http.NewServeMux()
			mux.Handle(path, h)
			srv := httptest.NewServer(mux)
			t.Cleanup(srv.Close)
			client := apiv1connect.NewAuthServiceClient(srv.Client(), srv.URL)
			_, _ = client.Me(context.Background(), connect.NewRequest(&apiv1.MeRequest{}))

			if got := testutil.ToFloat64(tm.RPCRequests.WithLabelValues(tt.wantLabel, tt.wantCode)); got != 1 {
				t.Errorf("rpc_requests_total{procedure=%q,code=%q} = %v, want 1", tt.wantLabel, tt.wantCode, got)
			}
			if n := testutil.CollectAndCount(tm.RPCDuration); n != 1 {
				t.Errorf("rpc_duration_seconds has %d series, want 1", n)
			}
			if tt.otherLabel != "" && testutil.CollectAndCount(tm.RPCRequests) != 1 {
				t.Errorf("unknown procedure %s got its own series", tt.otherLabel)
			}
		})
	}
}
