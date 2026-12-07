package server_test

// Feature checks of the end-to-end test (TestEndToEndRealAgent) for Phase 1
// steps 8-9 (Linux users and SSH keys, firewall) and Phase 2 (Kubernetes).
// The node agent runs unprivileged with users and firewall switched off by
// its local policy, so those paths assert the error mapping and the
// panel-side checks (key library, lockout analysis). The Kubernetes part runs
// the real cluster agent binary against an in-process fake API server: import,
// registration, the mTLS tunnel, the kubeconfig proxy with impersonation and
// node listing through the tunnel.

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"golang.org/x/crypto/ssh"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

// e2eClusterAgentImage satisfies kubernetes.cluster_agent_image (pinned by
// digest); the image itself is never pulled.
const e2eClusterAgentImage = "registry.example.org/zenitdeck/cluster-agent@sha256:" +
	"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// checkAccounts covers AccountService and SSHKeyLibraryService. The agent's
// local policy has users off: server-side user calls map the refused
// capability; the key library works without the agent.
func checkAccounts(t *testing.T, ctx context.Context, viewer, admin *http.Client, base, serverID string) {
	t.Helper()
	acc := apiv1connect.NewAccountServiceClient(viewer, base)
	_, err := acc.ListServerUsers(ctx, connect.NewRequest(&apiv1.ListServerUsersRequest{ServerId: serverID}))
	wantCode(t, "list users with users disabled by the agent policy", err, connect.CodeFailedPrecondition)
	_, err = acc.ListServerUsers(ctx, connect.NewRequest(&apiv1.ListServerUsersRequest{ServerId: "not-a-uuid"}))
	wantCode(t, "list users with an invalid server id", err, connect.CodeInvalidArgument)
	_, err = acc.CreateServerUser(ctx, connect.NewRequest(&apiv1.CreateServerUserRequest{ServerId: serverID, Name: "deploy"}))
	wantCode(t, "create user as readonly", err, connect.CodePermissionDenied)

	lib := apiv1connect.NewSSHKeyLibraryServiceClient(admin, base)
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub))) + " e2e@zenitdeck"
	created, err := lib.CreateKey(ctx, connect.NewRequest(&apiv1.CreateSSHKeyRequest{Name: "e2e-key", PublicKey: line}))
	if err != nil {
		t.Fatalf("create ssh key: %v", err)
	}
	if fp := created.Msg.GetKey().GetFingerprint(); fp != ssh.FingerprintSHA256(sshPub) {
		t.Fatalf("fingerprint %q, want %q", fp, ssh.FingerprintSHA256(sshPub))
	}
	privPEM, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	_, err = lib.CreateKey(ctx, connect.NewRequest(&apiv1.CreateSSHKeyRequest{Name: "e2e-private", PublicKey: string(pem.EncodeToMemory(privPEM))}))
	wantCode(t, "private key refused", err, connect.CodeInvalidArgument)
	_, err = lib.CreateKey(ctx, connect.NewRequest(&apiv1.CreateSSHKeyRequest{Name: "e2e-key", PublicKey: line}))
	wantCode(t, "duplicate key name", err, connect.CodeAlreadyExists)
	_, err = apiv1connect.NewSSHKeyLibraryServiceClient(viewer, base).CreateKey(ctx,
		connect.NewRequest(&apiv1.CreateSSHKeyRequest{Name: "e2e-viewer", PublicKey: line}))
	wantCode(t, "create key as readonly", err, connect.CodePermissionDenied)
	keys, err := apiv1connect.NewSSHKeyLibraryServiceClient(viewer, base).ListKeys(ctx, connect.NewRequest(&apiv1.ListSSHKeysRequest{}))
	if err != nil || len(keys.Msg.GetKeys()) != 1 || keys.Msg.GetKeys()[0].GetName() != "e2e-key" {
		t.Fatalf("list keys: %v %v", keys, err)
	}
	_, err = apiv1connect.NewAccountServiceClient(admin, base).SetAuthorizedKeys(ctx, connect.NewRequest(&apiv1.SetAuthorizedKeysRequest{
		ServerId: serverID, User: "Not A User", KeyIds: []string{created.Msg.GetKey().GetId()},
	}))
	wantCode(t, "keys of an invalid user name", err, connect.CodeInvalidArgument)
}

// checkFirewall covers FirewallService: the agent's policy has the firewall
// off (observe error, no backend), the panel-side lockout analysis and
// templates work regardless.
func checkFirewall(t *testing.T, ctx context.Context, viewer, admin *http.Client, base, serverID string) {
	t.Helper()
	fw := apiv1connect.NewFirewallServiceClient(viewer, base)
	st, err := fw.GetFirewall(ctx, connect.NewRequest(&apiv1.GetFirewallRequest{ServerId: serverID}))
	if err != nil {
		t.Fatalf("get firewall: %v", err)
	}
	if !st.Msg.GetConnected() || st.Msg.GetObserveError() == "" || st.Msg.GetManaged() {
		t.Fatalf("firewall state with the capability off: %v", st.Msg)
	}
	// Default deny without an SSH rule: the plan warns about the lockout.
	lockout := &apiv1.FirewallRuleset{InputPolicy: apiv1.FirewallPolicy_FIREWALL_POLICY_DROP, Rules: []*apiv1.FirewallRule{{
		Direction: apiv1.FirewallDirection_FIREWALL_DIRECTION_IN, Action: apiv1.FirewallVerdict_FIREWALL_VERDICT_ACCEPT,
		Protocol: apiv1.FirewallProtocol_FIREWALL_PROTOCOL_TCP, Ports: []*apiv1.FirewallPortRange{{From: 443}},
	}}}
	plan, err := fw.PlanFirewall(ctx, connect.NewRequest(&apiv1.PlanFirewallRequest{ServerId: serverID, Ruleset: lockout}))
	if err != nil {
		t.Fatalf("plan firewall: %v", err)
	}
	codes := map[string]bool{}
	for _, w := range plan.Msg.GetWarnings() {
		codes[w.GetCode()] = true
	}
	if !plan.Msg.GetRequiresConfirmation() || !codes["ssh_blocked"] {
		t.Fatalf("plan without SSH rule: confirmation=%v warnings=%v", plan.Msg.GetRequiresConfirmation(), plan.Msg.GetWarnings())
	}
	bad := &apiv1.FirewallRuleset{InputPolicy: apiv1.FirewallPolicy_FIREWALL_POLICY_DROP, Rules: []*apiv1.FirewallRule{{
		Direction: apiv1.FirewallDirection_FIREWALL_DIRECTION_IN, Action: apiv1.FirewallVerdict_FIREWALL_VERDICT_ACCEPT,
		Protocol: apiv1.FirewallProtocol_FIREWALL_PROTOCOL_TCP, Ports: []*apiv1.FirewallPortRange{{From: 70000}},
	}}}
	_, err = fw.PlanFirewall(ctx, connect.NewRequest(&apiv1.PlanFirewallRequest{ServerId: serverID, Ruleset: bad}))
	wantCode(t, "plan with an invalid port", err, connect.CodeInvalidArgument)
	_, err = fw.ApplyFirewall(ctx, connect.NewRequest(&apiv1.ApplyFirewallRequest{ServerId: serverID, Ruleset: lockout}))
	wantCode(t, "apply as readonly", err, connect.CodePermissionDenied)
	_, err = apiv1connect.NewFirewallServiceClient(admin, base).ApplyFirewall(ctx,
		connect.NewRequest(&apiv1.ApplyFirewallRequest{ServerId: serverID, Ruleset: lockout}))
	wantCode(t, "apply with warnings without force", err, connect.CodeFailedPrecondition)

	tpl, err := apiv1connect.NewFirewallServiceClient(admin, base).CreateTemplate(ctx, connect.NewRequest(&apiv1.CreateFirewallTemplateRequest{
		Name: "e2e-web", Description: "web server", Ruleset: lockout,
	}))
	if err != nil {
		t.Fatalf("create template: %v", err)
	}
	list, err := fw.ListTemplates(ctx, connect.NewRequest(&apiv1.ListFirewallTemplatesRequest{}))
	if err != nil || len(list.Msg.GetTemplates()) != 1 || list.Msg.GetTemplates()[0].GetId() != tpl.Msg.GetTemplate().GetId() {
		t.Fatalf("list templates: %v %v", list, err)
	}
}

// fakeAPIServer is the Kubernetes API server of the tunnel test: it stores
// the cluster agent's Secret, answers the health checks, lists one node and
// records the impersonation of proxied requests.
type fakeAPIServer struct {
	srv   *httptest.Server
	token string

	mu           sync.Mutex
	secret       corev1.Secret
	impersonated []string
}

const (
	fakeSecretNS   = "zenitdeck-system"
	fakeSecretName = "zenitdeck-cluster-agent"
)

func newFakeAPIServer(t *testing.T) *fakeAPIServer {
	t.Helper()
	f := &fakeAPIServer{token: "e2e-service-account-token"}
	f.secret = corev1.Secret{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{Name: fakeSecretName, Namespace: fakeSecretNS, ResourceVersion: "1"},
		Data:       map[string][]byte{},
	}
	f.srv = httptest.NewTLSServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fakeAPIServer) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+f.token {
		writeJSON(w, http.StatusUnauthorized, metav1.Status{Status: "Failure", Code: 401, Reason: metav1.StatusReasonUnauthorized})
		return
	}
	secretPath := "/api/v1/namespaces/" + fakeSecretNS + "/secrets/" + fakeSecretName
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/version":
		writeJSON(w, http.StatusOK, map[string]string{"major": "1", "minor": "31", "gitVersion": "v1.31.0"})
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/nodes":
		writeJSON(w, http.StatusOK, corev1.NodeList{
			TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "NodeList"},
			Items: []corev1.Node{{
				ObjectMeta: metav1.ObjectMeta{Name: "e2e-node-1", Labels: map[string]string{"node-role.kubernetes.io/control-plane": "true"}},
				Status: corev1.NodeStatus{
					Conditions:  []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
					NodeInfo:    corev1.NodeSystemInfo{KubeletVersion: "v1.31.0"},
					Addresses:   []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "192.0.2.10"}},
					Capacity:    corev1.ResourceList{},
					Allocatable: corev1.ResourceList{},
				},
			}},
		})
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces":
		f.mu.Lock()
		f.impersonated = append(f.impersonated, r.Header.Get("Impersonate-User")+"|"+strings.Join(r.Header.Values("Impersonate-Group"), ","))
		f.mu.Unlock()
		writeJSON(w, http.StatusOK, corev1.NamespaceList{
			TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "NamespaceList"},
			Items:    []corev1.Namespace{{ObjectMeta: metav1.ObjectMeta{Name: "default"}}},
		})
	case r.Method == http.MethodGet && r.URL.Path == secretPath:
		f.mu.Lock()
		defer f.mu.Unlock()
		writeJSON(w, http.StatusOK, f.secret)
	case r.Method == http.MethodPut && r.URL.Path == secretPath:
		// client-go sends protobuf or JSON.
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		var in *corev1.Secret
		if err == nil {
			var obj runtime.Object
			if obj, _, err = scheme.Codecs.UniversalDeserializer().Decode(body, nil, nil); err == nil {
				var ok bool
				if in, ok = obj.(*corev1.Secret); !ok {
					err = fmt.Errorf("not a secret: %T", obj)
				}
			}
		}
		if err != nil {
			writeJSON(w, http.StatusBadRequest, metav1.Status{Status: "Failure", Code: 400, Message: err.Error()})
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if in.ResourceVersion != f.secret.ResourceVersion {
			writeJSON(w, http.StatusConflict, metav1.Status{Status: "Failure", Code: 409, Reason: metav1.StatusReasonConflict})
			return
		}
		rv, _ := strconv.Atoi(f.secret.ResourceVersion)
		in.ResourceVersion = strconv.Itoa(rv + 1)
		f.secret = *in
		writeJSON(w, http.StatusOK, f.secret)
	default:
		writeJSON(w, http.StatusNotFound, metav1.Status{Status: "Failure", Code: 404, Reason: metav1.StatusReasonNotFound})
	}
}

func (f *fakeAPIServer) impersonations() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.impersonated...)
}

// buildClusterAgent compiles the real cluster agent binary.
func buildClusterAgent(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "zenitdeck-cluster-agent")
	dir, err := filepath.Abs(filepath.Join("..", "..", "..", "cluster-agent"))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "build", "-o", bin, "./cmd/zenitdeck-cluster-agent")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build cluster agent: %v\n%s", err, out)
	}
	return bin
}

var kubeconfigTokenRe = regexp.MustCompile(`zdk_[A-Za-z0-9_-]{43}`)

// checkKubernetes imports a cluster, runs the real cluster agent against the
// fake API server and uses the tunnel through the kubeconfig proxy and the
// node API.
func checkKubernetes(t *testing.T, ctx context.Context, viewer, admin *http.Client, base, caFingerprint string) {
	t.Helper()
	k8s := apiv1connect.NewKubernetesServiceClient(admin, base)
	_, err := apiv1connect.NewKubernetesServiceClient(viewer, base).CreateImport(ctx,
		connect.NewRequest(&apiv1.CreateK8SImportRequest{Name: "e2e-viewer", Mode: apiv1.K8SAgentMode_K8S_AGENT_MODE_FULL}))
	wantCode(t, "import as readonly", err, connect.CodePermissionDenied)
	imp, err := k8s.CreateImport(ctx, connect.NewRequest(&apiv1.CreateK8SImportRequest{Name: "e2e-k8s", Mode: apiv1.K8SAgentMode_K8S_AGENT_MODE_FULL}))
	if err != nil {
		t.Fatalf("create import: %v", err)
	}
	clusterID := imp.Msg.GetCluster().GetId()

	// The import YAML is served for the token only.
	hc := admin
	res, err := hc.Get(imp.Msg.GetManifestUrl())
	if err != nil {
		t.Fatalf("import yaml: %v", err)
	}
	body, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK || !strings.Contains(string(body), clusterID) || !strings.Contains(string(body), e2eClusterAgentImage) {
		t.Fatalf("import yaml: %d\n%s", res.StatusCode, body)
	}
	res, err = hc.Get(base + "/import/zdi_" + strings.Repeat("A", 43) + ".yaml")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("import yaml with an unknown token: %d", res.StatusCode)
	}

	// Real cluster agent against the fake API server.
	api := newFakeAPIServer(t)
	dir := t.TempDir()
	caFile := filepath.Join(dir, "ca.crt")
	tokenFile := filepath.Join(dir, "token")
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: api.srv.Certificate().Raw})
	if err := os.WriteFile(caFile, caPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tokenFile, []byte(api.token), 0o600); err != nil {
		t.Fatal(err)
	}
	agentCfg, err := json.Marshal(map[string]any{
		"panel_url": base, "ca_fingerprint": caFingerprint, "enroll_token": imp.Msg.GetToken(),
		"cluster_id": clusterID, "mode": "full",
		"secret":                     map[string]any{"namespace": fakeSecretNS, "name": fakeSecretName},
		"kubernetes":                 map[string]any{"api_server_url": api.srv.URL, "ca_file": caFile, "token_file": tokenFile},
		"heartbeat_interval_seconds": 1, "health_interval_seconds": 5,
		"log": map[string]any{"level": "debug", "format": "text"},
	})
	if err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "config.json")
	if err := os.WriteFile(cfgPath, agentCfg, 0o600); err != nil {
		t.Fatal(err)
	}
	bin := buildClusterAgent(t)
	out := &syncBuffer{}
	cmd := exec.Command(bin, "run", "--config", cfgPath)
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatalf("start cluster agent: %v", err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-done
		if t.Failed() {
			t.Logf("cluster agent output:\n%s", out.String())
		}
	})

	eventually(t, "kubernetes cluster online", 60*time.Second, func() error {
		select {
		case <-done:
			t.Fatalf("cluster agent exited:\n%s", out.String())
		default:
		}
		got, err := apiv1connect.NewKubernetesServiceClient(viewer, base).GetCluster(ctx, connect.NewRequest(&apiv1.GetK8SClusterRequest{Id: clusterID}))
		if err != nil {
			return err
		}
		c := got.Msg.GetCluster()
		if !c.GetAgentConnected() || c.GetStatus() != apiv1.K8SClusterStatus_K8S_CLUSTER_STATUS_ONLINE || c.GetNodeCount() != 1 {
			return fmt.Errorf("cluster %v", c)
		}
		return nil
	})

	// kubectl through the proxy: kubeconfig token, tunnel, impersonation.
	kc, err := k8s.CreateKubeconfig(ctx, connect.NewRequest(&apiv1.CreateKubeconfigRequest{ClusterId: clusterID, Name: "e2e"}))
	if err != nil {
		t.Fatalf("create kubeconfig: %v", err)
	}
	token := kubeconfigTokenRe.FindString(kc.Msg.GetKubeconfig())
	if token == "" || !strings.Contains(kc.Msg.GetKubeconfig(), base+"/k8s/clusters/"+clusterID) {
		t.Fatalf("kubeconfig without token or proxy server:\n%s", kc.Msg.GetKubeconfig())
	}
	kubectl := func(tok string) (int, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/k8s/clusters/"+clusterID+"/api/v1/namespaces", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		// kubectl has no cookies: a plain client with the panel's roots.
		res, err := (&http.Client{Transport: hc.Transport, Timeout: 30 * time.Second}).Do(req)
		if err != nil {
			t.Fatalf("proxy request: %v", err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	if code, body := kubectl(token); code != http.StatusOK || !strings.Contains(body, `"default"`) {
		t.Fatalf("proxied list namespaces: %d %s", code, body)
	}
	if got := api.impersonations(); len(got) == 0 || got[len(got)-1] != "zenitdeck:user:admin|zenitdeck:role:admin" {
		t.Fatalf("impersonation seen by the API server: %v", got)
	}
	if code, _ := kubectl("zdk_" + strings.Repeat("A", 43)); code != http.StatusUnauthorized {
		t.Fatalf("proxy with an unknown token: %d", code)
	}

	// Node management through the tunnel (background identity).
	nodes, err := apiv1connect.NewK8SNodeServiceClient(viewer, base).ListNodes(ctx, connect.NewRequest(&apiv1.ListK8SNodesRequest{ClusterId: clusterID}))
	if err != nil || len(nodes.Msg.GetNodes()) != 1 || nodes.Msg.GetNodes()[0].GetName() != "e2e-node-1" {
		t.Fatalf("list nodes: %v %v", nodes, err)
	}
	// Provisioning and Helm answer without a running workflow.
	if _, err := apiv1connect.NewProvisioningServiceClient(viewer, base).GetDistributions(ctx,
		connect.NewRequest(&apiv1.ProvGetDistributionsRequest{})); err != nil {
		t.Fatalf("provisioning distributions: %v", err)
	}
	if _, err := apiv1connect.NewHelmServiceClient(viewer, base).ListRepositories(ctx,
		connect.NewRequest(&apiv1.ListHelmRepositoriesRequest{})); err != nil {
		t.Fatalf("helm repositories: %v", err)
	}
}
