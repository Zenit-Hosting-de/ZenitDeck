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
		{"secret create redacted", "", secretV1, []string{"create Secret/demo"}, 0,
			[]string{"hunter2", "c2VjcmV0", "sha256:"}, []string{"[REDACTED]"}},
		{"secret change hides value and equality oracle", secretV1, secretV2, nil, 1,
			[]string{"hunter2", "correcthorse", "c2VjcmV0", "sha256:"}, nil},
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
	if strings.Contains(out, "hunter2") || strings.Contains(out, "c2VjcmV0") || strings.Contains(out, "sha256:") {
		t.Fatalf("secret not redacted:\n%s", out)
	}
	if !strings.Contains(out, "key: one") || !strings.Contains(out, "[REDACTED]") || strings.Count(out, "---\n") != 2 {
		t.Fatalf("unexpected manifest:\n%s", out)
	}
}

func TestRedactManifestBypasses(t *testing.T) {
	tests := []struct {
		name      string
		manifest  string
		forbidden []string
		contains  []string
	}{
		{
			name: "kind List with nested Secret",
			manifest: `apiVersion: v1
kind: List
metadata:
  annotations:
    kubectl.kubernetes.io/last-applied-configuration: '{"items":[{"kind":"Secret","data":{"pw":"list-ann-secret"}}]}'
items:
  - apiVersion: v1
    kind: Secret
    metadata:
      name: nested-secret
      annotations:
        kubectl.kubernetes.io/last-applied-configuration: '{"data":{"pw":"nested-ann-secret"}}'
        app.example.com/api-token: nested-tok-secret
        helm.sh/hook: pre-install
    data:
      password: nested-data-secret
    stringData:
      key: nested-stringdata-secret
  - apiVersion: v1
    kind: List
    items:
      - kind: Secret
        data:
          deep: deep-list-secret
  - apiVersion: v1
    kind: ConfigMap
    metadata:
      name: keep-cm
    data:
      public: visible-config
`,
			forbidden: []string{"list-ann-secret", "nested-ann-secret", "nested-tok-secret", "nested-data-secret", "nested-stringdata-secret", "deep-list-secret"},
			contains:  []string{"[REDACTED]", "visible-config", "pre-install"},
		},
		{
			name: "SecretList with items omitting kind",
			manifest: `apiVersion: v1
kind: SecretList
items:
  - metadata:
      name: implicit-secret
    data:
      token: implicit-list-secret
`,
			forbidden: []string{"implicit-list-secret"},
			contains:  []string{"[REDACTED]"},
		},
		{
			name: "Secret sensitive annotations redacted",
			manifest: `apiVersion: v1
kind: Secret
metadata:
  name: ann-secret
  annotations:
    kubectl.kubernetes.io/last-applied-configuration: '{"data":{"a":"lac-secret"}}'
    kustomize.config.k8s.io/last-applied-configuration: '{"data":{"a":"kust-secret"}}'
    example.com/private-key: privkey-secret
    example.com/password: pw-ann-secret
    example.com/client-secret: cs-ann-secret
    example.com/authorization: bearer-ann-secret
    example.com/note: safe-note
data:
  token: raw-token-secret
`,
			forbidden: []string{"lac-secret", "kust-secret", "privkey-secret", "pw-ann-secret", "cs-ann-secret", "bearer-ann-secret", "raw-token-secret"},
			contains:  []string{"[REDACTED]", "safe-note"},
		},
		{
			name:      "unparsable YAML never leaked",
			manifest:  "apiVersion: v1\nkind: Secret\ndata:\n  password: unparsable-secret\n  broken: [\n",
			forbidden: []string{"unparsable-secret", "broken:"},
			contains:  []string{"unparsable manifest document redacted"},
		},
		{
			name:      "yaml sequence doc fails closed",
			manifest:  "- kind: Secret\n  data:\n    password: seq-secret\n",
			forbidden: []string{"seq-secret"},
			contains:  []string{"unparsable manifest document redacted"},
		},
		{
			name:      "non-map secret data fails closed",
			manifest:  "apiVersion: v1\nkind: Secret\nmetadata:\n  name: weird\ndata: weird-scalar-secret\n",
			forbidden: []string{"weird-scalar-secret"},
			contains:  []string{"[REDACTED]"},
		},
		{
			name: "case-variant Secret keys and duplicate data fields",
			manifest: `apiVersion: v1
Kind: Secret
Metadata:
  name: case-secret
  Annotations:
    example.com/password: case-ann-secret
Data:
  token: upper-data-secret
data:
  token: lower-data-secret
StringData:
  pw: upper-stringdata-secret
`,
			forbidden: []string{"case-ann-secret", "upper-data-secret", "lower-data-secret", "upper-stringdata-secret"},
			contains:  []string{"[REDACTED]"},
		},
		{
			name: "case-variant List with Items containing Secret",
			manifest: `apiVersion: v1
Kind: List
Items:
  - Kind: Secret
    Data:
      apiKey: nested-case-secret
`,
			forbidden: []string{"nested-case-secret"},
			contains:  []string{"[REDACTED]"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := RedactManifest(tt.manifest)
			changes, _ := DiffManifests("", tt.manifest, 1<<20)
			diffOut := ""
			for _, c := range changes {
				diffOut += c.Diff
			}
			for _, f := range tt.forbidden {
				if strings.Contains(out, f) {
					t.Errorf("RedactManifest leaked %q:\n%s", f, out)
				}
				if strings.Contains(diffOut, f) {
					t.Errorf("DiffManifests leaked %q:\n%s", f, diffOut)
				}
			}
			for _, c := range tt.contains {
				if !strings.Contains(out, c) {
					t.Errorf("RedactManifest missing %q:\n%s", c, out)
				}
			}
		})
	}
}
