package k8sresourcesapi

import (
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

func TestPolicyCoversEveryProcedure(t *testing.T) {
	sd := apiv1.File_zenitdeck_api_v1_k8sresources_proto.Services().ByName("K8sResourceService")
	if sd == nil {
		t.Fatal("service descriptor missing")
	}
	pol := Policy()
	methods := sd.Methods()
	if methods.Len() != len(pol) {
		t.Fatalf("policy has %d entries, service %d methods", len(pol), methods.Len())
	}
	for i := range methods.Len() {
		proc := "/" + string(sd.FullName()) + "/" + string(methods.Get(i).Name())
		if _, ok := pol[proc]; !ok {
			t.Errorf("no policy for %s", proc)
		}
	}
}

func TestPolicyRoles(t *testing.T) {
	writes := map[string]bool{
		"ApplyResource": true, "DeleteResource": true, "ScaleResource": true, "RestartWorkload": true,
		"RevealSecret": true, "CreateExecTicket": true,
	}
	roles := []struct {
		name string
		role auth.Role
	}{{"readonly", auth.RoleReadonly}, {"operator", auth.RoleOperator}, {"admin", auth.RoleAdmin}}
	for proc, access := range Policy() {
		method := proc[strings.LastIndex(proc, "/")+1:]
		for _, r := range roles {
			p := &auth.Principal{Username: "u", Role: r.role, MFA: true, MFAAt: time.Now()}
			err := auth.Decide(access, true, p)
			wantAllowed := !writes[method] || r.role >= auth.RoleOperator
			if (err == nil) != wantAllowed {
				t.Errorf("%s as %s: err = %v, want allowed=%v", method, r.name, err, wantAllowed)
			}
			if err != nil && connect.CodeOf(err) != connect.CodePermissionDenied {
				t.Errorf("%s as %s: code %v", method, r.name, connect.CodeOf(err))
			}
		}
	}
}

func TestConfigValidate(t *testing.T) {
	tests := []struct {
		name string
		mod  func(*Config)
		want string
	}{
		{"defaults", func(*Config) {}, ""},
		{"list limits", func(c *Config) { c.DefaultListLimit = c.MaxListLimit + 1 }, "default_list_limit"},
		{"field manager", func(c *Config) { c.FieldManager = "a b" }, "field_manager"},
		{"exec role", func(c *Config) { c.Exec.MinRole = "readonly" }, "exec.min_role"},
		{"exec command", func(c *Config) { c.Exec.DefaultCommand = []string{"sh\n"} }, "default_command"},
		{"exec empty command", func(c *Config) { c.Exec.DefaultCommand = nil }, "default_command"},
		{"ws path", func(c *Config) { c.Exec.WebSocketPath = "ws" }, "websocket_path"},
		{"tail", func(c *Config) { c.DefaultTailLines = 0 }, "tail_lines"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := DefaultConfig()
			tc.mod(&c)
			err := c.Validate()
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}
