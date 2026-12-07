package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	iofs "io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"connectrpc.com/connect"
	clientcmdv1 "k8s.io/client-go/tools/clientcmd/api/v1"
	"sigs.k8s.io/yaml"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

// kubeProxyPath is the path prefix of the kubeconfig proxy
// (panel/internal/k8s/kubeproxy.PathPrefix).
const kubeProxyPath = "/k8s/clusters/"

// execCredentialAPIVersion is the exec credential API (ARCHITECTURE.md 5.3).
const execCredentialAPIVersion = "client.authentication.k8s.io/v1"

// credentialRenewBefore: a cached credential is renewed this long before it expires.
const credentialRenewBefore = 2 * time.Minute

// Kubeconfig token lifetimes for kube-credential.
const (
	defaultCredentialTTL = time.Hour
	minCredentialTTL     = 5 * time.Minute
	maxCredentialTTL     = 24 * time.Hour
)

// ExecCredential is the output of an exec credential plugin.
type ExecCredential struct {
	APIVersion string               `json:"apiVersion"`
	Kind       string               `json:"kind"`
	Status     ExecCredentialStatus `json:"status"`
}

// ExecCredentialStatus carries the bearer token.
type ExecCredentialStatus struct {
	ExpirationTimestamp string `json:"expirationTimestamp,omitempty"`
	Token               string `json:"token"`
}

// renderExecCredential returns the plugin output for kubectl.
func renderExecCredential(token string, exp time.Time) ([]byte, error) {
	ec := ExecCredential{APIVersion: execCredentialAPIVersion, Kind: "ExecCredential",
		Status: ExecCredentialStatus{Token: token}}
	if !exp.IsZero() {
		ec.Status.ExpirationTimestamp = exp.UTC().Format(time.RFC3339)
	}
	b, err := json.MarshalIndent(ec, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// tokenFromKubeconfig extracts the bearer token of a kubeconfig rendered by
// the panel (exactly one user with a zdk_ token).
func tokenFromKubeconfig(kc string) (string, error) {
	var cfg clientcmdv1.Config
	if err := yaml.Unmarshal([]byte(kc), &cfg); err != nil {
		return "", fmt.Errorf("invalid kubeconfig from panel: %w", err)
	}
	if len(cfg.AuthInfos) != 1 || !strings.HasPrefix(cfg.AuthInfos[0].AuthInfo.Token, "zdk_") {
		return "", errors.New("kubeconfig from panel contains no kubeconfig token")
	}
	return cfg.AuthInfos[0].AuthInfo.Token, nil
}

// credentialCache is a cached kubeconfig token of kube-credential.
type credentialCache struct {
	// Owner binds the cache entry to the panel and the API token in use
	// (SHA-256 of both), so switching tokens never reuses another identity.
	Owner     string    `json:"owner"`
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}

func cacheOwner(panel, apiToken string) string {
	sum := sha256.Sum256([]byte(panel + "\x00" + apiToken))
	return hex.EncodeToString(sum[:])
}

func (c *cmdCtx) credentialCachePath(clusterID string) (string, error) {
	dir, err := c.env.CacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "zenitdeck", "kube-credential", clusterID+".json"), nil
}

func readCredentialCache(path string) (credentialCache, bool) {
	var cc credentialCache
	st, err := os.Stat(path)
	if err != nil || st.Mode().Perm()&0o077 != 0 || st.Size() > 16<<10 {
		return cc, false
	}
	b, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(b, &cc) != nil {
		return cc, false
	}
	return cc, true
}

func runKubeCredential(c *cmdCtx, args []string) error {
	fs := c.flags()
	clusterRef := fs.String("cluster", "", "Kubernetes cluster id or name (required)")
	ttl := fs.Duration("ttl", defaultCredentialTTL, "lifetime of the kubeconfig token (5m..24h)")
	noCache := fs.Bool("no-cache", false, "do not use or store the cached token")
	if _, err := c.parse(fs, args, 0, 0); err != nil {
		return err
	}
	if *clusterRef == "" {
		return usagef("--cluster is required")
	}
	if *ttl < minCredentialTTL || *ttl > maxCredentialTTL {
		return usagef("--ttl must be between %s and %s", minCredentialTTL, maxCredentialTTL)
	}
	cl, err := c.api()
	if err != nil {
		return err
	}
	clusterID, err := c.resolveK8sCluster(cl, *clusterRef)
	if err != nil {
		return err
	}
	owner := cacheOwner(c.cfg.PanelURL, c.cfg.Token)
	cachePath, cacheErr := c.credentialCachePath(clusterID)
	now := c.env.Now()
	if !*noCache && cacheErr == nil {
		if cc, ok := readCredentialCache(cachePath); ok && cc.Owner == owner && cc.ExpiresAt.After(now.Add(credentialRenewBefore)) &&
			strings.HasPrefix(cc.Token, "zdk_") {
			out, err := renderExecCredential(cc.Token, cc.ExpiresAt)
			if err != nil {
				return err
			}
			_, err = c.env.Stdout.Write(out)
			return err
		}
	}
	ctx, cancel := c.call()
	defer cancel()
	res, err := cl.K8s.CreateKubeconfig(ctx, connect.NewRequest(&apiv1.CreateKubeconfigRequest{
		ClusterId: clusterID, TtlSeconds: uint32(ttl.Seconds()), Name: "zenitdeck kube-credential"}))
	if err != nil {
		return err
	}
	token, err := tokenFromKubeconfig(res.Msg.GetKubeconfig())
	if err != nil {
		return err
	}
	exp := res.Msg.GetToken().GetExpiresAt().AsTime()
	if res.Msg.GetToken().GetExpiresAt() == nil {
		exp = now.Add(*ttl)
	}
	if !*noCache && cacheErr == nil {
		b, _ := json.Marshal(credentialCache{Owner: owner, Token: token, ExpiresAt: exp})
		if err := os.MkdirAll(filepath.Dir(cachePath), 0o700); err == nil {
			if err := writeFileAtomic(cachePath, b, 0o600); err != nil {
				fmt.Fprintf(c.env.Stderr, "zenitdeck: cannot cache credential: %v\n", err)
			}
		}
	}
	out, err := renderExecCredential(token, exp)
	if err != nil {
		return err
	}
	_, err = c.env.Stdout.Write(out)
	return err
}

// execKubeconfig renders a kubeconfig whose credentials come from
// "zenitdeck kube-credential" (no token stored in the file).
func execKubeconfig(panelURL, clusterID, clusterName, username, executable, configPath string, caData []byte) ([]byte, error) {
	name := "zenitdeck-" + clusterName
	user := name + "-" + username
	args := []string{"kube-credential", "--cluster", clusterID}
	if configPath != "" {
		args = append([]string{"--config", configPath}, args...)
	}
	cfg := clientcmdv1.Config{
		Kind: "Config", APIVersion: "v1", CurrentContext: name,
		Clusters: []clientcmdv1.NamedCluster{{Name: name, Cluster: clientcmdv1.Cluster{
			Server: strings.TrimRight(panelURL, "/") + kubeProxyPath + clusterID, CertificateAuthorityData: caData,
		}}},
		AuthInfos: []clientcmdv1.NamedAuthInfo{{Name: user, AuthInfo: clientcmdv1.AuthInfo{Exec: &clientcmdv1.ExecConfig{
			APIVersion: execCredentialAPIVersion, Command: executable, Args: args,
			InteractiveMode:    clientcmdv1.NeverExecInteractiveMode,
			InstallHint:        "Install the ZenitDeck CLI (zenitdeck) and set ZENITDECK_TOKEN or run \"zenitdeck login\".",
			ProvideClusterInfo: false,
		}}}},
		Contexts: []clientcmdv1.NamedContext{{Name: name, Context: clientcmdv1.Context{Cluster: name, AuthInfo: user}}},
	}
	return yaml.Marshal(cfg)
}

func runKubeconfigGet(c *cmdCtx, args []string) error {
	fs := c.flags()
	file := fs.String("file", "-", "output file (- = stdout); written with mode 0600")
	force := fs.Bool("force", false, "overwrite an existing file")
	ttl := fs.Duration("ttl", 0, "token lifetime (0 = panel default)")
	name := fs.String("name", "", "token label shown in the panel")
	execMode := fs.Bool("exec", false, "use \"zenitdeck kube-credential\" for short-lived tokens instead of embedding a token")
	pos, err := c.parse(fs, args, 1, 1)
	if err != nil {
		return err
	}
	if *ttl < 0 || *ttl > 366*24*time.Hour {
		return usagef("invalid --ttl")
	}
	if len(*name) > 64 {
		return usagef("--name must be at most 64 characters")
	}
	cl, err := c.api()
	if err != nil {
		return err
	}
	clusterID, err := c.resolveK8sCluster(cl, pos[0])
	if err != nil {
		return err
	}
	ctx, cancel := c.call()
	defer cancel()
	var out []byte
	if *execMode {
		gc, err := cl.K8s.GetCluster(ctx, connect.NewRequest(&apiv1.GetK8SClusterRequest{Id: clusterID}))
		if err != nil {
			return err
		}
		me, err := cl.Auth.Me(ctx, connect.NewRequest(&apiv1.MeRequest{}))
		if err != nil {
			return err
		}
		exe, err := c.env.Executable()
		if err != nil {
			return fmt.Errorf("cannot determine the path of zenitdeck: %w", err)
		}
		var caData []byte
		if c.cfg.CAFile != "" {
			if caData, err = os.ReadFile(c.cfg.CAFile); err != nil {
				return err
			}
		}
		// An explicit --config must be passed on to the plugin
		// (ZENITDECK_CONFIG and ZENITDECK_TOKEN are inherited by kubectl).
		cfgArg := ""
		if c.cfgPath != "" {
			if cfgArg, err = filepath.Abs(c.cfgPath); err != nil {
				return err
			}
		}
		out, err = execKubeconfig(c.cfg.PanelURL, clusterID, gc.Msg.GetCluster().GetName(), me.Msg.GetUser().GetUsername(), exe, cfgArg, caData)
		if err != nil {
			return err
		}
	} else {
		res, err := cl.K8s.CreateKubeconfig(ctx, connect.NewRequest(&apiv1.CreateKubeconfigRequest{
			ClusterId: clusterID, TtlSeconds: uint32(ttl.Seconds()), Name: *name}))
		if err != nil {
			return err
		}
		out = []byte(res.Msg.GetKubeconfig())
	}
	if *file == "-" {
		_, err := c.env.Stdout.Write(out)
		return err
	}
	if _, err := os.Stat(*file); err == nil && !*force {
		return fmt.Errorf("%s exists (use --force to overwrite)", *file)
	} else if err != nil && !errors.Is(err, iofs.ErrNotExist) {
		return err
	}
	if err := writeFileAtomic(*file, out, 0o600); err != nil {
		return err
	}
	fmt.Fprintf(c.env.Stderr, "kubeconfig written to %s\n", *file)
	return nil
}
