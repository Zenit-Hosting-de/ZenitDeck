package accounts

import (
	"bytes"
	"encoding/binary"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestValidateName(t *testing.T) {
	tests := []struct {
		name string
		ok   bool
	}{
		{"alice", true},
		{"_svc", true},
		{"a", true},
		{"deploy-01", true},
		{"a_b-c9", true},
		{strings.Repeat("a", 32), true},
		{strings.Repeat("a", 33), false},
		{"", false},
		{"Alice", false},
		{"9lives", false},
		{"-rf", false},
		{"al.ice", false},
		{"al ice", false},
		{"alice$", false},
		{"alice\n", false},
		{"../etc", false},
		{"bøb", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := ValidateName(tt.name); (err == nil) != tt.ok {
				t.Fatalf("ValidateName(%q) = %v, want ok=%v", tt.name, err, tt.ok)
			}
		})
	}
}

func TestValidateComment(t *testing.T) {
	tests := []struct {
		in string
		ok bool
	}{
		{"", true},
		{"Alice Example, Room 4", true},
		{"Jürgen Müller", true},
		{"a:b", false},
		{"a\nb", false},
		{"a\x00b", false},
		{"a\x7f", false},
		{strings.Repeat("x", 257), false},
		{"\xff", false},
	}
	for _, tt := range tests {
		if err := ValidateComment(tt.in); (err == nil) != tt.ok {
			t.Errorf("ValidateComment(%q) = %v, want ok=%v", tt.in, err, tt.ok)
		}
	}
}

func TestValidateExpireDate(t *testing.T) {
	tests := []struct {
		in string
		ok bool
	}{
		{"", true},
		{"2027-01-31", true},
		{"2027-02-30", false},
		{"2027-1-31", false},
		{"-1", false},
		{"0", false},
		{"1960-01-01", false},
	}
	for _, tt := range tests {
		if err := ValidateExpireDate(tt.in); (err == nil) != tt.ok {
			t.Errorf("ValidateExpireDate(%q) = %v, want ok=%v", tt.in, err, tt.ok)
		}
	}
}

func TestValidateHome(t *testing.T) {
	roots := []string{"/home", "/srv/users"}
	tests := []struct {
		in string
		ok bool
	}{
		{"/home/alice", true},
		{"/srv/users/bob", true},
		{"/home", false},
		{"/home/../etc", false},
		{"/etc/alice", false},
		{"home/alice", false},
		{"/home/al ice", false},
		{"/home/a:b", false},
		{"/homework/x", false},
	}
	for _, tt := range tests {
		if err := validateHome(tt.in, roots); (err == nil) != tt.ok {
			t.Errorf("validateHome(%q) = %v, want ok=%v", tt.in, err, tt.ok)
		}
	}
}

func TestValidateSudoCommands(t *testing.T) {
	tests := []struct {
		name string
		cmds []string
		ok   bool
	}{
		{"none", nil, true},
		{"program", []string{"/usr/bin/systemctl"}, true},
		{"with args", []string{"/usr/bin/systemctl restart nginx.service", "/usr/bin/journalctl -u nginx"}, true},
		{"relative", []string{"systemctl"}, false},
		{"wildcard", []string{"/usr/bin/systemctl restart *"}, false},
		{"comma injection", []string{"/bin/true, ALL"}, false},
		{"colon", []string{"/bin/true:x"}, false},
		{"bang", []string{"!/bin/sh"}, false},
		{"newline", []string{"/bin/true\nalice ALL=(ALL) ALL"}, false},
		{"double space", []string{"/bin/echo  x"}, false},
		{"trailing space", []string{"/bin/echo "}, false},
		{"unclean path", []string{"/usr/bin/../bin/sh"}, false},
		{"directory", []string{"/usr/bin/"}, false},
		{"backslash", []string{`/bin/echo \,`}, false},
		{"duplicate", []string{"/bin/true", "/bin/true"}, false},
		{"too long", []string{"/" + strings.Repeat("a", 256)}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := ValidateSudoCommands(tt.cmds); (err == nil) != tt.ok {
				t.Fatalf("err = %v, want ok=%v", err, tt.ok)
			}
		})
	}
}

func TestParseConfig(t *testing.T) {
	tests := []struct {
		name string
		in   string
		ok   bool
	}{
		{"empty", "", true},
		{"null", "null", true},
		{"defaults object", "{}", true},
		{"override", `{"distro":"rhel","commands":{"useradd":"/opt/bin/useradd"},"min_rsa_bits":4096}`, true},
		{"unknown field", `{"distr":"rhel"}`, false},
		{"bad distro", `{"distro":"gentoo"}`, false},
		{"relative command", `{"commands":{"useradd":"useradd"}}`, false},
		{"unknown command", `{"commands":{"sh":"/bin/sh"}}`, false},
		{"bad key type", `{"allowed_key_types":["ssh-dss"]}`, false},
		{"rsa too small", `{"min_rsa_bits":1024}`, false},
		{"ssh_dir with slash", `{"ssh_dir":"a/b"}`, false},
		{"ssh_dir dotdot", `{"ssh_dir":".."}`, false},
		{"home root slash", `{"home_roots":["/"]}`, false},
		{"bad protected name", `{"protected_users":["Root"]}`, false},
		{"trailing data", `{} {}`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseConfig([]byte(tt.in))
			if (err == nil) != tt.ok {
				t.Fatalf("err = %v, want ok=%v", err, tt.ok)
			}
		})
	}
}

func TestDefaultDenyMemberGroups(t *testing.T) {
	cfg := DefaultConfig()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("DefaultConfig().Validate() = %v", err)
	}
	want := []string{"sudo", "wheel", "admin", "docker", "lxd", "kvm", "adm", "root", "shadow", "disk", "libvirt"}
	for _, g := range want {
		if !slices.Contains(cfg.DenyMemberGroups, g) {
			t.Errorf("DefaultConfig().DenyMemberGroups missing %q (got %v)", g, cfg.DenyMemberGroups)
		}
	}
}

func TestParseDatabases(t *testing.T) {
	users := ParsePasswd([]byte("root:x:0:0:root:/root:/bin/bash\n+nis::::::\nbroken:x:1\nbad:x:a:0::/:/bin/sh\nalice:x:1000:1000:A:/home/alice:/bin/bash\r\n"))
	if len(users) != 2 || users[1].Name != "alice" || users[1].UID != 1000 || users[1].Shell != "/bin/bash" {
		t.Fatalf("passwd = %+v", users)
	}
	groups := ParseGroup([]byte("devs:x:2000:bob,alice\nempty:x:2001:\n"))
	if len(groups) != 2 || strings.Join(groups[0].Members, ",") != "alice,bob" || len(groups[1].Members) != 0 {
		t.Fatalf("group = %+v", groups)
	}
	sh := ParseShadow([]byte("a:!$6$x:1:0:99999:7:::\nb:!:1:0:99999:7::20000:\nc:$6$y:1:0:99999:7:::\nd:*:1::::::\n"))
	if !sh["a"].Locked || !sh["a"].HasPassword || sh["a"].ExpireDays != -1 {
		t.Fatalf("a = %+v", sh["a"])
	}
	if !sh["b"].Locked || sh["b"].HasPassword || sh["b"].ExpireDays != 20000 {
		t.Fatalf("b = %+v", sh["b"])
	}
	if sh["c"].Locked || !sh["c"].HasPassword || sh["d"].HasPassword {
		t.Fatalf("c/d = %+v %+v", sh["c"], sh["d"])
	}
	defs := ParseLoginDefs([]byte("# x\nUID_MIN\t500\nUID_MAX 59999\nGID_MIN bogus\nSYS_UID_MAX 499\n"))
	if defs.UIDMin != 500 || defs.UIDMax != 59999 || defs.GIDMin != 1000 || defs.SysUIDMax != 499 {
		t.Fatalf("defs = %+v", defs)
	}
	if !defs.RegularUID(500) || defs.RegularUID(499) || defs.RegularUID(65534) {
		t.Fatal("RegularUID")
	}
}

func TestParseOSRelease(t *testing.T) {
	tests := []struct{ in, want string }{
		{"ID=debian\n", DistroDebian},
		{"ID=ubuntu\nID_LIKE=debian\n", DistroDebian},
		{`ID="rocky"` + "\n" + `ID_LIKE="rhel centos fedora"` + "\n", DistroRHEL},
		{"ID=fedora\n", DistroRHEL},
		{"ID=arch\n", DistroArch},
		{"ID=endeavouros\nID_LIKE=arch\n", DistroArch},
		{"ID=opensuse-leap\nID_LIKE=\"suse opensuse\"\n", ""},
	}
	for _, tt := range tests {
		if got := ParseOSRelease([]byte(tt.in)); got != tt.want {
			t.Errorf("ParseOSRelease(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestLastLogin(t *testing.T) {
	buf := make([]byte, 3*lastlogRecordSize)
	binary.LittleEndian.PutUint32(buf[2*lastlogRecordSize:], 1700000000)
	r := bytes.NewReader(buf)
	if _, ok := LastLogin(r, 1); ok {
		t.Fatal("uid 1 never logged in")
	}
	if got, ok := LastLogin(r, 2); !ok || !got.Equal(time.Unix(1700000000, 0)) {
		t.Fatalf("uid 2 = %v %v", got, ok)
	}
	if _, ok := LastLogin(r, 1000); ok {
		t.Fatal("beyond end of file")
	}
}
