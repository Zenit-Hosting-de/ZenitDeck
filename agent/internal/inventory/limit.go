package inventory

import (
	"cmp"
	"math"
	"net/netip"
	"slices"
	"strings"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Defaults and bounds of the inventory limits (agent.json "inventory").
const (
	DefaultMaxInterfaces            = 64
	DefaultMaxAddressesPerInterface = 16
	MaxMaxInterfaces                = 1024
	MaxMaxAddressesPerInterface     = 256
)

// Limits bounds the network part of the inventory. A Docker or Kubernetes host
// can have hundreds of veth/bridge interfaces; sending all of them would only
// make the inventory larger than the panel accepts.
type Limits struct {
	MaxInterfaces            int
	MaxAddressesPerInterface int
}

func (l Limits) withDefaults() Limits {
	if l.MaxInterfaces <= 0 {
		l.MaxInterfaces = DefaultMaxInterfaces
	} else if l.MaxInterfaces > MaxMaxInterfaces {
		l.MaxInterfaces = MaxMaxInterfaces
	}
	if l.MaxAddressesPerInterface <= 0 {
		l.MaxAddressesPerInterface = DefaultMaxAddressesPerInterface
	} else if l.MaxAddressesPerInterface > MaxMaxAddressesPerInterface {
		l.MaxAddressesPerInterface = MaxMaxAddressesPerInterface
	}
	return l
}

// Limit shrinks the interface list of inv deterministically: interfaces are
// ordered by relevance (physical first, then interfaces with a global
// address, then the rest; by name within each group) and cut at
// MaxInterfaces; the addresses of every interface are ordered (global
// addresses first, then by value) and cut at MaxAddressesPerInterface. The
// numbers of left-out interfaces and addresses are added to
// interfaces_omitted and addresses_omitted.
func Limit(inv *agentv1.Inventory, l Limits) {
	if inv == nil {
		return
	}
	l = l.withDefaults()
	ifs := inv.GetInterfaces()
	if slices.Contains(ifs, nil) {
		nonNil := make([]*agentv1.NetworkInterface, 0, len(ifs))
		for _, ni := range ifs {
			if ni != nil {
				nonNil = append(nonNil, ni)
			}
		}
		ifs = nonNil
	}
	for _, ni := range ifs {
		slices.SortStableFunc(ni.Addresses, compareAddresses)
	}
	slices.SortStableFunc(ifs, compareInterfaces)
	if len(ifs) > l.MaxInterfaces {
		inv.InterfacesOmitted = saturatingAddUint32(inv.InterfacesOmitted, len(ifs)-l.MaxInterfaces)
		ifs = ifs[:l.MaxInterfaces:l.MaxInterfaces]
	}
	for _, ni := range ifs {
		if n := len(ni.Addresses); n > l.MaxAddressesPerInterface {
			inv.AddressesOmitted = saturatingAddUint32(inv.AddressesOmitted, n-l.MaxAddressesPerInterface)
			ni.Addresses = ni.Addresses[:l.MaxAddressesPerInterface:l.MaxAddressesPerInterface]
		}
	}
	inv.Interfaces = ifs
}

func saturatingAddUint32(cur uint32, delta int) uint32 {
	if delta <= 0 {
		return cur
	}
	if uint64(delta) >= uint64(math.MaxUint32-cur) {
		return math.MaxUint32
	}
	return cur + uint32(delta) // #nosec G115 -- guarded above against uint32 overflow
}

// rank orders interfaces: lower is more relevant.
func rank(ni *agentv1.NetworkInterface) int {
	switch {
	case ni.GetPhysical():
		return 0
	case slices.ContainsFunc(ni.GetAddresses(), isGlobal):
		return 1
	}
	return 2
}

func compareInterfaces(a, b *agentv1.NetworkInterface) int {
	return cmp.Or(cmp.Compare(rank(a), rank(b)), strings.Compare(a.GetName(), b.GetName()))
}

func compareAddresses(a, b string) int {
	ga, gb := isGlobal(a), isGlobal(b)
	switch {
	case ga && !gb:
		return -1
	case gb && !ga:
		return 1
	}
	return strings.Compare(a, b)
}

// isGlobal reports whether an address in CIDR (or plain) notation is a global
// unicast address (private ranges included, link-local excluded).
func isGlobal(s string) bool {
	if p, err := netip.ParsePrefix(s); err == nil {
		return p.Addr().IsGlobalUnicast()
	}
	if a, err := netip.ParseAddr(s); err == nil {
		return a.IsGlobalUnicast()
	}
	return false
}
