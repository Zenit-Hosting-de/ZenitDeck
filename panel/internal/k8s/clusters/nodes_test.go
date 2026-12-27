package clusters

import (
	"errors"
	"net/netip"
	"strings"
	"testing"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	clusteragentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/clusteragent/v1"
)

const (
	mid1 = "0123456789abcdef0123456789abcdef"
	mid2 = "fedcba9876543210fedcba9876543210"
)

func node(name, mid, host string, ips ...string) Node {
	n := Node{Name: name, MachineID: mid, Hostname: host, Role: RoleWorker}
	for _, ip := range ips {
		n.InternalIPs = append(n.InternalIPs, netip.MustParseAddr(ip))
	}
	return n
}

func server(name, mid, host string, ips ...string) Server {
	s := Server{ID: uuid.NewSHA1(uuid.Nil, []byte(name)), Name: name, MachineID: mid, Hostname: host}
	for _, ip := range ips {
		s.IPs = append(s.IPs, netip.MustParseAddr(ip))
	}
	return s
}

func TestSuggest(t *testing.T) {
	tests := []struct {
		name    string
		nodes   []Node
		servers []Server
		linked  map[string]bool
		want    []string // node=server/match
	}{
		{"machine id", []Node{node("n1", mid1, "x")}, []Server{server("s1", mid1, "y")}, nil, []string{"n1=s1/machine-id"}},
		{"ip and hostname", []Node{node("n1", "", "web1", "10.0.0.5")}, []Server{server("s1", "", "web1.example.org", "10.0.0.5")}, nil,
			[]string{"n1=s1/ip+hostname"}},
		{"ip without hostname", []Node{node("n1", "", "web1", "10.0.0.5")}, []Server{server("s1", "", "db1", "10.0.0.5")}, nil, nil},
		{"hostname without ip", []Node{node("n1", "", "web1", "10.0.0.5")}, []Server{server("s1", "", "web1", "10.0.0.6")}, nil, nil},
		{"machine id wins over ip", []Node{node("n1", mid1, "web1", "10.0.0.5")},
			[]Server{server("s1", "", "web1", "10.0.0.5"), server("s2", mid1, "other")}, nil, []string{"n1=s2/machine-id"}},
		{"cloned machine id is ambiguous", []Node{node("n1", mid1, "a")}, []Server{server("s1", mid1, "b"), server("s2", mid1, "c")}, nil, nil},
		{"two nodes with one machine id", []Node{node("n1", mid1, "a"), node("n2", mid1, "b")}, []Server{server("s1", mid1, "c")}, nil, nil},
		{"ambiguous ip match", []Node{node("n1", "", "web1", "10.0.0.5")},
			[]Server{server("s1", "", "web1", "10.0.0.5"), server("s2", "", "web1", "10.0.0.5")}, nil, nil},
		{"already linked node", []Node{node("n1", mid1, "x")}, []Server{server("s1", mid1, "y")}, map[string]bool{"n1": true}, nil},
		{"server used once", []Node{node("n1", mid1, "web1", "10.0.0.5"), node("n2", "", "web1", "10.0.0.5")},
			[]Server{server("s1", mid1, "web1", "10.0.0.5")}, nil, []string{"n1=s1/machine-id"}},
		{"loopback ignored", []Node{node("n1", "", "web1", "127.0.0.1")}, []Server{server("s1", "", "web1", "127.0.0.1")}, nil, nil},
		{"several", []Node{node("b", mid2, "x"), node("a", mid1, "y")}, []Server{server("s1", mid1, ""), server("s2", mid2, "")}, nil,
			[]string{"a=s1/machine-id", "b=s2/machine-id"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			for _, s := range Suggest(tc.nodes, tc.servers, tc.linked) {
				got = append(got, s.NodeName+"="+s.ServerName+"/"+s.Match)
			}
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestNodeAndServerParsing(t *testing.T) {
	n := NodeFrom(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "cp1", Labels: map[string]string{"node-role.kubernetes.io/control-plane": ""}},
		Status: corev1.NodeStatus{
			NodeInfo: corev1.NodeSystemInfo{MachineID: strings.ToUpper(mid1)},
			Addresses: []corev1.NodeAddress{
				{Type: corev1.NodeInternalIP, Address: "10.0.0.1"}, {Type: corev1.NodeInternalIP, Address: "fd00::1"},
				{Type: corev1.NodeExternalIP, Address: "203.0.113.1"}, {Type: corev1.NodeHostName, Address: "CP1"},
				{Type: corev1.NodeInternalIP, Address: "garbage"},
			},
		},
	})
	if n.MachineID != mid1 || n.Hostname != "cp1" || len(n.InternalIPs) != 2 || n.Role != RoleControlPlane {
		t.Errorf("node %+v", n)
	}
	if NodeFrom(&corev1.Node{Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{MachineID: "../../etc"}}}).MachineID != "" {
		t.Error("invalid machine id accepted")
	}
	s := ServerFrom(uuid.New(), "s1", []byte(`{"hostname":"Web1","machineId":"`+mid2+`","interfaces":[{"name":"eth0","addresses":["10.0.0.5/24","fe80::1/64"]},{"addresses":["192.0.2.1"]}]}`))
	if s.MachineID != mid2 || s.Hostname != "web1" || len(s.IPs) != 3 || s.IPs[0] != netip.MustParseAddr("10.0.0.5") {
		t.Errorf("server %+v", s)
	}
	if s := ServerFrom(uuid.New(), "x", []byte(`not json`)); s.MachineID != "" || len(s.IPs) != 0 {
		t.Errorf("server %+v", s)
	}
	for labels, want := range map[string]string{"node-role.kubernetes.io/master": RoleControlPlane, "node-role.kubernetes.io/etcd": RoleEtcd, "": RoleWorker} {
		if got := RoleOf(map[string]string{labels: "true"}); got != want {
			t.Errorf("RoleOf(%s) = %s", labels, got)
		}
	}
}

func TestStatusOf(t *testing.T) {
	tests := []struct {
		name string
		h    *clusteragentv1.Health
		want string
	}{
		{"healthy", &clusteragentv1.Health{ApiServerReachable: true, NodeCount: 3, ReadyNodeCount: 3}, StatusOnline},
		{"node not ready", &clusteragentv1.Health{ApiServerReachable: true, NodeCount: 3, ReadyNodeCount: 2}, StatusDegraded},
		{"api unreachable", &clusteragentv1.Health{ApiServerReachable: false}, StatusDegraded},
		{"error", &clusteragentv1.Health{ApiServerReachable: true, Error: "x"}, StatusDegraded},
		{"nil", nil, StatusDegraded},
		{"ready above count clamped", &clusteragentv1.Health{ApiServerReachable: true, NodeCount: 1, ReadyNodeCount: 9}, StatusOnline},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := StatusOf(HealthFrom(tc.h)); got != tc.want {
				t.Fatalf("status %s, want %s", got, tc.want)
			}
		})
	}
	long := HealthFrom(&clusteragentv1.Health{Error: strings.Repeat("e", 5000) + "\x00", KubernetesVersion: strings.Repeat("v", 100)})
	if len(long.Error) > 512 || len(long.KubernetesVersion) > 64 {
		t.Error("health not bounded")
	}
}

func TestEdgeCasesAndSanitization(t *testing.T) {
	// NodeFrom nil safety.
	if got := NodeFrom(nil); got.Name != "" || got.MachineID != "" || len(got.InternalIPs) != 0 {
		t.Fatalf("NodeFrom(nil) = %+v", got)
	}
	// Invalid UTF-8, NUL, whitespace, and oversized names/hostnames are cleaned and bounded.
	n := NodeFrom(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "n\x00\xff" + strings.Repeat("ä", 200),
			Labels: map[string]string{"kubernetes.io/hostname": "  Host\x00\xff.Example  "},
		},
		Status: corev1.NodeStatus{
			Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "::ffff:10.0.0.9"}},
		},
	})
	if len(n.Name) > 253 || strings.ContainsRune(n.Name, 0) || len(n.Hostname) > 253 || strings.ContainsRune(n.Hostname, 0) {
		t.Fatalf("node not cleaned/bounded: nameLen=%d host=%q", len(n.Name), n.Hostname)
	}
	if len(n.InternalIPs) != 1 || n.InternalIPs[0] != netip.MustParseAddr("10.0.0.9") {
		t.Fatalf("IPv4-mapped IPv6 not unmapped: %v", n.InternalIPs)
	}
	s := ServerFrom(uuid.New(), "s", []byte(`{"hostname":"  W\u0000`+strings.Repeat("é", 200)+`  ","interfaces":[{"addresses":["::ffff:10.0.0.9/128"]}]}`))
	if len(s.Hostname) > 253 || strings.ContainsRune(s.Hostname, 0) || len(s.IPs) != 1 || s.IPs[0] != netip.MustParseAddr("10.0.0.9") {
		t.Fatalf("server not cleaned/bounded: %+v", s)
	}

	// Leading-dot hostnames must not falsely match via empty shortHost.
	if got := Suggest(
		[]Node{node("n1", "", ".example.org", "10.0.0.5")},
		[]Server{server("s1", "", ".other.org", "10.0.0.5")},
		nil,
	); len(got) != 0 {
		t.Fatalf("leading-dot hostnames matched: %+v", got)
	}
	// Link-local and unspecified IPs must be ignored.
	for _, ip := range []string{"0.0.0.0", "::", "169.254.1.2", "fe80::1", "224.0.0.1"} {
		if got := Suggest(
			[]Node{node("n1", "", "web1", ip)},
			[]Server{server("s1", "", "web1", ip)},
			nil,
		); len(got) != 0 {
			t.Fatalf("non-unique IP %s matched: %+v", ip, got)
		}
	}
	// Duplicate node names must not match twice even with distinct machine IDs.
	gotDup := Suggest(
		[]Node{node("dup", mid1, "a"), node("dup", mid2, "b")},
		[]Server{server("s1", mid1, "x"), server("s2", mid2, "y")},
		nil,
	)
	if len(gotDup) != 1 {
		t.Fatalf("duplicate node matched %d times: %+v", len(gotDup), gotDup)
	}

	// ValidRole bounds.
	for _, r := range []string{RoleControlPlane, RoleWorker, RoleEtcd} {
		if !ValidRole(r) {
			t.Errorf("ValidRole(%q) = false", r)
		}
	}
	for _, r := range []string{"", "admin", "worker\x00", "WORKER"} {
		if ValidRole(r) {
			t.Errorf("ValidRole(%q) = true", r)
		}
	}

	// Nil Factory / nil NodeLister / invalid ConfirmLink inputs do not panic.
	if _, err := (FactoryNodes{}).ListNodes(t.Context(), uuid.New()); err == nil {
		t.Fatal("nil Factory must error")
	}
	svc := &Service{}
	if _, err := svc.listNodes(t.Context(), uuid.New()); err == nil {
		t.Fatal("nil NodeLister must error")
	}
	if _, err := svc.ConfirmLink(t.Context(), nil, LinkRequest{NodeName: "BAD/NAME"}); !errors.Is(err, ErrInvalidNode) {
		t.Fatalf("invalid node err = %v", err)
	}
	if _, err := svc.ConfirmLink(t.Context(), nil, LinkRequest{NodeName: "node-1", Role: "admin"}); !errors.Is(err, ErrInvalidRole) {
		t.Fatalf("invalid role err = %v", err)
	}
}

func TestHealthAndStatusConcurrent(t *testing.T) {
	done := make(chan struct{})
	for i := 0; i < 8; i++ {
		go func() {
			defer func() { done <- struct{}{} }()
			for j := 0; j < 200; j++ {
				h := HealthFrom(&clusteragentv1.Health{
					ApiServerReachable: j%2 == 0,
					KubernetesVersion:  "v1.31.1\x00\xff" + strings.Repeat("ü", 40),
					NodeCount:          3,
					ReadyNodeCount:     uint32(j % 5),
					Error:              strings.Repeat("😀", 200) + "\x00\xff",
				})
				if len(h.KubernetesVersion) > 64 || len(h.Error) > 512 || strings.ContainsRune(h.Error, 0) {
					t.Errorf("dirty health: %+v", h)
				}
				_ = StatusOf(h)
			}
		}()
	}
	for i := 0; i < 8; i++ {
		<-done
	}
}
