package accounts

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// The parsers below read files that other local users (or a compromised
// package) may influence. They must never panic and must only return
// entries whose fields cannot smuggle separators into later rendering.

func FuzzParsePasswd(f *testing.F) {
	f.Add([]byte("root:x:0:0:root:/root:/bin/bash\nalice:x:1000:1000:Alice,,,:/home/alice:/bin/bash\n"))
	f.Add([]byte("+nis::::::\n-bad\n#comment\n\nbob:x:4294967295:1:b:/home/bob:/bin/sh\r\n"))
	f.Add([]byte("x:x:-1:0::/:/\nx:x:1:1:::\n" + strings.Repeat("a", 70000) + "\nz:x:2:2::/:/bin/sh\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		for _, e := range ParsePasswd(data) {
			if e.Name == "" || strings.ContainsAny(e.Name, ":\n") {
				t.Fatalf("invalid name %q", e.Name)
			}
			for _, s := range []string{e.Comment, e.Home, e.Shell} {
				if strings.ContainsAny(s, ":\n") {
					t.Fatalf("field with separator %q", s)
				}
			}
		}
	})
}

func FuzzParseGroup(f *testing.F) {
	f.Add([]byte("root:x:0:\nsudo:x:27:alice,bob\nusers:x:100: carol , ,dave\n"))
	f.Add([]byte("g::1:\n:x:2:a\ng:x:notanumber:a\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		for _, g := range ParseGroup(data) {
			if g.Name == "" || strings.ContainsAny(g.Name, ":\n") {
				t.Fatalf("invalid group name %q", g.Name)
			}
			if !slices.IsSorted(g.Members) {
				t.Fatalf("members not sorted: %v", g.Members)
			}
			for _, m := range g.Members {
				if m == "" || strings.ContainsAny(m, ",:\n") || strings.TrimSpace(m) != m {
					t.Fatalf("invalid member %q", m)
				}
			}
		}
	})
}

func FuzzParseShadow(f *testing.F) {
	f.Add([]byte("root:!$6$abc:19000:0:99999:7:::\nalice:*:19000:0:99999:7::20000:\nbob::1:2:3:4:5:-5:\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		for name, e := range ParseShadow(data) {
			if name == "" || name != e.Name {
				t.Fatalf("bad key %q for %q", name, e.Name)
			}
			if e.ExpireDays < -1 {
				t.Fatalf("expire %d", e.ExpireDays)
			}
		}
	})
}

func FuzzParseShells(f *testing.F) {
	f.Add([]byte("# /etc/shells\n/bin/sh\n/bin/bash\n  /usr/bin/zsh  \nrelative\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		for _, s := range ParseShells(data) {
			if !strings.HasPrefix(s, "/") || strings.TrimSpace(s) != s || strings.Contains(s, "\n") {
				t.Fatalf("invalid shell %q", s)
			}
		}
	})
}

func FuzzParseLoginDefs(f *testing.F) {
	f.Add([]byte("UID_MIN 1000\nUID_MAX 60000\nGID_MIN\t500\nSYS_UID_MAX 999\n"))
	f.Add([]byte("UID_MIN 70000\nUID_MAX 1\nGID_MIN 0\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		d := ParseLoginDefs(data)
		if d.UIDMin == 0 || d.UIDMin > d.UIDMax || d.GIDMin == 0 || d.GIDMin > d.GIDMax {
			t.Fatalf("inconsistent ranges %+v", d)
		}
	})
}

func FuzzParseOSRelease(f *testing.F) {
	f.Add([]byte("ID=ubuntu\nID_LIKE=debian\n"))
	f.Add([]byte("ID=\"rocky\"\nID_LIKE=\"rhel centos fedora\"\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		switch d := ParseOSRelease(data); d {
		case "", DistroDebian, DistroRHEL, DistroArch:
		default:
			t.Fatalf("unexpected distro %q", d)
		}
	})
}

func FuzzParseSudoers(f *testing.F) {
	f.Add("alice", "# Managed by ZenitDeck\nalice ALL=(ALL:ALL) ALL\n")
	f.Add("bob", "bob ALL=(ALL:ALL) NOPASSWD: /usr/bin/systemctl restart nginx, /bin/true\n")
	f.Add("bob", "bob ALL=(ALL:ALL) /bin/*, ALL\n")
	f.Fuzz(func(t *testing.T, user, content string) {
		level, cmds := ParseSudoers(user, content)
		if len(cmds) > 0 {
			if err := ValidateSudoCommands(cmds); err != nil {
				t.Fatalf("parsed commands fail validation: %v", err)
			}
			if level != agentv1.SudoLevel_SUDO_LEVEL_FULL && level != agentv1.SudoLevel_SUDO_LEVEL_NOPASSWD {
				t.Fatalf("commands with level %v", level)
			}
		}
	})
}

func FuzzValidateSudoCommand(f *testing.F) {
	f.Add("/usr/bin/systemctl restart nginx")
	f.Add("/bin/../bin/sh")
	f.Add("/usr/bin/foo  bar")
	f.Fuzz(func(t *testing.T, c string) {
		if ValidateSudoCommand(c) != nil {
			return
		}
		// Accepted commands carry no sudoers meta characters and no line
		// breaks, so they cannot widen the rule they are rendered into.
		if strings.ContainsAny(c, "*?[]!,:\\\"#\n\r\t") {
			t.Fatalf("meta character accepted in %q", c)
		}
	})
}

// FuzzKeyFile checks that ParseKeyFile never panics and that rendering a
// managed block keeps all foreign bytes and is idempotent.
func FuzzKeyFile(f *testing.F) {
	f.Add([]byte("ssh-ed25519 AAAA foreign\n"))
	f.Add([]byte("a\n" + BeginMarker + "\nold\n" + EndMarker + "\nb\n"))
	f.Add([]byte(BeginMarker + "\r\n" + EndMarker))
	f.Add([]byte("no newline at end"))
	f.Add([]byte(BeginMarker + "\nssh-ed25519 " + fuzzKey + " c\xff\n" + EndMarker + "\n"))
	f.Add([]byte(EndMarker + "\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		kf, err := ParseKeyFile(data)
		if err != nil {
			return
		}
		// The keys are sent to the panel: they must always be marshalable
		// (proto3 strings must be valid UTF-8), whatever the user wrote.
		for _, k := range append(kf.ManagedKeys(), kf.ForeignKeys()...) {
			if _, err := proto.Marshal(k); err != nil {
				t.Fatalf("key not marshalable: %v", err)
			}
		}
		lines := []string{"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl test"}
		out := kf.Render(lines)
		if !bytes.HasPrefix(out, kf.Before) || !bytes.HasSuffix(out, kf.After) {
			t.Fatalf("foreign content not preserved")
		}
		kf2, err := ParseKeyFile(out)
		if err != nil {
			t.Fatalf("rendered file does not parse: %v", err)
		}
		if !kf2.HasBlock || !slices.Equal(kf2.Managed, append([]string{blockNote}, lines...)) {
			t.Fatalf("managed block not read back: %q", kf2.Managed)
		}
		if !bytes.Equal(kf2.Render(lines), out) {
			t.Fatalf("render not idempotent")
		}
		// Removing the block keeps the foreign content.
		removed := kf2.Render(nil)
		kf3, err := ParseKeyFile(removed)
		if err != nil || kf3.HasBlock {
			t.Fatalf("block removal failed: %v", err)
		}
	})
}

func FuzzValidateOptions(f *testing.F) {
	f.Add("from=10.0.0.0/8,!10.1.0.0/16", "command=/usr/bin/true", "no-pty")
	f.Add("from=*.example.com", "no-port-forwarding", "no-X11-forwarding")
	f.Add(`command=echo "x"`, "from=", "x")
	f.Fuzz(func(t *testing.T, a, b, c string) {
		out, err := ValidateOptions([]string{a, b, c}, true)
		if err != nil {
			return
		}
		for _, o := range out {
			if strings.ContainsAny(o, "\n\r\x00") {
				t.Fatalf("option with line break: %q", o)
			}
			// Quoted values must contain exactly the two enclosing quotes.
			if n := strings.Count(o, `"`); n != 0 && n != 2 {
				t.Fatalf("unbalanced quotes in %q", o)
			}
		}
	})
}

func FuzzValidatePathAndHome(f *testing.F) {
	f.Add("/home/alice")
	f.Add("/home/../etc")
	f.Add("/home")
	f.Add("/homeevil/x")
	f.Fuzz(func(t *testing.T, p string) {
		if validateHome(p, []string{"/home"}) != nil {
			return
		}
		if !strings.HasPrefix(p, "/home/") || strings.Contains(p, "/../") || strings.HasSuffix(p, "/..") {
			t.Fatalf("home %q accepted outside /home", p)
		}
	})
}

func FuzzParseConfig(f *testing.F) {
	f.Add([]byte(`{}`))
	f.Add([]byte(`{"home_roots":["/home"],"max_keys":10}`))
	f.Add([]byte(`null`))
	f.Fuzz(func(t *testing.T, raw []byte) {
		cfg, err := ParseConfig(raw)
		if err != nil {
			return
		}
		if err := cfg.Validate(); err != nil {
			t.Fatalf("accepted config fails validation: %v", err)
		}
	})
}

// TestParsePasswdLongLine: an overlong line (e.g. a huge GECOS field) must
// not end the parse and hide the accounts listed after it.
func TestParsePasswdLongLine(t *testing.T) {
	data := []byte("root:x:0:0::/root:/bin/sh\nevil:x:1001:1001:" + strings.Repeat("A", 2<<20) +
		":/home/evil:/bin/sh\nalice:x:1000:1000::/home/alice:/bin/bash\n")
	var names []string
	for _, e := range ParsePasswd(data) {
		names = append(names, e.Name)
	}
	if !slices.Equal(names, []string{"root", "evil", "alice"}) {
		t.Fatalf("got %v", names)
	}
}

const fuzzKey = "AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl"

// TestManagedKeysUntrustedContent: the managed block lives in a file the
// account owner can edit. Whatever is written there must yield keys that
// can be marshaled and that carry no control characters.
func TestManagedKeysUntrustedContent(t *testing.T) {
	data := []byte(BeginMarker + "\n" +
		"ssh-ed25519 " + fuzzKey + " bad\xff\xfeutf8\n" +
		`from="10.0.0.1\xff" ssh-ed25519 ` + fuzzKey + " x\n" +
		"ssh-ed25519 " + fuzzKey + " esc\x1b[31m\n" +
		EndMarker + "\n")
	kf, err := ParseKeyFile(data)
	if err != nil {
		t.Fatal(err)
	}
	keys := kf.ManagedKeys()
	if len(keys) != 3 {
		t.Fatalf("got %d keys", len(keys))
	}
	for _, k := range keys {
		if _, err := proto.Marshal(k); err != nil {
			t.Fatalf("key %q not marshalable: %v", k.GetComment(), err)
		}
		if !printable(k.GetComment()) {
			t.Fatalf("comment %q not printable", k.GetComment())
		}
		for _, o := range k.GetOptions() {
			if !printable(o) {
				t.Fatalf("option %q not printable", o)
			}
		}
	}
}
