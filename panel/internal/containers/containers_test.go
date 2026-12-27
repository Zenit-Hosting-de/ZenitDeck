package containers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/crypto"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gateway"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// fakeGateway records the envelopes and answers with a canned result.
type fakeGateway struct {
	mu        sync.Mutex
	connected bool
	envs      []*agentv1.ActionEnvelope
	reqs      []gateway.Request
	result    func(env *agentv1.ActionEnvelope) (*agentv1.ActionResult, error)
}

func (f *fakeGateway) IsConnected(uuid.UUID) bool { return f.connected }

func (f *fakeGateway) Execute(_ context.Context, r gateway.Request) (*agentv1.ActionResult, error) {
	env := &agentv1.ActionEnvelope{}
	r.Set(env)
	f.mu.Lock()
	f.envs = append(f.envs, env)
	f.reqs = append(f.reqs, r)
	f.mu.Unlock()
	if !f.connected {
		return nil, gateway.ErrNotConnected
	}
	return f.result(env)
}

func okResult(set func(*agentv1.ActionResult)) func(*agentv1.ActionEnvelope) (*agentv1.ActionResult, error) {
	return func(*agentv1.ActionEnvelope) (*agentv1.ActionResult, error) {
		r := &agentv1.ActionResult{Status: agentv1.ResultStatus_RESULT_STATUS_OK}
		set(r)
		return r, nil
	}
}

func testConfig(t *testing.T) Config {
	t.Helper()
	c := DefaultConfig()
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestConfigDefaults(t *testing.T) {
	var c Config
	c.ApplyDefaults()
	if err := c.Validate(); err != nil {
		t.Fatalf("defaults invalid: %v", err)
	}
	tests := []struct {
		name string
		mod  func(*Config)
	}{
		{"exec role", func(c *Config) { c.Streams.ExecMinRole = "readonly" }},
		{"env value", func(c *Config) { c.MaxEnvValueBytes = 8192 }},
		{"path", func(c *Config) { c.SensitiveHostPaths = []string{"etc"} }},
		{"tail", func(c *Config) { c.Streams.LogTailDefault = c.Streams.LogTailMax + 1 }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := DefaultConfig()
			tc.mod(&c)
			if c.Validate() == nil {
				t.Fatal("expected error")
			}
		})
	}
}

func TestValidators(t *testing.T) {
	long := strings.Repeat("a", 300)
	tests := []struct {
		name string
		fn   func(string) error
		in   string
		ok   bool
	}{
		{"container id", ValidateContainerRef, "3f4e5d6c7b8a", true},
		{"container name", ValidateContainerRef, "web_1.blue-2", true},
		{"container leading dash", ValidateContainerRef, "-rm", false},
		{"container shell", ValidateContainerRef, "a;rm -rf /", false},
		{"container slash", ValidateContainerRef, "/web", false},
		{"image simple", ValidateImageRef, "nginx", true},
		{"image tag", ValidateImageRef, "nginx:1.27-alpine", true},
		{"image registry port", ValidateImageRef, "registry.example.com:5000/team/app:v1.2", true},
		{"image digest", ValidateImageRef, "ghcr.io/org/app@sha256:" + strings.Repeat("a", 64), true},
		{"image uppercase path", ValidateImageRef, "Nginx", false},
		{"image option", ValidateImageRef, "--help", false},
		{"image space", ValidateImageRef, "nginx latest", false},
		{"image too long", ValidateImageRef, long, false},
		{"image id", ValidateImageID, "sha256:" + strings.Repeat("b", 64), true},
		{"image id short", ValidateImageID, "0123456789ab", true},
		{"image id by ref", ValidateImageID, "nginx:1.27", true},
		{"image id bad", ValidateImageID, "sha256:xyz", false},
		{"project", ValidateProjectName, "my-app_2", true},
		{"project upper", ValidateProjectName, "MyApp", false},
		{"project dot", ValidateProjectName, "../x", false},
		{"exec user", ValidateExecUser, "www-data", true},
		{"exec uid gid", ValidateExecUser, "1000:1000", true},
		{"exec user bad", ValidateExecUser, "root;id", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.fn(tc.in)
			if (err == nil) != tc.ok {
				t.Fatalf("%q: err = %v, want ok=%v", tc.in, err, tc.ok)
			}
			if err != nil && !errors.Is(err, ErrInvalid) {
				t.Fatalf("error does not wrap ErrInvalid: %v", err)
			}
		})
	}
}

func TestValidateEnv(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		ok   bool
	}{
		{"ok", map[string]string{"DB_PASSWORD": "s3cr3t", "_X": ""}, true},
		{"bad key", map[string]string{"1X": "a"}, false},
		{"key dash", map[string]string{"A-B": "a"}, false},
		{"newline", map[string]string{"A": "a\nB=b"}, false},
		{"quote", map[string]string{"A": "it's"}, false},
		{"nul", map[string]string{"A": "a\x00"}, false},
		{"too long", map[string]string{"A": strings.Repeat("x", 4097)}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidateEnv(tc.env, 10, 4096); (err == nil) != tc.ok {
				t.Fatalf("err = %v", err)
			}
		})
	}
	if ValidateEnv(map[string]string{"A": "1", "B": "2"}, 1, 10) == nil {
		t.Fatal("expected too many variables")
	}
	if err := ValidateExecCommand([]string{"/bin/sh", "-c", "ls"}); err != nil {
		t.Fatal(err)
	}
	if ValidateExecCommand(nil) == nil || ValidateExecCommand([]string{""}) == nil {
		t.Fatal("expected invalid command")
	}
	if got := truncate("a\x00b\x00c", 5); got != "abc" {
		t.Fatalf("truncate with NUL = %q", got)
	}
	if got := truncate("äää", 3); got != "ä…" {
		t.Fatalf("truncate UTF-8 = %q", got)
	}
}

func TestAnalyzeCompose(t *testing.T) {
	cfg := testConfig(t)
	tests := []struct {
		name    string
		yaml    string
		wantErr string
		reasons []string // substrings, all must be present; nil = not privileged
	}{
		{name: "plain", yaml: "services:\n  web:\n    image: nginx\n    ports: ['80:80']\n    volumes: ['data:/data', './conf:/etc/nginx/conf.d:ro']\nvolumes:\n  data: {}\n"},
		{name: "privileged", yaml: "services:\n  a:\n    image: x\n    privileged: true\n", reasons: []string{"service a: privileged"}},
		{name: "host network", yaml: "services:\n  a:\n    image: x\n    network_mode: host\n    pid: host\n", reasons: []string{"network_mode: host", "pid: host"}},
		{name: "cap_add", yaml: "services:\n  a:\n    image: x\n    cap_add: [NET_ADMIN]\n    devices: ['/dev/fuse']\n", reasons: []string{"cap_add", "devices"}},
		{name: "docker socket", yaml: "services:\n  a:\n    image: x\n    volumes: ['/var/run/docker.sock:/var/run/docker.sock']\n", reasons: []string{"sensitive host path /var/run/docker.sock"}},
		{name: "etc subdir", yaml: "services:\n  a:\n    image: x\n    volumes: ['/etc/ssl:/ssl:ro']\n", reasons: []string{"/etc/ssl"}},
		{name: "parent of sensitive", yaml: "services:\n  a:\n    image: x\n    volumes: [{type: bind, source: /var, target: /host}]\n", reasons: []string{"/var"}},
		{name: "srv ok", yaml: "services:\n  a:\n    image: x\n    volumes: ['/srv/app/data:/data']\n"},
		{name: "escape", yaml: "services:\n  a:\n    image: x\n    volumes: ['../../:/x']\n", reasons: []string{"leaves the project directory"}},
		{name: "variable", yaml: "services:\n  a:\n    image: x\n    volumes: ['${HOST}:/x']\n", reasons: []string{"uses variables"}},
		{name: "home", yaml: "services:\n  a:\n    image: x\n    volumes: ['~/.ssh:/x']\n", reasons: []string{"home directory"}},
		{name: "driver opts", yaml: "services:\n  a:\n    image: x\nvolumes:\n  v:\n    driver_opts: {type: none, o: bind, device: /root}\n", reasons: []string{"driver_opts.device"}},
		{name: "driver opts relative bind", yaml: "services:\n  a:\n    image: x\nvolumes:\n  v:\n    driver: local\n    driver_opts: {type: none, o: bind, device: etc}\n", reasons: []string{"etc is not an absolute host path"}},
		{name: "driver opts relative block", yaml: "services:\n  a:\n    image: x\nvolumes:\n  v:\n    driver_opts: {type: ext4, device: dev/sda1}\n", reasons: []string{"not an absolute host path"}},
		{name: "driver opts nfs", yaml: "services:\n  a:\n    image: x\nvolumes:\n  v:\n    driver_opts: {type: nfs, o: 'addr=10.0.0.1,rw', device: ':/export'}\n"},
		{name: "driver opts srv", yaml: "services:\n  a:\n    image: x\nvolumes:\n  v:\n    driver_opts: {type: none, o: bind, device: /srv/app}\n"},
		{name: "volumes_from container", yaml: "services:\n  x:\n    image: alpine\n    volumes_from: ['container:watchtower']\n", reasons: []string{"volumes_from container:watchtower"}},
		{name: "volumes_from service", yaml: "services:\n  d:\n    image: x\n  x:\n    image: alpine\n    volumes_from: [d]\n"},
		{name: "volumes_from external name", yaml: "services:\n  x:\n    image: alpine\n    volumes_from: [other]\n", reasons: []string{"volumes_from other"}},
		{name: "volumes_from var", yaml: "services:\n  x:\n    image: alpine\n    volumes_from: ['${VF}']\n", reasons: []string{"uses variables"}},
		{name: "pid container", yaml: "services:\n  x:\n    image: alpine\n    pid: 'container:w'\n", reasons: []string{"pid: container:w"}},
		{name: "pid podman ns", yaml: "services:\n  x:\n    image: alpine\n    pid: 'ns:/proc/1/ns/pid'\n", reasons: []string{"pid: ns:/proc/1/ns/pid"}},
		{name: "network_mode podman ns upper", yaml: "services:\n  x:\n    image: alpine\n    network_mode: 'NS:/run/netns/host'\n", reasons: []string{"network_mode: NS:/run/netns/host"}},
		{name: "network_mode host upper", yaml: "services:\n  x:\n    image: alpine\n    network_mode: ' HOST '\n", reasons: []string{"network_mode"}},
		{name: "network_mode var", yaml: "services:\n  x:\n    image: alpine\n    network_mode: '${NET}'\n", reasons: []string{"uses variables"}},
		{name: "network_mode unknown scheme", yaml: "services:\n  x:\n    image: alpine\n    network_mode: 'slirp4netns:allow_host_loopback=true'\n", reasons: []string{"unsupported namespace scheme"}},
		{name: "network_mode service ok", yaml: "services:\n  web:\n    image: nginx\n  sidecar:\n    image: alpine\n    network_mode: 'service:web'\n"},
		{name: "network_mode missing service", yaml: "services:\n  x:\n    image: alpine\n    network_mode: 'service:ghost'\n", reasons: []string{"network_mode: service:ghost"}},
		{name: "ipc var", yaml: "services:\n  x:\n    image: alpine\n    ipc: '${IPC}'\n", reasons: []string{"ipc"}},
		{name: "uts ns", yaml: "services:\n  x:\n    image: alpine\n    uts: 'ns:/proc/1/ns/uts'\n", reasons: []string{"uts"}},
		{name: "userns_mode non-string", yaml: "services:\n  x:\n    image: alpine\n    userns_mode: 1\n", reasons: []string{"userns_mode must be a string"}},
		{name: "cgroup var", yaml: "services:\n  x:\n    image: alpine\n    cgroup: '${CG}'\n", reasons: []string{"cgroup"}},
		{name: "privileged var", yaml: "services:\n  a:\n    image: x\n    privileged: '${PRIV}'\n", reasons: []string{"service a: privileged"}},
		{name: "privileged numeric", yaml: "services:\n  a:\n    image: x\n    privileged: 1\n", reasons: []string{"service a: privileged"}},
		{name: "privileged false ok", yaml: "services:\n  a:\n    image: x\n    privileged: false\n"},
		{name: "post_start privileged", yaml: "services:\n  a:\n    image: x\n    post_start:\n      - command: id\n        privileged: true\n", reasons: []string{"post_start privileged"}},
		{name: "pre_stop privileged var", yaml: "services:\n  a:\n    image: x\n    pre_stop:\n      - command: id\n        privileged: '${P}'\n", reasons: []string{"pre_stop privileged"}},
		{name: "post_start unprivileged ok", yaml: "services:\n  a:\n    image: x\n    post_start:\n      - command: id\n        privileged: false\n"},
		{name: "cap_add var string", yaml: "services:\n  a:\n    image: x\n    cap_add: '${CAP}'\n", reasons: []string{"cap_add"}},
		{name: "cap_add var list", yaml: "services:\n  a:\n    image: x\n    cap_add: ['${CAP}']\n", reasons: []string{"cap_add"}},
		{name: "gpus all", yaml: "services:\n  a:\n    image: x\n    gpus: all\n", reasons: []string{"gpus"}},
		{name: "gpus list", yaml: "services:\n  a:\n    image: x\n    gpus: [{driver: nvidia, count: 1}]\n", reasons: []string{"gpus"}},
		{name: "deploy reservation devices", yaml: "services:\n  a:\n    image: x\n    deploy:\n      resources:\n        reservations:\n          devices:\n            - driver: nvidia\n              capabilities: [gpu]\n", reasons: []string{"deploy.resources.reservations.devices"}},
		{name: "volume short full var", yaml: "services:\n  a:\n    image: x\n    volumes: ['${MOUNT}']\n", reasons: []string{"uses variables"}},
		{name: "volume short target var", yaml: "services:\n  a:\n    image: x\n    volumes: ['/srv/app:${DST}']\n", reasons: []string{"uses variables"}},
		{name: "volume short nested escape", yaml: "services:\n  a:\n    image: x\n    volumes: ['foo/../../etc:/x']\n", reasons: []string{"leaves the project directory"}},
		{name: "volume long type var", yaml: "services:\n  a:\n    image: x\n    volumes: [{type: '${TYPE}', source: data, target: /data}]\n", reasons: []string{"type ${TYPE} uses variables"}},
		{name: "volume long source var on volume type", yaml: "services:\n  a:\n    image: x\n    volumes: [{type: volume, source: '${SRC}', target: /data}]\n", reasons: []string{"uses variables"}},
		{name: "volume long source var on tmpfs", yaml: "services:\n  a:\n    image: x\n    volumes: [{type: tmpfs, source: '${SRC}', target: /tmp}]\n", reasons: []string{"uses variables"}},
		{name: "volume long volume type host path", yaml: "services:\n  a:\n    image: x\n    volumes: [{type: volume, source: /etc, target: /data}]\n", reasons: []string{"is a host path"}},
		{name: "volume long bind uppercase", yaml: "services:\n  a:\n    image: x\n    volumes: [{type: BIND, source: /etc, target: /data}]\n", reasons: []string{"/etc"}},
		{name: "volume long unsupported type", yaml: "services:\n  a:\n    image: x\n    volumes: [{type: npipe, source: x, target: /data}]\n", reasons: []string{"unsupported volume type"}},
		{name: "var run containerd normalized", yaml: "services:\n  a:\n    image: x\n    volumes: ['/var/run/containerd/containerd.sock:/s']\n", reasons: []string{"/var/run/containerd/containerd.sock"}},
		{name: "driver_opts type var", yaml: "services:\n  a:\n    image: x\nvolumes:\n  v:\n    driver_opts: {type: '${TYP}', o: bind, device: /srv/app}\n", reasons: []string{"driver_opts.type uses variables"}},
		{name: "driver_opts o var", yaml: "services:\n  a:\n    image: x\nvolumes:\n  v:\n    driver_opts: {type: none, o: '${OPT}', device: /srv/app}\n", reasons: []string{"driver_opts.o uses variables"}},
		{name: "driver_opts nfs device var", yaml: "services:\n  a:\n    image: x\nvolumes:\n  v:\n    driver_opts: {type: nfs, o: 'addr=10.0.0.1,rw', device: '${DEV}'}\n", reasons: []string{"driver_opts.device uses variables"}},
		{name: "driver var", yaml: "services:\n  a:\n    image: x\nvolumes:\n  v:\n    driver: '${DRV}'\n    driver_opts: {type: none, o: bind, device: /srv/app}\n", reasons: []string{"driver uses variables"}},
		{name: "driver_opts overlay no device", yaml: "services:\n  a:\n    image: x\nvolumes:\n  v:\n    driver_opts: {type: overlay, o: 'lowerdir=/etc'}\n", reasons: []string{"driver_opts.type overlay is not allowed", "lowerdir"}},
		{name: "driver_opts bind missing device", yaml: "services:\n  a:\n    image: x\nvolumes:\n  v:\n    driver_opts: {type: bind}\n", reasons: []string{"requires an explicit absolute host path"}},
		{name: "driver_opts duplicate case key", yaml: "services:\n  a:\n    image: x\nvolumes:\n  v:\n    driver_opts: {type: nfs, Type: bind, device: ':/export'}\n", reasons: []string{"duplicate key"}},
		{name: "secret file", yaml: "services:\n  a:\n    image: x\nsecrets:\n  s:\n    file: /etc/shadow\n", reasons: []string{"secrets s"}},
		{name: "secret file var", yaml: "services:\n  a:\n    image: x\nsecrets:\n  s:\n    file: '${SECRET}'\n", reasons: []string{"uses variables"}},
		{name: "config file non-string", yaml: "services:\n  a:\n    image: x\nconfigs:\n  c:\n    file: 123\n", reasons: []string{"file must be a string"}},
		{name: "unconfined", yaml: "services:\n  a:\n    image: x\n    security_opt: ['seccomp:unconfined']\n", reasons: []string{"security_opt"}},
		{name: "security_opt var list", yaml: "services:\n  a:\n    image: x\n    security_opt: ['${OPT}']\n", reasons: []string{"uses variables"}},
		{name: "security_opt var string", yaml: "services:\n  a:\n    image: x\n    security_opt: '${OPT}'\n", reasons: []string{"security_opt must be a list"}},
		{name: "security_opt custom profile", yaml: "services:\n  a:\n    image: x\n    security_opt: ['seccomp:./custom.json']\n", reasons: []string{"security_opt"}},
		{name: "security_opt no-new-privileges ok", yaml: "services:\n  a:\n    image: x\n    security_opt: ['no-new-privileges:true', 'no-new-privileges']\n"},
		{name: "build", yaml: "services:\n  a:\n    build: .\n", wantErr: "build is not supported"},
		{name: "env_file", yaml: "services:\n  a:\n    image: x\n    env_file: /etc/passwd\n", wantErr: "env_file"},
		{name: "label_file", yaml: "services:\n  a:\n    image: x\n    label_file: /etc/labels\n", wantErr: "label_file"},
		{name: "yaml escaped nul", yaml: "services:\n  a:\n    image: \"nginx\\u0000\"\n", wantErr: "NUL"},
		{name: "include", yaml: "include: [other.yaml]\nservices:\n  a:\n    image: x\n", wantErr: "include"},
		{name: "no services", yaml: "version: '3'\n", wantErr: "at least one service"},
		{name: "bad yaml", yaml: "services: [\n", wantErr: "not valid YAML"},
		{name: "empty", yaml: "", wantErr: "empty"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a, err := AnalyzeCompose(tc.yaml, cfg)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || !errors.Is(err, ErrInvalid) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if a.Privileged != (tc.reasons != nil) {
				t.Fatalf("privileged = %v, reasons %v", a.Privileged, a.Reasons)
			}
			joined := strings.Join(a.Reasons, "|")
			for _, r := range tc.reasons {
				if !strings.Contains(joined, r) {
					t.Fatalf("reasons %v lack %q", a.Reasons, r)
				}
			}
		})
	}
	if _, err := AnalyzeCompose(strings.Repeat("#", cfg.MaxComposeBytes+1), cfg); err == nil {
		t.Fatal("expected size error")
	}
}

func TestSealEnvRoundtrip(t *testing.T) {
	kek, err := crypto.NewKEK(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	s := crypto.NewSealer(kek)
	id, other := uuid.New(), uuid.New()
	env := map[string]string{"DB_PASSWORD": "hunter2", "API_TOKEN": "abc"}
	sealed, err := SealEnv(s, id, env)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(sealed, []byte("hunter2")) {
		t.Fatal("plaintext in sealed value")
	}
	got, err := OpenEnv(s, id, sealed)
	if err != nil || len(got) != 2 || got["DB_PASSWORD"] != "hunter2" {
		t.Fatalf("open = %v, %v", got, err)
	}
	if _, err := OpenEnv(s, other, sealed); err == nil {
		t.Fatal("sealed env must be bound to the stack id")
	}
	if b, err := SealEnv(s, id, nil); err != nil || b != nil {
		t.Fatalf("empty env = %v, %v", b, err)
	}
	if got, err := OpenEnv(s, id, nil); err != nil || len(got) != 0 {
		t.Fatalf("open empty = %v, %v", got, err)
	}
}

func TestGatewayAgentProtoCodec(t *testing.T) {
	cfg := testConfig(t)
	server := uuid.New()
	ctx := context.Background()
	call := Call{ServerID: server, RequestedBy: "alice", AuditID: "a1"}
	tests := []struct {
		name   string
		result func(*agentv1.ActionResult)
		run    func(s *Service) (any, error)
		check  func(t *testing.T, env *agentv1.ActionEnvelope, out any)
	}{
		{
			name: "runtime",
			result: func(r *agentv1.ActionResult) {
				r.Result = &agentv1.ActionResult_ContainerRuntime{ContainerRuntime: &agentv1.ContainerRuntimeInfo{Runtime: "podman", Available: true, Version: "5.2", Rootless: true}}
			},
			run: func(s *Service) (any, error) { return s.Runtime(ctx, call) },
			check: func(t *testing.T, env *agentv1.ActionEnvelope, out any) {
				if env.GetContainers().GetDetect() == nil {
					t.Fatal("no detect")
				}
				if rt := out.(RuntimeInfo); rt.Kind != "podman" || !rt.Rootless {
					t.Fatalf("runtime %+v", rt)
				}
			},
		},
		{
			name: "list",
			result: func(r *agentv1.ActionResult) {
				r.Result = &agentv1.ActionResult_ContainerList{ContainerList: &agentv1.ContainerList{Containers: []*agentv1.Container{
					{Id: "abc", Names: []string{"/web"}, State: "running", Labels: map[string]string{LabelComposeProject: "shop", LabelComposeService: "web"}},
				}}}
			},
			run: func(s *Service) (any, error) { return s.ListContainers(ctx, call, true) },
			check: func(t *testing.T, env *agentv1.ActionEnvelope, out any) {
				if !env.GetContainers().GetListContainers().GetAll() {
					t.Fatal("all not set")
				}
				cs := out.([]Container)
				if len(cs) != 1 || cs[0].Name != "web" || cs[0].ComposeProject != "shop" || cs[0].ComposeService != "web" {
					t.Fatalf("containers %+v", cs)
				}
			},
		},
		{
			name: "stop",
			result: func(r *agentv1.ActionResult) {
				r.Result = &agentv1.ActionResult_ContainerDetails{ContainerDetails: &agentv1.ContainerDetails{
					Container: &agentv1.Container{Id: "abc", Names: []string{"/web"}, State: "exited"}, EnvNames: []string{"B", "A"}}}
			},
			run: func(s *Service) (any, error) {
				return s.ContainerAction(ctx, call, ContainerOp{Op: OpStopContainer, ContainerID: "web", TimeoutSeconds: 30})
			},
			check: func(t *testing.T, env *agentv1.ActionEnvelope, out any) {
				c := env.GetContainers().GetControl()
				if c.GetId() != "web" || c.GetOp() != agentv1.ContainerOperation_CONTAINER_OPERATION_STOP || c.GetTimeoutSeconds() != 30 {
					t.Fatalf("control %v", c)
				}
				if out.(Container).State != "exited" {
					t.Fatalf("container %+v", out)
				}
			},
		},
		{
			name: "compose up converts yaml to json and sorts env",
			result: func(r *agentv1.ActionResult) {
				r.Result = &agentv1.ActionResult_ComposeResult{ComposeResult: &agentv1.ComposeResult{Project: "shop", Output: "started", OutputTruncated: true}}
			},
			run: func(s *Service) (any, error) {
				return s.ComposeUp(ctx, call, "shop", "services:\n  web:\n    image: nginx\n", map[string]string{"Z": "1", "A": "2"}, true)
			},
			check: func(t *testing.T, env *agentv1.ActionEnvelope, out any) {
				up := env.GetContainers().GetComposeUp()
				var doc map[string]any
				if err := json.Unmarshal([]byte(up.GetComposeYaml()), &doc); err != nil {
					t.Fatalf("compose document is not JSON: %v", err)
				}
				if !up.GetPull() || len(up.GetEnv()) != 2 || up.GetEnv()[0].GetName() != "A" {
					t.Fatalf("compose up %v", up)
				}
				if !strings.Contains(out.(string), "truncated") {
					t.Fatalf("output %q", out)
				}
			},
		},
		{
			name: "pull",
			result: func(r *agentv1.ActionResult) {
				r.Result = &agentv1.ActionResult_ImageOperation{ImageOperation: &agentv1.ImageOperationResult{Ref: "nginx:1.27", Digest: "sha256:" + strings.Repeat("c", 64), Status: "done"}}
			},
			run: func(s *Service) (any, error) {
				img, _, err := s.PullImage(ctx, call, "nginx:1.27")
				return img, err
			},
			check: func(t *testing.T, env *agentv1.ActionEnvelope, out any) {
				if env.GetContainers().GetPullImage().GetRef() != "nginx:1.27" {
					t.Fatal("ref")
				}
				if d := out.(Image).RepoDigests; len(d) != 1 || !strings.HasPrefix(d[0], "nginx@sha256:") {
					t.Fatalf("digests %v", d)
				}
			},
		},
		{
			name: "prune dangling",
			result: func(r *agentv1.ActionResult) {
				r.Result = &agentv1.ActionResult_ImageOperation{ImageOperation: &agentv1.ImageOperationResult{Deleted: []string{"x"}, SpaceReclaimedBytes: 42}}
			},
			run: func(s *Service) (any, error) { return s.PruneImages(ctx, call, false) },
			check: func(t *testing.T, env *agentv1.ActionEnvelope, out any) {
				if !env.GetContainers().GetPruneImages().GetDanglingOnly() || out.(PruneResult).ReclaimedBytes != 42 {
					t.Fatalf("prune %v %+v", env, out)
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gw := &fakeGateway{connected: true, result: okResult(tc.result)}
			s, err := NewService(&GatewayAgent{GW: gw, Codec: ProtoCodec{}}, cfg)
			if err != nil {
				t.Fatal(err)
			}
			out, err := tc.run(s)
			if err != nil {
				t.Fatal(err)
			}
			if len(gw.envs) != 1 || gw.reqs[0].AgentID != server || gw.reqs[0].RequestedBy != "alice" || gw.reqs[0].AuditID != "a1" {
				t.Fatalf("request %+v", gw.reqs)
			}
			tc.check(t, gw.envs[0], out)
		})
	}
}

func TestGatewayAgentErrors(t *testing.T) {
	cfg := testConfig(t)
	call := Call{ServerID: uuid.New()}
	tests := []struct {
		name      string
		connected bool
		result    func(*agentv1.ActionEnvelope) (*agentv1.ActionResult, error)
		run       func(s *Service) error
		want      error
		calls     int
	}{
		{name: "not connected", run: func(s *Service) error { _, err := s.ListImages(context.Background(), call); return err }, want: ErrNotConnected, calls: 1},
		{name: "rejected", connected: true, result: func(*agentv1.ActionEnvelope) (*agentv1.ActionResult, error) {
			return nil, errors.New(gateway.ErrRejected.Error() + ": capability containers disabled")
		}, run: func(s *Service) error { _, err := s.ListImages(context.Background(), call); return err }, calls: 1},
		{name: "agent error", connected: true, result: func(*agentv1.ActionEnvelope) (*agentv1.ActionResult, error) {
			return &agentv1.ActionResult{Status: agentv1.ResultStatus_RESULT_STATUS_ERROR, Error: "no such container"}, nil
		}, run: func(s *Service) error { _, err := s.InspectContainer(context.Background(), call, "web"); return err }, want: ErrRejected, calls: 1},
		{name: "wrong result", connected: true, result: okResult(func(*agentv1.ActionResult) {}),
			run: func(s *Service) error { _, err := s.ListVolumes(context.Background(), call); return err }, calls: 1},
		{name: "invalid ref never sent", connected: true, run: func(s *Service) error {
			_, _, err := s.PullImage(context.Background(), call, "bad ref")
			return err
		}, want: ErrInvalid},
		{name: "registry digest unsupported", connected: true, run: func(s *Service) error {
			_, err := s.RegistryDigest(context.Background(), call, "nginx")
			return err
		}, want: ErrUnsupported},
		{name: "remove volumes unsupported", connected: true, run: func(s *Service) error {
			_, err := s.ContainerAction(context.Background(), call, ContainerOp{Op: OpRemoveContainer, ContainerID: "web", RemoveVolumes: true})
			return err
		}, want: ErrUnsupported},
		{name: "timeout too long", connected: true, run: func(s *Service) error {
			_, err := s.ContainerAction(context.Background(), call, ContainerOp{Op: OpStopContainer, ContainerID: "web", TimeoutSeconds: 601})
			return err
		}, want: ErrInvalid},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gw := &fakeGateway{connected: tc.connected, result: tc.result}
			s, _ := NewService(&GatewayAgent{GW: gw, Codec: ProtoCodec{}}, cfg)
			err := tc.run(s)
			if err == nil {
				t.Fatal("expected error")
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if len(gw.envs) != tc.calls {
				t.Fatalf("calls = %d, want %d", len(gw.envs), tc.calls)
			}
		})
	}
}

// fakeAgent answers per op.
type fakeAgent struct {
	connected bool
	answer    func(r Request) (Response, error)
}

func (f *fakeAgent) IsConnected(uuid.UUID) bool { return f.connected }
func (f *fakeAgent) Do(_ context.Context, _ Call, r Request) (Response, error) {
	return f.answer(r)
}

func TestImageUpdateCheckServer(t *testing.T) {
	cfg := testConfig(t)
	dOld, dNew := "sha256:"+strings.Repeat("1", 64), "sha256:"+strings.Repeat("2", 64)
	base := func(digest func(ref string) (string, error)) func(r Request) (Response, error) {
		return func(r Request) (Response, error) {
			switch r.Op {
			case OpRuntime:
				return Response{Runtime: RuntimeInfo{Kind: "docker"}}, nil
			case OpListContainers:
				return Response{Containers: []Container{
					{Name: "web1", Image: "nginx:1.27", ImageID: "img1", State: "running"},
					{Name: "web2", Image: "nginx:1.27", ImageID: "img1", State: "running"},
					{Name: "db", Image: "postgres:16", ImageID: "img2", State: "running"},
					{Name: "local", Image: "myapp", ImageID: "img3", State: "running"},
					{Name: "pinned", Image: "redis@sha256:" + strings.Repeat("3", 64), ImageID: "img4", State: "running"},
				}}, nil
			case OpListImages:
				return Response{Images: []Image{
					{ID: "img1", RepoDigests: []string{"nginx@" + dOld}},
					{ID: "img2", RepoDigests: []string{"postgres@" + dNew}},
					{ID: "img3"},
				}}, nil
			case OpRegistryDigest:
				d, err := digest(r.ImageRef)
				return Response{Digest: d}, err
			}
			return Response{}, ErrUnsupported
		}
	}
	tests := []struct {
		name      string
		connected bool
		digest    func(string) (string, error)
		skipped   string
		updates   map[string]bool // image -> update available
	}{
		{name: "offline", skipped: "agent not connected"},
		{name: "unsupported", connected: true, digest: func(string) (string, error) { return "", ErrUnsupported }, skipped: "not supported"},
		{name: "compare", connected: true, digest: func(string) (string, error) { return dNew, nil },
			updates: map[string]bool{"nginx:1.27": true, "postgres:16": false, "myapp": false}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svc, _ := NewService(&fakeAgent{connected: tc.connected, answer: base(tc.digest)}, cfg)
			r := NewRunner(nil, svc, nil, nil)
			ups, reason := r.checkServer(context.Background(), uuid.New())
			if tc.skipped != "" {
				if !strings.Contains(reason, tc.skipped) {
					t.Fatalf("reason %q", reason)
				}
				return
			}
			if reason != "" {
				t.Fatalf("reason %q", reason)
			}
			if len(ups) != len(tc.updates) {
				t.Fatalf("updates %+v", ups)
			}
			for _, u := range ups {
				want, ok := tc.updates[u.Image]
				if !ok || u.UpdateAvailable != want {
					t.Fatalf("%s: update %v, want %v (%+v)", u.Image, u.UpdateAvailable, want, u)
				}
				if u.Image == "nginx:1.27" && len(u.Containers) != 2 {
					t.Fatalf("containers %v", u.Containers)
				}
				if u.Image == "myapp" && u.Error == "" {
					t.Fatal("local image must report missing digest")
				}
			}
		})
	}
}
