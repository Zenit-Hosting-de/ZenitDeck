package k8sapi

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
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

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/migrations"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/clusters"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/importer"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/k8sconfig"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/kubeproxy"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/tunnel"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/keystore"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/pki"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	clusteragentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/clusteragent/v1"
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

func csrPEM(t *testing.T) []byte {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "zenitdeck-cluster-agent"}}, priv)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})
}

func auditCount(t *testing.T, pool *pgxpool.Pool, action, result string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM audit_log WHERE action = $1 AND result = $2`, action, result).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestIntegrationKubernetes covers import (token, YAML, registration),
// status from the agent, kubeconfig tokens (authentication, revocation,
// disabled and locked users), role binding overrides, node links and the
// deletion of a cluster against PostgreSQL with the real migrations.
func TestIntegrationKubernetes(t *testing.T) {
	pool := startDB(t)
	ctx := context.Background()
	q := sqlc.New(pool)
	log := quietLog()

	mkUser := func(name, role string) sqlc.User {
		u, err := q.CreateUser(ctx, sqlc.CreateUserParams{ID: uuid.New(), Username: name, DisplayName: name, PasswordHash: "x", Role: role})
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	alice, bob := mkUser("alice", "admin"), mkUser("bob", "readonly")
	asUser := func(u sqlc.User, role auth.Role, mfaAge time.Duration) context.Context {
		return auth.WithPrincipal(ctx, auth.Principal{UserID: u.ID, Username: u.Username, Role: role, MFA: true, MFAAt: time.Now().Add(-mfaAge)})
	}
	adminCtx := asUser(alice, auth.RoleAdmin, 0)
	bobCtx := asUser(bob, auth.RoleReadonly, 0)

	caPEM, err := pki.Generate()
	if err != nil {
		t.Fatal(err)
	}
	ca, err := pki.Load(caPEM)
	if err != nil {
		t.Fatal(err)
	}
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer := keystore.NewSigner(priv)
	al := audit.New(pool, log)

	cfg := k8sconfig.Default()
	cfg.ClusterAgentImage = "registry.example.org/zenitdeck/cluster-agent@sha256:" + strings.Repeat("ab", 32)
	imp := importer.New(pool, ca, signer, al, log, importer.Options{PublicURL: "https://deck.example.org",
		GatewayEndpoint: "deck.example.org:8443", Config: cfg})
	agents := &fakeAgents{connected: map[uuid.UUID]bool{}}
	rb := &fakeRBAC{}
	var deleted []uuid.UUID
	svc, err := New(Deps{Pool: pool, Audit: al, Log: log, Importer: imp, Clusters: clusters.NewService(pool, nil), RBAC: rb,
		Agents: agents, PublicURL: "https://deck.example.org", Config: cfg, FreshMFAWindow: 5 * time.Minute,
		OnDeleted: func(id uuid.UUID) { deleted = append(deleted, id) }})
	if err != nil {
		t.Fatal(err)
	}

	// --- import ------------------------------------------------------------
	if _, err := svc.CreateImport(bobCtx, connect.NewRequest(&apiv1.CreateK8SImportRequest{Name: "Bad Name", Mode: apiv1.K8SAgentMode_K8S_AGENT_MODE_FULL})); code(err) != connect.CodeInvalidArgument {
		t.Fatalf("invalid name: %v", err)
	}
	res, err := svc.CreateImport(adminCtx, connect.NewRequest(&apiv1.CreateK8SImportRequest{Name: "prod", Mode: apiv1.K8SAgentMode_K8S_AGENT_MODE_FULL}))
	if err != nil {
		t.Fatal(err)
	}
	tok := res.Msg.GetToken()
	clusterID := uuid.MustParse(res.Msg.GetCluster().GetId())
	if !strings.HasPrefix(tok, importer.TokenPrefix) || res.Msg.GetCluster().GetStatus() != apiv1.K8SClusterStatus_K8S_CLUSTER_STATUS_PENDING ||
		!strings.Contains(res.Msg.GetKubectlCommand(), res.Msg.GetManifestUrl()) || time.Until(res.Msg.GetExpiresAt().AsTime()) > time.Hour {
		t.Fatalf("import %+v", res.Msg)
	}
	if _, err := svc.CreateImport(adminCtx, connect.NewRequest(&apiv1.CreateK8SImportRequest{Name: "prod", Mode: apiv1.K8SAgentMode_K8S_AGENT_MODE_READONLY})); code(err) != connect.CodeAlreadyExists {
		t.Fatalf("duplicate name: %v", err)
	}
	var stored int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM import_tokens WHERE token_hash = $1`, importer.HashToken(tok)).Scan(&stored); err != nil || stored != 1 {
		t.Fatalf("token hash not stored: %d %v", stored, err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM import_tokens WHERE convert_from(token_hash, 'SQL_ASCII') LIKE '%zdi_%'`).Scan(&stored); err == nil && stored != 0 {
		t.Fatal("plain token stored")
	}
	// Fetching the YAML does not consume the token.
	for i := 0; i < 2; i++ {
		y, err := imp.Manifest(ctx, tok)
		if err != nil || !strings.Contains(string(y), tok) || !strings.Contains(string(y), clusterID.String()) {
			t.Fatalf("manifest %d: %v", i, err)
		}
	}
	register := func(token string) (*connect.Response[agentv1.RegisterResponse], error) {
		return imp.Register(ctx, connect.NewRequest(&agentv1.RegisterRequest{Token: token, Kind: agentv1.AgentKind_AGENT_KIND_CLUSTER,
			CsrPem: csrPEM(t), Inventory: &agentv1.Inventory{Hostname: "zenitdeck-cluster-agent-abc"}}))
	}
	reg, err := register(tok)
	if err != nil {
		t.Fatal(err)
	}
	agentID := uuid.MustParse(reg.Msg.GetAgentId())
	if _, err := register(tok); code(err) != connect.CodeUnauthenticated {
		t.Fatalf("token reused: %v", err)
	}
	if _, err := imp.Manifest(ctx, tok); err == nil {
		t.Fatal("manifest served for a used token")
	}
	cl, _ := q.GetK8sCluster(ctx, clusterID)
	if cl.Status != clusters.StatusOffline {
		t.Fatalf("status after registration %s", cl.Status)
	}
	if auditCount(t, pool, ActionImport, audit.ResultOK) != 1 || auditCount(t, pool, ActionImport, audit.ResultDenied) != 2 ||
		auditCount(t, pool, "cluster_agent.register", audit.ResultOK) != 1 || auditCount(t, pool, "cluster_agent.register", audit.ResultDenied) != 1 {
		t.Error("import audit records missing")
	}

	// --- status from the agent ----------------------------------------------
	sink := clusters.NewSink(pool, log)
	info := tunnel.AgentInfo{AgentID: agentID, ClusterID: clusterID}
	sink.AgentConnected(ctx, info, &clusteragentv1.Hello{AgentVersion: "0.1.0", KubernetesVersion: "v1.33.1",
		Health: &clusteragentv1.Health{ApiServerReachable: true, KubernetesVersion: "v1.33.1", NodeCount: 3, ReadyNodeCount: 3}})
	agents.connected[clusterID] = true
	got, err := svc.GetCluster(bobCtx, connect.NewRequest(&apiv1.GetK8SClusterRequest{Id: clusterID.String()}))
	if err != nil {
		t.Fatal(err)
	}
	if c := got.Msg.GetCluster(); c.GetStatus() != apiv1.K8SClusterStatus_K8S_CLUSTER_STATUS_ONLINE || c.GetVersion() != "v1.33.1" ||
		c.GetNodeCount() != 3 || c.GetReadyNodeCount() != 3 || !c.GetAgentConnected() || !c.GetApiServerReachable() {
		t.Fatalf("cluster %+v", c)
	}
	sink.AgentHeartbeat(ctx, info, &clusteragentv1.Health{ApiServerReachable: true, NodeCount: 3, ReadyNodeCount: 2, KubernetesVersion: "v1.33.1"})
	if cl, _ := q.GetK8sCluster(ctx, clusterID); cl.Status != clusters.StatusDegraded {
		t.Fatalf("status %s, want degraded", cl.Status)
	}

	// --- kubeconfig tokens --------------------------------------------------
	kc, err := svc.CreateKubeconfig(bobCtx, connect.NewRequest(&apiv1.CreateKubeconfigRequest{ClusterId: clusterID.String(), Name: "laptop"}))
	if err != nil {
		t.Fatal(err)
	}
	var bobToken string
	for _, line := range strings.Split(kc.Msg.GetKubeconfig(), "\n") {
		if l := strings.TrimSpace(line); strings.HasPrefix(l, "token: ") {
			bobToken = strings.TrimPrefix(l, "token: ")
		}
	}
	if !kubeproxy.ValidTokenFormat(bobToken) || !strings.Contains(kc.Msg.GetKubeconfig(), "https://deck.example.org/k8s/clusters/"+clusterID.String()) {
		t.Fatalf("kubeconfig:\n%s", kc.Msg.GetKubeconfig())
	}
	if exp := kc.Msg.GetToken().GetExpiresAt().AsTime(); time.Until(exp) > 8*time.Hour+time.Minute || time.Until(exp) < 7*time.Hour {
		t.Errorf("default TTL: expires %s", exp)
	}
	store := kubeproxy.DBStore{Pool: pool}
	a, err := store.Authenticate(ctx, kubeproxy.HashToken(bobToken))
	if err != nil || a.Username != "bob" || a.Role != "readonly" || a.ClusterID != clusterID || a.AgentMode != "full" {
		t.Fatalf("authenticate: %+v %v", a, err)
	}
	if err := store.Touch(ctx, a.TokenID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Authenticate(ctx, kubeproxy.HashToken(bobToken+"x")); !errors.Is(err, kubeproxy.ErrUnauthenticated) {
		t.Fatalf("unknown token: %v", err)
	}
	// Disabled and locked users cannot use their tokens.
	for _, tc := range []struct{ set, reset string }{
		{`UPDATE users SET disabled = true WHERE id = $1`, `UPDATE users SET disabled = false WHERE id = $1`},
		{`UPDATE users SET locked_until = now() + interval '1 hour' WHERE id = $1`, `UPDATE users SET locked_until = NULL WHERE id = $1`},
	} {
		if _, err := pool.Exec(ctx, tc.set, bob.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Authenticate(ctx, kubeproxy.HashToken(bobToken)); !errors.Is(err, kubeproxy.ErrUnauthenticated) {
			t.Errorf("%s: token still valid (%v)", tc.set, err)
		}
		if _, err := pool.Exec(ctx, tc.reset, bob.ID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.Authenticate(ctx, kubeproxy.HashToken(bobToken)); err != nil {
		t.Fatalf("token after unlock: %v", err)
	}
	// Listing: own tokens only, all_users needs admin.
	own, err := svc.ListKubeconfigTokens(bobCtx, connect.NewRequest(&apiv1.ListKubeconfigTokensRequest{}))
	if err != nil || len(own.Msg.GetTokens()) != 1 || own.Msg.GetTokens()[0].GetName() != "laptop" {
		t.Fatalf("own tokens %v %v", own, err)
	}
	if mine, _ := svc.ListKubeconfigTokens(adminCtx, connect.NewRequest(&apiv1.ListKubeconfigTokensRequest{})); len(mine.Msg.GetTokens()) != 0 {
		t.Error("admin sees other tokens without all_users")
	}
	if all, err := svc.ListKubeconfigTokens(adminCtx, connect.NewRequest(&apiv1.ListKubeconfigTokensRequest{AllUsers: true})); err != nil || len(all.Msg.GetTokens()) != 1 {
		t.Fatalf("all tokens %v", err)
	}
	// Another readonly user cannot revoke bob's token (and does not learn it exists).
	carol := mkUser("carol", "readonly")
	tokID := kc.Msg.GetToken().GetId()
	if _, err := svc.RevokeKubeconfigToken(asUser(carol, auth.RoleReadonly, 0), connect.NewRequest(&apiv1.RevokeKubeconfigTokenRequest{Id: tokID})); code(err) != connect.CodeNotFound {
		t.Fatalf("foreign revoke: %v", err)
	}
	if _, err := svc.RevokeKubeconfigToken(adminCtx, connect.NewRequest(&apiv1.RevokeKubeconfigTokenRequest{Id: tokID})); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Authenticate(ctx, kubeproxy.HashToken(bobToken)); !errors.Is(err, kubeproxy.ErrUnauthenticated) {
		t.Fatal("revoked token still valid")
	}
	if _, err := svc.RevokeKubeconfigToken(adminCtx, connect.NewRequest(&apiv1.RevokeKubeconfigTokenRequest{Id: tokID})); code(err) != connect.CodeFailedPrecondition {
		t.Fatalf("double revoke: %v", err)
	}
	if auditCount(t, pool, ActionKubeconfig, audit.ResultOK) != 1 || auditCount(t, pool, ActionRevokeToken, audit.ResultOK) != 1 ||
		auditCount(t, pool, ActionRevokeToken, audit.ResultDenied) != 2 {
		t.Error("token audit records missing")
	}
	// Token limit per user.
	small := cfg
	small.MaxKubeconfigTokensPerUser = 1
	tk := kubeproxy.NewTokens(small)
	if _, err := tk.Create(ctx, q, kubeproxy.CreateParams{UserID: carol.ID, ClusterID: clusterID}); err != nil {
		t.Fatal(err)
	}
	if _, err := tk.Create(ctx, q, kubeproxy.CreateParams{UserID: carol.ID, ClusterID: clusterID}); err == nil {
		t.Fatal("token limit not enforced")
	}

	// --- role bindings --------------------------------------------------------
	setRB := func(c context.Context, ns, kind, subject, role string) (*connect.Response[apiv1.SetK8SRoleBindingResponse], error) {
		return svc.SetRoleBinding(c, connect.NewRequest(&apiv1.SetK8SRoleBindingRequest{ClusterId: clusterID.String(), Namespace: ns,
			SubjectKind: kind, Subject: subject, ClusterRole: role}))
	}
	set, err := setRB(adminCtx, "team-a", "role", "operator", "edit")
	if err != nil {
		t.Fatal(err)
	}
	if set.Msg.GetReconcileError() != "" || len(rb.reconciled) != 1 || set.Msg.GetBinding().GetKubernetesSubject() != "zenitdeck:role:operator" {
		t.Fatalf("set binding %+v (reconciled %d)", set.Msg, len(rb.reconciled))
	}
	if _, err := setRB(adminCtx, "team-a", "role", "operator", "edit"); code(err) != connect.CodeAlreadyExists {
		t.Fatalf("duplicate binding: %v", err)
	}
	if _, err := setRB(adminCtx, "", "user", "nobody", "view"); code(err) != connect.CodeNotFound {
		t.Fatalf("unknown user: %v", err)
	}
	if _, err := setRB(asUser(alice, auth.RoleAdmin, time.Hour), "", "user", "bob", "view"); code(err) != connect.CodePermissionDenied {
		t.Fatalf("stale MFA: %v", err)
	}
	ub, err := setRB(adminCtx, "", "user", "bob", "view")
	if err != nil {
		t.Fatal(err)
	}
	list, err := svc.ListRoleBindings(bobCtx, connect.NewRequest(&apiv1.ListK8SRoleBindingsRequest{ClusterId: clusterID.String()}))
	if err != nil {
		t.Fatal(err)
	}
	var desc []string
	for _, b := range list.Msg.GetBindings() {
		desc = append(desc, b.GetSubject()+":"+b.GetClusterRole()+"@"+b.GetNamespace())
	}
	// The operator default is replaced by the namespace override.
	if strings.Join(desc, " ") != "admin:cluster-admin@ readonly:view@ bob:view@ operator:edit@team-a" || !list.Msg.GetManaged() || len(list.Msg.GetDrift()) != 1 {
		t.Fatalf("bindings %v managed=%v drift=%v", desc, list.Msg.GetManaged(), list.Msg.GetDrift())
	}
	if _, err := svc.DeleteRoleBinding(adminCtx, connect.NewRequest(&apiv1.DeleteK8SRoleBindingRequest{Id: ub.Msg.GetBinding().GetId()})); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.DeleteRoleBinding(adminCtx, connect.NewRequest(&apiv1.DeleteK8SRoleBindingRequest{Id: ub.Msg.GetBinding().GetId()})); code(err) != connect.CodeNotFound {
		t.Fatalf("double delete: %v", err)
	}
	if auditCount(t, pool, ActionBindingSet, audit.ResultOK) != 2 || auditCount(t, pool, ActionBindingSet, audit.ResultDenied) != 3 ||
		auditCount(t, pool, ActionBindingDelete, audit.ResultOK) != 1 {
		t.Error("binding audit records missing")
	}

	// --- node links (memberships) ----------------------------------------------
	srv, err := q.CreateServer(ctx, sqlc.CreateServerParams{ID: uuid.New(), Name: "web1", Inventory: []byte(`{"hostname":"web1"}`)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.CreateK8sMembership(ctx, sqlc.CreateK8sMembershipParams{ServerID: srv.ID, K8sClusterID: clusterID, Role: "worker", NodeName: "web1", ConfirmedBy: "alice"}); err != nil {
		t.Fatal(err)
	}
	if rows, _ := q.ListServersForNodeLinking(ctx); len(rows) != 0 {
		t.Error("linked server offered for linking")
	}
	opCtx := asUser(alice, auth.RoleOperator, 0)
	if _, err := svc.UnlinkNode(opCtx, connect.NewRequest(&apiv1.UnlinkK8SNodeRequest{ClusterId: clusterID.String(), ServerId: srv.ID.String()})); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.UnlinkNode(opCtx, connect.NewRequest(&apiv1.UnlinkK8SNodeRequest{ClusterId: clusterID.String(), ServerId: srv.ID.String()})); code(err) != connect.CodeNotFound {
		t.Fatalf("double unlink: %v", err)
	}

	// --- delete --------------------------------------------------------------
	del := func(c context.Context, name string) error {
		_, err := svc.DeleteCluster(c, connect.NewRequest(&apiv1.DeleteK8SClusterRequest{Id: clusterID.String(), ConfirmName: name}))
		return err
	}
	if err := del(adminCtx, "prod-x"); code(err) != connect.CodeInvalidArgument {
		t.Fatalf("wrong confirm name: %v", err)
	}
	if err := del(asUser(alice, auth.RoleAdmin, time.Hour), "prod"); code(err) != connect.CodePermissionDenied {
		t.Fatalf("stale MFA: %v", err)
	}
	if len(deleted) != 0 {
		t.Fatalf("OnDeleted called for refused deletes: %v", deleted)
	}
	if err := del(adminCtx, "prod"); err != nil {
		t.Fatal(err)
	}
	if len(agents.dropped) != 1 || agents.dropped[0] != clusterID {
		t.Error("agent not disconnected")
	}
	if len(deleted) != 1 || deleted[0] != clusterID {
		t.Errorf("informers of the deleted cluster not released: %v", deleted)
	}
	var revoked bool
	if err := pool.QueryRow(ctx, `SELECT revoked_at IS NOT NULL FROM agent_certs WHERE agent_id = $1`, agentID).Scan(&revoked); err != nil || !revoked {
		t.Fatalf("agent certificate not revoked: %v", err)
	}
	var left int
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM kubeconfig_tokens) + (SELECT count(*) FROM k8s_role_bindings) + (SELECT count(*) FROM import_tokens) + (SELECT count(*) FROM cluster_agents)`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("rows left after delete: %d %v", left, err)
	}
	if auditCount(t, pool, ActionDelete, audit.ResultOK) != 1 || auditCount(t, pool, ActionDelete, audit.ResultDenied) != 2 {
		t.Error("delete audit records missing")
	}
	if broken, err := al.Verify(ctx); err != nil || broken != 0 {
		t.Fatalf("audit chain broken at %d: %v", broken, err)
	}

	// --- cleanup queries ---------------------------------------------------------
	if _, err := q.DeleteStaleImportTokens(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := q.DeleteStaleKubeconfigTokens(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := q.SetAllK8sClustersOffline(ctx); err != nil {
		t.Fatal(err)
	}
}
