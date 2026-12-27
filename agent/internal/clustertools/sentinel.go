package clustertools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// redisCli returns the redis-cli command for a Sentinel command. The
// password is passed via REDISCLI_AUTH, never as an argument.
func (s *Service) redisCli(args ...string) (Cmd, error) {
	r := s.cfg.RedisSentinel
	base := []string{"-h", r.Host, "-p", strconv.Itoa(r.Port), "--raw"}
	if r.TLS {
		base = append(base, "--tls")
		if r.CAFile != "" {
			base = append(base, "--cacert", r.CAFile)
		}
	}
	c := Cmd{Path: r.RedisCliPath, Args: append(base, args...)}
	if r.PasswordFile != "" {
		pw, err := os.ReadFile(r.PasswordFile)
		if err != nil {
			return Cmd{}, fmt.Errorf("read sentinel password file: %w", err)
		}
		c.Env = []string{"REDISCLI_AUTH=" + strings.TrimRight(string(pw), "\r\n")}
	}
	return c, nil
}

// redisErrPrefixes are error replies redis-cli prints in raw mode.
var redisErrPrefixes = []string{"ERR", "NOAUTH", "WRONGPASS", "NOPERM", "NOGOODSLAVE", "NOQUORUM", "INPROG", "IDONTKNOW", "Could not connect"}

func redisError(out string) error {
	t := strings.TrimSpace(out)
	for _, p := range redisErrPrefixes {
		if strings.HasPrefix(t, p) || strings.HasPrefix(t, "(error) "+p) {
			return errors.New(firstLine(t))
		}
	}
	return nil
}

func firstLine(s string) string {
	l, _, _ := strings.Cut(s, "\n")
	if len(l) > 512 {
		l = l[:512]
	}
	return l
}

// ParseSentinelMasters parses the raw ("--raw") output of SENTINEL MASTERS:
// a flattened list of key/value lines, each master starting with "name".
func ParseSentinelMasters(out string) (*agentv1.RedisSentinelState, error) {
	if err := redisError(out); err != nil {
		return nil, err
	}
	var lines []string
	for _, l := range strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n") {
		lines = append(lines, strings.TrimSpace(l))
	}
	for len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	st := &agentv1.RedisSentinelState{}
	if len(lines) == 0 {
		return st, nil
	}
	if len(lines)%2 != 0 || lines[0] != "name" {
		return nil, errors.New("unrecognized SENTINEL MASTERS output")
	}
	var cur *agentv1.RedisSentinelMaster
	for i := 0; i < len(lines); i += 2 {
		k, v := lines[i], lines[i+1]
		if k == "name" {
			cur = &agentv1.RedisSentinelMaster{Name: v}
			st.Masters = append(st.Masters, cur)
			continue
		}
		switch k {
		case "ip":
			cur.Ip = v
		case "port":
			cur.Port = parseU32(v)
		case "flags":
			cur.Flags = strings.Split(v, ",")
		case "num-slaves", "num-replicas":
			cur.NumReplicas = parseU32(v)
		case "num-other-sentinels":
			cur.NumOtherSentinels = parseU32(v)
		case "quorum":
			cur.Quorum = parseU32(v)
		case "failover-timeout":
			cur.FailoverTimeoutMs, _ = strconv.ParseUint(v, 10, 64)
		}
	}
	return st, nil
}

// RedisSentinelStatus returns the monitored masters and their quorum state.
func (s *Service) RedisSentinelStatus(ctx context.Context) (*agentv1.RedisSentinelState, error) {
	c, err := s.redisCli("SENTINEL", "MASTERS")
	if err != nil {
		return nil, err
	}
	res, err := s.runOK(ctx, s.cfg.timeout(), c)
	if err != nil {
		return nil, fmt.Errorf("sentinel %s: %w", s.sentinelAddr(), err)
	}
	st, err := ParseSentinelMasters(string(res.Stdout))
	if err != nil {
		return nil, redactErr(err, collectSecrets(c, nil))
	}
	for i, m := range st.GetMasters() {
		if i >= s.cfg.RedisSentinel.MaxMasters {
			break
		}
		if !sentinelMasterRe.MatchString(m.GetName()) {
			m.QuorumMessage = "master name not checked (unexpected characters)"
			continue
		}
		c, err := s.redisCli("SENTINEL", "CKQUORUM", m.GetName())
		if err != nil {
			return nil, err
		}
		r, err := s.run(ctx, s.cfg.timeout(), c)
		if err != nil {
			return nil, err
		}
		raw := strings.TrimSpace(string(r.Stdout) + "\n" + string(r.Stderr))
		msg := strings.TrimSpace(firstLine(RedactText(raw, collectSecrets(c, nil))))
		m.QuorumOk = r.ExitCode == 0 && strings.HasPrefix(msg, "OK")
		m.QuorumMessage = msg
	}
	return st, nil
}

// RedisSentinelFailover forces a failover of master.
func (s *Service) RedisSentinelFailover(ctx context.Context, master string) (*agentv1.ClusterToolCommandResult, error) {
	unlock, err := acquire(ctx, s.sentinelMu)
	if err != nil {
		return nil, err
	}
	defer unlock()
	c, err := s.redisCli("SENTINEL", "FAILOVER", master)
	if err != nil {
		return nil, err
	}
	res, err := s.runOK(ctx, s.cfg.timeout(), c)
	if err != nil {
		return nil, err
	}
	secrets := collectSecrets(c, nil)
	out := strings.TrimSpace(string(res.Stdout))
	if out != "OK" {
		redactedOut := RedactText(out, secrets)
		if e := redisError(redactedOut); e != nil {
			return nil, fmt.Errorf("sentinel failover %s: %w", master, e)
		}
		return nil, fmt.Errorf("sentinel failover %s: unexpected reply %q", master, firstLine(redactedOut))
	}
	return s.cmdResultWithSecrets("redis-sentinel", "failover", res, secrets), nil
}

// sentinelAddr is used in messages.
func (s *Service) sentinelAddr() string {
	return hostPort(s.cfg.RedisSentinel.Host, s.cfg.RedisSentinel.Port)
}
