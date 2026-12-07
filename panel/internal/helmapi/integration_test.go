package helmapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"google.golang.org/protobuf/proto"
	"helm.sh/helm/v3/pkg/action"
	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/chartutil"
	kubefake "helm.sh/helm/v3/pkg/kube/fake"
	"helm.sh/helm/v3/pkg/storage"
	"helm.sh/helm/v3/pkg/storage/driver"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/crypto"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/migrations"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/helm"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

func startDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test (docker) skipped in -short mode")
	}
	testcontainers.SkipIfProviderIsNotHealthy(t)
	ctx := context.Background()
	ctr, err := postgres.Run(ctx, "timescale/timescaledb:2.17.2-pg16",
		postgres.WithDatabase("zenitdeck"), postgres.WithUsername("zenitdeck"), postgres.WithPassword("zenitdeck"),
		postgres.BasicWaitStrategies(),
	)
	testcontainers.CleanupContainer(t, ctr)
	if err != nil {
		t.Skipf("database container not available: %v", err)
	}
	dsn, err := ctr.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	p, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS, goose.WithAllowOutofOrder(true))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Up(ctx); err != nil {
		t.Fatalf("migrations up: %v", err)
	}
	return pool
}

// memConfigs runs Helm against helm's fake kube client and memory storage
// (the tunnel path is tested in panel/internal/k8s/helm).
type memConfigs struct{ mem *driver.Memory }

func (m *memConfigs) For(_ context.Context, _ uuid.UUID, ns string, _ helm.User, log action.DebugLog) (*action.Configuration, error) {
	m.mem.SetNamespace(ns)
	return &action.Configuration{Releases: storage.Init(m.mem), KubeClient: &kubefake.PrintingKubeClient{Out: io.Discard},
		Capabilities: chartutil.DefaultCapabilities, Log: log}, nil
}

func demoArchive(t *testing.T) []byte {
	t.Helper()
	ch := &chart.Chart{
		Metadata: &chart.Metadata{APIVersion: chart.APIVersionV2, Name: "demo", Version: "1.0.0", Description: "Demo"},
		Templates: []*chart.File{
			{Name: "templates/cm.yaml", Data: []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: {{ .Release.Name }}\ndata:\n  greeting: {{ .Values.greeting | quote }}\n")},
			{Name: "templates/secret.yaml", Data: []byte("apiVersion: v1\nkind: Secret\nmetadata:\n  name: {{ .Release.Name }}\nstringData:\n  password: {{ .Values.password | quote }}\n")},
		},
		Values: map[string]any{"greeting": "hello", "password": "x"},
		Raw:    []*chart.File{{Name: "values.yaml", Data: []byte("greeting: hello\npassword: x\n")}},
		Files:  []*chart.File{{Name: "README.md", Data: []byte("# Demo chart\n")}},
	}
	p, err := chartutil.Save(ch, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func chartRepo(t *testing.T, archive []byte, user, pass string) *httptest.Server {
	t.Helper()
	sum := sha256.Sum256(archive)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, ok := r.BasicAuth(); !ok || u != user || p != pass {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/index.yaml":
			fmt.Fprintf(w, "apiVersion: v1\nentries:\n  demo:\n  - apiVersion: v2\n    name: demo\n    version: 1.0.0\n    description: Demo\n    digest: %s\n    urls: [demo-1.0.0.tgz]\n",
				hex.EncodeToString(sum[:]))
		case "/demo-1.0.0.tgz":
			_, _ = w.Write(archive)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func waitJob(t *testing.T, e *jobs.Engine, id string) jobs.Record {
	t.Helper()
	jid := uuid.MustParse(id)
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		rec, err := e.Get(context.Background(), jid)
		if err != nil {
			t.Fatal(err)
		}
		if jobs.State(rec.State).Final() {
			return rec
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("job %s did not finish", id)
	return jobs.Record{}
}

func code(err error) connect.Code {
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce.Code()
	}
	return connect.CodeUnknown
}

// TestIntegrationHelm covers repositories (encrypted credentials, index
// refresh job, OCI disabled), charts, plan → install job → release, values
// handling in jobs and audit, and uninstall against PostgreSQL with the real
// migrations and job engine.
func TestIntegrationHelm(t *testing.T) {
	pool := startDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	q := sqlc.New(pool)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	mkUser := func(name, role string) context.Context {
		u, err := q.CreateUser(ctx, sqlc.CreateUserParams{ID: uuid.New(), Username: name, DisplayName: name, PasswordHash: "x", Role: role})
		if err != nil {
			t.Fatal(err)
		}
		r, _ := auth.ParseRole(role)
		return auth.WithPrincipal(ctx, auth.Principal{UserID: u.ID, Username: u.Username, Role: r, MFA: true, MFAAt: time.Now()})
	}
	adminCtx, opCtx, roCtx := mkUser("alice", "admin"), mkUser("olli", "operator"), mkUser("rita", "readonly")

	kekStr, _ := crypto.GenerateKEKString()
	kek, _ := crypto.ParseKEK(kekStr)
	sealer := crypto.NewSealer(kek)
	al := audit.New(pool, log)
	jcfg := jobs.DefaultConfig()
	jcfg.PollInterval, jcfg.WatchPollInterval = jobs.Duration{Duration: 100 * time.Millisecond}, jobs.Duration{Duration: 100 * time.Millisecond}
	engine, err := jobs.New(pool, jcfg, log)
	if err != nil {
		t.Fatal(err)
	}
	archive := demoArchive(t)
	repo := chartRepo(t, archive, "bot", "pw-repo")
	hcfg := helm.DefaultConfig()
	hcfg.AllowOCI = false
	hs, err := helm.New(helm.Deps{DB: pool, Sealer: sealer, Configs: &memConfigs{mem: driver.NewMemory()}, Audit: al, Config: hcfg,
		HTTPClient: repo.Client(), Log: log})
	if err != nil {
		t.Fatal(err)
	}
	if err := hs.RegisterJobs(engine); err != nil {
		t.Fatal(err)
	}
	go func() { _ = engine.Run(ctx) }()
	svc, err := New(Deps{Pool: pool, Audit: al, Helm: hs, Jobs: engine, Log: log})
	if err != nil {
		t.Fatal(err)
	}

	// --- repositories ---
	add, err := svc.AddRepository(adminCtx, connect.NewRequest(&apiv1.AddHelmRepositoryRequest{Name: "demo-repo", Url: repo.URL + "/",
		Credentials: &apiv1.HelmCredentials{Username: "bot", Password: "pw-repo"}}))
	if err != nil {
		t.Fatal(err)
	}
	repoID := add.Msg.GetRepository().GetId()
	if rec := waitJob(t, engine, add.Msg.GetJobId()); rec.State != string(jobs.StateSucceeded) {
		t.Fatalf("index refresh %s: %s", rec.State, rec.Error)
	}
	row, err := q.GetHelmRepository(ctx, uuid.MustParse(repoID))
	if err != nil || bytes.Contains(row.CredentialsEnc, []byte("pw-repo")) || len(row.CredentialsEnc) == 0 {
		t.Fatalf("credentials not encrypted: %v", err)
	}
	list, err := svc.ListRepositories(roCtx, connect.NewRequest(&apiv1.ListHelmRepositoriesRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if r := list.Msg.GetRepositories(); len(r) != 1 || r[0].GetChartCount() != 1 || r[0].GetUsername() != "bot" || !r[0].GetHasCredentials() ||
		r[0].GetUrl() != repo.URL || list.Msg.GetOciEnabled() {
		t.Fatalf("repositories %v", list.Msg)
	}

	repoErrs := []struct {
		name string
		req  *apiv1.AddHelmRepositoryRequest
		want connect.Code
	}{
		{"duplicate", &apiv1.AddHelmRepositoryRequest{Name: "demo-repo", Url: repo.URL}, connect.CodeAlreadyExists},
		{"http", &apiv1.AddHelmRepositoryRequest{Name: "plain", Url: "http://charts.example.com"}, connect.CodeInvalidArgument},
		{"oci disabled", &apiv1.AddHelmRepositoryRequest{Name: "oci", Url: "oci://ghcr.io/org", Oci: true}, connect.CodeFailedPrecondition},
		{"bad name", &apiv1.AddHelmRepositoryRequest{Name: "Bad Name", Url: repo.URL}, connect.CodeInvalidArgument},
	}
	for _, tt := range repoErrs {
		t.Run("add "+tt.name, func(t *testing.T) {
			if _, err := svc.AddRepository(adminCtx, connect.NewRequest(tt.req)); code(err) != tt.want {
				t.Fatalf("err %v, want %v", err, tt.want)
			}
		})
	}

	// --- charts ---
	search, err := svc.SearchCharts(roCtx, connect.NewRequest(&apiv1.SearchHelmChartsRequest{Query: "dem"}))
	if err != nil || len(search.Msg.GetCharts()) != 1 || search.Msg.GetCharts()[0].GetRepositoryName() != "demo-repo" {
		t.Fatalf("search: %v %v", err, search)
	}
	ch, err := svc.GetChart(roCtx, connect.NewRequest(&apiv1.GetHelmChartRequest{RepositoryId: repoID, Chart: "demo"}))
	if err != nil {
		t.Fatal(err)
	}
	if ch.Msg.GetVersion() != "1.0.0" || !strings.Contains(ch.Msg.GetValuesYaml(), "greeting: hello") ||
		!strings.Contains(ch.Msg.GetReadme(), "Demo chart") || len(ch.Msg.GetVersions()) != 1 || !strings.HasPrefix(ch.Msg.GetDigest(), "sha256:") {
		t.Fatalf("chart %v", ch.Msg)
	}
	if _, err := svc.GetChart(roCtx, connect.NewRequest(&apiv1.GetHelmChartRequest{RepositoryId: repoID, Chart: "demo", Version: "9.9.9"})); code(err) != connect.CodeNotFound {
		t.Fatalf("unknown version: %v", err)
	}

	// --- releases ---
	mkCluster := func(name, mode string) string {
		c, err := q.CreateK8sCluster(ctx, sqlc.CreateK8sClusterParams{ID: uuid.New(), Name: name, Origin: "imported", Distribution: "k3s", AgentMode: mode})
		if err != nil {
			t.Fatal(err)
		}
		return c.ID.String()
	}
	full, ro := mkCluster("prod", "full"), mkCluster("view", "readonly")
	const secretValues = "password: topsecret-value\ngreeting: servus\n"
	planReq := &apiv1.PlanHelmInstallRequest{ClusterId: full, Namespace: "apps", ReleaseName: "web",
		Chart: &apiv1.HelmChartRef{RepositoryId: repoID, Chart: "demo"}, ValuesYaml: secretValues, CreateNamespace: true}
	plan, err := svc.PlanInstall(opCtx, connect.NewRequest(planReq))
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Msg.GetChanges()) != 2 || plan.Msg.GetChartVersion() != "1.0.0" || strings.Contains(plan.Msg.GetManifest(), "topsecret") {
		t.Fatalf("plan %v", plan.Msg)
	}
	roPlan := &apiv1.PlanHelmInstallRequest{ClusterId: ro, Namespace: "apps", ReleaseName: "web", Chart: planReq.Chart}
	if _, err := svc.PlanInstall(opCtx, connect.NewRequest(roPlan)); code(err) != connect.CodeFailedPrecondition {
		t.Fatalf("readonly cluster: %v", err)
	}

	planReq.Chart.Version = plan.Msg.GetChartVersion()
	installErrs := []struct {
		name   string
		digest string
		values string
		want   connect.Code
	}{
		{"no digest", "", secretValues, connect.CodeInvalidArgument},
		{"too large values", plan.Msg.GetPlanDigest(), "a: " + strings.Repeat("x", hcfg.MaxValuesBytes), connect.CodeResourceExhausted},
	}
	for _, tt := range installErrs {
		t.Run("install "+tt.name, func(t *testing.T) {
			r := proto.CloneOf(planReq)
			r.ValuesYaml = tt.values
			if _, err := svc.InstallRelease(opCtx, connect.NewRequest(&apiv1.InstallHelmReleaseRequest{Plan: r, PlanDigest: tt.digest})); code(err) != tt.want {
				t.Fatalf("err %v, want %v", err, tt.want)
			}
		})
	}
	// Different values than planned: the job refuses.
	changed := proto.CloneOf(planReq)
	changed.ValuesYaml = "password: other\n"
	inst, err := svc.InstallRelease(opCtx, connect.NewRequest(&apiv1.InstallHelmReleaseRequest{Plan: changed, PlanDigest: plan.Msg.GetPlanDigest()}))
	if err != nil {
		t.Fatal(err)
	}
	if rec := waitJob(t, engine, inst.Msg.GetJobId()); rec.State != string(jobs.StateFailed) || !strings.Contains(rec.Error, "plan again") {
		t.Fatalf("changed values: %s %s", rec.State, rec.Error)
	}

	inst, err = svc.InstallRelease(opCtx, connect.NewRequest(&apiv1.InstallHelmReleaseRequest{Plan: planReq, PlanDigest: plan.Msg.GetPlanDigest(),
		Options: &apiv1.HelmApplyOptions{Wait: true, TimeoutSeconds: 60}}))
	if err != nil {
		t.Fatal(err)
	}
	rec := waitJob(t, engine, inst.Msg.GetJobId())
	if rec.State != string(jobs.StateSucceeded) {
		t.Fatalf("install %s: %s", rec.State, rec.Error)
	}
	if bytes.Contains(rec.Payload, []byte("topsecret")) {
		t.Fatal("values in the job payload")
	}
	if _, err := q.GetHelmOperationValues(ctx, uuid.MustParse(inst.Msg.GetJobId())); err == nil {
		t.Fatal("job values not deleted")
	}

	rels, err := svc.ListReleases(roCtx, connect.NewRequest(&apiv1.ListHelmReleasesRequest{ClusterId: full}))
	if err != nil || len(rels.Msg.GetReleases()) != 1 || rels.Msg.GetReleases()[0].GetStatus() != apiv1.HelmReleaseStatus_HELM_RELEASE_STATUS_DEPLOYED {
		t.Fatalf("releases %v %v", err, rels)
	}
	get, err := svc.GetRelease(roCtx, connect.NewRequest(&apiv1.GetHelmReleaseRequest{ClusterId: full, Namespace: "apps", Name: "web"}))
	if err != nil {
		t.Fatal(err)
	}
	if get.Msg.GetValuesYaml() != "" || strings.Contains(get.Msg.GetManifest(), "topsecret") || get.Msg.GetRepositoryId() != repoID ||
		strings.Join(get.Msg.GetValuesKeys(), ",") != "greeting,password" {
		t.Fatalf("release %v", get.Msg)
	}
	get, err = svc.GetRelease(roCtx, connect.NewRequest(&apiv1.GetHelmReleaseRequest{ClusterId: full, Namespace: "apps", Name: "web", IncludeValues: true}))
	if err != nil || !strings.Contains(get.Msg.GetValuesYaml(), "topsecret-value") {
		t.Fatalf("values: %v %v", err, get)
	}

	// Uninstall needs the release name.
	if _, err := svc.UninstallRelease(opCtx, connect.NewRequest(&apiv1.UninstallHelmReleaseRequest{ClusterId: full, Namespace: "apps", Name: "web", ConfirmName: "wbe"})); code(err) != connect.CodeInvalidArgument {
		t.Fatalf("wrong confirm: %v", err)
	}
	un, err := svc.UninstallRelease(opCtx, connect.NewRequest(&apiv1.UninstallHelmReleaseRequest{ClusterId: full, Namespace: "apps", Name: "web", ConfirmName: "web"}))
	if err != nil {
		t.Fatal(err)
	}
	if rec := waitJob(t, engine, un.Msg.GetJobId()); rec.State != string(jobs.StateSucceeded) {
		t.Fatalf("uninstall %s: %s", rec.State, rec.Error)
	}

	// --- repository changes ---
	upd, err := svc.UpdateRepository(adminCtx, connect.NewRequest(&apiv1.UpdateHelmRepositoryRequest{Id: repoID, Url: "https://mirror.example.com/charts"}))
	if err != nil || !upd.Msg.GetCredentialsDropped() || upd.Msg.GetRepository().GetHasCredentials() || upd.Msg.GetJobId() == "" {
		t.Fatalf("update: %v %v", err, upd)
	}
	if _, err := svc.DeleteRepository(adminCtx, connect.NewRequest(&apiv1.DeleteHelmRepositoryRequest{Id: repoID, ConfirmName: "nope"})); code(err) != connect.CodeInvalidArgument {
		t.Fatalf("delete with wrong name: %v", err)
	}
	if _, err := svc.DeleteRepository(adminCtx, connect.NewRequest(&apiv1.DeleteHelmRepositoryRequest{Id: repoID, ConfirmName: "demo-repo"})); err != nil {
		t.Fatal(err)
	}

	// --- audit: every write with result, values only as hash/keys ---
	rows, err := pool.Query(ctx, "SELECT action, result, details::text FROM audit_log WHERE action LIKE 'helm.%' ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	seen := map[string]int{}
	for rows.Next() {
		var action, result, req string
		if err := rows.Scan(&action, &result, &req); err != nil {
			t.Fatal(err)
		}
		seen[action+":"+result]++
		if strings.Contains(req, "topsecret") || strings.Contains(req, "pw-repo") {
			t.Fatalf("secret in audit entry %s: %s", action, req)
		}
		if action == ActionInstall && result == audit.ResultOK {
			var d map[string]any
			_ = json.Unmarshal([]byte(req), &d)
			if d["values_sha256"] == nil || !strings.Contains(fmt.Sprint(d["values_keys"]), "password") {
				t.Fatalf("install audit details %s", req)
			}
		}
	}
	for _, want := range []string{"helm.repository.add:ok", "helm.repository.add:denied", "helm.release.install:ok", "helm.release.install:denied",
		"helm.release.install.finished:ok", "helm.release.install.finished:error", "helm.release.values_read:ok",
		"helm.release.uninstall:denied", "helm.release.uninstall:ok", "helm.release.uninstall.finished:ok",
		"helm.repository.update:ok", "helm.repository.delete:denied", "helm.repository.delete:ok"} {
		if seen[want] == 0 {
			t.Errorf("no audit entry %s (have %v)", want, seen)
		}
	}
}
