package inventory

import (
	"fmt"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// testInterfaces returns n interfaces with two addresses each; the first one is
// physical (agents send the most relevant interfaces first).
func testInterfaces(n int) []*agentv1.NetworkInterface {
	out := make([]*agentv1.NetworkInterface, n)
	for i := range n {
		out[i] = &agentv1.NetworkInterface{
			Name: fmt.Sprintf("veth%06d", i), Mac: "02:42:ac:11:00:02", Physical: i == 0,
			Addresses: []string{fmt.Sprintf("fe80::42:acff:fe11:%x/64", i), fmt.Sprintf("10.%d.%d.1/24", i/256, i%256)},
		}
	}
	return out
}

func TestBound(t *testing.T) {
	tests := []struct {
		name          string
		inv           *agentv1.Inventory
		limit         int
		wantDropped   bool
		wantTruncated bool
		wantOmitted   uint32 // minimum
		wantErr       bool
	}{
		{"nil inventory", nil, MaxBytes, false, false, 0, false},
		{"small inventory unchanged", &agentv1.Inventory{Hostname: "web01", Interfaces: testInterfaces(3)}, MaxBytes, false, false, 0, false},
		{"2000 interfaces", &agentv1.Inventory{Hostname: "docker01", Interfaces: testInterfaces(2000)}, MaxBytes, true, false, 1, false},
		{"agent already omitted some", &agentv1.Inventory{Interfaces: testInterfaces(2000), InterfacesOmitted: 5}, MaxBytes, true, false, 6, false},
		{"oversized hostname", &agentv1.Inventory{Hostname: strings.Repeat("x", MaxBytes)}, MaxBytes, false, true, 0, false},
		{"oversized multibyte field", &agentv1.Inventory{CpuModel: strings.Repeat("ä", MaxBytes)}, MaxBytes, false, true, 0, false},
		{"too many addresses", &agentv1.Inventory{Interfaces: []*agentv1.NetworkInterface{{Name: "eth0", Addresses: repeat("2001:db8::1/64", 5000)}}}, MaxBytes, false, true, 0, false},
		{"limit below the fixed fields", &agentv1.Inventory{Hostname: strings.Repeat("x", 200), Interfaces: testInterfaces(2)}, 50, false, true, 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var before []byte
			if tt.inv != nil {
				before, _ = protojson.Marshal(tt.inv)
			}
			res, err := Bound(tt.inv, tt.limit)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected an error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if StoredSize(res.JSON) > tt.limit || len(res.JSON) > tt.limit {
				t.Fatalf("%d bytes JSON (%d stored), limit %d", len(res.JSON), StoredSize(res.JSON), tt.limit)
			}
			if (res.DroppedInterfaces > 0) != tt.wantDropped || res.Truncated != tt.wantTruncated {
				t.Fatalf("dropped %d truncated %v", res.DroppedInterfaces, res.Truncated)
			}
			var got agentv1.Inventory
			if err := protojson.Unmarshal(res.JSON, &got); err != nil {
				t.Fatalf("stored JSON does not decode: %v", err)
			}
			if got.GetInterfacesOmitted() < tt.wantOmitted {
				t.Fatalf("interfaces_omitted %d, want >= %d", got.GetInterfacesOmitted(), tt.wantOmitted)
			}
			if tt.wantDropped {
				// The first (most relevant) interfaces are kept.
				if got.GetInterfaces()[0].GetName() != "veth000000" || !got.GetInterfaces()[0].GetPhysical() {
					t.Fatalf("first interface %v", got.GetInterfaces()[0])
				}
				kept := len(got.GetInterfaces())
				if int(got.GetInterfacesOmitted()) != res.DroppedInterfaces+int(tt.inv.GetInterfacesOmitted()) || kept+res.DroppedInterfaces != len(tt.inv.GetInterfaces()) {
					t.Fatalf("kept %d, dropped %d, omitted %d", kept, res.DroppedInterfaces, got.GetInterfacesOmitted())
				}
				// The largest prefix that fits: one more would not.
				one := &agentv1.Inventory{Hostname: got.Hostname, Interfaces: tt.inv.Interfaces[:kept+1], InterfacesOmitted: got.InterfacesOmitted - 1}
				if b, _ := encode(one); StoredSize(b) <= tt.limit {
					t.Fatalf("%d interfaces would still fit", kept+1)
				}
			}
			if tt.inv != nil {
				after, _ := protojson.Marshal(tt.inv)
				if string(after) != string(before) {
					t.Fatal("Bound modified its input")
				}
			}
		})
	}
}

// TestBoundRemovesNUL checks that NUL characters (rejected by jsonb) are
// removed from every string field and the inventory is marked shortened.
func TestBoundRemovesNUL(t *testing.T) {
	tests := []struct {
		name string
		inv  *agentv1.Inventory
		want string
	}{
		{"hostname", &agentv1.Inventory{Hostname: "a\x00b"}, `"hostname":"ab"`},
		{"interface", &agentv1.Inventory{Interfaces: []*agentv1.NetworkInterface{{Name: "\x00eth0"}}}, `"name":"eth0"`},
		{"address", &agentv1.Inventory{Interfaces: []*agentv1.NetworkInterface{{Name: "e", Addresses: []string{"10.0.0.1\x00"}}}}, `"10.0.0.1"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := Bound(tt.inv, MaxBytes)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(res.JSON), `\u0000`) || !strings.Contains(string(res.JSON), tt.want) || !res.Truncated {
				t.Fatalf("got %s (truncated=%v), want %s without NUL", res.JSON, res.Truncated, tt.want)
			}
		})
	}
}

func repeat(s string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = s
	}
	return out
}

func TestStoredSize(t *testing.T) {
	tests := []struct {
		json string
		want int
	}{
		{`{}`, 2},
		{`{"a":1}`, 8},
		{`{"a":[1,2],"b":"x"}`, 23},
		{`{"a":"x:y,z"}`, 14},
		{`{"a":"q\":,"}`, 14},
	}
	for _, tt := range tests {
		if got := StoredSize([]byte(tt.json)); got != tt.want {
			t.Errorf("StoredSize(%s) = %d, want %d", tt.json, got, tt.want)
		}
	}
}
