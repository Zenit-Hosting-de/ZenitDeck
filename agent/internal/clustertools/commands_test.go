package clustertools

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

var notClusteredRes = RunResult{ExitCode: 2, Stderr: []byte("Error: Corosync config '/etc/pve/corosync.conf' does not exist - is this node part of a cluster?\n")}

func TestCommandConstruction(t *testing.T) {
	cephCfg := DefaultConfig()
	cephCfg.Ceph.ConfPath = "/etc/ceph/ceph.conf"
	cephCfg.Ceph.ClientID = "zenitdeck"

	tests := []struct {
		name     string
		cfg      *Config
		resp     map[string]RunResult
		run      func(s *Service) error
		wantCmds []string
		check    func(t *testing.T, f *fakeRunner)
	}{
		{
			name: "pve create",
			resp: map[string]RunResult{"pvecm status": notClusteredRes, "pvecm create pve-prod --link0 10.0.0.1": ok("ok")},
			run: func(s *Service) error {
				_, err := s.PveCreate(context.Background(), &agentv1.PveCreate{ClusterName: "pve-prod", Link0Address: "10.0.0.1"})
				return err
			},
			wantCmds: []string{"pvecm status", "pvecm create pve-prod --link0 10.0.0.1"},
		},
		{
			name: "pve join password on stdin only",
			resp: map[string]RunResult{"pvecm status": notClusteredRes, "pvecm add pve1.example.org --fingerprint " + testFP: ok("successfully added node")},
			run: func(s *Service) error {
				_, err := s.PveJoin(context.Background(), &agentv1.PveJoin{PeerAddress: "pve1.example.org", Fingerprint: strings.ToLower(testFP), Password: "Very$ecret pw"})
				return err
			},
			wantCmds: []string{"pvecm status", "pvecm add pve1.example.org --fingerprint " + testFP},
			check: func(t *testing.T, f *fakeRunner) {
				c := f.calls[1]
				if string(c.Stdin) != "Very$ecret pw\n" {
					t.Fatalf("stdin = %q", c.Stdin)
				}
				for _, a := range append(c.Args, c.Env...) {
					if strings.Contains(a, "ecret") {
						t.Fatalf("password in argv/env: %v", c)
					}
				}
			},
		},
		{
			name: "pve join ssh",
			resp: map[string]RunResult{"pvecm status": notClusteredRes, "pvecm add 10.0.0.1 --link0 10.0.0.5 --use_ssh 1": ok("")},
			run: func(s *Service) error {
				_, err := s.PveJoin(context.Background(), &agentv1.PveJoin{PeerAddress: "10.0.0.1", UseSsh: true, Link0Address: "10.0.0.5"})
				return err
			},
			wantCmds: []string{"pvecm status", "pvecm add 10.0.0.1 --link0 10.0.0.5 --use_ssh 1"},
			check: func(t *testing.T, f *fakeRunner) {
				if f.calls[1].Stdin != nil {
					t.Fatal("stdin set for ssh join")
				}
			},
		},
		{
			name: "pve join refused when clustered",
			resp: map[string]RunResult{"pvecm status": {Stdout: fixture(t, "pvecm_status.txt")}, "pvesh get /cluster/status --output-format json": {Stdout: fixture(t, "pvesh_cluster_status.json")}},
			run: func(s *Service) error {
				_, err := s.PveJoin(context.Background(), &agentv1.PveJoin{PeerAddress: "10.0.0.1", UseSsh: true})
				return wantErr(err, "already member")
			},
			wantCmds: []string{"pvecm status", "pvesh get /cluster/status --output-format json"},
		},
		{
			name: "pve delnode offline remote node",
			resp: map[string]RunResult{
				"pvecm status": {Stdout: fixture(t, "pvecm_status.txt")}, "pvesh get /cluster/status --output-format json": {Stdout: fixture(t, "pvesh_cluster_status.json")},
				"pvecm delnode pve4": ok("Killing node 4"),
			},
			run: func(s *Service) error {
				_, err := s.PveDelNode(context.Background(), &agentv1.PveDelNode{Node: "pve4", Confirm: "pve4"})
				return err
			},
			wantCmds: []string{"pvecm status", "pvesh get /cluster/status --output-format json", "pvecm delnode pve4"},
		},
		{
			name: "pve delnode refuses online node",
			resp: map[string]RunResult{"pvecm status": {Stdout: fixture(t, "pvecm_status.txt")}, "pvesh get /cluster/status --output-format json": {Stdout: fixture(t, "pvesh_cluster_status.json")}},
			run: func(s *Service) error {
				_, err := s.PveDelNode(context.Background(), &agentv1.PveDelNode{Node: "pve2", Confirm: "pve2"})
				return wantErr(err, "still online")
			},
			wantCmds: []string{"pvecm status", "pvesh get /cluster/status --output-format json"},
		},
		{
			name: "pve delnode refuses without quorum",
			resp: map[string]RunResult{"pvecm status": {Stdout: fixture(t, "pvecm_status_noquorum.txt")}, "pvesh get /cluster/status --output-format json": ok("[]")},
			run: func(s *Service) error {
				_, err := s.PveDelNode(context.Background(), &agentv1.PveDelNode{Node: "pve1", Confirm: "pve1"})
				return wantErr(err, "not quorate")
			},
			wantCmds: []string{"pvecm status", "pvesh get /cluster/status --output-format json"},
		},
		{
			name: "pve status pvesh failure is a warning",
			resp: map[string]RunResult{"pvecm status": {Stdout: fixture(t, "pvecm_status.txt")}},
			run: func(s *Service) error {
				st, err := s.PveStatus(context.Background())
				if err != nil {
					return err
				}
				if len(st.Warnings) != 1 || !st.Quorate {
					t.Fatalf("status %v", st)
				}
				return nil
			},
			wantCmds: []string{"pvecm status", "pvesh get /cluster/status --output-format json"},
		},
		{
			name: "ceph status with conf and id",
			cfg:  &cephCfg,
			resp: map[string]RunResult{"ceph --conf /etc/ceph/ceph.conf --id zenitdeck status --format json": {Stdout: fixture(t, "ceph_status.json")}},
			run: func(s *Service) error {
				_, err := s.CephStatus(context.Background())
				return err
			},
			wantCmds: []string{"ceph --conf /etc/ceph/ceph.conf --id zenitdeck status --format json"},
		},
		{
			name: "ceph osd out and in",
			resp: map[string]RunResult{"ceph osd out 3": {Stderr: []byte("marked out osd.3.")}, "ceph osd in 3": {Stderr: []byte("marked in osd.3.")}},
			run: func(s *Service) error {
				r, err := s.CephOsdMark(context.Background(), 3, false)
				if err != nil || r.Output != "marked out osd.3." || r.Operation != "osd out" {
					t.Fatalf("out %v %v", r, err)
				}
				_, err = s.CephOsdMark(context.Background(), 3, true)
				return err
			},
			wantCmds: []string{"ceph osd out 3", "ceph osd in 3"},
		},
		{
			name: "ceph purge happy path",
			resp: map[string]RunResult{
				"systemctl stop ceph-osd@2.service":        ok(""),
				"ceph osd tree --format json":              {Stdout: fixture(t, "ceph_osd_tree.json")},
				"ceph osd safe-to-destroy 2 --format json": ok(`{"safe_to_destroy":[2],"active":[],"missing_stats":[],"stored_pgs":[]}`),
				"ceph osd purge 2 --yes-i-really-mean-it":  {Stderr: []byte("purged osd.2")},
			},
			run: func(s *Service) error {
				_, err := s.CephOsdPurge(context.Background(), &agentv1.CephOsdPurge{Id: 2, Confirm: "osd.2", StopDaemon: true}, func(string) {})
				return err
			},
			wantCmds: []string{"systemctl stop ceph-osd@2.service", "ceph osd tree --format json", "ceph osd safe-to-destroy 2 --format json", "ceph osd purge 2 --yes-i-really-mean-it"},
		},
		{
			name: "ceph purge refuses up osd",
			resp: map[string]RunResult{"ceph osd tree --format json": {Stdout: fixture(t, "ceph_osd_tree.json")}},
			run: func(s *Service) error {
				_, err := s.CephOsdPurge(context.Background(), &agentv1.CephOsdPurge{Id: 0, Confirm: "osd.0"}, func(string) {})
				return wantErr(err, "is up")
			},
			wantCmds: []string{"ceph osd tree --format json"},
		},
		{
			name: "ceph purge refuses in osd",
			resp: map[string]RunResult{"ceph osd tree --format json": {Stdout: fixture(t, "ceph_osd_tree.json")}},
			run: func(s *Service) error {
				_, err := s.CephOsdPurge(context.Background(), &agentv1.CephOsdPurge{Id: 4, Confirm: "osd.4"}, func(string) {})
				return wantErr(err, "still in")
			},
			wantCmds: []string{"ceph osd tree --format json"},
		},
		{
			name: "ceph purge refuses missing osd",
			resp: map[string]RunResult{"ceph osd tree --format json": {Stdout: fixture(t, "ceph_osd_tree.json")}},
			run: func(s *Service) error {
				_, err := s.CephOsdPurge(context.Background(), &agentv1.CephOsdPurge{Id: 9, Confirm: "osd.9"}, func(string) {})
				return wantErr(err, "does not exist")
			},
			wantCmds: []string{"ceph osd tree --format json"},
		},
		{
			name: "ceph purge refuses unsafe",
			resp: map[string]RunResult{
				"ceph osd tree --format json":              {Stdout: fixture(t, "ceph_osd_tree.json")},
				"ceph osd safe-to-destroy 2 --format json": {ExitCode: 16, Stdout: []byte(`{"safe_to_destroy":[],"active":[2]}`), Stderr: []byte("Error EBUSY: OSD(s) 2 have 3 pgs currently mapped to them.")},
			},
			run: func(s *Service) error {
				_, err := s.CephOsdPurge(context.Background(), &agentv1.CephOsdPurge{Id: 2, Confirm: "osd.2"}, func(string) {})
				return wantErr(err, "not safe to destroy")
			},
			wantCmds: []string{"ceph osd tree --format json", "ceph osd safe-to-destroy 2 --format json"},
		},
		{
			name: "ceph purge refuses wrong confirmation",
			run: func(s *Service) error {
				_, err := s.CephOsdPurge(context.Background(), &agentv1.CephOsdPurge{Id: 2, Confirm: "osd.3"}, func(string) {})
				return wantErr(err, "confirmation")
			},
		},
		{
			name: "sentinel status with ckquorum",
			resp: map[string]RunResult{
				"redis-cli -h 127.0.0.1 -p 26379 --raw SENTINEL MASTERS":           {Stdout: fixture(t, "sentinel_masters.txt")},
				"redis-cli -h 127.0.0.1 -p 26379 --raw SENTINEL CKQUORUM mymaster": ok("OK 3 usable Sentinels. Quorum and failover authorization can be reached\n"),
				"redis-cli -h 127.0.0.1 -p 26379 --raw SENTINEL CKQUORUM cache":    {ExitCode: 1, Stdout: []byte("NOQUORUM 1 usable Sentinels. Not enough available Sentinels to reach the specified quorum for this master\n")},
			},
			run: func(s *Service) error {
				st, err := s.RedisSentinelStatus(context.Background())
				if err != nil {
					return err
				}
				if !st.Masters[0].QuorumOk || st.Masters[1].QuorumOk || !strings.HasPrefix(st.Masters[1].QuorumMessage, "NOQUORUM") {
					t.Fatalf("quorum %v", st)
				}
				return nil
			},
			wantCmds: []string{
				"redis-cli -h 127.0.0.1 -p 26379 --raw SENTINEL MASTERS",
				"redis-cli -h 127.0.0.1 -p 26379 --raw SENTINEL CKQUORUM mymaster",
				"redis-cli -h 127.0.0.1 -p 26379 --raw SENTINEL CKQUORUM cache",
			},
		},
		{
			name: "sentinel failover",
			resp: map[string]RunResult{"redis-cli -h 127.0.0.1 -p 26379 --raw SENTINEL FAILOVER mymaster": ok("OK\n")},
			run: func(s *Service) error {
				_, err := s.RedisSentinelFailover(context.Background(), "mymaster")
				return err
			},
			wantCmds: []string{"redis-cli -h 127.0.0.1 -p 26379 --raw SENTINEL FAILOVER mymaster"},
		},
		{
			name: "sentinel failover error reply",
			resp: map[string]RunResult{"redis-cli -h 127.0.0.1 -p 26379 --raw SENTINEL FAILOVER mymaster": ok("NOGOODSLAVE No suitable replica to promote\n")},
			run: func(s *Service) error {
				_, err := s.RedisSentinelFailover(context.Background(), "mymaster")
				return wantErr(err, "NOGOODSLAVE")
			},
			wantCmds: []string{"redis-cli -h 127.0.0.1 -p 26379 --raw SENTINEL FAILOVER mymaster"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DefaultConfig()
			if tt.cfg != nil {
				cfg = *tt.cfg
			}
			f := newFake(tt.resp)
			s := newTestService(t, cfg, f)
			if err := tt.run(s); err != nil {
				t.Fatalf("run: %v", err)
			}
			if diff := cmp.Diff(tt.wantCmds, f.keys()); diff != "" {
				t.Fatalf("commands (-want +got):\n%s", diff)
			}
			for _, c := range f.calls {
				if !filepath.IsAbs(c.Path) {
					t.Fatalf("relative command path %q", c.Path)
				}
			}
			if tt.check != nil {
				tt.check(t, f)
			}
		})
	}
}

// wantErr converts an expected error into nil (and an unexpected outcome
// into an error) for TestCommandConstruction.
func wantErr(err error, part string) error {
	if err == nil {
		return errString("expected error containing " + part)
	}
	if !strings.Contains(err.Error(), part) {
		return errString("error " + err.Error() + " does not contain " + part)
	}
	return nil
}

type errString string

func (e errString) Error() string { return string(e) }

func TestSentinelPasswordViaEnv(t *testing.T) {
	dir := t.TempDir()
	pw := filepath.Join(dir, "sentinel.pw")
	if err := os.WriteFile(pw, []byte("Sent1nelPW\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.RedisSentinel.PasswordFile = pw
	cfg.RedisSentinel.TLS = true
	cfg.RedisSentinel.CAFile = "/etc/redis/ca.pem"
	f := newFake(map[string]RunResult{"redis-cli -h 127.0.0.1 -p 26379 --raw --tls --cacert /etc/redis/ca.pem SENTINEL MASTERS": ok("")})
	s := newTestService(t, cfg, f)
	if _, err := s.RedisSentinelStatus(context.Background()); err != nil {
		t.Fatal(err)
	}
	c := f.calls[0]
	if !slices.Equal(c.Env, []string{"REDISCLI_AUTH=Sent1nelPW"}) {
		t.Fatalf("env %v", c.Env)
	}
	if slices.ContainsFunc(c.Args, func(a string) bool { return strings.Contains(a, "Sent1nel") || a == "-a" }) {
		t.Fatalf("password on command line: %v", c.Args)
	}
}

func TestCheckDelNode(t *testing.T) {
	st, _ := ParsePvecmStatus(string(fixture(t, "pvecm_status.txt")))
	_ = MergePveshStatus(st, fixture(t, "pvesh_cluster_status.json"))
	tests := []struct {
		node, want string
	}{
		{"pve4", ""},
		{"pve1", "local node"},
		{"pve3", "still online"},
		{"pve9", "not a member"},
	}
	for _, tt := range tests {
		t.Run(tt.node, func(t *testing.T) {
			err := CheckDelNode(st, tt.node)
			if tt.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
		})
	}
	if err := CheckDelNode(&agentv1.PveClusterStatus{}, "pve4"); !errors.Is(err, ErrNotClustered) {
		t.Fatalf("err = %v", err)
	}
}

func TestExecRunner(t *testing.T) {
	sh := "/bin/sh"
	if _, err := os.Stat(sh); err != nil {
		t.Skip("no /bin/sh")
	}
	r := ExecRunner{}
	tests := []struct {
		name     string
		cmd      Cmd
		max      int
		stdout   string
		exit     int
		truncate bool
	}{
		{name: "stdin and env", cmd: Cmd{Path: sh, Args: []string{"-c", `read x; printf '%s-%s' "$x" "$FOO"`}, Stdin: []byte("pw\n"), Env: []string{"FOO=bar"}}, max: 1024, stdout: "pw-bar"},
		{name: "exit code", cmd: Cmd{Path: sh, Args: []string{"-c", "exit 3"}}, max: 1024, exit: 3},
		{name: "truncated", cmd: Cmd{Path: sh, Args: []string{"-c", "printf 0123456789"}}, max: 4, stdout: "0123", truncate: true},
		{name: "lang C", cmd: Cmd{Path: sh, Args: []string{"-c", `printf '%s' "$LC_ALL"`}}, max: 64, stdout: "C"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := r.Run(context.Background(), tt.cmd, tt.max)
			if err != nil {
				t.Fatal(err)
			}
			if string(res.Stdout) != tt.stdout || res.ExitCode != tt.exit || res.Truncated != tt.truncate {
				t.Fatalf("got %+v", res)
			}
		})
	}
	if _, err := r.Run(context.Background(), Cmd{Path: "/nonexistent/zenitdeck-test"}, 10); err == nil {
		t.Fatal("start of missing binary succeeded")
	}
}
