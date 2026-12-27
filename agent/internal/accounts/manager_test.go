package accounts

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

func ua(op any) *agentv1.UserAction {
	a := &agentv1.UserAction{}
	switch o := op.(type) {
	case *agentv1.UserAction_ListUsers:
		a.Op = &agentv1.UserAction_ListUsers_{ListUsers: o}
	case *agentv1.UserAction_ListGroups:
		a.Op = &agentv1.UserAction_ListGroups_{ListGroups: o}
	case *agentv1.UserAction_CreateUser:
		a.Op = &agentv1.UserAction_CreateUser_{CreateUser: o}
	case *agentv1.UserAction_ModifyUser:
		a.Op = &agentv1.UserAction_ModifyUser_{ModifyUser: o}
	case *agentv1.UserAction_DeleteUser:
		a.Op = &agentv1.UserAction_DeleteUser_{DeleteUser: o}
	case *agentv1.UserAction_SetSudo:
		a.Op = &agentv1.UserAction_SetSudo_{SetSudo: o}
	case *agentv1.UserAction_CreateGroup:
		a.Op = &agentv1.UserAction_CreateGroup_{CreateGroup: o}
	case *agentv1.UserAction_DeleteGroup:
		a.Op = &agentv1.UserAction_DeleteGroup_{DeleteGroup: o}
	}
	return a
}

// TestCommandsPerDistro checks the exact command lines (absolute program
// paths, argument arrays) for every changing operation on each distribution.
func TestCommandsPerDistro(t *testing.T) {
	alice, bob := "alice", "bob"
	tests := []struct {
		name string
		op   any
		// want uses {sbin} for the shadow tools directory and {bin} for /usr/bin.
		want []string
	}{
		{"create with defaults", &agentv1.UserAction_CreateUser{Name: "carol", Groups: []string{"devs"}, Comment: "Carol C", CreateHome: true},
			[]string{"{sbin}/useradd -U -G devs -d /home/carol -s /bin/bash -c Carol C -m carol"}},
		{"create explicit", &agentv1.UserAction_CreateUser{Name: "dave", Uid: proto.Uint32(1500), PrimaryGroup: "ops", Shell: "/usr/bin/zsh", Home: "/home/d"},
			[]string{"{sbin}/useradd -u 1500 -g ops -d /home/d -s /usr/bin/zsh -M dave"}},
		{"add group", &agentv1.UserAction_ModifyUser{Name: alice, AddGroups: []string{"ops"}},
			[]string{"{sbin}/usermod -G devs,ops alice"}},
		{"add existing group is a no-op", &agentv1.UserAction_ModifyUser{Name: alice, AddGroups: []string{"devs"}}, nil},
		{"remove group and shell", &agentv1.UserAction_ModifyUser{Name: alice, RemoveGroups: []string{"devs"}, Shell: proto.String("/bin/sh")},
			[]string{"{sbin}/usermod -G  -s /bin/sh alice"}},
		{"replace groups and clear comment", &agentv1.UserAction_ModifyUser{Name: alice, ReplaceGroups: true, Groups: []string{"ops"}, Comment: proto.String("")},
			[]string{"{sbin}/usermod -G ops -c  alice"}},
		{"lock", &agentv1.UserAction_ModifyUser{Name: alice, Lock: true},
			[]string{"{bin}/passwd -l alice", "{bin}/chage -E 0 alice"}},
		{"lock already locked", &agentv1.UserAction_ModifyUser{Name: bob, Lock: true},
			[]string{"{bin}/chage -E 0 bob"}},
		{"unlock without password", &agentv1.UserAction_ModifyUser{Name: bob, Unlock: true},
			[]string{"{bin}/chage -E -1 bob"}},
		{"unlock with expiry", &agentv1.UserAction_ModifyUser{Name: alice, Unlock: true, ExpireDate: proto.String("2027-01-31")},
			[]string{"{bin}/chage -E 2027-01-31 alice"}},
		{"expire", &agentv1.UserAction_ModifyUser{Name: alice, ExpireDate: proto.String("2027-01-31")},
			[]string{"{bin}/chage -E 2027-01-31 alice"}},
		{"remove expiry", &agentv1.UserAction_ModifyUser{Name: alice, ExpireDate: proto.String("")},
			[]string{"{bin}/chage -E -1 alice"}},
		{"delete keep home", &agentv1.UserAction_DeleteUser{Name: alice},
			[]string{"{sbin}/userdel alice"}},
		{"delete remove home", &agentv1.UserAction_DeleteUser{Name: alice, RemoveHome: true},
			[]string{"{sbin}/userdel -r alice"}},
		{"create group", &agentv1.UserAction_CreateGroup{Name: "qa", Gid: proto.Uint32(3000)},
			[]string{"{sbin}/groupadd -g 3000 qa"}},
		{"delete group", &agentv1.UserAction_DeleteGroup{Name: "ops"},
			[]string{"{sbin}/groupdel ops"}},
	}
	dirs := map[string][2]string{
		DistroDebian: {"/usr/sbin", "/usr/bin"},
		DistroRHEL:   {"/usr/sbin", "/usr/bin"},
		DistroArch:   {"/usr/bin", "/usr/bin"},
	}
	for distro, d := range dirs {
		for _, tt := range tests {
			t.Run(distro+"/"+tt.name, func(t *testing.T) {
				root := newTestRoot(t)
				m, fr := newTestManager(t, root, func(c *Config) { c.Distro = distro })
				a := ua(tt.op)
				if err := m.ValidateUserAction(a); err != nil {
					t.Fatalf("validate: %v", err)
				}
				if _, err := m.DoUserAction(context.Background(), a); err != nil {
					t.Fatalf("execute: %v", err)
				}
				var want []string
				for _, w := range tt.want {
					want = append(want, strings.NewReplacer("{sbin}", d[0], "{bin}", d[1]).Replace(w))
				}
				if got := fr.commands(); strings.Join(got, "\n") != strings.Join(want, "\n") {
					t.Fatalf("commands:\n got %q\nwant %q", got, want)
				}
			})
		}
	}
}

func TestConfiguredCommandPathWins(t *testing.T) {
	root := newTestRoot(t)
	m, fr := newTestManager(t, root, func(c *Config) { c.Commands = map[string]string{CmdGroupadd: "/opt/shadow/groupadd"} })
	if _, err := m.DoUserAction(context.Background(), ua(&agentv1.UserAction_CreateGroup{Name: "qa"})); err != nil {
		t.Fatal(err)
	}
	if got := fr.commands(); len(got) != 1 || got[0] != "/opt/shadow/groupadd qa" {
		t.Fatalf("commands = %q", got)
	}
}

func TestDistroAutoDetectAndSearchPath(t *testing.T) {
	root := newTestRoot(t)
	writeFile(t, filepath.Join(root, "etc/os-release"), "ID=arch\n", 0o644)
	// useradd only exists in /usr/sbin below the root: found via the search path.
	writeFile(t, filepath.Join(root, "usr/sbin/useradd"), "#!/bin/true\n", 0o755)
	m, _ := newTestManager(t, root, func(c *Config) { c.Distro = DistroAuto })
	if m.Distro() != DistroArch {
		t.Fatalf("distro = %q", m.Distro())
	}
	if got := m.Program(CmdUseradd); got != "/usr/sbin/useradd" {
		t.Fatalf("useradd = %q", got)
	}
	if got := m.Program(CmdUsermod); got != "/usr/bin/usermod" {
		t.Fatalf("usermod = %q", got)
	}
	if got := m.Program(CmdRestorecon); got != "" {
		t.Fatalf("restorecon = %q", got)
	}
}

func TestCommandFailure(t *testing.T) {
	root := newTestRoot(t)
	m, fr := newTestManager(t, root, nil)
	fr.results["userdel"] = Result{ExitCode: 8, Stderr: "userdel: user alice is currently used by process 42\n"}
	_, err := m.DoUserAction(context.Background(), ua(&agentv1.UserAction_DeleteUser{Name: "alice"}))
	if err == nil || !strings.Contains(err.Error(), "exit 8") || !strings.Contains(err.Error(), "used by process") {
		t.Fatalf("err = %v", err)
	}
	fr.errs["groupadd"] = errors.New("boom")
	if _, err := m.DoUserAction(context.Background(), ua(&agentv1.UserAction_CreateGroup{Name: "qa"})); err == nil {
		t.Fatal("expected start error")
	}
}

// TestRefusals checks that invalid or forbidden operations fail validation
// and never execute a command.
func TestRefusals(t *testing.T) {
	sys := func(c *Config) { c.AllowSystemAccounts = true }
	tests := []struct {
		name   string
		op     any
		mutate func(*Config)
		ok     bool
	}{
		{"modify root", &agentv1.UserAction_ModifyUser{Name: "root", Shell: proto.String("/bin/sh")}, nil, false},
		{"modify root even with system", &agentv1.UserAction_ModifyUser{Name: "root", Shell: proto.String("/bin/sh"), System: true}, sys, false},
		{"delete root", &agentv1.UserAction_DeleteUser{Name: "root"}, nil, false},
		{"sudo root", &agentv1.UserAction_SetSudo{Name: "root", Level: agentv1.SudoLevel_SUDO_LEVEL_NONE}, nil, false},
		{"configured protected user", &agentv1.UserAction_DeleteUser{Name: "alice"}, func(c *Config) { c.ProtectedUsers = []string{"root", "alice"} }, false},
		{"service user", &agentv1.UserAction_DeleteUser{Name: "alice"}, func(c *Config) { c.ServiceUser = "alice" }, false},
		{"system user without flag", &agentv1.UserAction_ModifyUser{Name: "svc", Shell: proto.String("/bin/sh")}, sys, false},
		{"system user with flag, policy denies", &agentv1.UserAction_ModifyUser{Name: "svc", Shell: proto.String("/bin/sh"), System: true}, nil, false},
		{"system user with flag and policy", &agentv1.UserAction_ModifyUser{Name: "svc", Shell: proto.String("/bin/sh"), System: true}, sys, true},
		{"daemon uid 1 with flag and policy", &agentv1.UserAction_DeleteUser{Name: "daemon", System: true}, sys, true},
		{"unknown user", &agentv1.UserAction_ModifyUser{Name: "nobody2", Shell: proto.String("/bin/sh")}, nil, false},
		{"invalid name", &agentv1.UserAction_DeleteUser{Name: "-r"}, nil, false},
		{"create existing", &agentv1.UserAction_CreateUser{Name: "alice"}, nil, false},
		{"create root", &agentv1.UserAction_CreateUser{Name: "root"}, nil, false},
		{"create uid 0", &agentv1.UserAction_CreateUser{Name: "carol", Uid: proto.Uint32(0)}, nil, false},
		{"create system uid without system", &agentv1.UserAction_CreateUser{Name: "carol", Uid: proto.Uint32(500)}, nil, false},
		{"create uid in use", &agentv1.UserAction_CreateUser{Name: "carol", Uid: proto.Uint32(testUID())}, nil, false},
		{"create system denied", &agentv1.UserAction_CreateUser{Name: "carol", System: true}, nil, false},
		{"create system allowed", &agentv1.UserAction_CreateUser{Name: "carol", System: true, Uid: proto.Uint32(600)}, sys, true},
		{"create with shadow group", &agentv1.UserAction_CreateUser{Name: "carol", Groups: []string{"shadow"}}, nil, false},
		{"create with root primary group", &agentv1.UserAction_CreateUser{Name: "carol", PrimaryGroup: "root"}, nil, false},
		{"create with missing group", &agentv1.UserAction_CreateUser{Name: "carol", Groups: []string{"nope"}}, nil, false},
		{"create where group exists", &agentv1.UserAction_CreateUser{Name: "devs"}, nil, false},
		{"create bad shell", &agentv1.UserAction_CreateUser{Name: "carol", Shell: "/tmp/evil"}, nil, false},
		{"create nologin", &agentv1.UserAction_CreateUser{Name: "carol", Shell: "/usr/sbin/nologin"}, nil, true},
		{"create home outside roots", &agentv1.UserAction_CreateUser{Name: "carol", Home: "/etc/carol"}, nil, false},
		{"create comment colon", &agentv1.UserAction_CreateUser{Name: "carol", Comment: "a:b"}, nil, false},
		{"lock and unlock", &agentv1.UserAction_ModifyUser{Name: "alice", Lock: true, Unlock: true}, nil, false},
		{"lock with expire", &agentv1.UserAction_ModifyUser{Name: "alice", Lock: true, ExpireDate: proto.String("2030-01-01")}, nil, false},
		{"groups without replace", &agentv1.UserAction_ModifyUser{Name: "alice", Groups: []string{"ops"}}, nil, false},
		{"replace and add", &agentv1.UserAction_ModifyUser{Name: "alice", ReplaceGroups: true, AddGroups: []string{"ops"}}, nil, false},
		{"add and remove same", &agentv1.UserAction_ModifyUser{Name: "alice", AddGroups: []string{"ops"}, RemoveGroups: []string{"ops"}}, nil, false},
		{"add denied group", &agentv1.UserAction_ModifyUser{Name: "alice", AddGroups: []string{"shadow"}}, nil, false},
		{"bad expire", &agentv1.UserAction_ModifyUser{Name: "alice", ExpireDate: proto.String("tomorrow")}, nil, false},
		{"sudo unspecified", &agentv1.UserAction_SetSudo{Name: "alice"}, nil, false},
		{"sudo none with commands", &agentv1.UserAction_SetSudo{Name: "alice", Level: agentv1.SudoLevel_SUDO_LEVEL_NONE, Commands: []string{"/bin/true"}}, nil, false},
		{"sudo bad command", &agentv1.UserAction_SetSudo{Name: "alice", Level: agentv1.SudoLevel_SUDO_LEVEL_FULL, Commands: []string{"/bin/true, ALL"}}, nil, false},
		{"create group existing", &agentv1.UserAction_CreateGroup{Name: "devs"}, nil, false},
		{"create group gid in use", &agentv1.UserAction_CreateGroup{Name: "qa", Gid: proto.Uint32(2000)}, nil, false},
		{"create group gid 0", &agentv1.UserAction_CreateGroup{Name: "qa", Gid: proto.Uint32(0)}, sys, false},
		{"create system group denied", &agentv1.UserAction_CreateGroup{Name: "qa", System: true}, nil, false},
		{"delete root group", &agentv1.UserAction_DeleteGroup{Name: "root", System: true}, sys, false},
		{"delete protected sudo group", &agentv1.UserAction_DeleteGroup{Name: "sudo", System: true}, sys, false},
		{"delete primary group", &agentv1.UserAction_DeleteGroup{Name: "alice"}, nil, false},
		{"delete system group without flag", &agentv1.UserAction_DeleteGroup{Name: "shadow"}, sys, false},
		{"delete missing group", &agentv1.UserAction_DeleteGroup{Name: "nope"}, nil, false},
		{"empty action", nil, nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := newTestRoot(t)
			m, fr := newTestManager(t, root, tt.mutate)
			a := ua(tt.op)
			verr := m.ValidateUserAction(a)
			_, xerr := m.DoUserAction(context.Background(), a)
			if (verr == nil) != tt.ok || (xerr == nil) != tt.ok {
				t.Fatalf("validate = %v, execute = %v, want ok=%v", verr, xerr, tt.ok)
			}
			if !tt.ok && len(fr.commands()) != 0 {
				t.Fatalf("commands executed: %q", fr.commands())
			}
		})
	}
}

func TestProtectedError(t *testing.T) {
	root := newTestRoot(t)
	m, _ := newTestManager(t, root, nil)
	err := m.ValidateUserAction(ua(&agentv1.UserAction_DeleteUser{Name: "root"}))
	if !errors.Is(err, ErrProtected) {
		t.Fatalf("err = %v", err)
	}
}

func TestListUsersAndGroups(t *testing.T) {
	root := newTestRoot(t)
	uid := testUID()
	// lastlog record for alice.
	ll := make([]byte, (int(uid)+1)*lastlogRecordSize)
	ll[int(uid)*lastlogRecordSize] = 0x00
	ll[int(uid)*lastlogRecordSize+1] = 0xf1
	ll[int(uid)*lastlogRecordSize+2] = 0x53
	ll[int(uid)*lastlogRecordSize+3] = 0x65 // 0x6553f100 = 1700000000
	writeFile(t, filepath.Join(root, "var/log/lastlog"), string(ll), 0o644)
	// bob's account expired.
	writeFile(t, filepath.Join(root, "etc/shadow"), "alice:$6$x:1:0:99999:7:::\nbob:$6$y:1:0:99999:7::1:\n", 0o600)
	writeFile(t, filepath.Join(root, "etc/sudoers.d/zenitdeck-alice"), sudoHeader+"alice ALL=(ALL:ALL) NOPASSWD: /usr/bin/systemctl restart nginx\n", 0o440)
	m, _ := newTestManager(t, root, nil)

	res, err := m.DoUserAction(context.Background(), ua(&agentv1.UserAction_ListUsers{}))
	if err != nil {
		t.Fatal(err)
	}
	users := AsUserList(res).GetUsers()
	if len(users) != 2 || users[0].GetName() != "alice" || users[1].GetName() != "bob" {
		t.Fatalf("users = %v", users)
	}
	a, b := users[0], users[1]
	if a.GetPrimaryGroup() != "alice" || strings.Join(a.GetGroups(), ",") != "devs" || a.GetComment() != "Alice A" || a.GetLocked() || a.GetSystem() || a.GetProtected() {
		t.Fatalf("alice = %v", a)
	}
	if a.GetSudo() != agentv1.SudoLevel_SUDO_LEVEL_NOPASSWD || strings.Join(a.GetSudoCommands(), ";") != "/usr/bin/systemctl restart nginx" {
		t.Fatalf("alice sudo = %v %q", a.GetSudo(), a.GetSudoCommands())
	}
	if a.GetLastLogin().GetSeconds() != 1700000000 {
		t.Fatalf("alice last login = %v", a.GetLastLogin())
	}
	if !b.GetLocked() || b.GetExpireDate() != "1970-01-02" || b.GetSudo() != agentv1.SudoLevel_SUDO_LEVEL_NONE || b.LastLogin != nil {
		t.Fatalf("bob = %v", b)
	}

	res, err = m.DoUserAction(context.Background(), ua(&agentv1.UserAction_ListUsers{IncludeSystem: true}))
	if err != nil {
		t.Fatal(err)
	}
	all := AsUserList(res).GetUsers()
	if len(all) != 5 || all[0].GetName() != "root" || !all[0].GetProtected() || !all[0].GetSystem() {
		t.Fatalf("all = %v", all)
	}

	res, err = m.DoUserAction(context.Background(), ua(&agentv1.UserAction_ListGroups{}))
	if err != nil {
		t.Fatal(err)
	}
	groups := AsGroupList(res).GetGroups()
	byName := map[string]*agentv1.LocalGroup{}
	for _, g := range groups {
		byName[g.GetName()] = g
	}
	if len(groups) != 8 || !byName["root"].GetProtected() || !byName["sudo"].GetProtected() || !byName["sudo"].GetSystem() ||
		byName["devs"].GetSystem() || strings.Join(byName["devs"].GetMembers(), ",") != "alice" {
		t.Fatalf("groups = %v", groups)
	}
}

func TestSetSudo(t *testing.T) {
	ctx := context.Background()
	root := newTestRoot(t)
	m, fr := newTestManager(t, root, nil)
	file := filepath.Join(root, "etc/sudoers.d/zenitdeck-alice")

	tests := []struct {
		name    string
		level   agentv1.SudoLevel
		cmds    []string
		visudo  Result
		want    string // "" = file absent
		wantErr bool
	}{
		{"full", agentv1.SudoLevel_SUDO_LEVEL_FULL, nil, Result{}, sudoHeader + "alice ALL=(ALL:ALL) ALL\n", false},
		{"nopasswd restricted", agentv1.SudoLevel_SUDO_LEVEL_NOPASSWD, []string{"/usr/bin/systemctl restart nginx", "/usr/bin/journalctl"}, Result{},
			sudoHeader + "alice ALL=(ALL:ALL) NOPASSWD: /usr/bin/systemctl restart nginx, /usr/bin/journalctl\n", false},
		{"visudo rejects keeps old file", agentv1.SudoLevel_SUDO_LEVEL_FULL, nil, Result{ExitCode: 1, Stderr: "syntax error"},
			sudoHeader + "alice ALL=(ALL:ALL) NOPASSWD: /usr/bin/systemctl restart nginx, /usr/bin/journalctl\n", true},
		{"none removes", agentv1.SudoLevel_SUDO_LEVEL_NONE, nil, Result{}, "", false},
		{"none again is fine", agentv1.SudoLevel_SUDO_LEVEL_NONE, nil, Result{}, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fr.calls = nil
			fr.results["visudo"] = tt.visudo
			res, err := m.DoUserAction(ctx, ua(&agentv1.UserAction_SetSudo{Name: "alice", Level: tt.level, Commands: tt.cmds}))
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v", err)
			}
			data, rerr := os.ReadFile(file)
			if tt.want == "" {
				if !errors.Is(rerr, os.ErrNotExist) {
					t.Fatalf("file still present: %v", rerr)
				}
			} else {
				if string(data) != tt.want {
					t.Fatalf("content = %q, want %q", data, tt.want)
				}
				fi, _ := os.Stat(file)
				if fi.Mode().Perm() != 0o440 {
					t.Fatalf("mode = %v", fi.Mode())
				}
			}
			if tt.level != agentv1.SudoLevel_SUDO_LEVEL_NONE {
				calls := fr.commands()
				if len(calls) != 1 || !strings.HasPrefix(calls[0], "/usr/sbin/visudo -c -q -f "+filepath.Join(root, "etc/sudoers.d/.zenitdeck-alice.tmp-")) {
					t.Fatalf("visudo calls = %q", calls)
				}
			}
			entries, _ := os.ReadDir(filepath.Join(root, "etc/sudoers.d"))
			for _, e := range entries {
				if strings.HasPrefix(e.Name(), ".") {
					t.Fatalf("temporary file left: %s", e.Name())
				}
			}
			if err == nil {
				u := AsUserList(res).GetUsers()
				if len(u) != 1 || u[0].GetSudo() != tt.level || len(u[0].GetSudoCommands()) != len(tt.cmds) {
					t.Fatalf("result = %v", u)
				}
			}
		})
	}
}

func TestSudoersDirChecks(t *testing.T) {
	root := newTestRoot(t)
	m, _ := newTestManager(t, root, nil)
	dir := filepath.Join(root, "etc/sudoers.d")
	set := ua(&agentv1.UserAction_SetSudo{Name: "alice", Level: agentv1.SudoLevel_SUDO_LEVEL_FULL})

	// Non-root owner must be rejected.
	if os.Geteuid() != 0 {
		plain, err := New(m.cfg, Options{Root: root, Runner: &fakeRunner{}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := plain.DoUserAction(context.Background(), set); err == nil || !strings.Contains(err.Error(), "owned by uid") {
			t.Fatalf("non-root sudoers dir err = %v, want owned by uid error", err)
		}
	}
	m.sudoersStat = func(string) (unix.Stat_t, error) {
		return unix.Stat_t{Mode: unix.S_IFDIR | 0o750, Uid: 4242}, nil
	}
	if _, err := m.DoUserAction(context.Background(), set); err == nil || !strings.Contains(err.Error(), "owned by uid 4242") {
		t.Fatalf("uid 4242 sudoers dir err = %v, want owned by uid 4242", err)
	}
	m.sudoersStat = func(path string) (unix.Stat_t, error) {
		st, err := lstatSudoers(path)
		if err == nil && st.Uid == uint32(os.Geteuid()) {
			st.Uid = 0
		}
		return st, err
	}

	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	if _, err := m.DoUserAction(context.Background(), set); err == nil {
		t.Fatal("world writable sudoers dir accepted")
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "tmp"), dir); err != nil {
		t.Fatal(err)
	}
	if _, err := m.DoUserAction(context.Background(), set); err == nil {
		t.Fatal("symlinked sudoers dir accepted")
	}
}

func TestDefaultDenyMemberGroupsEnforced(t *testing.T) {
	root := newTestRoot(t)
	var groupLines strings.Builder
	fmt.Fprintf(&groupLines, "root:x:0:\nalice:x:%d:\n", testGID())
	for i, g := range []string{"sudo", "wheel", "admin", "docker", "lxd", "kvm", "adm", "shadow", "disk", "libvirt"} {
		fmt.Fprintf(&groupLines, "%s:x:%d:\n", g, 100+i)
	}
	writeFile(t, filepath.Join(root, "etc/group"), groupLines.String(), 0o644)
	m, fr := newTestManager(t, root, nil)
	for _, g := range DefaultConfig().DenyMemberGroups {
		err := m.ValidateUserAction(ua(&agentv1.UserAction_ModifyUser{Name: "alice", AddGroups: []string{g}}))
		if !errors.Is(err, ErrProtected) {
			t.Fatalf("group %q err = %v, want ErrProtected", g, err)
		}
	}
	if len(fr.commands()) != 0 {
		t.Fatalf("unexpected commands: %q", fr.commands())
	}
}

func TestDeleteUserRemovesSudo(t *testing.T) {
	root := newTestRoot(t)
	file := filepath.Join(root, "etc/sudoers.d/zenitdeck-alice")
	writeFile(t, file, sudoHeader+"alice ALL=(ALL:ALL) ALL\n", 0o440)
	m, _ := newTestManager(t, root, nil)
	if _, err := m.DoUserAction(context.Background(), ua(&agentv1.UserAction_DeleteUser{Name: "alice"})); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("drop-in not removed: %v", err)
	}
}

func TestRenderParseSudoers(t *testing.T) {
	tests := []struct {
		level agentv1.SudoLevel
		cmds  []string
	}{
		{agentv1.SudoLevel_SUDO_LEVEL_NONE, nil},
		{agentv1.SudoLevel_SUDO_LEVEL_FULL, nil},
		{agentv1.SudoLevel_SUDO_LEVEL_NOPASSWD, nil},
		{agentv1.SudoLevel_SUDO_LEVEL_FULL, []string{"/bin/a", "/bin/b x"}},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprint(tt.level, tt.cmds), func(t *testing.T) {
			content, err := RenderSudoers("alice", tt.level, tt.cmds)
			if err != nil {
				t.Fatal(err)
			}
			level, cmds := ParseSudoers("alice", content)
			if level != tt.level || strings.Join(cmds, "|") != strings.Join(tt.cmds, "|") {
				t.Fatalf("parsed %v %q", level, cmds)
			}
		})
	}
	if _, err := RenderSudoers("alice", agentv1.SudoLevel_SUDO_LEVEL_UNSPECIFIED, nil); err == nil {
		t.Fatal("unspecified level rendered")
	}
	if level, _ := ParseSudoers("alice", "alice ALL=(root) ALL\n"); level != agentv1.SudoLevel_SUDO_LEVEL_UNSPECIFIED {
		t.Fatalf("foreign content parsed as %v", level)
	}
}

// TestListNonUTF8Databases: a Latin-1 GECOS field or group member must not
// make the user and group lists unmarshalable.
func TestListNonUTF8Databases(t *testing.T) {
	root := newTestRoot(t)
	uid, gid := testUID(), testGID()
	writeFile(t, filepath.Join(root, "etc/passwd"), fmt.Sprintf("alice:x:%d:%d:J\xfcrgen M\xfcller:/home/alice:/bin/bash\n", uid, gid), 0o644)
	writeFile(t, filepath.Join(root, "etc/group"), fmt.Sprintf("alice:x:%d:\ndevs:x:2000:alice,j\xfcrgen\n", gid), 0o644)
	m, _ := newTestManager(t, root, nil)
	for _, op := range []*agentv1.UserAction{ua(&agentv1.UserAction_ListUsers{}), ua(&agentv1.UserAction_ListGroups{})} {
		res, err := m.DoUserAction(context.Background(), op)
		if err != nil {
			t.Fatal(err)
		}
		var msg proto.Message = AsUserList(res)
		if AsUserList(res) == nil {
			msg = AsGroupList(res)
		}
		if _, err := proto.Marshal(msg); err != nil {
			t.Fatalf("%T not marshalable: %v", msg, err)
		}
	}
}
