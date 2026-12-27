package api

import (
	"context"
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gateway"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

// apiProcedures returns every procedure of every service the panel serves
// (Services), so new methods of a served service are covered automatically.
// Services that are generated but not mounted yet stay out of the check;
// their procedures are denied by default.
func apiProcedures(t *testing.T) []string {
	t.Helper()
	var procs []string
	for _, svc := range Services() {
		if svc == nil {
			t.Fatal("Services() contains an unknown service name")
		}
		methods := svc.Methods()
		for j := 0; j < methods.Len(); j++ {
			procs = append(procs, "/"+string(svc.FullName())+"/"+string(methods.Get(j).Name()))
		}
	}
	if len(procs) == 0 {
		t.Fatal("no API procedures found")
	}
	return procs
}

func TestPolicyCoversEveryProcedure(t *testing.T) {
	policy := Policy()
	procs := apiProcedures(t)
	known := map[string]bool{}
	for _, p := range procs {
		known[p] = true
		t.Run(p, func(t *testing.T) {
			access, ok := policy[p]
			if !ok {
				t.Fatalf("procedure %s has no access policy entry (it would be denied by default)", p)
			}
			if !access.Public && access.MinRole == auth.RoleNone {
				t.Fatalf("procedure %s has neither Public nor a MinRole", p)
			}
		})
	}
	for p := range policy {
		if !known[p] {
			t.Errorf("policy entry %s does not match any procedure", p)
		}
	}
}

func TestPolicyRoles(t *testing.T) {
	policy := Policy()
	readonly := &auth.Principal{UserID: uuid.New(), Role: auth.RoleReadonly, MFA: true}
	operator := &auth.Principal{UserID: uuid.New(), Role: auth.RoleOperator, MFA: true}
	admin := &auth.Principal{UserID: uuid.New(), Role: auth.RoleAdmin, MFA: true}
	pending := &auth.Principal{UserID: uuid.New(), Role: auth.RoleAdmin}

	tests := []struct {
		procedure string
		principal *auth.Principal
		want      connect.Code // 0 = allowed
	}{
		{"/zenitdeck.api.v1.AuthService/Login", nil, 0},
		{"/zenitdeck.api.v1.AuthService/VerifyTotp", nil, connect.CodeUnauthenticated},
		{"/zenitdeck.api.v1.AuthService/VerifyTotp", pending, 0},
		{"/zenitdeck.api.v1.AuthService/Logout", pending, 0},
		{"/zenitdeck.api.v1.AuthService/Me", pending, connect.CodeUnauthenticated},
		{"/zenitdeck.api.v1.AuthService/Me", readonly, 0},
		{"/zenitdeck.api.v1.ServerService/ListServers", nil, connect.CodeUnauthenticated},
		{"/zenitdeck.api.v1.ServerService/ListServers", pending, connect.CodeUnauthenticated},
		{"/zenitdeck.api.v1.ServerService/ListServers", readonly, 0},
		{"/zenitdeck.api.v1.ServerService/GetServer", readonly, 0},
		{"/zenitdeck.api.v1.ServerService/CreateEnrollToken", readonly, connect.CodePermissionDenied},
		{"/zenitdeck.api.v1.ServerService/CreateEnrollToken", operator, 0},
		{"/zenitdeck.api.v1.ServerService/ListEnrollTokens", readonly, connect.CodePermissionDenied},
		{"/zenitdeck.api.v1.ServerService/ListEnrollTokens", operator, 0},
		{"/zenitdeck.api.v1.ServerService/RevokeEnrollToken", nil, connect.CodeUnauthenticated},
		{"/zenitdeck.api.v1.ServerService/RevokeEnrollToken", readonly, connect.CodePermissionDenied},
		{"/zenitdeck.api.v1.ServerService/RevokeEnrollToken", operator, connect.CodePermissionDenied},
		{"/zenitdeck.api.v1.ServerService/RevokeEnrollToken", pending, connect.CodeUnauthenticated},
		{"/zenitdeck.api.v1.ServerService/RevokeEnrollToken", admin, 0},
		{"/zenitdeck.api.v1.ServerService/UpdateServerLabels", readonly, connect.CodePermissionDenied},
		{"/zenitdeck.api.v1.ServerService/UpdateServerLabels", operator, 0},
		{"/zenitdeck.api.v1.ServerService/PingServer", readonly, connect.CodePermissionDenied},
		{"/zenitdeck.api.v1.ServerService/PingServer", operator, 0},
		{"/zenitdeck.api.v1.ServerService/DeleteServer", operator, connect.CodePermissionDenied},
		{"/zenitdeck.api.v1.ServerService/DeleteServer", admin, 0},
		{"/zenitdeck.api.v1.ServerService/RevokeAgentCertificates", nil, connect.CodeUnauthenticated},
		{"/zenitdeck.api.v1.ServerService/RevokeAgentCertificates", readonly, connect.CodePermissionDenied},
		{"/zenitdeck.api.v1.ServerService/RevokeAgentCertificates", operator, connect.CodePermissionDenied},
		{"/zenitdeck.api.v1.ServerService/RevokeAgentCertificates", pending, connect.CodeUnauthenticated},
		{"/zenitdeck.api.v1.ServerService/RevokeAgentCertificates", admin, 0},
		{"/zenitdeck.api.v1.ServerService/ListServerEvents", nil, connect.CodeUnauthenticated},
		{"/zenitdeck.api.v1.ServerService/ListServerEvents", pending, connect.CodeUnauthenticated},
		{"/zenitdeck.api.v1.ServerService/ListServerEvents", readonly, 0},
		{"/zenitdeck.api.v1.ServerService/ListServerEvents", admin, 0},
		{"/zenitdeck.api.v1.ServerService/DoesNotExist", admin, connect.CodePermissionDenied},
		{"/zenitdeck.api.v1.ServiceUnitService/ListUnits", readonly, 0},
		{"/zenitdeck.api.v1.ServiceUnitService/FollowJournal", readonly, 0},
		{"/zenitdeck.api.v1.ServiceUnitService/ControlUnit", readonly, connect.CodePermissionDenied},
		{"/zenitdeck.api.v1.ServiceUnitService/ControlUnit", operator, 0},
		{"/zenitdeck.api.v1.UpdateService/ListUpdates", readonly, 0},
		{"/zenitdeck.api.v1.UpdateService/InstallUpdates", readonly, connect.CodePermissionDenied},
		{"/zenitdeck.api.v1.UpdateService/InstallUpdates", operator, 0},
		{"/zenitdeck.api.v1.UpdateService/RebootServer", operator, connect.CodePermissionDenied},
		{"/zenitdeck.api.v1.UpdateService/RebootServer", admin, 0},
		{"/zenitdeck.api.v1.UpdateService/WatchJob", readonly, 0},
		{"/zenitdeck.api.v1.LogicalClusterService/ListClusters", readonly, 0},
		{"/zenitdeck.api.v1.LogicalClusterService/CreateCluster", readonly, connect.CodePermissionDenied},
		{"/zenitdeck.api.v1.LogicalClusterService/DeleteCluster", operator, connect.CodePermissionDenied},
		{"/zenitdeck.api.v1.LogicalClusterService/DeleteCluster", admin, 0},
		{"/zenitdeck.api.v1.RolloutService/WatchRollout", readonly, 0},
		{"/zenitdeck.api.v1.RolloutService/StartRollout", operator, 0},
		{"/zenitdeck.api.v1.MaintenanceService/SetMaintenance", readonly, connect.CodePermissionDenied},
		{"/zenitdeck.api.v1.AlertService/WatchAlerts", readonly, 0},
		{"/zenitdeck.api.v1.AlertService/AcknowledgeAlert", readonly, connect.CodePermissionDenied},
		{"/zenitdeck.api.v1.AlertService/AcknowledgeAlert", operator, 0},
		{"/zenitdeck.api.v1.AlertService/CreateRule", operator, connect.CodePermissionDenied},
		{"/zenitdeck.api.v1.AlertService/CreateRule", admin, 0},
		{"/zenitdeck.api.v1.TerminalService/CreateTerminalTicket", readonly, connect.CodePermissionDenied},
		{"/zenitdeck.api.v1.TerminalService/CreateTerminalTicket", operator, 0},
		{"/zenitdeck.api.v1.TerminalService/GetRecording", operator, connect.CodePermissionDenied},
		{"/zenitdeck.api.v1.TerminalService/GetRecording", admin, 0},
		{"/zenitdeck.api.v1.UpdateService/CancelJob", readonly, connect.CodePermissionDenied},
		{"/zenitdeck.api.v1.UpdateService/CancelJob", operator, 0},
		{"/zenitdeck.api.v1.AccountService/SetAuthorizedKeys", operator, connect.CodePermissionDenied},
		{"/zenitdeck.api.v1.AccountService/SetAuthorizedKeys", admin, 0},
		{"/zenitdeck.api.v1.SSHKeyLibraryService/CreateKey", operator, connect.CodePermissionDenied},
		{"/zenitdeck.api.v1.SSHKeyLibraryService/CreateKey", admin, 0},
		{"/zenitdeck.api.v1.SSHKeyLibraryService/UpdateKey", operator, connect.CodePermissionDenied},
		{"/zenitdeck.api.v1.SSHKeyLibraryService/DeleteKey", operator, connect.CodePermissionDenied},
		{"/zenitdeck.api.v1.SSHKeyLibraryService/AssignKey", operator, connect.CodePermissionDenied},
		{"/zenitdeck.api.v1.SSHKeyLibraryService/UnassignKey", operator, connect.CodePermissionDenied},
		{"/zenitdeck.api.v1.SSHKeyLibraryService/Sync", operator, connect.CodePermissionDenied},
	}
	for _, tt := range tests {
		name := tt.procedure + "/anonymous"
		if tt.principal != nil {
			name = tt.procedure + "/" + tt.principal.Role.String()
			if !tt.principal.MFA {
				name += "-pending"
			}
		}
		t.Run(name, func(t *testing.T) {
			access, known := policy[tt.procedure]
			err := auth.Decide(access, known, tt.principal)
			if tt.want == 0 {
				if err != nil {
					t.Fatalf("expected access, got %v", err)
				}
				return
			}
			if connect.CodeOf(err) != tt.want {
				t.Fatalf("code = %v, want %v (err %v)", connect.CodeOf(err), tt.want, err)
			}
		})
	}
}

func TestServerStatus(t *testing.T) {
	tests := []struct {
		db        string
		connected bool
		want      apiv1.ServerStatus
	}{
		{"online", true, apiv1.ServerStatus_SERVER_STATUS_ONLINE},
		{"offline", true, apiv1.ServerStatus_SERVER_STATUS_ONLINE},
		{"online", false, apiv1.ServerStatus_SERVER_STATUS_OFFLINE},
		{"offline", false, apiv1.ServerStatus_SERVER_STATUS_OFFLINE},
		{"bogus", false, apiv1.ServerStatus_SERVER_STATUS_UNSPECIFIED},
	}
	for _, tt := range tests {
		if got := serverStatus(tt.db, tt.connected); got != tt.want {
			t.Errorf("serverStatus(%q, %v) = %v, want %v", tt.db, tt.connected, got, tt.want)
		}
	}
}

func TestMatchLabels(t *testing.T) {
	have := map[string]string{"env": "prod", "role": "game"}
	tests := []struct {
		name     string
		have     map[string]string
		selector map[string]string
		want     bool
	}{
		{"empty selector", have, nil, true},
		{"single match", have, map[string]string{"env": "prod"}, true},
		{"all match", have, map[string]string{"env": "prod", "role": "game"}, true},
		{"value mismatch", have, map[string]string{"env": "dev"}, false},
		{"missing key", have, map[string]string{"zone": "a"}, false},
		{"no labels", nil, map[string]string{"env": "prod"}, false},
		{"empty value must exist", map[string]string{"x": ""}, map[string]string{"x": ""}, true},
		{"empty value missing key", nil, map[string]string{"x": ""}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := matchLabels(tt.have, tt.selector); got != tt.want {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func mustJSON(t *testing.T, m proto.Message) []byte {
	t.Helper()
	b, err := protojson.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestServerToProto(t *testing.T) {
	id := uuid.New()
	seen := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	inv := &agentv1.Inventory{Hostname: "web01", OsId: "debian", CpuCount: 4, MemoryTotalBytes: 8 << 30,
		Interfaces: []*agentv1.NetworkInterface{{Name: "eth0", Addresses: []string{"10.0.0.1/24"}}}}
	storedCaps := &agentv1.Capabilities{Terminal: true, PackageManager: "apt"}
	liveCaps := &agentv1.Capabilities{Files: true, FileRoots: []string{"/srv"}}

	base := sqlc.Server{ID: id, Name: "web01", Status: "online", AgentVersion: "1.0.0", LastSeenAt: &seen, CreatedAt: seen,
		Inventory: mustJSON(t, inv), Capabilities: mustJSON(t, storedCaps)}

	tests := []struct {
		name      string
		row       sqlc.Server
		connected bool
		live      *agentv1.Capabilities
		wantCaps  *agentv1.Capabilities
		wantInv   *agentv1.Inventory
		wantErr   bool
	}{
		{"stored capabilities when offline", base, false, nil, storedCaps, inv, false},
		{"live capabilities take precedence", base, true, liveCaps, liveCaps, inv, false},
		{"empty documents", sqlc.Server{ID: id, Name: "x", Status: "offline", Inventory: []byte("{}"), Capabilities: nil},
			false, nil, &agentv1.Capabilities{}, &agentv1.Inventory{}, false},
		{"unknown fields are ignored", sqlc.Server{ID: id, Name: "x", Status: "offline",
			Inventory: []byte(`{"hostname":"h","futureField":1}`), Capabilities: []byte(`{}`)},
			false, nil, &agentv1.Capabilities{}, &agentv1.Inventory{Hostname: "h"}, false},
		{"corrupt inventory", sqlc.Server{ID: id, Name: "x", Inventory: []byte(`{"cpuCount":"many"}`)}, false, nil, nil, nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := serverToProto(tt.row, map[string]string{"env": "prod"}, tt.connected, tt.live)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v", err)
			}
			if err != nil {
				return
			}
			if got.GetId() != id.String() || got.GetLabels()["env"] != "prod" {
				t.Fatalf("unexpected server %v", got)
			}
			if !proto.Equal(got.GetCapabilities(), tt.wantCaps) {
				t.Errorf("capabilities = %v, want %v", got.GetCapabilities(), tt.wantCaps)
			}
			if !proto.Equal(got.GetInventory(), tt.wantInv) {
				t.Errorf("inventory = %v, want %v", got.GetInventory(), tt.wantInv)
			}
			if tt.row.LastSeenAt == nil && got.GetLastSeenAt() != nil {
				t.Errorf("last_seen_at should be unset")
			}
		})
	}
}

func TestUserToProto(t *testing.T) {
	login := time.Now()
	tests := []struct {
		name    string
		user    sqlc.User
		want    apiv1.Role
		wantErr bool
	}{
		{"admin", sqlc.User{ID: uuid.New(), Username: "a", Role: "admin", LastLoginAt: &login}, apiv1.Role_ROLE_ADMIN, false},
		{"readonly", sqlc.User{ID: uuid.New(), Username: "r", Role: "readonly"}, apiv1.Role_ROLE_READONLY, false},
		{"invalid role", sqlc.User{ID: uuid.New(), Username: "x", Role: "root"}, 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := userToProto(tt.user)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v", err)
			}
			if err == nil && (got.GetRole() != tt.want || got.GetUsername() != tt.user.Username || (tt.user.LastLoginAt != nil) != (got.GetLastLoginAt() != nil)) {
				t.Fatalf("unexpected user %v", got)
			}
		})
	}
}

func TestFreshMFA(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name string
		p    auth.Principal
		want bool
	}{
		{"recent", auth.Principal{MFA: true, MFAAt: now.Add(-time.Minute)}, true},
		{"stale", auth.Principal{MFA: true, MFAAt: now.Add(-11 * time.Minute)}, false},
		{"pending", auth.Principal{MFA: false, MFAAt: now}, false},
		{"zero time", auth.Principal{MFA: true}, false},
	}
	for _, tt := range tests {
		if got := freshMFA(tt.p, now, 10*time.Minute); got != tt.want {
			t.Errorf("%s: got %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestCheckPingResult(t *testing.T) {
	tests := []struct {
		name    string
		res     *agentv1.ActionResult
		wantErr bool
	}{
		{"ok", &agentv1.ActionResult{Status: agentv1.ResultStatus_RESULT_STATUS_OK, Result: &agentv1.ActionResult_Ping{Ping: &agentv1.PingResult{Payload: "p"}}}, false},
		{"wrong payload", &agentv1.ActionResult{Status: agentv1.ResultStatus_RESULT_STATUS_OK, Result: &agentv1.ActionResult_Ping{Ping: &agentv1.PingResult{Payload: "x"}}}, true},
		{"error status", &agentv1.ActionResult{Status: agentv1.ResultStatus_RESULT_STATUS_ERROR, Error: "boom"}, true},
		{"nil", nil, true},
	}
	for _, tt := range tests {
		if err := checkPingResult(tt.res, "p"); (err != nil) != tt.wantErr {
			t.Errorf("%s: err = %v", tt.name, err)
		}
	}
}

func TestPingError(t *testing.T) {
	tests := []struct {
		err  error
		want connect.Code
	}{
		{gateway.ErrNotConnected, connect.CodeUnavailable},
		{gateway.ErrDisconnected, connect.CodeUnavailable},
		{errors.Join(gateway.ErrRejected, errors.New("policy")), connect.CodeFailedPrecondition},
		{context.DeadlineExceeded, connect.CodeDeadlineExceeded},
		{errors.New("other"), connect.CodeInternal},
	}
	for _, tt := range tests {
		if got := connect.CodeOf(pingError(tt.err)); got != tt.want {
			t.Errorf("pingError(%v) = %v, want %v", tt.err, got, tt.want)
		}
	}
}
