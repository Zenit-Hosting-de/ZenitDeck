package inventory

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// dockerHost returns n interfaces like a busy container host: eth0 (physical,
// global address), docker0 (bridge with a private address) and veth pairs
// with link-local IPv6 addresses only, in kernel (unsorted) order.
func dockerHost(n int) []*agentv1.NetworkInterface {
	var out []*agentv1.NetworkInterface
	for i := range n - 2 {
		out = append(out, &agentv1.NetworkInterface{
			Name: fmt.Sprintf("veth%05x", (i*7919)%0xfffff), Mac: "02:42:ac:11:00:02",
			Addresses: []string{fmt.Sprintf("fe80::42:acff:fe11:%x/64", i)},
		})
	}
	out = append(out,
		&agentv1.NetworkInterface{Name: "docker0", Mac: "02:42:00:00:00:01", Addresses: []string{"fe80::1/64", "172.17.0.1/16"}},
		&agentv1.NetworkInterface{Name: "eth0", Mac: "52:54:00:00:00:01", Physical: true, Addresses: []string{"fe80::5054:ff:fe00:1/64", "203.0.113.10/24", "2001:db8::10/64"}},
	)
	return out
}

func names(ifs []*agentv1.NetworkInterface) []string {
	var out []string
	for _, i := range ifs {
		out = append(out, i.GetName())
	}
	return out
}

func TestLimit(t *testing.T) {
	tests := []struct {
		name          string
		ifaces        []*agentv1.NetworkInterface
		limits        Limits
		wantFirst     []string
		wantCount     int
		wantOmitted   uint32
		wantAddrOmit  uint32
		wantEth0Addrs []string
	}{
		{"small host unchanged", dockerHost(4), Limits{}, []string{"eth0", "docker0"}, 4, 0, 0,
			[]string{"2001:db8::10/64", "203.0.113.10/24", "fe80::5054:ff:fe00:1/64"}},
		{"2000 interfaces with defaults", dockerHost(2000), Limits{}, []string{"eth0", "docker0"}, DefaultMaxInterfaces, 2000 - DefaultMaxInterfaces, 0, nil},
		{"interface limit", dockerHost(10), Limits{MaxInterfaces: 3}, []string{"eth0", "docker0"}, 3, 7, 0, nil},
		{"address limit", dockerHost(2), Limits{MaxAddressesPerInterface: 1}, []string{"eth0", "docker0"}, 2, 0, 3,
			[]string{"2001:db8::10/64"}},
		{"no interfaces", nil, Limits{}, nil, 0, 0, 0, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inv := &agentv1.Inventory{Hostname: "h", Interfaces: tt.ifaces}
			Limit(inv, tt.limits)
			got := names(inv.GetInterfaces())
			if len(got) != tt.wantCount {
				t.Fatalf("%d interfaces, want %d", len(got), tt.wantCount)
			}
			if len(tt.wantFirst) > 0 && !slices.Equal(got[:len(tt.wantFirst)], tt.wantFirst) {
				t.Fatalf("order %v, want prefix %v", got, tt.wantFirst)
			}
			if inv.GetInterfacesOmitted() != tt.wantOmitted || inv.GetAddressesOmitted() != tt.wantAddrOmit {
				t.Fatalf("omitted %d/%d, want %d/%d", inv.GetInterfacesOmitted(), inv.GetAddressesOmitted(), tt.wantOmitted, tt.wantAddrOmit)
			}
			if tt.wantEth0Addrs != nil && !slices.Equal(inv.GetInterfaces()[0].GetAddresses(), tt.wantEth0Addrs) {
				t.Fatalf("eth0 addresses %v, want %v", inv.GetInterfaces()[0].GetAddresses(), tt.wantEth0Addrs)
			}
			// The rest is sorted by name, so the result does not depend on
			// the order the kernel lists interfaces in.
			rest := got[min(len(got), 2):]
			if !slices.IsSorted(rest) {
				t.Fatalf("remaining interfaces not sorted: %v", rest)
			}
			// Deterministic: limiting again changes nothing.
			again := &agentv1.Inventory{Interfaces: dockerHostCopy(inv.GetInterfaces())}
			Limit(again, tt.limits)
			if !slices.Equal(names(again.GetInterfaces()), got) {
				t.Fatal("second Limit changed the order")
			}
			b, err := protojson.Marshal(inv)
			if err != nil {
				t.Fatal(err)
			}
			if len(b) > 64<<10 {
				t.Fatalf("limited inventory is %d bytes JSON", len(b))
			}
		})
	}
}

func TestLimitBoundsAndNilSafety(t *testing.T) {
	Limit(nil, Limits{})

	// Nil entries in Interfaces must be dropped without panicking.
	inv := &agentv1.Inventory{
		Interfaces: []*agentv1.NetworkInterface{
			nil,
			{Name: "eth0", Physical: true, Addresses: []string{"fe80::1/64", "203.0.113.1/24"}},
			nil,
		},
	}
	Limit(inv, Limits{MaxInterfaces: 10})
	if len(inv.GetInterfaces()) != 1 || inv.GetInterfaces()[0].GetName() != "eth0" || inv.GetInterfacesOmitted() != 0 {
		t.Fatalf("unexpected nil filtering result: %+v omitted=%d", inv.GetInterfaces(), inv.GetInterfacesOmitted())
	}

	// Limits above maximums must be clamped.
	big := &agentv1.Inventory{
		Interfaces:        dockerHost(MaxMaxInterfaces + 50),
		InterfacesOmitted: math.MaxUint32 - 2,
		AddressesOmitted:  math.MaxUint32 - 1,
	}
	addrs := make([]string, MaxMaxAddressesPerInterface+10)
	for i := range addrs {
		addrs[i] = fmt.Sprintf("10.0.%d.%d/32", i/256, i%256)
	}
	big.Interfaces[len(big.Interfaces)-1].Addresses = addrs
	Limit(big, Limits{MaxInterfaces: MaxMaxInterfaces + 500, MaxAddressesPerInterface: MaxMaxAddressesPerInterface + 500})
	if len(big.GetInterfaces()) != MaxMaxInterfaces {
		t.Fatalf("interfaces len = %d, want clamped %d", len(big.GetInterfaces()), MaxMaxInterfaces)
	}
	if len(big.GetInterfaces()[0].GetAddresses()) != MaxMaxAddressesPerInterface {
		t.Fatalf("addresses len = %d, want clamped %d", len(big.GetInterfaces()[0].GetAddresses()), MaxMaxAddressesPerInterface)
	}
	if big.GetInterfacesOmitted() != math.MaxUint32 || big.GetAddressesOmitted() != math.MaxUint32 {
		t.Fatalf("expected saturating counters, got %d/%d", big.GetInterfacesOmitted(), big.GetAddressesOmitted())
	}
}

func dockerHostCopy(in []*agentv1.NetworkInterface) []*agentv1.NetworkInterface {
	out := make([]*agentv1.NetworkInterface, len(in))
	for i, ni := range in {
		out[len(in)-1-i] = &agentv1.NetworkInterface{Name: ni.Name, Mac: ni.Mac, Physical: ni.Physical, Addresses: slices.Clone(ni.Addresses)}
	}
	return out
}

func TestIsPhysical(t *testing.T) {
	root := t.TempDir()
	for _, d := range []string{"eth0/device", "docker0"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	tests := []struct {
		name string
		want bool
	}{
		{"eth0", true},
		{"docker0", false},
		{"missing", false},
		{"..", false},
		{".", false},
		{"a/b", false},
		{`a\b`, false},
		{"eth0\x00", false},
		{"", false},
	}
	for _, tt := range tests {
		if got := isPhysical(root, tt.name); got != tt.want {
			t.Errorf("isPhysical(%q) = %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestCollectAppliesLimits(t *testing.T) {
	c := Collector{
		Root:       t.TempDir(),
		DetectVirt: func(context.Context) string { return "" },
		Interfaces: func() ([]*agentv1.NetworkInterface, error) { return dockerHost(500), nil },
		Uname:      func() (string, string, error) { return "6.1", "x86_64", nil },
		Limits:     Limits{MaxInterfaces: 10},
	}
	inv := c.Collect(context.Background())
	if len(inv.GetInterfaces()) != 10 || inv.GetInterfacesOmitted() != 490 || inv.GetInterfaces()[0].GetName() != "eth0" {
		t.Fatalf("collected %v (omitted %d)", names(inv.GetInterfaces()), inv.GetInterfacesOmitted())
	}
}
