package accounts

import (
	"slices"
	"testing"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

func TestAgentProtocolEnvelopes(t *testing.T) {
	p := AgentProtocol{}
	uid := uint32(1500)
	shell := "/bin/bash"
	no := false
	set := func(f func(*agentv1.ActionEnvelope)) *agentv1.ActionEnvelope {
		e := &agentv1.ActionEnvelope{}
		f(e)
		return e
	}
	tests := []struct {
		name string
		env  *agentv1.ActionEnvelope
		want *agentv1.ActionEnvelope
	}{
		{"list users", set(p.ListUsers(true).Set), &agentv1.ActionEnvelope{Action: &agentv1.ActionEnvelope_Users{Users: &agentv1.UserAction{
			Op: &agentv1.UserAction_ListUsers_{ListUsers: &agentv1.UserAction_ListUsers{IncludeSystem: true}}}}}},
		{"create", set(p.CreateUser(CreateUserSpec{Name: "deploy", UID: &uid, Shell: shell, Groups: []string{"docker"}, CreateHome: true, Sudo: SudoNopasswd}).Set),
			&agentv1.ActionEnvelope{Action: &agentv1.ActionEnvelope_Users{Users: &agentv1.UserAction{Op: &agentv1.UserAction_CreateUser_{
				CreateUser: &agentv1.UserAction_CreateUser{Name: "deploy", Uid: &uid, Shell: shell, Groups: []string{"docker"}, CreateHome: true}}}}}},
		{"unlock", set(p.ModifyUser(ModifyUserSpec{Name: "deploy", Locked: &no, AddGroups: []string{"adm"}}).Set),
			&agentv1.ActionEnvelope{Action: &agentv1.ActionEnvelope_Users{Users: &agentv1.UserAction{Op: &agentv1.UserAction_ModifyUser_{
				ModifyUser: &agentv1.UserAction_ModifyUser{Name: "deploy", Unlock: true, AddGroups: []string{"adm"}}}}}}},
		{"delete", set(p.DeleteUser("deploy", true).Set), &agentv1.ActionEnvelope{Action: &agentv1.ActionEnvelope_Users{Users: &agentv1.UserAction{
			Op: &agentv1.UserAction_DeleteUser_{DeleteUser: &agentv1.UserAction_DeleteUser{Name: "deploy", RemoveHome: true}}}}}},
		{"sudo password", set(p.SetSudo("deploy", SudoPassword).Set), &agentv1.ActionEnvelope{Action: &agentv1.ActionEnvelope_Users{Users: &agentv1.UserAction{
			Op: &agentv1.UserAction_SetSudo_{SetSudo: &agentv1.UserAction_SetSudo{Name: "deploy", Level: agentv1.SudoLevel_SUDO_LEVEL_FULL}}}}}},
		{"list keys", set(p.GetAuthorizedKeys("deploy").Set), &agentv1.ActionEnvelope{Action: &agentv1.ActionEnvelope_SshKeys{SshKeys: &agentv1.SSHKeyAction{
			Op: &agentv1.SSHKeyAction_ListKeys_{ListKeys: &agentv1.SSHKeyAction_ListKeys{User: "deploy"}}}}}},
		{"set keys", set(p.SetManagedKeys("deploy", []string{"ssh-ed25519 AAAA a b", "ssh-ed25519 BBBB"}).Set),
			&agentv1.ActionEnvelope{Action: &agentv1.ActionEnvelope_SshKeys{SshKeys: &agentv1.SSHKeyAction{Op: &agentv1.SSHKeyAction_SetManagedKeys_{
				SetManagedKeys: &agentv1.SSHKeyAction_SetManagedKeys{User: "deploy", Keys: []*agentv1.AuthorizedKey{
					{Type: "ssh-ed25519", Key: "AAAA", Comment: "a b"}, {Type: "ssh-ed25519", Key: "BBBB"},
				}}}}}}},
		{"clear keys", set(p.SetManagedKeys("deploy", nil).Set), &agentv1.ActionEnvelope{Action: &agentv1.ActionEnvelope_SshKeys{SshKeys: &agentv1.SSHKeyAction{
			Op: &agentv1.SSHKeyAction_SetManagedKeys_{SetManagedKeys: &agentv1.SSHKeyAction_SetManagedKeys{User: "deploy", Keys: []*agentv1.AuthorizedKey{}}}}}}},
		{"bad line sets no action", set(p.SetManagedKeys("deploy", []string{"garbage"}).Set), &agentv1.ActionEnvelope{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if !proto.Equal(tc.env, tc.want) {
				t.Fatalf("got %v\nwant %v", tc.env, tc.want)
			}
		})
	}
}

func TestAgentProtocolDecode(t *testing.T) {
	loadTestKeys(t)
	p := AgentProtocol{}
	pk, err := ParsePublicKey(tkEd1, DefaultConfig().KeyPolicy())
	if err != nil {
		t.Fatal(err)
	}
	ok := func(r *agentv1.ActionResult) *agentv1.ActionResult {
		r.Status = agentv1.ResultStatus_RESULT_STATUS_OK
		return r
	}
	users := ok(&agentv1.ActionResult{Result: &agentv1.ActionResult_UserList{UserList: &agentv1.UserList{Users: []*agentv1.LocalUser{
		{Name: "deploy", Uid: 1000, Sudo: agentv1.SudoLevel_SUDO_LEVEL_NOPASSWD, Groups: []string{"docker"}, Locked: true},
	}}}})

	t.Run("users", func(t *testing.T) {
		got, err := p.ListUsers(false).Decode(users)
		if err != nil || len(got) != 1 || got[0].Sudo != SudoNopasswd || !got[0].Locked || got[0].Groups[0] != "docker" {
			t.Fatalf("%+v %v", got, err)
		}
		u, err := p.ModifyUser(ModifyUserSpec{Name: "deploy"}).Decode(users)
		if err != nil || u.Name != "deploy" {
			t.Fatalf("%+v %v", u, err)
		}
		if _, err := p.CreateUser(CreateUserSpec{Name: "other"}).Decode(users); err == nil {
			t.Fatal("missing user accepted")
		}
		if _, err := p.ListUsers(false).Decode(ok(&agentv1.ActionResult{})); err == nil {
			t.Fatal("wrong result type accepted")
		}
	})

	t.Run("keys round trip", func(t *testing.T) {
		set := &agentv1.ActionEnvelope{}
		p.SetManagedKeys("deploy", []string{pk.Line()}).Set(set)
		sent := set.GetSshKeys().GetSetManagedKeys().GetKeys()
		res := ok(&agentv1.ActionResult{Result: &agentv1.ActionResult_AuthorizedKeys{AuthorizedKeys: &agentv1.AuthorizedKeys{
			User:    "deploy",
			Managed: []*agentv1.AuthorizedKey{{Type: sent[0].GetType(), Key: sent[0].GetKey(), Comment: sent[0].GetComment(), Fingerprint: pk.Fingerprint}},
			Foreign: []*agentv1.AuthorizedKey{{Fingerprint: "SHA256:foreign", Comment: "old"}},
		}}})
		ak, err := p.GetAuthorizedKeys("deploy").Decode(res)
		if err != nil {
			t.Fatal(err)
		}
		if len(ak.Managed) != 1 || ak.Managed[0].Line != pk.Line() || ak.Managed[0].Fingerprint != pk.Fingerprint {
			t.Fatalf("managed %+v", ak.Managed)
		}
		if len(ak.Foreign) != 1 || ak.Foreign[0].Line != "" {
			t.Fatalf("foreign %+v", ak.Foreign)
		}
		if _, err := p.SetManagedKeys("deploy", nil).Decode(res); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal([]string{ak.Managed[0].Line}, []string{tkEd1}) {
			t.Fatalf("line changed: %q", ak.Managed[0].Line)
		}
	})
}
