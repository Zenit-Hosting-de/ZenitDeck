// Package inventory bounds the inventory an agent stores in the panel
// (Register, Hello and Inventory messages; SECURITY.md 5.2/5.3). Instead of
// refusing an oversized inventory (which would lock a host with many virtual
// interfaces out of enrollment and the gateway), it drops interfaces from the
// end of the list until the JSON fits. Agents order the list by relevance
// (physical interfaces and interfaces with global addresses first), so the
// interfaces that matter are kept.
package inventory

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// MaxBytes is the maximum size of a stored inventory (JSON encoded, as
// PostgreSQL renders the jsonb value).
const MaxBytes = 64 << 10

// Per-field bounds applied before interfaces are dropped. They are far above
// any real value; they only stop a single field from filling the budget.
const (
	maxFieldLen   = 256
	maxIfaceField = 64
	maxAddrLen    = 64
	maxAddresses  = 256
)

// Result is a bounded inventory.
type Result struct {
	// JSON is the compact protojson encoding; rendered as jsonb (which adds
	// a space after every ':' and ',') it is at most the requested limit.
	JSON []byte
	// DroppedInterfaces is the number of interfaces removed by the panel
	// (already included in interfaces_omitted of the stored inventory).
	DroppedInterfaces int
	// Truncated is set when string fields or address lists were shortened.
	Truncated bool
}

// Bound encodes inv as JSON of at most limit bytes. inv itself is not
// modified. An error is only returned when the inventory cannot be encoded
// or does not fit even without interfaces (limit far too small).
func Bound(inv *agentv1.Inventory, limit int) (Result, error) {
	if inv == nil {
		inv = &agentv1.Inventory{}
	}
	// Each interface takes at least 3 bytes ("{},") in compact JSON, so more
	// than limit/3 interfaces can never fit; skip encoding/clamping the excess.
	limitKeep := 0
	if limit > 0 {
		limitKeep = limit / 3
	}
	// PostgreSQL rejects \u0000 in jsonb (and protojson rejects invalid UTF-8):
	// such inventories take the slow path, which runs textutil.Clean.
	if len(inv.Interfaces) <= limitKeep {
		if b, err := encode(inv); err == nil && StoredSize(b) <= limit && !bytes.Contains(b, []byte(`\u0000`)) {
			return Result{JSON: b}, nil
		}
	}
	c, ok := proto.Clone(inv).(*agentv1.Inventory)
	if !ok {
		return Result{}, fmt.Errorf("clone inventory: unexpected type %T", c)
	}
	all := c.Interfaces
	totalIfaces := len(all)
	if len(all) > limitKeep {
		all = all[:limitKeep]
		c.Interfaces = all
	}
	res := Result{Truncated: clampFields(c)}
	encodeN := func(n int) ([]byte, error) {
		c.Interfaces = all[:n]
		c.InterfacesOmitted = addSaturating(inv.GetInterfacesOmitted(), totalIfaces-n)
		return encode(c)
	}
	b, err := encodeN(len(all))
	if err != nil {
		return Result{}, fmt.Errorf("encode inventory: %w", err)
	}
	if StoredSize(b) <= limit {
		res.JSON = b
		res.DroppedInterfaces = totalIfaces - len(all)
		return res, nil
	}
	// Largest number of interfaces that fits (the size grows with n).
	lo, hi := 0, len(all)-1
	best := -1
	var bestJSON []byte
	zeroSize := StoredSize(b)
	for lo <= hi {
		mid := lo + (hi-lo)/2
		mb, err := encodeN(mid)
		if err != nil {
			return Result{}, fmt.Errorf("encode inventory: %w", err)
		}
		if mid == 0 {
			zeroSize = StoredSize(mb)
		}
		if StoredSize(mb) <= limit {
			best, bestJSON = mid, mb
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	if best < 0 {
		return Result{}, fmt.Errorf("inventory too large (%d bytes JSON without interfaces, limit %d)", zeroSize, limit)
	}
	res.JSON = bestJSON
	res.DroppedInterfaces = totalIfaces - best
	return res, nil
}

func addSaturating(base uint32, delta int) uint32 {
	if delta <= 0 {
		return base
	}
	d := uint64(delta)
	if d > math.MaxUint32-uint64(base) {
		return math.MaxUint32
	}
	return base + uint32(d)
}

// encode returns the compact protojson encoding (protojson adds random
// whitespace on purpose; it is removed so that sizes are stable).
func encode(inv *agentv1.Inventory) ([]byte, error) {
	b, err := protojson.Marshal(inv)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, b); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// StoredSize returns the length of compact JSON b as PostgreSQL renders it
// from a jsonb column: one space is added after every ':' and ',' outside of
// strings.
func StoredSize(b []byte) int {
	n := len(b)
	inString, escaped := false, false
	for _, c := range b {
		switch {
		case escaped:
			escaped = false
		case inString && c == '\\':
			escaped = true
		case c == '"':
			inString = !inString
		case !inString && (c == ':' || c == ','):
			n++
		}
	}
	return n
}

// clampFields shortens oversized strings and address lists in place and
// reports whether anything was changed.
func clampFields(inv *agentv1.Inventory) bool {
	changed := false
	clamp := func(s *string, n int) {
		if c := textutil.Clean(*s, n); c != *s {
			*s = c
			changed = true
		}
	}
	for _, f := range []*string{&inv.Hostname, &inv.MachineId, &inv.OsId, &inv.OsName, &inv.OsVersion,
		&inv.Kernel, &inv.Arch, &inv.CpuModel, &inv.Virtualization} {
		clamp(f, maxFieldLen)
	}
	for _, ni := range inv.Interfaces {
		if ni == nil {
			continue
		}
		clamp(&ni.Name, maxIfaceField)
		clamp(&ni.Mac, maxIfaceField)
		if len(ni.Addresses) > maxAddresses {
			inv.AddressesOmitted = addSaturating(inv.AddressesOmitted, len(ni.Addresses)-maxAddresses)
			ni.Addresses = ni.Addresses[:maxAddresses]
			changed = true
		}
		for i := range ni.Addresses {
			clamp(&ni.Addresses[i], maxAddrLen)
		}
	}
	return changed
}
