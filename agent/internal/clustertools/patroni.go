package clustertools

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

func newPatroniClient(c PatroniConfig, timeout time.Duration) (*http.Client, error) {
	tr := &http.Transport{Proxy: nil, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}}
	if c.CAFile != "" {
		pem, err := os.ReadFile(c.CAFile)
		if err != nil {
			return nil, fmt.Errorf("clustertools.patroni.ca_file: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("clustertools.patroni.ca_file contains no certificate")
		}
		tr.TLSClientConfig.RootCAs = pool
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: tr,
		// Never follow redirects away from the configured endpoint.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, nil
}

// patroniURL returns the configured base URL for an action's rest_url.
func (c *Config) patroniURL(raw string) (string, error) {
	if raw == "" {
		if len(c.Patroni.AllowedURLs) == 0 {
			return "", errors.New("no patroni url configured")
		}
		raw = c.Patroni.AllowedURLs[0]
	}
	want := strings.TrimSuffix(raw, "/")
	for _, a := range c.Patroni.AllowedURLs {
		if strings.TrimSuffix(a, "/") == want {
			u, err := parseBaseURL(a, c.Patroni.AllowNonLoopback)
			if err != nil {
				return "", err
			}
			return u.String(), nil
		}
	}
	return "", errors.New("rest_url is not in clustertools.patroni.allowed_urls")
}

type patroniClusterJSON struct {
	Scope   string `json:"scope"`
	Pause   bool   `json:"pause"`
	Members []struct {
		Name     string          `json:"name"`
		Role     string          `json:"role"`
		State    string          `json:"state"`
		APIURL   string          `json:"api_url"`
		Host     string          `json:"host"`
		Port     uint32          `json:"port"`
		Timeline uint32          `json:"timeline"`
		Lag      json.RawMessage `json:"lag"`
	} `json:"members"`
}

// ParsePatroniCluster parses the response of GET /cluster.
func ParsePatroniCluster(data []byte) (*agentv1.PatroniClusterState, error) {
	var j patroniClusterJSON
	if err := json.Unmarshal(data, &j); err != nil {
		return nil, fmt.Errorf("parse patroni /cluster: %w", err)
	}
	if j.Members == nil {
		return nil, errors.New("parse patroni /cluster: members missing")
	}
	out := &agentv1.PatroniClusterState{Scope: j.Scope, Paused: j.Pause}
	for _, m := range j.Members {
		lag := int64(-1)
		if len(m.Lag) > 0 {
			if n, err := strconv.ParseInt(string(m.Lag), 10, 64); err == nil {
				lag = n
			}
		}
		if m.Role == "leader" || m.Role == "master" || m.Role == "standby_leader" {
			out.Leader = m.Name
			if len(m.Lag) == 0 {
				lag = 0
			}
		}
		out.Members = append(out.Members, &agentv1.PatroniMember{
			Name: m.Name, Role: m.Role, State: m.State, Host: m.Host, Port: m.Port,
			Timeline: m.Timeline, LagBytes: lag, ApiUrl: m.APIURL,
		})
	}
	return out, nil
}

func (s *Service) patroniDo(ctx context.Context, method, base, path string, body any) (int, []byte, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, rd)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	var secrets []string
	if p := s.cfg.Patroni; p.Username != "" {
		pw, err := os.ReadFile(p.PasswordFile)
		if err != nil {
			return 0, nil, fmt.Errorf("read patroni password file: %w", err)
		}
		trimmed := strings.TrimRight(string(pw), "\r\n")
		if trimmed != "" {
			secrets = append(secrets, trimmed, base64.StdEncoding.EncodeToString([]byte(p.Username+":"+trimmed)))
		}
		req.SetBasicAuth(p.Username, trimmed)
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return 0, nil, redactErr(fmt.Errorf("patroni %s %s: %w", method, path, err), secrets)
	}
	defer resp.Body.Close()
	limit := int64(s.cfg.Patroni.MaxResponseBytes)
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return 0, nil, redactErr(fmt.Errorf("patroni %s %s: %w", method, path, err), secrets)
	}
	if int64(len(data)) > limit {
		return 0, nil, fmt.Errorf("patroni %s %s: response exceeds %d bytes", method, path, limit)
	}
	if len(secrets) > 0 && len(data) > 0 {
		data = []byte(Redact(string(data), secrets))
	}
	return resp.StatusCode, data, nil
}

// PatroniStatus returns the cluster state from the local REST API.
func (s *Service) PatroniStatus(ctx context.Context, restURL string) (*agentv1.PatroniClusterState, error) {
	base, err := s.cfg.patroniURL(restURL)
	if err != nil {
		return nil, err
	}
	code, data, err := s.patroniDo(ctx, http.MethodGet, base, "/cluster", nil)
	if err != nil {
		return nil, err
	}
	if code != http.StatusOK {
		return nil, fmt.Errorf("patroni GET /cluster: HTTP %d: %s", code, shortBody([]byte(RedactText(string(data), nil))))
	}
	return ParsePatroniCluster(data)
}

func member(st *agentv1.PatroniClusterState, name string) *agentv1.PatroniMember {
	for _, m := range st.GetMembers() {
		if m.GetName() == name {
			return m
		}
	}
	return nil
}

// PatroniSwitchover performs a planned switchover.
func (s *Service) PatroniSwitchover(ctx context.Context, op *agentv1.PatroniSwitchover) (*agentv1.ClusterToolCommandResult, error) {
	unlock, err := acquire(ctx, s.patroniMu)
	if err != nil {
		return nil, err
	}
	defer unlock()
	st, err := s.PatroniStatus(ctx, op.GetRestUrl())
	if err != nil {
		return nil, err
	}
	if st.GetPaused() {
		return nil, errors.New("patroni cluster is in maintenance mode (paused)")
	}
	if st.GetLeader() != op.GetLeader() {
		return nil, fmt.Errorf("%q is not the current leader (leader: %q)", op.GetLeader(), st.GetLeader())
	}
	body := map[string]string{"leader": op.GetLeader()}
	if c := op.GetCandidate(); c != "" {
		if member(st, c) == nil {
			return nil, fmt.Errorf("candidate %q is not a cluster member", c)
		}
		body["candidate"] = c
	}
	return s.patroniPost(ctx, op.GetRestUrl(), "/switchover", "switchover", body)
}

// PatroniFailover performs a manual failover to a candidate.
func (s *Service) PatroniFailover(ctx context.Context, op *agentv1.PatroniFailover) (*agentv1.ClusterToolCommandResult, error) {
	unlock, err := acquire(ctx, s.patroniMu)
	if err != nil {
		return nil, err
	}
	defer unlock()
	st, err := s.PatroniStatus(ctx, op.GetRestUrl())
	if err != nil {
		return nil, err
	}
	if member(st, op.GetCandidate()) == nil {
		return nil, fmt.Errorf("candidate %q is not a cluster member", op.GetCandidate())
	}
	if st.GetLeader() == op.GetCandidate() {
		return nil, fmt.Errorf("%q is already the leader", op.GetCandidate())
	}
	return s.patroniPost(ctx, op.GetRestUrl(), "/failover", "failover", map[string]string{"candidate": op.GetCandidate()})
}

func (s *Service) patroniPost(ctx context.Context, restURL, path, opName string, body map[string]string) (*agentv1.ClusterToolCommandResult, error) {
	base, err := s.cfg.patroniURL(restURL)
	if err != nil {
		return nil, err
	}
	code, data, err := s.patroniDo(ctx, http.MethodPost, base, path, body)
	if err != nil {
		return nil, err
	}
	if code != http.StatusOK && code != http.StatusAccepted {
		return nil, fmt.Errorf("patroni POST %s: HTTP %d: %s", path, code, shortBody([]byte(RedactText(string(data), nil))))
	}
	out := RedactText(string(data), nil)
	trunc := false
	if len(out) > s.cfg.MaxOutputBytes {
		out, trunc = out[:s.cfg.MaxOutputBytes], true
	}
	return &agentv1.ClusterToolCommandResult{Tool: "patroni", Operation: opName, Output: strings.TrimSpace(out), Truncated: trunc}, nil
}

func shortBody(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 512 {
		s = s[:512]
	}
	if s == "" {
		return "empty response"
	}
	return s
}
