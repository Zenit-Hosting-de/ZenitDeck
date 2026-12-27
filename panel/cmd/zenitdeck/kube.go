package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"os"
	"path/filepath"
	"regexp"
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

// maxKubeconfigBytes bounds server-returned kubeconfigs before parsing.
const maxKubeconfigBytes = 1 << 20

var (
	kubeTokenRE = regexp.MustCompile(`^zdk_[A-Za-z0-9_-]{1,252}$`)

	forbiddenClusterKeys = map[string]string{
		"certificate-authority": "certificate-authority",
	}
	forbiddenUserKeys = map[string]string{
		"exec":               "exec",
		"auth-provider":      "auth-provider",
		"client-certificate": "client-certificate",
		"client-key":         "client-key",
		"tokenfile":          "tokenFile",
	}
)

func validKubeToken(tok string) bool {
	return kubeTokenRE.MatchString(tok)
}

func isSafeBearerToken(tok string) bool {
	if tok == "" {
		return false
	}
	for i := 0; i < len(tok); i++ {
		if b := tok[i]; b < 0x21 || b > 0x7e {
			return false
		}
	}
	return true
}

func hasUnsafeRune(s string) bool {
	for _, r := range s {
		if unsafeRune(r) {
			return true
		}
	}
	return false
}

func isYAMLDocMarker(line string) bool {
	if strings.HasPrefix(line, "---") || strings.HasPrefix(line, "...") {
		return len(line) == 3 || line[3] == ' ' || line[3] == '\t'
	}
	return false
}

// hasMultipleYAMLDocs rejects multi-document YAML streams (sigs.k8s.io/yaml
// only decodes the first document). A single leading "---" and an optional
// trailing "..." are permitted.
func hasMultipleYAMLDocs(raw string) bool {
	seenContent := false
	sawEnd := false
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSuffix(line, "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if sawEnd {
			return true
		}
		if isYAMLDocMarker(line) {
			if strings.HasPrefix(line, "...") {
				if !seenContent {
					return true
				}
				sawEnd = true
				continue
			}
			if seenContent {
				return true
			}
			seenContent = true
			continue
		}
		seenContent = true
	}
	return false
}

func checkCaseInsensitiveDupKeys(m map[string]any, where string) error {
	seen := make(map[string]string, len(m))
	for k := range m {
		lk := strings.ToLower(k)
		if prev, ok := seen[lk]; ok {
			return fmt.Errorf("duplicate key %q / %q in %s", prev, k, where)
		}
		seen[lk] = k
	}
	return nil
}

func checkForbiddenMapKeys(m map[string]any, forbidden map[string]string, where string) error {
	if err := checkCaseInsensitiveDupKeys(m, where); err != nil {
		return err
	}
	for k := range m {
		if canon, bad := forbidden[strings.ToLower(k)]; bad {
			return fmt.Errorf("forbidden kubeconfig field %s in %s", canon, where)
		}
	}
	return nil
}

func checkForbiddenKubeconfigKeys(rawObj map[string]any) error {
	if err := checkCaseInsensitiveDupKeys(rawObj, "kubeconfig root"); err != nil {
		return err
	}
	for k, v := range rawObj {
		switch strings.ToLower(k) {
		case "clusters":
			items, ok := v.([]any)
			if !ok {
				continue
			}
			for i, item := range items {
				m, ok := item.(map[string]any)
				if !ok {
					return fmt.Errorf("kubeconfig clusters[%d] must be a mapping", i)
				}
				if err := checkCaseInsensitiveDupKeys(m, fmt.Sprintf("clusters[%d]", i)); err != nil {
					return err
				}
				for ck, cv := range m {
					if strings.ToLower(ck) != "cluster" {
						continue
					}
					cm, ok := cv.(map[string]any)
					if !ok {
						return fmt.Errorf("kubeconfig clusters[%d].cluster must be a mapping", i)
					}
					if err := checkForbiddenMapKeys(cm, forbiddenClusterKeys, fmt.Sprintf("clusters[%d].cluster", i)); err != nil {
						return err
					}
				}
			}
		case "users":
			items, ok := v.([]any)
			if !ok {
				continue
			}
			for i, item := range items {
				m, ok := item.(map[string]any)
				if !ok {
					return fmt.Errorf("kubeconfig users[%d] must be a mapping", i)
				}
				if err := checkCaseInsensitiveDupKeys(m, fmt.Sprintf("users[%d]", i)); err != nil {
					return err
				}
				for uk, uv := range m {
					if strings.ToLower(uk) != "user" {
						continue
					}
					um, ok := uv.(map[string]any)
					if !ok {
						return fmt.Errorf("kubeconfig users[%d].user must be a mapping", i)
					}
					if err := checkForbiddenMapKeys(um, forbiddenUserKeys, fmt.Sprintf("users[%d].user", i)); err != nil {
						return err
					}
				}
			}
		case "contexts":
			items, ok := v.([]any)
			if !ok {
				continue
			}
			for i, item := range items {
				m, ok := item.(map[string]any)
				if !ok {
					return fmt.Errorf("kubeconfig contexts[%d] must be a mapping", i)
				}
				if err := checkCaseInsensitiveDupKeys(m, fmt.Sprintf("contexts[%d]", i)); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// parseAndValidateKubeconfig strictly parses a server-issued static kubeconfig
// and rejects exec plugins, auth-provider entries, local filesystem path
// fields, multi-document YAML, duplicate keys, unknown fields, and unsafe tokens.
func parseAndValidateKubeconfig(raw string) (clientcmdv1.Config, error) {
	var cfg clientcmdv1.Config
	if strings.TrimSpace(raw) == "" {
		return cfg, errors.New("empty kubeconfig")
	}
	if len(raw) > maxKubeconfigBytes {
		return cfg, errors.New("kubeconfig exceeds maximum allowed size")
	}
	if hasMultipleYAMLDocs(raw) {
		return cfg, errors.New("multi-document kubeconfig is not allowed")
	}
	jsonBytes, err := yaml.YAMLToJSONStrict([]byte(raw))
	if err != nil {
		return cfg, fmt.Errorf("invalid kubeconfig YAML: %w", err)
	}
	var rawObj map[string]any
	dec := json.NewDecoder(bytes.NewReader(jsonBytes))
	if err := dec.Decode(&rawObj); err != nil {
		return cfg, fmt.Errorf("invalid kubeconfig object: %w", err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return cfg, errors.New("unexpected trailing data in kubeconfig")
	}
	if rawObj == nil {
		return cfg, errors.New("kubeconfig must be a mapping")
	}
	if err := checkForbiddenKubeconfigKeys(rawObj); err != nil {
		return cfg, err
	}
	decStrict := json.NewDecoder(bytes.NewReader(jsonBytes))
	decStrict.DisallowUnknownFields()
	if err := decStrict.Decode(&cfg); err != nil {
		return cfg, fmt.Errorf("invalid kubeconfig schema: %w", err)
	}
	if cfg.APIVersion != "" && cfg.APIVersion != "v1" {
		return cfg, fmt.Errorf("unsupported kubeconfig apiVersion %q", cfg.APIVersion)
	}
	if cfg.Kind != "" && cfg.Kind != "Config" {
		return cfg, fmt.Errorf("unsupported kubeconfig kind %q", cfg.Kind)
	}
	if len(cfg.Clusters) == 0 || len(cfg.AuthInfos) == 0 {
		return cfg, errors.New("kubeconfig must contain at least one cluster and one user")
	}
	for _, cl := range cfg.Clusters {
		if cl.Cluster.CertificateAuthority != "" {
			return cfg, errors.New("forbidden kubeconfig field certificate-authority")
		}
		if hasUnsafeRune(cl.Cluster.Server) {
			return cfg, errors.New("kubeconfig cluster server contains control characters")
		}
	}
	for _, u := range cfg.AuthInfos {
		if u.AuthInfo.Exec != nil {
			return cfg, errors.New("forbidden kubeconfig field exec")
		}
		if u.AuthInfo.AuthProvider != nil {
			return cfg, errors.New("forbidden kubeconfig field auth-provider")
		}
		if u.AuthInfo.ClientCertificate != "" {
			return cfg, errors.New("forbidden kubeconfig field client-certificate")
		}
		if u.AuthInfo.ClientKey != "" {
			return cfg, errors.New("forbidden kubeconfig field client-key")
		}
		if u.AuthInfo.TokenFile != "" {
			return cfg, errors.New("forbidden kubeconfig field tokenFile")
		}
		if u.AuthInfo.Token != "" && !isSafeBearerToken(u.AuthInfo.Token) {
			return cfg, errors.New("kubeconfig token contains invalid characters")
		}
	}
	return cfg, nil
}

// validateStaticKubeconfig validates a server-issued static kubeconfig and
// re-marshals it to canonical YAML so unparsed content cannot slip through.
func validateStaticKubeconfig(raw string) ([]byte, error) {
	cfg, err := parseAndValidateKubeconfig(raw)
	if err != nil {
		return nil, err
	}
	return yaml.Marshal(cfg)
}

// renderExecCredential returns the plugin output for kubectl.
func renderExecCredential(token string, exp time.Time) ([]byte, error) {
	if !validKubeToken(token) {
		return nil, errors.New("invalid kubeconfig token")
	}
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
// the panel (exactly one user with a valid zdk_ token).
func tokenFromKubeconfig(kc string) (string, error) {
	cfg, err := parseAndValidateKubeconfig(kc)
	if err != nil {
		return "", fmt.Errorf("invalid kubeconfig from panel: %w", err)
	}
	if len(cfg.AuthInfos) != 1 || !validKubeToken(cfg.AuthInfos[0].AuthInfo.Token) {
		return "", errors.New("kubeconfig from panel contains no valid kubeconfig token")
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

func pathWithinDir(base, target string) bool {
	cleanBase := filepath.Clean(base)
	cleanTarget := filepath.Clean(target)
	rel, err := filepath.Rel(cleanBase, cleanTarget)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.Dir(rel) != "." {
		return false
	}
	return filepath.Dir(cleanTarget) == cleanBase
}

func (c *cmdCtx) credentialCacheBase() (string, error) {
	dir, err := c.env.CacheDir()
	if err != nil {
		return "", err
	}
	if dir == "" {
		return "", errors.New("cache directory is empty")
	}
	return filepath.Clean(filepath.Join(dir, "zenitdeck", "kube-credential")), nil
}

func (c *cmdCtx) credentialCachePath(clusterID string) (string, error) {
	if !validClusterID(clusterID) {
		return "", fmt.Errorf("invalid cluster id %q", clusterID)
	}
	base, err := c.credentialCacheBase()
	if err != nil {
		return "", err
	}
	target := filepath.Clean(filepath.Join(base, clusterID+".json"))
	if !pathWithinDir(base, target) {
		return "", fmt.Errorf("invalid credential cache path for cluster %q", clusterID)
	}
	return target, nil
}

func readCredentialCache(path string) (credentialCache, bool) {
	var cc credentialCache
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0o077 != 0 || st.Size() > 16<<10 {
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
	if !validClusterID(clusterID) {
		return fmt.Errorf("invalid cluster id %q", clusterID)
	}
	owner := cacheOwner(c.cfg.PanelURL, c.cfg.Token)
	cacheBase, baseErr := c.credentialCacheBase()
	cachePath, cacheErr := c.credentialCachePath(clusterID)
	now := c.env.Now()
	if !*noCache && baseErr == nil && cacheErr == nil && pathWithinDir(cacheBase, cachePath) {
		if cc, ok := readCredentialCache(cachePath); ok && cc.Owner == owner && cc.ExpiresAt.After(now.Add(credentialRenewBefore)) &&
			validKubeToken(cc.Token) {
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
	if !*noCache && baseErr == nil && cacheErr == nil && pathWithinDir(cacheBase, cachePath) {
		b, err := json.Marshal(credentialCache{Owner: owner, Token: token, ExpiresAt: exp})
		if err == nil {
			if err := os.MkdirAll(cacheBase, 0o700); err == nil && pathWithinDir(cacheBase, cachePath) {
				if err := writeFileAtomic(cachePath, b, 0o600); err != nil {
					fmt.Fprintf(c.env.Stderr, "zenitdeck: cannot cache credential: %v\n", err)
				}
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
		out, err = validateStaticKubeconfig(res.Msg.GetKubeconfig())
		if err != nil {
			return fmt.Errorf("panel returned unsafe kubeconfig: %w", err)
		}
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
