package containers

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// realService returns a Service on the local Docker daemon or skips.
func realService(t *testing.T) *Service {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test (-short)")
	}
	sock := os.Getenv("ZENITDECK_TEST_DOCKER_SOCKET")
	if sock == "" {
		sock = DefaultSocketPath
	}
	c, err := net.DialTimeout("unix", sock, time.Second)
	if err != nil {
		t.Skipf("no container engine at %s: %v", sock, err)
	}
	c.Close()
	s, err := New(Config{SocketPath: sock, ComposeDir: t.TempDir()}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestIntegrationReadOnly(t *testing.T) {
	s := realService(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	info, err := s.Detect(ctx)
	if err != nil || !info.Available {
		t.Fatalf("detect = %v, %v", info, err)
	}
	t.Logf("runtime %s %s (API %s), compose %v %s", info.Runtime, info.Version, info.ApiVersion, info.ComposeAvailable, info.ComposeVersion)
	if _, err := s.ListContainers(ctx, true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ListImages(ctx, false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ListNetworks(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ListVolumes(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ComposeList(ctx); err != nil {
		t.Fatal(err)
	}
}

// TestIntegrationCompose deploys a one-service stack from a locally present
// image (no pull: Docker Hub rate limits), reads its logs, runs an exec
// session and takes it down.
func TestIntegrationCompose(t *testing.T) {
	s := realService(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	info, _ := s.Detect(ctx)
	if !info.GetComposeAvailable() {
		t.Skip("compose not available")
	}
	imgs, err := s.ListImages(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	image := ""
	for _, im := range imgs.Images {
		for _, tag := range im.RepoTags {
			for _, want := range []string{"alpine", "busybox", "debian", "ubuntu"} {
				if image == "" && strings.Contains(tag, want) {
					image = tag
				}
			}
		}
	}
	if image == "" {
		t.Skip("no suitable local image (alpine, busybox, debian, ubuntu)")
	}
	project := fmt.Sprintf("zdit%d", time.Now().UnixNano()%1e9)
	doc := fmt.Sprintf(`{"services":{"app":{"image":%q,"command":["sh","-c","echo hello-$${GREETING}; sleep 300"],"environment":{"GREETING":"${GREETING}"},"labels":{"de.zenit-hosting.zenitdeck.test":"1"}}}}`, image)
	t.Cleanup(func() {
		_, _ = s.ComposeDown(context.Background(), &agentv1.ComposeDown{Project: project, RemoveVolumes: true, RemoveFiles: true})
	})
	res, err := s.ComposeUp(ctx, &agentv1.ComposeUp{Project: project, ComposeYaml: doc, Env: []*agentv1.ComposeEnvEntry{{Name: "GREETING", Value: "world"}}}, nil)
	if err != nil {
		t.Fatalf("compose up: %v (output %q)", err, res.GetOutput())
	}
	if len(res.Services) != 1 {
		t.Fatalf("services = %v", res.Services)
	}
	id := res.Services[0].ContainerId

	var logs strings.Builder
	deadline := time.Now().Add(20 * time.Second)
	for !strings.Contains(logs.String(), "hello-world") && time.Now().Before(deadline) {
		logs.Reset()
		if err := s.Logs(ctx, &agentv1.ContainerLogs{Id: id}, func(p []byte) error { logs.Write(p); return nil }); err != nil {
			t.Fatal(err)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !strings.Contains(logs.String(), "hello-world") {
		t.Fatalf("logs = %q", logs.String())
	}

	c := &fakeConn{in: make(chan *agentv1.StreamFrame, 1), sent: make(chan []byte, 64)}
	close(c.in) // no stdin
	code, err := s.Exec(ctx, &agentv1.ContainerExec{Id: id, Cmd: []string{"sh", "-c", "echo exec-ok; exit 7"}}, c)
	if err != nil || code != 7 {
		t.Fatalf("exec code = %d, err = %v", code, err)
	}
	var out strings.Builder
	for len(c.sent) > 0 {
		out.Write(<-c.sent)
	}
	if !strings.Contains(out.String(), "exec-ok") {
		t.Fatalf("exec output = %q", out.String())
	}

	if _, err := s.ControlContainer(ctx, &agentv1.ControlContainer{Id: id, Op: agentv1.ContainerOperation_CONTAINER_OPERATION_STOP, TimeoutSeconds: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ComposeDown(ctx, &agentv1.ComposeDown{Project: project, RemoveFiles: true}); err != nil {
		t.Fatal(err)
	}
}

func TestExecRunner(t *testing.T) {
	if _, err := exec.LookPath("echo"); err != nil {
		t.Skip("echo not available")
	}
	r := ExecRunner{}
	res, err := r.Run(context.Background(), []string{"echo", "a;b", "$HOME"}, []string{"PATH=/usr/bin:/bin"}, "", 5)
	if err != nil || res.Output != "a;b $" || !res.Truncated {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
	if _, err := r.Run(context.Background(), []string{"false"}, []string{"PATH=/usr/bin:/bin"}, "", 100); err == nil || !strings.Contains(err.Error(), "exited with code 1") {
		t.Fatalf("err = %v", err)
	}
}
