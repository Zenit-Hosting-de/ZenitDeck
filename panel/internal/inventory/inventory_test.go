package inventory

import (
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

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

func TestBoundInvalidUTF8(t *testing.T) {
	cases := []struct {
		name string
		inv  *agentv1.Inventory
	}{
		{"hostname", &agentv1.Inventory{Hostname: "host\xff\xfe"}},
		{"cpu model", &agentv1.Inventory{CpuModel: "cpu\x80name"}},
		{"interface fields", &agentv1.Inventory{Interfaces: []*agentv1.NetworkInterface{
			{Name: "eth\xff0", Mac: "00:\xfe11", Addresses: []string{"10.0.0.\xff1"}},
		}}},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			res, err := Bound(tt.inv, MaxBytes)
			if err != nil {
				t.Fatal(err)
			}
			if !res.Truncated || !utf8.Valid(res.JSON) || strings.Contains(string(res.JSON), `\u0000`) {
				t.Fatalf("got %q (truncated=%v), want valid UTF-8 without NUL and truncated=true", res.JSON, res.Truncated)
			}
			if !strings.Contains(string(res.JSON), "\uFFFD") {
				t.Fatalf("expected replacement rune in %q", res.JSON)
			}
		})
	}
}

func TestBoundOmittedCounterSaturation(t *testing.T) {
	res, err := Bound(&agentv1.Inventory{
		Interfaces:        testInterfaces(2000),
		InterfacesOmitted: math.MaxUint32,
	}, MaxBytes)
	if err != nil {
		t.Fatal(err)
	}
	var got agentv1.Inventory
	if err := protojson.Unmarshal(res.JSON, &got); err != nil {
		t.Fatal(err)
	}
	if got.GetInterfacesOmitted() != math.MaxUint32 {
		t.Fatalf("interfaces_omitted wrapped to %d, want %d", got.GetInterfacesOmitted(), uint32(math.MaxUint32))
	}

	res, err = Bound(&agentv1.Inventory{
		AddressesOmitted: math.MaxUint32,
		Interfaces: []*agentv1.NetworkInterface{
			{Name: "eth0", Addresses: repeat("2001:db8::1/64", maxAddresses+50)},
		},
	}, MaxBytes)
	if err != nil {
		t.Fatal(err)
	}
	got.Reset()
	if err := protojson.Unmarshal(res.JSON, &got); err != nil {
		t.Fatal(err)
	}
	if got.GetAddressesOmitted() != math.MaxUint32 {
		t.Fatalf("addresses_omitted wrapped to %d, want %d", got.GetAddressesOmitted(), uint32(math.MaxUint32))
	}
}

func TestBoundExcessEmptyInterfaces(t *testing.T) {
	ifaces := make([]*agentv1.NetworkInterface, 10000)
	for i := range ifaces {
		ifaces[i] = &agentv1.NetworkInterface{}
	}
	const limit = 100
	res, err := Bound(&agentv1.Inventory{Interfaces: ifaces}, limit)
	if err != nil {
		t.Fatal(err)
	}
	if StoredSize(res.JSON) > limit {
		t.Fatalf("stored size %d > limit %d", StoredSize(res.JSON), limit)
	}
	var got agentv1.Inventory
	if err := protojson.Unmarshal(res.JSON, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.GetInterfaces())+res.DroppedInterfaces != len(ifaces) {
		t.Fatalf("kept %d + dropped %d != %d", len(got.GetInterfaces()), res.DroppedInterfaces, len(ifaces))
	}
	if int(got.GetInterfacesOmitted()) != res.DroppedInterfaces {
		t.Fatalf("interfaces_omitted %d != dropped %d", got.GetInterfacesOmitted(), res.DroppedInterfaces)
	}
}

func TestBoundNilInterfaceEntry(t *testing.T) {
	inv := &agentv1.Inventory{
		Hostname:   "h\x00", // force slow path clampFields
		Interfaces: []*agentv1.NetworkInterface{nil, {Name: "eth0"}},
	}
	res, err := Bound(inv, MaxBytes)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(res.JSON), `\u0000`) {
		t.Fatalf("NUL remained in %s", res.JSON)
	}
}

func TestBoundErrorReportsZeroInterfaceSize(t *testing.T) {
	inv := &agentv1.Inventory{
		Hostname:   strings.Repeat("x", 200),
		Interfaces: testInterfaces(20),
	}
	_, err := Bound(inv, 50)
	if err == nil {
		t.Fatal("expected error")
	}
	wantZero, _ := encode(&agentv1.Inventory{Hostname: inv.Hostname, InterfacesOmitted: uint32(len(inv.Interfaces))})
	wantMsg := fmt.Sprintf("(%d bytes JSON without interfaces, limit 50)", StoredSize(wantZero))
	if !strings.Contains(err.Error(), wantMsg) {
		t.Fatalf("err = %q, want substring %q", err.Error(), wantMsg)
	}
}

func TestBoundConcurrentRace(t *testing.T) {
	fast := &agentv1.Inventory{Hostname: "web01", Interfaces: testInterfaces(3)}
	slow := &agentv1.Inventory{Hostname: "web\x00\xff01", Interfaces: testInterfaces(1500)}
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 10 {
				res, err := Bound(fast, MaxBytes)
				if err != nil || StoredSize(res.JSON) > MaxBytes {
					t.Errorf("fast Bound: err=%v size=%d", err, StoredSize(res.JSON))
					return
				}
				res, err = Bound(slow, MaxBytes)
				if err != nil || StoredSize(res.JSON) > MaxBytes || !utf8.Valid(res.JSON) || strings.Contains(string(res.JSON), `\u0000`) {
					t.Errorf("slow Bound: err=%v size=%d", err, StoredSize(res.JSON))
					return
				}
			}
		}()
	}
	wg.Wait()
}
