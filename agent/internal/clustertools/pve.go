package clustertools

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// ErrNotClustered marks the pvecm answer of a node without corosync.conf.
var ErrNotClustered = errors.New("node is not part of a Proxmox VE cluster")

var pveMemberRe = regexp.MustCompile(`^\s*(0x[0-9A-Fa-f]+)\s+(\d+)\s+(\S+)(\s+\(local\))?\s*$`)

// ParsePvecmStatus parses the text output of "pvecm status".
func ParsePvecmStatus(out string) (*agentv1.PveClusterStatus, error) {
	st := &agentv1.PveClusterStatus{Clustered: true}
	section := ""
	sc := bufio.NewScanner(strings.NewReader(out))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	seenQuorate := false
	for sc.Scan() {
		line := sc.Text()
		t := strings.TrimSpace(line)
		if t == "" || strings.Trim(t, "-") == "" {
			continue
		}
		if strings.HasSuffix(t, "information") && !strings.Contains(t, ":") {
			section = t
			continue
		}
		if section == "Membership information" {
			if strings.HasPrefix(t, "Nodeid") {
				continue
			}
			m := pveMemberRe.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			id, err := strconv.ParseUint(strings.TrimPrefix(strings.ToLower(m[1]), "0x"), 16, 32)
			if err != nil {
				continue
			}
			votes, _ := strconv.ParseUint(m[2], 10, 32)
			st.Nodes = append(st.Nodes, &agentv1.PveNode{
				NodeId: uint32(id), Votes: uint32(votes), Address: m[3], Online: true, Local: m[4] != "",
			})
			continue
		}
		k, v, ok := strings.Cut(t, ":")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		first := v
		if f := strings.Fields(v); len(f) > 0 {
			first = f[0]
		}
		switch k {
		case "Name":
			st.ClusterName = v
		case "Config Version":
			st.ConfigVersion = parseU32(first)
		case "Transport":
			st.Transport = v
		case "Quorate":
			st.Quorate = strings.EqualFold(first, "yes")
			seenQuorate = true
		case "Expected votes":
			st.ExpectedVotes = parseU32(first)
		case "Total votes":
			st.TotalVotes = parseU32(first)
		case "Quorum":
			st.Quorum = parseU32(first)
		case "Node ID":
			if id, err := strconv.ParseUint(strings.TrimPrefix(strings.ToLower(first), "0x"), 16, 32); err == nil {
				st.LocalNodeId = uint32(id)
			}
		case "Flags":
			if !seenQuorate {
				st.Quorate = strings.Contains(" "+v+" ", " Quorate ")
			}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if st.ClusterName == "" && st.Quorum == 0 && len(st.Nodes) == 0 {
		return nil, errors.New("unrecognized pvecm status output")
	}
	if st.TotalVotes >= st.Quorum && st.Quorum > 0 {
		st.TolerableVoteLoss = st.TotalVotes - st.Quorum
	}
	return st, nil
}

func parseU32(s string) uint32 {
	n, err := strconv.ParseUint(s, 10, 32)
	if err != nil {
		return 0
	}
	return uint32(n)
}

// pveshEntry is an element of "pvesh get /cluster/status --output-format json".
type pveshEntry struct {
	Type    string `json:"type"`
	ID      string `json:"id"`
	Name    string `json:"name"`
	IP      string `json:"ip"`
	NodeID  uint32 `json:"nodeid"`
	Online  int    `json:"online"`
	Local   int    `json:"local"`
	Quorate int    `json:"quorate"`
	Version uint32 `json:"version"`
}

// MergePveshStatus adds node names and offline nodes from the pvesh
// /cluster/status JSON to st.
func MergePveshStatus(st *agentv1.PveClusterStatus, data []byte) error {
	var entries []pveshEntry
	if err := json.Unmarshal(data, &entries); err != nil {
		return fmt.Errorf("parse pvesh /cluster/status: %w", err)
	}
	byID := map[uint32]*agentv1.PveNode{}
	for _, n := range st.Nodes {
		byID[n.NodeId] = n
	}
	for _, e := range entries {
		switch e.Type {
		case "cluster":
			if st.ClusterName == "" {
				st.ClusterName = e.Name
			}
			if st.ConfigVersion == 0 {
				st.ConfigVersion = e.Version
			}
		case "node":
			n, ok := byID[e.NodeID]
			if !ok {
				n = &agentv1.PveNode{NodeId: e.NodeID}
				byID[e.NodeID] = n
				st.Nodes = append(st.Nodes, n)
			}
			n.Name = e.Name
			if e.IP != "" {
				n.Address = e.IP
			}
			n.Online = e.Online == 1
			n.Local = n.Local || e.Local == 1
		}
	}
	sort.Slice(st.Nodes, func(i, j int) bool { return st.Nodes[i].NodeId < st.Nodes[j].NodeId })
	return nil
}

func (s *Service) pvecm(args ...string) Cmd { return Cmd{Path: s.cfg.Pve.PvecmPath, Args: args} }

func (s *Service) joinTimeout() time.Duration {
	return time.Duration(s.cfg.Pve.JoinTimeoutSeconds) * time.Second
}

// PveStatus returns the cluster status of this node.
func (s *Service) PveStatus(ctx context.Context) (*agentv1.PveClusterStatus, error) {
	res, err := s.run(ctx, s.cfg.timeout(), s.pvecm("status"))
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		if notClustered(res) {
			return &agentv1.PveClusterStatus{Clustered: false}, nil
		}
		return nil, fmt.Errorf("pvecm status exited with code %d: %s", res.ExitCode, lastLineRedacted(res, nil))
	}
	st, err := ParsePvecmStatus(string(res.Stdout))
	if err != nil {
		return nil, err
	}
	if s.cfg.Pve.PveshPath != "" {
		r, err := s.runOK(ctx, s.cfg.timeout(), Cmd{Path: s.cfg.Pve.PveshPath,
			Args: []string{"get", "/cluster/status", "--output-format", "json"}})
		switch {
		case err != nil:
			st.Warnings = append(st.Warnings, "pvesh: "+err.Error())
		default:
			if err := MergePveshStatus(st, r.Stdout); err != nil {
				st.Warnings = append(st.Warnings, err.Error())
			}
		}
	}
	return st, nil
}

func notClustered(r RunResult) bool {
	o := strings.ToLower(string(r.Stderr) + string(r.Stdout))
	return strings.Contains(o, "corosync.conf") && (strings.Contains(o, "does not exist") || strings.Contains(o, "part of a cluster"))
}

func (s *Service) requireNotClustered(ctx context.Context) error {
	st, err := s.PveStatus(ctx)
	if err != nil {
		return err
	}
	if st.GetClustered() {
		return fmt.Errorf("node is already member of cluster %q", st.GetClusterName())
	}
	return nil
}

// PveCreate creates a cluster on this node.
func (s *Service) PveCreate(ctx context.Context, op *agentv1.PveCreate) (*agentv1.ClusterToolCommandResult, error) {
	unlock, err := acquire(ctx, s.pveMu)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := s.requireNotClustered(ctx); err != nil {
		return nil, err
	}
	args := []string{"create", op.GetClusterName()}
	if l := op.GetLink0Address(); l != "" {
		args = append(args, "--link0", l)
	}
	res, err := s.runOK(ctx, s.joinTimeout(), s.pvecm(args...))
	if err != nil {
		return nil, err
	}
	return s.cmdResult("pvecm", "create", res), nil
}

// PveJoinArgs returns the pvecm arguments and stdin of a join. The password
// is only ever passed on stdin.
func PveJoinArgs(op *agentv1.PveJoin) ([]string, []byte) {
	args := []string{"add", op.GetPeerAddress()}
	if fp := op.GetFingerprint(); fp != "" {
		args = append(args, "--fingerprint", strings.ToUpper(fp))
	}
	if l := op.GetLink0Address(); l != "" {
		args = append(args, "--link0", l)
	}
	if op.GetUseSsh() {
		return append(args, "--use_ssh", "1"), nil
	}
	return args, []byte(op.GetPassword() + "\n")
}

func pveJoinSecrets(op *agentv1.PveJoin) []string {
	if p := op.GetPassword(); p != "" {
		return []string{p}
	}
	return nil
}

// PveJoin joins this node to an existing cluster.
func (s *Service) PveJoin(ctx context.Context, op *agentv1.PveJoin) (*agentv1.ClusterToolCommandResult, error) {
	unlock, err := acquire(ctx, s.pveMu)
	if err != nil {
		return nil, err
	}
	defer unlock()
	secrets := pveJoinSecrets(op)
	if err := s.requireNotClustered(ctx); err != nil {
		return nil, redactErr(err, secrets)
	}
	args, stdin := PveJoinArgs(op)
	c := s.pvecm(args...)
	c.Stdin = stdin
	res, err := s.runOKWithSecrets(ctx, s.joinTimeout(), c, secrets)
	if err != nil {
		return nil, redactErr(err, secrets)
	}
	return s.cmdResultWithSecrets("pvecm", "join", res, secrets), nil
}

// PveDelNode removes a node from the cluster. It refuses without quorum, for
// the local node and for nodes that are still online.
func (s *Service) PveDelNode(ctx context.Context, op *agentv1.PveDelNode) (*agentv1.ClusterToolCommandResult, error) {
	unlock, err := acquire(ctx, s.pveMu)
	if err != nil {
		return nil, err
	}
	defer unlock()
	st, err := s.PveStatus(ctx)
	if err != nil {
		return nil, err
	}
	if err := CheckDelNode(st, op.GetNode()); err != nil {
		return nil, err
	}
	res, err := s.runOK(ctx, s.joinTimeout(), s.pvecm("delnode", op.GetNode()))
	if err != nil {
		return nil, err
	}
	return s.cmdResult("pvecm", "delnode", res), nil
}

// CheckDelNode checks the quorum preconditions of removing node.
func CheckDelNode(st *agentv1.PveClusterStatus, node string) error {
	if !st.GetClustered() {
		return ErrNotClustered
	}
	if !st.GetQuorate() {
		return errors.New("cluster is not quorate; refusing to remove a node")
	}
	for _, n := range st.GetNodes() {
		if n.GetName() != node {
			continue
		}
		if n.GetLocal() {
			return errors.New("cannot remove the local node; run the removal on another cluster member")
		}
		if n.GetOnline() {
			return fmt.Errorf("node %q is still online; shut it down before removing it", node)
		}
		return nil
	}
	if len(st.GetWarnings()) > 0 {
		return fmt.Errorf("node %q not found (node names unavailable: %s)", node, st.GetWarnings()[0])
	}
	return fmt.Errorf("node %q is not a member of the cluster", node)
}

