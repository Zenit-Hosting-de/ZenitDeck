package containers

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

var ctx = context.Background()

func TestDetect(t *testing.T) {
	tests := []struct {
		name        string
		version     any
		info        any
		runnerErr   error
		cfgRuntime  string
		wantRuntime string
		wantRootles bool
		wantCompose bool
	}{
		{"docker", map[string]any{"Version": "27.3.1", "ApiVersion": "1.47", "Os": "linux", "Arch": "amd64", "Components": []any{map[string]any{"Name": "Engine"}}},
			map[string]any{"Containers": 3, "ContainersRunning": 2, "Images": 5, "Driver": "overlay2", "SecurityOptions": []string{"name=seccomp"}}, nil, RuntimeAuto, RuntimeDocker, false, true},
		{"podman rootless", map[string]any{"Version": "5.2.0", "Components": []any{map[string]any{"Name": "Podman Engine"}}},
			map[string]any{"SecurityOptions": []string{"name=rootless"}}, nil, RuntimeAuto, RuntimePodman, true, true},
		{"compose missing", map[string]any{"Version": "27"}, map[string]any{}, errors.New("not found"), RuntimeAuto, RuntimeDocker, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeEngine(t)
			f.json("GET /version", 200, tt.version)
			f.json("GET /info", 200, tt.info)
			r := &fakeRunner{out: "2.29.7\n", err: tt.runnerErr}
			s := newTestService(t, f, r, func(c *Config) { c.Runtime = tt.cfgRuntime })
			info, err := s.Detect(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if !info.Available || info.Runtime != tt.wantRuntime || info.Rootless != tt.wantRootles || info.ComposeAvailable != tt.wantCompose {
				t.Fatalf("info = %v", info)
			}
			if tt.wantCompose && info.ComposeVersion != "2.29.7" {
				t.Fatalf("compose version %q", info.ComposeVersion)
			}
			want := []string{"docker", "compose", "version", "--short"}
			if tt.wantRuntime == RuntimePodman {
				want[0] = "podman"
			}
			if !slices.Equal(r.calls[0].argv, want) {
				t.Fatalf("argv = %v", r.calls[0].argv)
			}
			if !slices.Contains(r.calls[0].env, "DOCKER_HOST=unix://"+f.socket) {
				t.Fatalf("env = %v", r.calls[0].env)
			}
		})
	}
}

func TestDetectUnavailable(t *testing.T) {
	s, err := New(Config{SocketPath: "/nonexistent/zd.sock", ComposeDir: t.TempDir()}, &fakeRunner{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	info, err := s.Detect(ctx)
	if err != nil || info.Available || info.Error == "" {
		t.Fatalf("info = %v, err = %v", info, err)
	}
}

func containersFixture() []map[string]any {
	return []map[string]any{
		{"Id": "aaa111", "Names": []string{"/web-1"}, "Image": "nginx", "State": "running", "Status": "Up", "Created": 1700000000,
			"Labels": map[string]string{LabelComposeProject: "web", LabelComposeService: "nginx"},
			"Ports":  []any{map[string]any{"IP": "0.0.0.0", "PrivatePort": 80, "PublicPort": 8080, "Type": "tcp"}}},
		{"Id": "bbb222", "Names": []string{"/zenitdeck-agent-helper"}, "Image": "x", "State": "running", "Labels": map[string]string{}},
		{"Id": "ccc333", "Names": []string{"/db"}, "Image": "postgres", "State": "exited", "Labels": map[string]string{DefaultProtectedLabel: "true"}},
		{"Id": "ddd444", "Names": []string{"/worker"}, "Image": "x", "State": "exited", "Labels": map[string]string{LabelComposeProject: "web", LabelComposeService: "worker"}},
	}
}

func TestListContainers(t *testing.T) {
	f := newFakeEngine(t)
	f.json("GET /containers/json", 200, containersFixture())
	s := newTestService(t, f, nil, nil)
	l, err := s.ListContainers(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, c := range l.Containers {
		got[c.Names[0]] = c.Protected
	}
	want := map[string]bool{"web-1": false, "zenitdeck-agent-helper": true, "db": true, "worker": false}
	if d := cmp.Diff(want, got); d != "" {
		t.Fatal(d)
	}
	if c := l.Containers[0]; c.ComposeProject != "web" || c.Ports[0].PublicPort != 8080 || c.Created.AsTime().Unix() != 1700000000 {
		t.Fatalf("container = %v", c)
	}
	if r := f.seen("GET /containers/json"); len(r) != 1 || !strings.Contains(r[0], "all=1") {
		t.Fatalf("requests = %v", r)
	}
}

func inspectFixture(name string, labels map[string]string, tty bool) map[string]any {
	return map[string]any{
		"Id": "abc123def456", "Name": "/" + name, "Created": "2024-05-01T10:00:00.5Z", "Image": "sha256:1",
		"State":           map[string]any{"Status": "running", "StartedAt": "2024-05-01T10:00:01Z", "FinishedAt": "0001-01-01T00:00:00Z", "Health": map[string]any{"Status": "healthy"}},
		"Config":          map[string]any{"Image": "nginx", "Labels": labels, "Env": []string{"PATH=/bin", "DB_PASSWORD=topsecret"}, "Tty": tty, "Cmd": []string{"nginx", "-g", "daemon off;"}},
		"HostConfig":      map[string]any{"Privileged": false, "NetworkMode": "bridge", "RestartPolicy": map[string]any{"Name": "always"}},
		"Mounts":          []any{map[string]any{"Type": "volume", "Name": "data", "Source": "/var/lib/docker/volumes/data", "Destination": "/data", "RW": true}},
		"NetworkSettings": map[string]any{"Networks": map[string]any{"web_default": map[string]any{}, "bridge": map[string]any{}}},
	}
}

func TestInspectContainerHidesEnvValues(t *testing.T) {
	f := newFakeEngine(t)
	f.json("GET /containers/web/json", 200, inspectFixture("web", nil, false))
	s := newTestService(t, f, nil, nil)
	d, err := s.InspectContainer(ctx, "web")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(d.String(), "topsecret") {
		t.Fatal("inspect result leaks environment values")
	}
	if !slices.Equal(d.EnvNames, []string{"PATH", "DB_PASSWORD"}) || d.Health != "healthy" || d.FinishedAt != nil ||
		!slices.Equal(d.Networks, []string{"bridge", "web_default"}) || d.RestartPolicy != "always" {
		t.Fatalf("details = %v", d)
	}
}

func TestControlContainer(t *testing.T) {
	tests := []struct {
		name     string
		cname    string
		labels   map[string]string
		op       agentv1.ContainerOperation
		force    bool
		timeout  uint32
		status   int
		wantReq  string
		wantErr  string
		wantGone bool
	}{
		{"start", "web", nil, agentv1.ContainerOperation_CONTAINER_OPERATION_START, false, 0, 204, "POST /containers/abc123def456/start", "", false},
		{"start already running", "web", nil, agentv1.ContainerOperation_CONTAINER_OPERATION_START, false, 0, 304, "POST /containers/abc123def456/start", "", false},
		{"stop default timeout", "web", nil, agentv1.ContainerOperation_CONTAINER_OPERATION_STOP, false, 0, 204, "POST /containers/abc123def456/stop?t=10", "", false},
		{"restart timeout", "web", nil, agentv1.ContainerOperation_CONTAINER_OPERATION_RESTART, false, 30, 204, "POST /containers/abc123def456/restart?t=30", "", false},
		{"remove force", "web", nil, agentv1.ContainerOperation_CONTAINER_OPERATION_REMOVE, true, 0, 204, "DELETE /containers/abc123def456?force=1", "", true},
		{"engine error", "web", nil, agentv1.ContainerOperation_CONTAINER_OPERATION_RESTART, false, 0, 500, "", "boom", false},
		{"protected by name", "zenitdeck-agent", nil, agentv1.ContainerOperation_CONTAINER_OPERATION_STOP, false, 0, 204, "", "protected", false},
		{"protected by label", "db", map[string]string{DefaultProtectedLabel: "true"}, agentv1.ContainerOperation_CONTAINER_OPERATION_REMOVE, true, 0, 204, "", "protected", false},
		{"label value mismatch", "db", map[string]string{DefaultProtectedLabel: "false"}, agentv1.ContainerOperation_CONTAINER_OPERATION_STOP, false, 0, 204, "POST /containers/abc123def456/stop", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeEngine(t)
			f.json("GET /containers/x/json", 200, inspectFixture(tt.cname, tt.labels, false))
			f.json("GET /containers/abc123def456/json", 200, inspectFixture(tt.cname, tt.labels, false))
			for _, p := range []string{"POST /containers/abc123def456/start", "POST /containers/abc123def456/stop", "POST /containers/abc123def456/restart", "DELETE /containers/abc123def456"} {
				if tt.status >= 400 {
					f.json(p, tt.status, map[string]string{"message": "boom"})
				} else {
					f.json(p, tt.status, nil)
				}
			}
			s := newTestService(t, f, nil, nil)
			d, err := s.ControlContainer(ctx, &agentv1.ControlContainer{Id: "x", Op: tt.op, Force: tt.force, TimeoutSeconds: tt.timeout})
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				if tt.wantErr == "protected" && (len(f.seen("POST")) > 0 || len(f.seen("DELETE")) > 0) {
					t.Fatal("protected container was changed")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if d.Removed != tt.wantGone {
				t.Fatalf("removed = %v", d.Removed)
			}
			method, _, _ := strings.Cut(tt.wantReq, " ")
			if r := f.seen(method + " /containers/abc123def456"); len(r) != 1 || !strings.HasPrefix(r[0], tt.wantReq) {
				t.Fatalf("requests = %v, want %q", r, tt.wantReq)
			}
		})
	}
}

func TestImages(t *testing.T) {
	f := newFakeEngine(t)
	f.json("GET /images/json", 200, []any{
		map[string]any{"Id": "sha256:1", "RepoTags": []string{"nginx:1.27"}, "Size": 100, "Created": 1700000000, "Containers": 2},
		map[string]any{"Id": "sha256:2", "RepoTags": []string{"<none>:<none>"}, "Size": 5, "Containers": -1},
	})
	f.handle("POST /images/create", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("fromImage") == "bad:1" {
			_, _ = io.WriteString(w, `{"status":"Pulling"}`+"\n"+`{"errorDetail":{"message":"manifest unknown"},"error":"manifest unknown"}`+"\n")
			return
		}
		_, _ = io.WriteString(w, `{"status":"Pulling from library/nginx","id":"1.27"}`+"\n"+`{"status":"Digest: sha256:abc"}`+"\n"+`{"status":"Status: Downloaded newer image for nginx:1.27"}`+"\n")
	})
	f.json("DELETE /images/nginx:1.27", 200, []any{map[string]string{"Untagged": "nginx:1.27"}, map[string]string{"Deleted": "sha256:1"}})
	f.json("DELETE /images/ghcr.io/a/b:1", 200, []any{map[string]string{"Untagged": "ghcr.io/a/b:1"}})
	f.json("POST /images/prune", 200, map[string]any{"ImagesDeleted": []any{map[string]string{"Deleted": "sha256:2"}}, "SpaceReclaimed": 5})
	f.json("GET /containers/json", 200, []any{})
	s := newTestService(t, f, nil, nil)

	l, err := s.ListImages(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Images) != 2 || l.Images[0].Dangling || !l.Images[1].Dangling || len(l.Images[1].RepoTags) != 0 {
		t.Fatalf("images = %v", l)
	}

	var prog []string
	res, err := s.PullImage(ctx, &agentv1.PullImage{Ref: "nginx:1.27", Platform: "linux/amd64"}, func(m string) { prog = append(prog, m) })
	if err != nil || res.Digest != "sha256:abc" || !strings.Contains(res.Status, "Downloaded") || len(prog) == 0 {
		t.Fatalf("pull = %v, %v, progress %v", res, err, prog)
	}
	if r := f.seen("POST /images/create"); !strings.Contains(r[0], "platform=linux%2Famd64") {
		t.Fatalf("requests = %v", r)
	}
	if _, err := s.PullImage(ctx, &agentv1.PullImage{Ref: "bad:1"}, nil); err == nil || !strings.Contains(err.Error(), "manifest unknown") {
		t.Fatalf("pull error = %v", err)
	}

	rm, err := s.RemoveImage(ctx, &agentv1.RemoveImage{Ref: "nginx:1.27"})
	if err != nil || !slices.Equal(rm.Deleted, []string{"sha256:1"}) {
		t.Fatalf("remove = %v, %v", rm, err)
	}
	if _, err := s.RemoveImage(ctx, &agentv1.RemoveImage{Ref: "ghcr.io/a/b:1", Force: true}); err != nil {
		t.Fatal(err)
	}
	if r := f.seen("DELETE /images/ghcr.io"); len(r) != 1 || !strings.Contains(r[0], "force=1") {
		t.Fatalf("requests = %v", r)
	}

	pr, err := s.PruneImages(ctx, true)
	if err != nil || pr.SpaceReclaimedBytes != 5 {
		t.Fatalf("prune = %v, %v", pr, err)
	}
	if r := f.seen("POST /images/prune"); !strings.Contains(r[0], "dangling%22%3A%5B%22true") {
		t.Fatalf("requests = %v", r)
	}
}

func TestRemoveImageUsedByProtected(t *testing.T) {
	f := newFakeEngine(t)
	f.json("GET /containers/json", 200, containersFixture()[1:2])
	s := newTestService(t, f, nil, nil)
	_, err := s.RemoveImage(ctx, &agentv1.RemoveImage{Ref: "x", Force: true})
	if !errors.Is(err, ErrProtected) || len(f.seen("DELETE")) != 0 {
		t.Fatalf("err = %v", err)
	}
}

func TestNetworksVolumes(t *testing.T) {
	f := newFakeEngine(t)
	f.json("GET /networks", 200, []any{map[string]any{"Id": "n1", "Name": "bridge", "Driver": "bridge", "Scope": "local"}})
	f.json("GET /volumes", 200, map[string]any{"Volumes": []any{map[string]any{"Name": "data", "Driver": "local", "CreatedAt": "2024-01-01T00:00:00Z"}}})
	s := newTestService(t, f, nil, nil)
	n, err := s.ListNetworks(ctx)
	if err != nil || len(n.Networks) != 1 || n.Networks[0].Name != "bridge" {
		t.Fatalf("networks = %v, %v", n, err)
	}
	v, err := s.ListVolumes(ctx)
	if err != nil || len(v.Volumes) != 1 || v.Volumes[0].Created == nil {
		t.Fatalf("volumes = %v, %v", v, err)
	}
}

func TestStats(t *testing.T) {
	f := newFakeEngine(t)
	f.json("GET /containers/json", 200, containersFixture()[:1])
	f.json("GET /containers/aaa111/stats", 200, map[string]any{
		"id": "aaa111", "name": "/web-1",
		"cpu_stats":    map[string]any{"cpu_usage": map[string]any{"total_usage": 300}, "system_cpu_usage": 2000, "online_cpus": 2},
		"precpu_stats": map[string]any{"cpu_usage": map[string]any{"total_usage": 100}, "system_cpu_usage": 1000},
		"memory_stats": map[string]any{"usage": 1000, "limit": 4000, "stats": map[string]any{"inactive_file": 200}},
		"networks":     map[string]any{"eth0": map[string]any{"rx_bytes": 10, "tx_bytes": 20}, "eth1": map[string]any{"rx_bytes": 1, "tx_bytes": 2}},
		"blkio_stats":  map[string]any{"io_service_bytes_recursive": []any{map[string]any{"op": "Read", "value": 7}, map[string]any{"op": "write", "value": 9}}},
		"pids_stats":   map[string]any{"current": 4},
	})
	s := newTestService(t, f, nil, nil)
	l, err := s.Stats(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := &agentv1.ContainerStats{Id: "aaa111", Name: "web-1", CpuPercent: 40, MemoryUsageBytes: 800, MemoryLimitBytes: 4000,
		NetworkRxBytes: 11, NetworkTxBytes: 22, BlockReadBytes: 7, BlockWriteBytes: 9, Pids: 4}
	if len(l.Stats) != 1 || l.Stats[0].String() != want.String() {
		t.Fatalf("stats = %v, want %v", l.Stats, want)
	}
	// Vanished containers are skipped.
	l, err = s.Stats(ctx, []string{"gone"})
	if err != nil || len(l.Stats) != 0 {
		t.Fatalf("stats = %v, %v", l, err)
	}
}

func TestComposeUpDown(t *testing.T) {
	f := newFakeEngine(t)
	f.handle("GET /containers/json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `[{"Id":"aaa111","Names":["/web-nginx-1"],"Image":"nginx","State":"running","Status":"Up","Labels":{"com.docker.compose.project":"web","com.docker.compose.service":"nginx"}}]`)
	})
	r := &fakeRunner{out: "Container web-nginx-1 Started\n"}
	s := newTestService(t, f, r, nil)
	doc := `{"services":{"nginx":{"image":"nginx:1.27","env_file":".env"}}}`
	res, err := s.ComposeUp(ctx, &agentv1.ComposeUp{Project: "web", ComposeYaml: doc, Pull: true,
		Env: []*agentv1.ComposeEnvEntry{{Name: "DB_PASSWORD", Value: `p"a$s`}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(s.cfg.ComposeDir, "web")
	for name, want := range map[string]string{ComposeFileName: doc, EnvFileName: "# Managed by ZenitDeck. Do not edit.\nDB_PASSWORD='p\"a$s'\n"} {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || string(b) != want {
			t.Fatalf("%s = %q, %v", name, b, err)
		}
		fi, _ := os.Stat(filepath.Join(dir, name))
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode %v", name, fi.Mode())
		}
	}
	if fi, _ := os.Stat(dir); fi.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode %v", fi.Mode())
	}
	wantArgv := []string{"docker", "compose", "--project-name", "web", "--project-directory", dir,
		"--file", filepath.Join(dir, ComposeFileName), "--env-file", filepath.Join(dir, EnvFileName),
		"up", "--detach", "--remove-orphans", "--pull", "always"}
	if d := cmp.Diff(wantArgv, r.calls[0].argv); d != "" {
		t.Fatal(d)
	}
	for _, e := range r.calls[0].env {
		if strings.Contains(e, "p\"a$s") {
			t.Fatal("secret passed via process environment")
		}
	}
	if len(res.Services) != 1 || res.Services[0].Service != "nginx" || !strings.Contains(res.Output, "Started") {
		t.Fatalf("result = %v", res)
	}

	// Policy violations never touch the disk or run compose.
	if _, err := s.ComposeUp(ctx, &agentv1.ComposeUp{Project: "evil", ComposeYaml: `{"services":{"a":{"image":"x","volumes":["/var/run/docker.sock:/s"]}}}`}, nil); err == nil {
		t.Fatal("policy violation accepted")
	}
	if _, err := os.Stat(filepath.Join(s.cfg.ComposeDir, "evil")); !os.IsNotExist(err) {
		t.Fatal("project dir created for rejected document")
	}
	// A symlink planted in the project directory (e.g. by a container that
	// binds ".") cannot redirect a later bind mount to a protected path.
	if err := os.Symlink("/etc", filepath.Join(dir, "evil")); err != nil {
		t.Fatal(err)
	}
	calls := len(r.calls)
	var pe *PolicyError
	if _, err := s.ComposeUp(ctx, &agentv1.ComposeUp{Project: "web", ComposeYaml: `{"services":{"a":{"image":"x","volumes":["./evil:/x"]}}}`}, nil); !errors.As(err, &pe) {
		t.Fatalf("symlinked bind accepted: %v", err)
	}
	if len(r.calls) != calls {
		t.Fatal("compose ran for a symlinked bind")
	}
	if b, _ := os.ReadFile(filepath.Join(dir, ComposeFileName)); string(b) != doc {
		t.Fatal("compose file overwritten for a rejected document")
	}

	// List: managed project from labels and directory.
	pl, err := s.ComposeList(ctx)
	if err != nil || len(pl.Projects) != 1 || !pl.Projects[0].Managed || pl.Projects[0].Status != "running(1)" {
		t.Fatalf("list = %v, %v", pl, err)
	}

	// Down.
	if _, err := s.ComposeDown(ctx, &agentv1.ComposeDown{Project: "other"}); err == nil || !strings.Contains(err.Error(), "not managed") {
		t.Fatalf("down unmanaged err = %v", err)
	}
	if _, err := s.ComposeDown(ctx, &agentv1.ComposeDown{Project: "web", RemoveVolumes: true, RemoveFiles: true}); err != nil {
		t.Fatal(err)
	}
	last := r.calls[len(r.calls)-1].argv
	if !slices.Equal(last[len(last)-3:], []string{"down", "--remove-orphans", "--volumes"}) {
		t.Fatalf("down argv = %v", last)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("project dir not removed")
	}
}

func TestComposeDownProtectedContainer(t *testing.T) {
	f := newFakeEngine(t)
	f.json("GET /containers/json", 200, []any{map[string]any{"Id": "a", "Names": []string{"/x"}, "Labels": map[string]string{LabelComposeProject: "web", DefaultProtectedLabel: "true"}}})
	r := &fakeRunner{}
	s := newTestService(t, f, r, nil)
	dir, _ := s.ensureProjectDir("web")
	_ = writeFileAtomic(filepath.Join(dir, ComposeFileName), []byte(`{"services":{}}`))
	if _, err := s.ComposeDown(ctx, &agentv1.ComposeDown{Project: "web"}); !errors.Is(err, ErrProtected) {
		t.Fatalf("err = %v", err)
	}
	if len(r.calls) != 0 {
		t.Fatal("compose ran")
	}
}

func TestEnsureProjectDirRefusesSymlink(t *testing.T) {
	f := newFakeEngine(t)
	s := newTestService(t, f, nil, nil)
	if err := os.MkdirAll(s.cfg.ComposeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(s.cfg.ComposeDir, "web")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ensureProjectDir("web"); err == nil {
		t.Fatal("symlinked project dir accepted")
	}
}

func TestLogs(t *testing.T) {
	tests := []struct {
		name  string
		tty   bool
		body  []byte
		want  string
		query string
	}{
		{"multiplexed", false, append(muxFrame(1, "out line\n"), muxFrame(2, "err line\n")...), "out line\nerr line\n", "follow=1"},
		{"tty raw", true, []byte("raw output\n"), "raw output\n", "tail=50"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeEngine(t)
			f.json("GET /containers/web/json", 200, inspectFixture("web", nil, tt.tty))
			f.handle("GET /containers/abc123def456/logs", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(tt.body) })
			s := newTestService(t, f, nil, nil)
			var got strings.Builder
			err := s.Logs(ctx, &agentv1.ContainerLogs{Id: "web", Follow: !tt.tty, Tail: 50, Timestamps: true}, func(p []byte) error {
				got.Write(p)
				return nil
			})
			if err != nil || got.String() != tt.want {
				t.Fatalf("logs = %q, %v", got.String(), err)
			}
			if r := f.seen("GET /containers/abc123def456/logs"); !strings.Contains(r[0], tt.query) || !strings.Contains(r[0], "timestamps=1") {
				t.Fatalf("requests = %v", r)
			}
		})
	}
}

func TestDemuxErrors(t *testing.T) {
	big := muxFrame(1, "")
	big[4] = 0xff
	if err := Demux(strings.NewReader(string(big)), func(byte, []byte) error { return nil }); err == nil {
		t.Fatal("oversized frame accepted")
	}
	if err := Demux(strings.NewReader(string(muxFrame(1, "abc")[:9])), func(byte, []byte) error { return nil }); err == nil {
		t.Fatal("truncated frame accepted")
	}
}

// fakeConn is a StreamConn.
type fakeConn struct {
	in   chan *agentv1.StreamFrame
	sent chan []byte
}

func (c *fakeConn) Send(f *agentv1.StreamFrame) error {
	c.sent <- f.GetData().GetData()
	return nil
}
func (c *fakeConn) Incoming() <-chan *agentv1.StreamFrame { return c.in }

func TestExec(t *testing.T) {
	f := newFakeEngine(t)
	f.json("GET /containers/web/json", 200, inspectFixture("web", nil, true))
	var created map[string]any
	f.handle("POST /containers/abc123def456/exec", func(w http.ResponseWriter, r *http.Request) {
		_ = jsonDecode(r.Body, &created)
		w.WriteHeader(201)
		_, _ = io.WriteString(w, `{"Id":"e1e1e1"}`)
	})
	resized := make(chan string, 4)
	f.handle("POST /exec/e1e1e1/resize", func(w http.ResponseWriter, r *http.Request) {
		resized <- r.URL.RawQuery
		w.WriteHeader(201)
	})
	f.json("GET /exec/e1e1e1/json", 200, map[string]any{"Running": false, "ExitCode": 3})
	f.handle("POST /exec/e1e1e1/start", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") != "tcp" {
			w.WriteHeader(400)
			return
		}
		_, _ = io.ReadAll(r.Body) // consume the start body before hijacking
		conn, brw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = io.WriteString(conn, "HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.raw-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
		// Echo one line of input in upper case, then exit.
		line, _ := bufio.NewReader(brw).ReadString('\n')
		_, _ = io.WriteString(conn, "OUT:"+strings.ToUpper(line))
	})
	s := newTestService(t, f, nil, nil)
	c := &fakeConn{in: make(chan *agentv1.StreamFrame, 4), sent: make(chan []byte, 16)}
	c.in <- &agentv1.StreamFrame{Frame: &agentv1.StreamFrame_Resize{Resize: &agentv1.StreamResize{Cols: 120, Rows: 40}}}
	c.in <- &agentv1.StreamFrame{Frame: &agentv1.StreamFrame_Data{Data: &agentv1.StreamData{Data: []byte("hello\n")}}}
	tctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	code, err := s.Exec(tctx, &agentv1.ContainerExec{Id: "web", Cmd: []string{"sh"}, Tty: true, Cols: 80, Rows: 24}, c)
	if err != nil || code != 3 {
		t.Fatalf("code = %d, err = %v", code, err)
	}
	var out strings.Builder
	for len(c.sent) > 0 {
		out.Write(<-c.sent)
	}
	if out.String() != "OUT:HELLO\n" {
		t.Fatalf("output = %q", out.String())
	}
	if created["Tty"] != true || created["AttachStdin"] != true {
		t.Fatalf("exec create = %v", created)
	}
	if q := <-resized; q != "h=24&w=80" {
		t.Fatalf("first resize = %q", q)
	}
}

func TestExecProtected(t *testing.T) {
	f := newFakeEngine(t)
	f.json("GET /containers/zenitdeck-agent/json", 200, inspectFixture("zenitdeck-agent", nil, true))
	s := newTestService(t, f, nil, nil)
	c := &fakeConn{in: make(chan *agentv1.StreamFrame), sent: make(chan []byte, 1)}
	if _, err := s.Exec(ctx, &agentv1.ContainerExec{Id: "zenitdeck-agent", Cmd: []string{"sh"}}, c); !errors.Is(err, ErrProtected) {
		t.Fatalf("err = %v", err)
	}
	if len(f.seen("POST")) != 0 {
		t.Fatal("exec created on protected container")
	}
}
