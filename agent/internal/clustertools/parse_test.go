package clustertools

import (
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"google.golang.org/protobuf/testing/protocmp"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

func TestParsePvecmStatus(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		want    *agentv1.PveClusterStatus
		wantErr bool
	}{
		{
			name: "quorate three of four",
			in:   string(fixture(t, "pvecm_status.txt")),
			want: &agentv1.PveClusterStatus{
				Clustered: true, ClusterName: "pve-prod", ConfigVersion: 5, Transport: "knet", Quorate: true,
				ExpectedVotes: 4, TotalVotes: 3, Quorum: 3, TolerableVoteLoss: 0, LocalNodeId: 1,
				Nodes: []*agentv1.PveNode{
					{NodeId: 1, Votes: 1, Address: "10.10.0.11", Online: true, Local: true},
					{NodeId: 2, Votes: 1, Address: "10.10.0.12", Online: true},
					{NodeId: 3, Votes: 1, Address: "10.10.0.13", Online: true},
				},
			},
		},
		{
			name: "not quorate, activity blocked",
			in:   string(fixture(t, "pvecm_status_noquorum.txt")),
			want: &agentv1.PveClusterStatus{
				Clustered: true, ClusterName: "pve-lab", ConfigVersion: 2, Transport: "knet", Quorate: false,
				ExpectedVotes: 2, TotalVotes: 1, Quorum: 2, LocalNodeId: 2,
				Nodes: []*agentv1.PveNode{{NodeId: 2, Votes: 1, Address: "192.168.50.2", Online: true, Local: true}},
			},
		},
		{name: "garbage", in: "hello\nworld\n", wantErr: true},
		{name: "empty", in: "", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParsePvecmStatus(tt.in)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if diff := cmp.Diff(tt.want, got, protocmp.Transform()); diff != "" {
				t.Fatalf("mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestMergePveshStatus(t *testing.T) {
	st, err := ParsePvecmStatus(string(fixture(t, "pvecm_status.txt")))
	if err != nil {
		t.Fatal(err)
	}
	if err := MergePveshStatus(st, fixture(t, "pvesh_cluster_status.json")); err != nil {
		t.Fatal(err)
	}
	want := []*agentv1.PveNode{
		{NodeId: 1, Name: "pve1", Votes: 1, Address: "10.10.0.11", Online: true, Local: true},
		{NodeId: 2, Name: "pve2", Votes: 1, Address: "10.10.0.12", Online: true},
		{NodeId: 3, Name: "pve3", Votes: 1, Address: "10.10.0.13", Online: true},
		{NodeId: 4, Name: "pve4", Address: "10.10.0.14"},
	}
	if diff := cmp.Diff(want, st.Nodes, protocmp.Transform()); diff != "" {
		t.Fatalf("mismatch (-want +got):\n%s", diff)
	}
	if err := MergePveshStatus(st, []byte("{")); err == nil {
		t.Fatal("invalid JSON accepted")
	}
}

func TestParseCephStatus(t *testing.T) {
	tests := []struct {
		name    string
		in      []byte
		check   func(t *testing.T, s *agentv1.CephClusterStatus)
		wantErr bool
	}{
		{
			name: "reef warn",
			in:   fixture(t, "ceph_status.json"),
			check: func(t *testing.T, s *agentv1.CephClusterStatus) {
				want := &agentv1.CephClusterStatus{
					Fsid: "3a1c9a52-6f0e-4a4b-9a43-1d6f1b2c7e10", Health: "HEALTH_WARN",
					Checks: []*agentv1.CephHealthCheck{
						{Code: "OSD_DOWN", Severity: "HEALTH_WARN", Summary: "1 osds down"},
						{Code: "PG_DEGRADED", Severity: "HEALTH_WARN", Summary: "Degraded data redundancy: 120/3600 objects degraded (3.333%), 12 pgs degraded"},
					},
					NumMons: 3, QuorumNames: []string{"pve1", "pve2", "pve3"},
					NumOsds: 6, NumUpOsds: 5, NumInOsds: 6, NumPgs: 129,
					PgStates: []*agentv1.CephPgStateCount{{State: "active+clean", Count: 117}, {State: "active+undersized+degraded", Count: 12}},
					NumPools: 3, NumObjects: 1200, DataBytes: 4831838208, BytesUsed: 15032385536,
					BytesAvail: 5986231549952, BytesTotal: 6001263935488, MgrAvailable: true,
				}
				if diff := cmp.Diff(want, s, protocmp.Transform()); diff != "" {
					t.Fatalf("mismatch (-want +got):\n%s", diff)
				}
			},
		},
		{
			name: "nautilus nested osdmap",
			in:   fixture(t, "ceph_status_nautilus.json"),
			check: func(t *testing.T, s *agentv1.CephClusterStatus) {
				if s.Health != "HEALTH_OK" || s.NumOsds != 3 || s.NumUpOsds != 3 || s.NumMons != 1 || s.MgrAvailable {
					t.Fatalf("unexpected %v", s)
				}
			},
		},
		{name: "not json", in: []byte("Error initializing cluster client"), wantErr: true},
		{name: "missing fsid", in: []byte(`{"health":{"status":"HEALTH_OK"}}`), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseCephStatus(tt.in)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v", err)
			}
			if tt.check != nil {
				tt.check(t, got)
			}
		})
	}
}

func TestParseCephOsdTree(t *testing.T) {
	got, err := ParseCephOsdTree(fixture(t, "ceph_osd_tree.json"))
	if err != nil {
		t.Fatal(err)
	}
	type row struct {
		ID           uint32
		Host, Status string
		Class        string
		In           bool
	}
	var rows []row
	for _, o := range got.Osds {
		rows = append(rows, row{o.Id, o.Host, o.Status, o.DeviceClass, o.In})
	}
	want := []row{
		{0, "pve1", "up", "ssd", true},
		{1, "pve1", "up", "ssd", true},
		{2, "pve2", "down", "hdd", false},
		{3, "pve2", "up", "hdd", true},
		{4, "pve3", "down", "nvme", true},
		{7, "", "down", "", false},
	}
	if diff := cmp.Diff(want, rows); diff != "" {
		t.Fatalf("mismatch (-want +got):\n%s", diff)
	}
	if got.Osds[3].Reweight != 0.85 || got.Osds[3].PrimaryAffinity != 0.5 || got.Osds[0].Name != "osd.0" {
		t.Fatalf("osd.3 %v", got.Osds[3])
	}
	for _, bad := range []string{"", "[]", `{"stray":[]}`} {
		if _, err := ParseCephOsdTree([]byte(bad)); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
}

func TestParseSafeToDestroy(t *testing.T) {
	tests := []struct {
		name       string
		id         uint32
		res        RunResult
		safe       bool
		reasonPart string
	}{
		{
			name: "safe", id: 2,
			res:  RunResult{Stdout: []byte(`{"safe_to_destroy":[2],"active":[],"missing_stats":[],"stored_pgs":[]}`), Stderr: []byte("OSD(s) 2 are safe to destroy without reducing data durability.\n")},
			safe: true,
		},
		{
			name: "busy", id: 0,
			res:        RunResult{ExitCode: 16, Stdout: []byte(`{"safe_to_destroy":[],"active":[0],"missing_stats":[],"stored_pgs":[0]}`), Stderr: []byte("Error EBUSY: OSD(s) 0 have 55 pgs currently mapped to them.\n")},
			reasonPart: "EBUSY",
		},
		{
			name: "listed but nonzero exit", id: 1,
			res:        RunResult{ExitCode: 11, Stdout: []byte(`{"safe_to_destroy":[1]}`), Stderr: []byte("Error EAGAIN: OSD(s) 1 have no reported stats\n")},
			reasonPart: "EAGAIN",
		},
		{
			name: "no json", id: 5,
			res:        RunResult{ExitCode: 2, Stderr: []byte("Error ENOENT: osd.5 does not exist\n")},
			reasonPart: "ENOENT",
		},
		{
			name: "other id listed", id: 3,
			res:        RunResult{Stdout: []byte(`{"safe_to_destroy":[4]}`)},
			reasonPart: "did not report",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ParseSafeToDestroy(tt.id, tt.res)
			if got.SafeToDestroy != tt.safe || got.Id != tt.id {
				t.Fatalf("got %v", got)
			}
			if !strings.Contains(got.Reason, tt.reasonPart) {
				t.Fatalf("reason %q does not contain %q", got.Reason, tt.reasonPart)
			}
		})
	}
}

func TestParsePatroniCluster(t *testing.T) {
	got, err := ParsePatroniCluster(fixture(t, "patroni_cluster.json"))
	if err != nil {
		t.Fatal(err)
	}
	want := &agentv1.PatroniClusterState{
		Scope: "pg-main", Leader: "pg-node1",
		Members: []*agentv1.PatroniMember{
			{Name: "pg-node1", Role: "leader", State: "running", Host: "10.20.0.1", Port: 5432, Timeline: 7, LagBytes: 0, ApiUrl: "http://10.20.0.1:8008/patroni"},
			{Name: "pg-node2", Role: "sync_standby", State: "streaming", Host: "10.20.0.2", Port: 5432, Timeline: 7, LagBytes: 0, ApiUrl: "http://10.20.0.2:8008/patroni"},
			{Name: "pg-node3", Role: "replica", State: "streaming", Host: "10.20.0.3", Port: 5432, Timeline: 7, LagBytes: 16384, ApiUrl: "http://10.20.0.3:8008/patroni"},
			{Name: "pg-node4", Role: "replica", State: "stopped", Host: "10.20.0.4", Port: 5432, LagBytes: -1, ApiUrl: "http://10.20.0.4:8008/patroni"},
		},
	}
	if diff := cmp.Diff(want, got, protocmp.Transform()); diff != "" {
		t.Fatalf("mismatch (-want +got):\n%s", diff)
	}
	for _, bad := range []string{"", "{}", "[1]"} {
		if _, err := ParsePatroniCluster([]byte(bad)); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
}

func TestParseSentinelMasters(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		want    *agentv1.RedisSentinelState
		wantErr string
	}{
		{
			name: "two masters",
			in:   string(fixture(t, "sentinel_masters.txt")),
			want: &agentv1.RedisSentinelState{Masters: []*agentv1.RedisSentinelMaster{
				{Name: "mymaster", Ip: "10.30.0.5", Port: 6379, Flags: []string{"master"}, NumReplicas: 2, NumOtherSentinels: 2, Quorum: 2, FailoverTimeoutMs: 180000},
				{Name: "cache", Ip: "10.30.0.9", Port: 6380, Flags: []string{"master", "s_down", "o_down"}, NumOtherSentinels: 1, Quorum: 2, FailoverTimeoutMs: 60000},
			}},
		},
		{name: "no masters", in: "\n", want: &agentv1.RedisSentinelState{}},
		{name: "auth error", in: "NOAUTH Authentication required.\n", wantErr: "NOAUTH"},
		{name: "odd lines", in: "name\nmymaster\nip\n", wantErr: "unrecognized"},
		{name: "not starting with name", in: "ip\n1.2.3.4\n", wantErr: "unrecognized"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseSentinelMasters(tt.in)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(tt.want, got, protocmp.Transform()); diff != "" {
				t.Fatalf("mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
