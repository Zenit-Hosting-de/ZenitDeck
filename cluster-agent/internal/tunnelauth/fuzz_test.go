package tunnelauth

import (
	"strings"
	"testing"
	"unicode"

	clusteragentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/clusteragent/v1"
)

// FuzzValidateImpersonation checks that every accepted impersonation is a
// ZenitDeck identity that is safe to put into HTTP headers: never a system:
// identity, no separators or control characters, bounded size.
func FuzzValidateImpersonation(f *testing.F) {
	f.Add(false, "zenitdeck:user:alice", "zenitdeck:role:admin", "zenitdeck:authenticated")
	f.Add(false, "system:admin", "system:masters", "")
	f.Add(true, "", "", "")
	f.Add(true, "zenitdeck:user:bob", "", "")
	f.Add(false, "zenitdeck:user:a\r\nImpersonate-User: system:admin", "zenitdeck:x,system:masters", "")
	f.Add(false, "zenitdeck:user:alice", "zenitdeck:role:admin", "zenitdeck:role:admin")
	f.Fuzz(func(t *testing.T, background bool, user, g1, g2 string) {
		var groups []string
		for _, g := range []string{g1, g2} {
			if g != "" {
				groups = append(groups, g)
			}
		}
		h := &clusteragentv1.TunnelHeader{ReadOnlyBackground: background, ImpersonateUser: user, ImpersonateGroups: groups}
		if validateImpersonation(h) != nil {
			return
		}
		if background {
			if user != "" || len(groups) > 0 {
				t.Fatal("background access with impersonation accepted")
			}
			return
		}
		check := func(kind, v, prefix string) {
			if !strings.HasPrefix(v, prefix) || strings.HasPrefix(v, "system:") || len(v) > 256 {
				t.Fatalf("%s %q accepted", kind, v)
			}
			for _, r := range v {
				if r > unicode.MaxASCII || unicode.IsSpace(r) || unicode.IsControl(r) || r == ',' {
					t.Fatalf("%s %q with unsafe character accepted", kind, v)
				}
			}
		}
		check("user", user, "zenitdeck:user:")
		for _, g := range groups {
			check("group", g, "zenitdeck:")
		}
		if len(groups) == 2 && groups[0] == groups[1] {
			t.Fatal("duplicate groups accepted")
		}
	})
}
