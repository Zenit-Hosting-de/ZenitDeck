package backups

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// TestBuiltinAgainstMinIO runs the builtin engine against a real MinIO
// container (docker CLI with argument arrays). It is skipped when docker is
// unavailable, the image cannot be pulled (e.g. Docker Hub rate limits) or
// testing.Short is set. Image: ZENITDECK_TEST_MINIO_IMAGE (default
// minio/minio:latest).
func TestBuiltinAgainstMinIO(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode")
	}
	docker, err := exec.LookPath("docker")
	if err != nil {
		t.Skip("docker not installed")
	}
	image := os.Getenv("ZENITDECK_TEST_MINIO_IMAGE")
	if image == "" {
		image = "minio/minio:latest"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if err := exec.CommandContext(ctx, docker, "image", "inspect", image).Run(); err != nil {
		if out, err := exec.CommandContext(ctx, docker, "pull", image).CombinedOutput(); err != nil {
			t.Skipf("cannot pull %s: %v %s", image, err, strings.TrimSpace(string(out)))
		}
	}
	out, err := exec.CommandContext(ctx, docker, "run", "-d", "--rm", "-p", "127.0.0.1::9000",
		"-e", "MINIO_ROOT_USER=zdtestaccess", "-e", "MINIO_ROOT_PASSWORD=zdtestsecret123", image, "server", "/data").Output()
	if err != nil {
		t.Skipf("cannot start minio: %v", err)
	}
	id := strings.TrimSpace(string(out))
	t.Cleanup(func() { _ = exec.Command(docker, "rm", "-f", id).Run() })
	portOut, err := exec.CommandContext(ctx, docker, "port", id, "9000/tcp").Output()
	if err != nil {
		t.Fatalf("docker port: %v", err)
	}
	hostPort := strings.TrimSpace(strings.Split(string(portOut), "\n")[0])
	endpoint := "http://" + hostPort
	ep, _ := ParseEndpoint(endpoint, true)
	c := NewS3Client(ep, "zd-backups", "", "zdtestaccess", "zdtestsecret123", true, nil)
	deadline := time.Now().Add(60 * time.Second)
	for {
		resp, cancelReq, err := c.do(ctx, http.MethodPut, "", nil, nil, nil)
		if err == nil {
			resp.Body.Close()
			cancelReq()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("create bucket: %v", err)
		}
		time.Sleep(time.Second)
	}

	base := t.TempDir()
	src := filepath.Join(base, "srv")
	os.MkdirAll(filepath.Join(src, "app"), 0o755)
	os.WriteFile(filepath.Join(src, "app", "a.txt"), []byte("hello minio"), 0o644)
	s := testService(t, Config{AllowedRoots: []string{src}, RestoreRoots: []string{base}, StagingDir: filepath.Join(base, "staging"), ResticPath: "none", AllowHTTPEndpoints: true}, Options{})
	repo := &agentv1.BackupRepository{JobId: testJob, Engine: agentv1.BackupEngine_BACKUP_ENGINE_BUILTIN, Encryption: &agentv1.BackupEncryption{Key: testKey(4)},
		S3: &agentv1.BackupS3Target{Endpoint: endpoint, Bucket: "zd-backups", Prefix: "it", AccessKeyId: "zdtestaccess", SecretAccessKey: "zdtestsecret123", PathStyle: true}}
	if _, err := s.Run(ctx, &agentv1.RunBackup{Repository: repo, SnapshotId: testSnap, Sources: []*agentv1.BackupSource{dirSource("app", filepath.Join(src, "app"), nil, nil)}}, noProgress); err != nil {
		t.Fatal(err)
	}
	list, err := s.List(ctx, &agentv1.ListBackupSnapshots{Repository: repo})
	if err != nil || len(list.GetSnapshots()) != 1 {
		t.Fatalf("list: %v %v", list, err)
	}
	rt, err := s.RestoreTest(ctx, &agentv1.BackupRestoreTest{Repository: repo, SnapshotId: testSnap}, noProgress)
	if err != nil || !rt.GetOk() {
		t.Fatalf("restore test: %v %v", rt, err)
	}
	target := filepath.Join(base, "restored")
	if _, err := s.Restore(ctx, &agentv1.RestoreBackup{Repository: repo, SnapshotId: testSnap, TargetPath: target}, noProgress); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(target, "a.txt")); string(b) != "hello minio" {
		t.Fatalf("restored %q", b)
	}
}
