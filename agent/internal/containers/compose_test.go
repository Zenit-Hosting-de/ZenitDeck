package containers

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

func TestComposeUpProtectedOrphan(t *testing.T) {
	tests := []struct {
		name       string
		containers []map[string]any
		doc        string
		wantErr    error
	}{
		{
			name: "protected by name removed as orphan",
			containers: []map[string]any{{
				"Id":     "a1",
				"Names":  []string{"/zenitdeck-agent"},
				"Labels": map[string]string{LabelComposeProject: "web", LabelComposeService: "agent"},
			}},
			doc:     `{"services":{"nginx":{"image":"nginx:1.27"}}}`,
			wantErr: ErrProtected,
		},
		{
			name: "protected by label removed as orphan",
			containers: []map[string]any{{
				"Id":     "a2",
				"Names":  []string{"/db-1"},
				"Labels": map[string]string{LabelComposeProject: "web", LabelComposeService: "db", DefaultProtectedLabel: "true"},
			}},
			doc:     `{"services":{"nginx":{"image":"nginx:1.27"}}}`,
			wantErr: ErrProtected,
		},
		{
			name: "protected container with empty service label",
			containers: []map[string]any{{
				"Id":     "a3",
				"Names":  []string{"/custom"},
				"Labels": map[string]string{LabelComposeProject: "web", DefaultProtectedLabel: "true"},
			}},
			doc:     `{"services":{"nginx":{"image":"nginx:1.27"}}}`,
			wantErr: ErrProtected,
		},
		{
			name: "protected service kept in compose doc",
			containers: []map[string]any{{
				"Id":     "a4",
				"Names":  []string{"/zenitdeck-agent"},
				"Labels": map[string]string{LabelComposeProject: "web", LabelComposeService: "agent"},
			}},
			doc: `{"services":{"agent":{"image":"zenitdeck/agent:1"},"nginx":{"image":"nginx:1.27"}}}`,
		},
		{
			name: "protected container in another project ignored",
			containers: []map[string]any{{
				"Id":     "a5",
				"Names":  []string{"/zenitdeck-agent"},
				"Labels": map[string]string{LabelComposeProject: "other", LabelComposeService: "agent"},
			}},
			doc: `{"services":{"nginx":{"image":"nginx:1.27"}}}`,
		},
		{
			name: "unprotected orphan allowed",
			containers: []map[string]any{{
				"Id":     "a6",
				"Names":  []string{"/web-old-1"},
				"Labels": map[string]string{LabelComposeProject: "web", LabelComposeService: "old"},
			}},
			doc: `{"services":{"nginx":{"image":"nginx:1.27"}}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeEngine(t)
			f.json("GET /containers/json", 200, tt.containers)
			r := &fakeRunner{}
			s := newTestService(t, f, r, nil)
			dir, err := s.ensureProjectDir("web")
			if err != nil {
				t.Fatal(err)
			}
			const origDoc = `{"services":{"orig":{"image":"nginx"}}}`
			if err := writeFileAtomic(filepath.Join(dir, ComposeFileName), []byte(origDoc)); err != nil {
				t.Fatal(err)
			}
			_, err = s.ComposeUp(ctx, &agentv1.ComposeUp{Project: "web", ComposeYaml: tt.doc}, nil)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("err = %v, want %v", err, tt.wantErr)
				}
				if len(r.calls) != 0 {
					t.Fatalf("compose ran unexpectedly: %v", r.calls)
				}
				if b, rerr := os.ReadFile(filepath.Join(dir, ComposeFileName)); rerr != nil || string(b) != origDoc {
					t.Fatalf("compose file modified on rejected up: %q, %v", b, rerr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if len(r.calls) != 1 {
				t.Fatalf("expected 1 compose call, got %d", len(r.calls))
			}
		})
	}
}

func TestComposeUpEngineListErrorFailsClosed(t *testing.T) {
	f := newFakeEngine(t)
	f.json("GET /containers/json", 500, map[string]string{"message": "engine down"})
	r := &fakeRunner{}
	s := newTestService(t, f, r, nil)
	if _, err := s.ComposeUp(ctx, &agentv1.ComposeUp{Project: "web", ComposeYaml: `{"services":{"nginx":{"image":"nginx:1.27"}}}`}, nil); err == nil {
		t.Fatal("expected error when container listing fails")
	}
	if len(r.calls) != 0 {
		t.Fatal("compose ran despite engine list failure")
	}
}

func TestCheckComposeHostPathsNestedAndDockerfileSymlinks(t *testing.T) {
	base := t.TempDir()
	project := filepath.Join(base, "compose/shop")
	etc := filepath.Join(base, "etc")
	for _, d := range []string{filepath.Join(project, "dir"), filepath.Join(project, "ctx"), etc} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(etc, filepath.Join(project, "dir/evil")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(etc, "Dockerfile"), []byte("FROM scratch\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(etc, "Dockerfile"), filepath.Join(project, "ctx/Dockerfile")); err != nil {
		t.Fatal(err)
	}
	pol := ComposePolicy{AllowBuild: true, DeniedHostPaths: []string{etc}}
	sock := filepath.Join(base, "docker.sock")

	tests := []struct {
		name string
		doc  string
	}{
		{
			name: "nested relative symlink bind",
			doc:  `{"services":{"a":{"image":"x","volumes":["dir/evil:/x"]}}}`,
		},
		{
			name: "build dockerfile symlink inside context",
			doc:  `{"services":{"a":{"build":{"context":"./ctx","dockerfile":"Dockerfile"}}}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := CheckComposePolicy([]byte(tt.doc), pol, project, sock); err != nil {
				t.Fatalf("lexical check failed: %v", err)
			}
			var pe *PolicyError
			if err := CheckComposeHostPaths([]byte(tt.doc), pol, project, sock); !errors.As(err, &pe) {
				t.Fatalf("err = %v, want *PolicyError", err)
			}
		})
	}
}
