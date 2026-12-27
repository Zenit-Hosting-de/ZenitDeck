package accounts

import (
	"strings"
	"testing"
	"time"
)

func TestValidateUnixName(t *testing.T) {
	tests := []struct {
		in string
		ok bool
	}{
		{"deploy", true}, {"_svc", true}, {"a-b_c9", true}, {strings.Repeat("a", 32), true},
		{"", false}, {"Root", false}, {"9user", false}, {"-x", false}, {"a b", false},
		{"a;id", false}, {"user$", false}, {strings.Repeat("a", 33), false}, {"../etc", false},
	}
	for _, tc := range tests {
		if err := ValidateUnixName(tc.in); (err == nil) != tc.ok {
			t.Errorf("ValidateUnixName(%q) = %v", tc.in, err)
		}
	}
}

func TestValidateGECOS(t *testing.T) {
	tests := []struct {
		in string
		ok bool
	}{
		{"", true}, {"Max Mustermann,Raum 1", true}, {"Jürgen", true},
		{"a:b", false}, {"a\nb", false}, {" lead", false}, {strings.Repeat("x", MaxGECOSBytes+1), false},
	}
	for _, tc := range tests {
		if err := ValidateGECOS(tc.in); (err == nil) != tc.ok {
			t.Errorf("ValidateGECOS(%q) = %v", tc.in, err)
		}
	}
}

func TestValidateCreateUser(t *testing.T) {
	c := DefaultConfig()
	uid := func(v uint32) *uint32 { return &v }
	tests := []struct {
		name string
		s    CreateUserSpec
		ok   bool
	}{
		{"minimal", CreateUserSpec{Name: "deploy"}, true},
		{"full", CreateUserSpec{Name: "deploy", UID: uid(1500), Shell: "/bin/bash", Comment: "Deploy", Groups: []string{"docker", "adm"}, CreateHome: true, Sudo: SudoNopasswd}, true},
		{"protected", CreateUserSpec{Name: "root"}, false},
		{"bad name", CreateUserSpec{Name: "De ploy"}, false},
		{"uid too low", CreateUserSpec{Name: "deploy", UID: uid(0)}, false},
		{"uid too high", CreateUserSpec{Name: "deploy", UID: uid(70000)}, false},
		{"shell not allowed", CreateUserSpec{Name: "deploy", Shell: "/tmp/sh"}, false},
		{"shell relative", CreateUserSpec{Name: "deploy", Shell: "bash"}, false},
		{"protected group", CreateUserSpec{Name: "deploy", Groups: []string{"root"}}, false},
		{"duplicate group", CreateUserSpec{Name: "deploy", Groups: []string{"adm", "adm"}}, false},
		{"bad group", CreateUserSpec{Name: "deploy", Groups: []string{"a,b"}}, false},
		{"bad sudo", CreateUserSpec{Name: "deploy", Sudo: SudoMode(9)}, false},
		{"gecos colon", CreateUserSpec{Name: "deploy", Comment: "a:b"}, false},
	}
	for _, tc := range tests {
		if err := c.ValidateCreateUser(tc.s); (err == nil) != tc.ok {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

func TestValidateModifyUser(t *testing.T) {
	c := DefaultConfig()
	str := func(s string) *string { return &s }
	yes := true
	tests := []struct {
		name string
		s    ModifyUserSpec
		ok   bool
	}{
		{"lock", ModifyUserSpec{Name: "deploy", Locked: &yes}, true},
		{"shell", ModifyUserSpec{Name: "deploy", Shell: str("/usr/sbin/nologin")}, true},
		{"groups", ModifyUserSpec{Name: "deploy", AddGroups: []string{"docker"}, RemoveGroups: []string{"adm"}}, true},
		{"nothing", ModifyUserSpec{Name: "deploy"}, false},
		{"protected", ModifyUserSpec{Name: "root", Locked: &yes}, false},
		{"empty shell", ModifyUserSpec{Name: "deploy", Shell: str("")}, false},
		{"add and remove same", ModifyUserSpec{Name: "deploy", AddGroups: []string{"adm"}, RemoveGroups: []string{"adm"}}, false},
		{"remove protected group", ModifyUserSpec{Name: "deploy", RemoveGroups: []string{"root"}}, false},
		{"bad comment", ModifyUserSpec{Name: "deploy", Comment: str("x\x00")}, false},
	}
	for _, tc := range tests {
		if err := c.ValidateModifyUser(tc.s); (err == nil) != tc.ok {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

func TestConfigValidate(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Config)
		ok     bool
	}{
		{"defaults", func(*Config) {}, true},
		{"unknown key type", func(c *Config) { c.AllowedKeyTypes = []string{"ssh-dss"} }, false},
		{"no key types", func(c *Config) { c.AllowedKeyTypes = nil }, false},
		{"weak rsa", func(c *Config) { c.MinRSABits = 1024 }, false},
		{"bad protected user", func(c *Config) { c.ProtectedUsers = []string{"Root"} }, false},
		{"relative shell", func(c *Config) { c.AllowedShells = []string{"bash"} }, false},
		{"dotdot shell", func(c *Config) { c.AllowedShells = []string{"/bin/../tmp/sh"} }, false},
		{"uid range", func(c *Config) { c.MinUID, c.MaxUID = 2000, 1000 }, false},
		{"mfa window too long", func(c *Config) { c.FreshMFAWindow.Duration = time.Hour }, false},
		{"inline above max", func(c *Config) { c.MaxInlineKeys = c.MaxKeysPerUser + 1 }, false},
		{"sweep too often", func(c *Config) { c.ExpirySweepInterval.Duration = time.Second }, false},
	}
	for _, tc := range tests {
		c := DefaultConfig()
		tc.mutate(&c)
		if err := c.Validate(); (err == nil) != tc.ok {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

func TestIsProtectedUserAlwaysProtectsRoot(t *testing.T) {
	c := DefaultConfig()
	c.ProtectedUsers = nil
	if !c.IsProtectedUser("root") {
		t.Fatal("root must always be protected")
	}
	c.ProtectedUsers = []string{"svc"}
	if !c.IsProtectedUser("svc") || c.IsProtectedUser("deploy") {
		t.Fatal("unexpected protected user match")
	}
}
