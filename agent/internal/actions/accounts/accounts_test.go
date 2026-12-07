package accounts

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/accounts"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/actions"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/config"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

type nopRunner struct{}

func (nopRunner) Run(context.Context, accounts.Command) (accounts.Result, error) {
	return accounts.Result{}, nil
}

func newManager(t *testing.T) *accounts.Manager {
	t.Helper()
	root := t.TempDir()
	// The home directory below is owned by the user running the test; the
	// manager accepts it when it belongs to alice or to root, so alice gets the
	// current uid when that is a regular user (CI runs as uid 1001).
	uid := os.Getuid()
	if uid < 1000 {
		uid = 1000
	}
	files := map[string]string{
		"etc/passwd": fmt.Sprintf("root:x:0:0:root:/root:/bin/bash\nalice:x:%d:%d::/home/alice:/bin/bash\n", uid, uid),
		"etc/group":  fmt.Sprintf("root:x:0:\nalice:x:%d:\nops:x:2000:\n", uid),
		"etc/shells": "/bin/bash\n",
	}
	for p, c := range files {
		full := filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(root, "home/alice"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := accounts.DefaultConfig()
	cfg.Distro = accounts.DistroDebian
	m, err := accounts.New(cfg, accounts.Options{Root: root, Runner: nopRunner{}})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestRegisterAndCapability(t *testing.T) {
	d := actions.NewDispatcher()
	Register(d, newManager(t))
	for _, kind := range []string{KindUsers, KindSSHKeys} {
		h, ok := d.Lookup(kind)
		if !ok {
			t.Fatalf("%s not registered", kind)
		}
		if h.Capability() != config.CapabilityUsers {
			t.Fatalf("%s capability = %q", kind, h.Capability())
		}
	}
	// The policy switch policy.users disables both.
	if (config.Policy{Users: false}).Allows(config.CapabilityUsers) {
		t.Fatal("policy.users=false allows users")
	}
}

func TestHandlers(t *testing.T) {
	m := newManager(t)
	ctx := context.Background()
	tests := []struct {
		name       string
		env        *agentv1.ActionEnvelope
		handler    actions.Handler
		wantValErr bool
		check      func(t *testing.T, r *agentv1.ActionResult)
	}{
		{"list users", &agentv1.ActionEnvelope{Action: &agentv1.ActionEnvelope_Users{Users: &agentv1.UserAction{
			Op: &agentv1.UserAction_ListUsers_{ListUsers: &agentv1.UserAction_ListUsers{}}}}},
			UsersHandler{Manager: m}, false,
			func(t *testing.T, r *agentv1.ActionResult) {
				if u := r.GetUserList().GetUsers(); len(u) != 1 || u[0].GetName() != "alice" {
					t.Fatalf("users = %v", u)
				}
			}},
		{"list groups", &agentv1.ActionEnvelope{Action: &agentv1.ActionEnvelope_Users{Users: &agentv1.UserAction{
			Op: &agentv1.UserAction_ListGroups_{ListGroups: &agentv1.UserAction_ListGroups{}}}}},
			UsersHandler{Manager: m}, false,
			func(t *testing.T, r *agentv1.ActionResult) {
				if g := r.GetGroupList().GetGroups(); len(g) != 3 {
					t.Fatalf("groups = %v", g)
				}
			}},
		{"delete root rejected", &agentv1.ActionEnvelope{Action: &agentv1.ActionEnvelope_Users{Users: &agentv1.UserAction{
			Op: &agentv1.UserAction_DeleteUser_{DeleteUser: &agentv1.UserAction_DeleteUser{Name: "root"}}}}},
			UsersHandler{Manager: m}, true, nil},
		{"users without op", &agentv1.ActionEnvelope{Action: &agentv1.ActionEnvelope_Users{Users: &agentv1.UserAction{}}},
			UsersHandler{Manager: m}, true, nil},
		{"list keys", &agentv1.ActionEnvelope{Action: &agentv1.ActionEnvelope_SshKeys{SshKeys: &agentv1.SSHKeyAction{
			Op: &agentv1.SSHKeyAction_ListKeys_{ListKeys: &agentv1.SSHKeyAction_ListKeys{User: "alice"}}}}},
			SSHKeysHandler{Manager: m}, false,
			func(t *testing.T, r *agentv1.ActionResult) {
				if k := r.GetAuthorizedKeys(); k == nil || k.GetUser() != "alice" {
					t.Fatalf("keys = %v", k)
				}
			}},
		{"keys without op", &agentv1.ActionEnvelope{Action: &agentv1.ActionEnvelope_SshKeys{SshKeys: &agentv1.SSHKeyAction{}}},
			SSHKeysHandler{Manager: m}, true, nil},
		{"keys for root rejected", &agentv1.ActionEnvelope{Action: &agentv1.ActionEnvelope_SshKeys{SshKeys: &agentv1.SSHKeyAction{
			Op: &agentv1.SSHKeyAction_SetManagedKeys_{SetManagedKeys: &agentv1.SSHKeyAction_SetManagedKeys{User: "root"}}}}},
			SSHKeysHandler{Manager: m}, true, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.handler.Validate(tt.env)
			if (err != nil) != tt.wantValErr {
				t.Fatalf("validate = %v", err)
			}
			if err != nil {
				return
			}
			res := actions.Execute(ctx, &actions.Accepted{Envelope: tt.env, Handler: tt.handler}, nil)
			if res.GetStatus() != agentv1.ResultStatus_RESULT_STATUS_OK {
				t.Fatalf("status = %v (%s)", res.GetStatus(), res.GetError())
			}
			tt.check(t, res)
		})
	}
}

func TestExecuteCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	env := &agentv1.ActionEnvelope{Action: &agentv1.ActionEnvelope_Users{Users: &agentv1.UserAction{
		Op: &agentv1.UserAction_ListUsers_{ListUsers: &agentv1.UserAction_ListUsers{}}}}}
	_, err := UsersHandler{Manager: newManager(t)}.Execute(ctx, env, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}
