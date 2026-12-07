package k8sprov

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

type fakeProbe struct {
	os         OSInfo
	osErr      error
	kernel     string
	arch       string
	swap       uint64
	tsService  string
	synced     bool
	tcp, udp   map[uint32]bool
	cgroupV    int
	cgroupCtl  []string
	cpus       int
	mem        uint64
	disk       uint64
	diskPathed string
}

func (f *fakeProbe) OS() (OSInfo, error)        { return f.os, f.osErr }
func (f *fakeProbe) Kernel() (string, error)    { return f.kernel, nil }
func (f *fakeProbe) Arch() string               { return f.arch }
func (f *fakeProbe) SwapTotal() (uint64, error) { return f.swap, nil }
func (f *fakeProbe) TimeSync(context.Context) (string, bool, error) {
	return f.tsService, f.synced, nil
}
func (f *fakeProbe) PortsInUse() (map[uint32]bool, map[uint32]bool, error) { return f.tcp, f.udp, nil }
func (f *fakeProbe) Cgroup() (int, []string, error)                        { return f.cgroupV, f.cgroupCtl, nil }
func (f *fakeProbe) CPUCount() int                                         { return f.cpus }
func (f *fakeProbe) MemoryTotal() (uint64, error)                          { return f.mem, nil }
func (f *fakeProbe) DiskFree(p string) (uint64, error)                     { f.diskPathed = p; return f.disk, nil }

func goodProbe() *fakeProbe {
	return &fakeProbe{
		os: OSInfo{ID: "ubuntu", Version: "24.04"}, kernel: "6.8.0-45-generic", arch: "amd64",
		tsService: "chrony", synced: true, tcp: map[uint32]bool{22: true}, udp: map[uint32]bool{123: true},
		cgroupV: 2, cgroupCtl: []string{"cpuset", "cpu", "io", "memory", "pids"}, cpus: 4, mem: 8 << 30, disk: 50 << 30,
	}
}

func TestPreflight(t *testing.T) {
	server := agentv1.KubernetesNodeRole_KUBERNETES_NODE_ROLE_SERVER
	agent := agentv1.KubernetesNodeRole_KUBERNETES_NODE_ROLE_AGENT
	const (
		ok   = agentv1.KubernetesCheckStatus_KUBERNETES_CHECK_STATUS_OK
		warn = agentv1.KubernetesCheckStatus_KUBERNETES_CHECK_STATUS_WARNING
		fail = agentv1.KubernetesCheckStatus_KUBERNETES_CHECK_STATUS_FAILED
	)
	tests := []struct {
		name       string
		distro     agentv1.KubernetesDistribution
		role       agentv1.KubernetesNodeRole
		ports      []*agentv1.KubernetesPort
		mod        func(p *fakeProbe)
		setup      func(t *testing.T, m *Manager)
		wantPassed bool
		want       map[string]agentv1.KubernetesCheckStatus
	}{
		{name: "all good", distro: k3s, role: server, wantPassed: true,
			want: map[string]agentv1.KubernetesCheckStatus{"os": ok, "arch": ok, "kernel": ok, "swap": ok, "time_sync": ok,
				"ports": ok, "existing_install": ok, "cgroup": ok, "cpu": ok, "memory": ok, "disk": ok}},
		{name: "unsupported os warns", distro: k3s, role: server, wantPassed: true,
			mod:  func(p *fakeProbe) { p.os = OSInfo{ID: "gentoo"} },
			want: map[string]agentv1.KubernetesCheckStatus{"os": warn}},
		{name: "id_like supported", distro: k3s, role: server, wantPassed: true,
			mod:  func(p *fakeProbe) { p.os = OSInfo{ID: "linuxmint", IDLike: []string{"ubuntu", "debian"}} },
			want: map[string]agentv1.KubernetesCheckStatus{"os": ok}},
		{name: "os unreadable", distro: k3s, role: server, wantPassed: true,
			mod:  func(p *fakeProbe) { p.osErr = errors.New("x") },
			want: map[string]agentv1.KubernetesCheckStatus{"os": warn}},
		{name: "swap fails", distro: k3s, role: server, mod: func(p *fakeProbe) { p.swap = 2 << 30 },
			want: map[string]agentv1.KubernetesCheckStatus{"swap": fail}},
		{name: "time not synced", distro: rke2, role: agent, mod: func(p *fakeProbe) { p.synced = false },
			want: map[string]agentv1.KubernetesCheckStatus{"time_sync": fail}},
		{name: "api port busy", distro: k3s, role: server, mod: func(p *fakeProbe) { p.tcp[6443] = true },
			want: map[string]agentv1.KubernetesCheckStatus{"ports": fail}},
		{name: "etcd range busy rke2", distro: rke2, role: server, mod: func(p *fakeProbe) { p.tcp[2381] = true },
			want: map[string]agentv1.KubernetesCheckStatus{"ports": fail}},
		{name: "6443 irrelevant for agent", distro: k3s, role: agent, wantPassed: true, mod: func(p *fakeProbe) { p.tcp[6443] = true },
			want: map[string]agentv1.KubernetesCheckStatus{"ports": ok}},
		{name: "vxlan udp busy", distro: k3s, role: agent, mod: func(p *fakeProbe) { p.udp[8472] = true },
			want: map[string]agentv1.KubernetesCheckStatus{"ports": fail}},
		{name: "explicit ports", distro: k3s, role: server, mod: func(p *fakeProbe) { p.tcp[30080] = true },
			ports: []*agentv1.KubernetesPort{{Port: 30000, To: 30100, Protocol: agentv1.KubernetesPortProtocol_KUBERNETES_PORT_PROTOCOL_TCP}},
			want:  map[string]agentv1.KubernetesCheckStatus{"ports": fail}},
		{name: "arch", distro: k3s, role: server, mod: func(p *fakeProbe) { p.arch = "riscv64" },
			want: map[string]agentv1.KubernetesCheckStatus{"arch": fail}},
		{name: "old kernel warns", distro: k3s, role: server, wantPassed: true, mod: func(p *fakeProbe) { p.kernel = "3.10.0-1160.el7" },
			want: map[string]agentv1.KubernetesCheckStatus{"kernel": warn}},
		{name: "cgroup v1 warns", distro: k3s, role: server, wantPassed: true,
			mod:  func(p *fakeProbe) { p.cgroupV = 1 },
			want: map[string]agentv1.KubernetesCheckStatus{"cgroup": warn}},
		{name: "missing controller", distro: k3s, role: server, mod: func(p *fakeProbe) { p.cgroupCtl = []string{"cpu", "memory"} },
			want: map[string]agentv1.KubernetesCheckStatus{"cgroup": fail}},
		{name: "resources", distro: k3s, role: server, mod: func(p *fakeProbe) { p.cpus, p.mem, p.disk = 1, 1<<30, 1<<30 },
			want: map[string]agentv1.KubernetesCheckStatus{"cpu": fail, "memory": fail, "disk": warn}},
		{name: "resources enough for agent", distro: k3s, role: agent, wantPassed: true, mod: func(p *fakeProbe) { p.cpus, p.mem = 1, 1<<30 },
			want: map[string]agentv1.KubernetesCheckStatus{"cpu": ok, "memory": ok}},
		{name: "existing rke2", distro: k3s, role: server,
			setup: func(t *testing.T, m *Manager) {
				mustWrite(t, filepath.Join(m.Sys.Root, "usr/local/bin/rke2"), "#fake rke2 v1.30.1+rke2r1", 0o755)
				mustWrite(t, filepath.Join(m.Sys.Root, "usr/local/lib/systemd/system/rke2-agent.service"), "[Unit]", 0o644)
			},
			want: map[string]agentv1.KubernetesCheckStatus{"existing_install": fail}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, _, _ := testManager(t)
			p := goodProbe()
			if tt.mod != nil {
				tt.mod(p)
			}
			m.Probe = p
			if tt.setup != nil {
				tt.setup(t, m)
			}
			res, err := m.Preflight(context.Background(), &agentv1.KubernetesPreflight{Distribution: tt.distro, Role: tt.role, Ports: tt.ports})
			if err != nil {
				t.Fatal(err)
			}
			if res.GetPassed() != tt.wantPassed {
				t.Errorf("passed = %v, want %v (%v)", res.GetPassed(), tt.wantPassed, res.GetChecks())
			}
			got := map[string]agentv1.KubernetesCheckStatus{}
			for _, c := range res.GetChecks() {
				got[c.GetName()] = c.GetStatus()
			}
			for k, v := range tt.want {
				if got[k] != v {
					t.Errorf("check %s = %v, want %v", k, got[k], v)
				}
			}
			if tt.name == "existing rke2" {
				ei := res.GetExistingInstall()
				if ei.GetDistribution() != rke2 || ei.GetRole() != agent || ei.GetVersion() != "v1.30.1+rke2r1" {
					t.Errorf("existing install = %v", ei)
				}
			}
		})
	}
}

func TestProbeParsers(t *testing.T) {
	tcp := `  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 00000000:1A0B 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 1 1 0000000000000000 100 0 0 10 0
   1: 0100007F:0016 0100007F:C350 01 00000000:00000000 00:00000000 00000000     0        0 2 1 0000000000000000 100 0 0 10 0
`
	got := ParseProcNet([]byte(tcp), true)
	if !got[6667] || got[22] || len(got) != 1 {
		t.Errorf("tcp listen = %v", got)
	}
	if all := ParseProcNet([]byte(tcp), false); !all[22] {
		t.Errorf("udp-style = %v", all)
	}
	swaps := "Filename\tType\tSize\tUsed\tPriority\n/swap.img file 2097148 0 -2\n/dev/sdb2 partition 1024 0 -3\n"
	if n := ParseSwaps([]byte(swaps)); n != (2097148+1024)*1024 {
		t.Errorf("swaps = %d", n)
	}
	if n := ParseSwaps([]byte("Filename\tType\tSize\tUsed\tPriority\n")); n != 0 {
		t.Errorf("no swap = %d", n)
	}
	osr := ParseOSRelease([]byte("NAME=\"Rocky Linux\"\nID=\"rocky\"\nID_LIKE=\"rhel centos fedora\"\nVERSION_ID=\"9.4\"\n"))
	if osr.ID != "rocky" || osr.Version != "9.4" || len(osr.IDLike) != 3 {
		t.Errorf("os-release = %+v", osr)
	}
}

func TestHostProbeOnRoot(t *testing.T) {
	m, _, _ := testManager(t)
	root := m.Sys.Root
	mustWrite(t, filepath.Join(root, "etc/os-release"), "ID=debian\nVERSION_ID=\"12\"\n", 0o644)
	mustWrite(t, filepath.Join(root, "proc/sys/kernel/osrelease"), "6.1.0-25-amd64\n", 0o644)
	mustWrite(t, filepath.Join(root, "proc/meminfo"), "MemTotal:        4031424 kB\nMemFree: 1 kB\n", 0o644)
	mustWrite(t, filepath.Join(root, "sys/fs/cgroup/cgroup.controllers"), "cpuset cpu io memory hugetlb pids rdma misc\n", 0o644)
	mustWrite(t, filepath.Join(root, "proc/net/udp"), "  sl  local_address rem_address   st\n   0: 00000000:2118 00000000:0000 07 x\n", 0o644)
	p := NewHostProbe(m.Sys)
	if o, err := p.OS(); err != nil || o.ID != "debian" {
		t.Errorf("OS = %+v %v", o, err)
	}
	if k, _ := p.Kernel(); k != "6.1.0-25-amd64" {
		t.Errorf("kernel = %q", k)
	}
	if mem, _ := p.MemoryTotal(); mem != 4031424*1024 {
		t.Errorf("mem = %d", mem)
	}
	if v, ctl, _ := p.Cgroup(); v != 2 || len(ctl) != 8 {
		t.Errorf("cgroup = %d %v", v, ctl)
	}
	if _, udp, err := p.PortsInUse(); err != nil || !udp[8472] {
		t.Errorf("udp = %v %v", udp, err)
	}
	if free, err := p.DiskFree("/var/lib/rancher"); err != nil || free == 0 {
		t.Errorf("disk = %d %v", free, err)
	}
}
