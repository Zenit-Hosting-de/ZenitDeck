package helm

import (
	"strings"
	"testing"
)

const cmV1 = `# Source: demo/templates/cm.yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: demo
data:
  key: one
`

const cmV2 = `apiVersion: v1
kind: ConfigMap
metadata:
  name: demo
data:
  key: two
`

const secretV1 = `apiVersion: v1
kind: Secret
metadata:
  name: demo
stringData:
  password: hunter2
data:
  token: c2VjcmV0
`

const secretV2 = `apiVersion: v1
kind: Secret
metadata:
  name: demo
stringData:
  password: correcthorse
data:
  token: c2VjcmV0
`

const svc = `apiVersion: v1
kind: Service
metadata:
  name: demo
spec:
  ports: [{port: 80}]
`

func TestDiffManifests(t *testing.T) {
	join := func(docs ...string) string { return strings.Join(docs, "\n---\n") }
	tests := []struct {
		name      string
		old, new  string
		want      []string // action kind/name
		unchanged int
		forbidden []string
		contains  []string
	}{
		{"install", "", join(cmV1, svc), []string{"create ConfigMap/demo", "create Service/demo"}, 0, nil, []string{"+kind: ConfigMap"}},
		{"no change (comments, formatting)", cmV1, cmV2[:0] + strings.ReplaceAll(cmV1, "# Source: demo/templates/cm.yaml\n", ""), nil, 1, nil, nil},
		{"update", join(cmV1, svc), join(cmV2, svc), []string{"update ConfigMap/demo"}, 1, nil, []string{"-  key: one", "+  key: two"}},
		{"delete", join(cmV1, svc), cmV1, []string{"delete Service/demo"}, 1, nil, nil},
		{"secret change redacted", secretV1, secretV2, []string{"update Secret/demo"}, 0,
			[]string{"hunter2", "correcthorse", "c2VjcmV0"}, []string{"(redacted, sha256:"}},
		{"secret unchanged", secretV1, secretV1, nil, 1, nil, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			changes, unchanged := DiffManifests(tt.old, tt.new, 1<<20)
			var got []string
			all := ""
			for _, c := range changes {
				got = append(got, string(c.Action)+" "+c.Kind+"/"+c.Name)
				all += c.Diff
			}
			if strings.Join(got, ",") != strings.Join(tt.want, ",") || unchanged != tt.unchanged {
				t.Fatalf("got %v (unchanged %d), want %v (unchanged %d)\n%s", got, unchanged, tt.want, tt.unchanged, all)
			}
			for _, f := range tt.forbidden {
				if strings.Contains(all, f) {
					t.Errorf("diff contains %q:\n%s", f, all)
				}
			}
			for _, c := range tt.contains {
				if !strings.Contains(all, c) {
					t.Errorf("diff lacks %q:\n%s", c, all)
				}
			}
		})
	}
}

func TestDiffTruncated(t *testing.T) {
	big := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: big\ndata:\n"
	for i := range 2000 {
		big += "  k" + strings.Repeat("x", i%7) + string(rune('a'+i%26)) + string(rune('a'+i/26%26)) + ": v\n"
	}
	changes, _ := DiffManifests("", big, 2048)
	if len(changes) != 1 || !changes[0].DiffTruncated || len(changes[0].Diff) > 2048 {
		t.Fatalf("diff not truncated: %d bytes, truncated=%v", len(changes[0].Diff), changes[0].DiffTruncated)
	}
}

func TestRedactManifest(t *testing.T) {
	out := RedactManifest(cmV1 + "\n---\n" + secretV1)
	if strings.Contains(out, "hunter2") || strings.Contains(out, "c2VjcmV0") {
		t.Fatalf("secret not redacted:\n%s", out)
	}
	if !strings.Contains(out, "key: one") || strings.Count(out, "---\n") != 2 {
		t.Fatalf("unexpected manifest:\n%s", out)
	}
}
