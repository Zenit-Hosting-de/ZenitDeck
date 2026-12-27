package playbooks

import (
	"reflect"
	"slices"
	"sort"
	"strings"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Facts are the inventory facts of a server used by when conditions.
type Facts map[string]string

// osFamilies maps os-release IDs to families.
var osFamilies = map[string]string{
	"debian": "debian", "ubuntu": "debian", "raspbian": "debian", "linuxmint": "debian", "pop": "debian", "devuan": "debian",
	"rhel": "rhel", "centos": "rhel", "rocky": "rhel", "almalinux": "rhel", "fedora": "rhel", "ol": "rhel", "amzn": "rhel",
	"sles": "suse", "opensuse": "suse", "opensuse-leap": "suse", "opensuse-tumbleweed": "suse",
	"arch": "arch", "manjaro": "arch",
	"alpine": "alpine",
}

// OSFamily returns the family of an os-release ID ("" if unknown).
func OSFamily(osID string) string { return osFamilies[strings.ToLower(osID)] }

// FactsFrom derives the facts from the stored inventory and capabilities JSON
// (protojson of agentv1.Inventory / agentv1.Capabilities). Unreadable input
// yields empty facts.
func FactsFrom(inventoryJSON, capabilitiesJSON []byte) Facts {
	f := Facts{}
	opts := protojson.UnmarshalOptions{DiscardUnknown: true}
	var inv agentv1.Inventory
	if len(inventoryJSON) > 0 && opts.Unmarshal(inventoryJSON, &inv) == nil {
		id := strings.ToLower(inv.GetOsId())
		f["os_id"] = id
		f["os_family"] = OSFamily(id)
		f["os_version"] = inv.GetOsVersion()
		f["arch"] = inv.GetArch()
		f["virtualization"] = inv.GetVirtualization()
	}
	var caps agentv1.Capabilities
	if len(capabilitiesJSON) > 0 && opts.Unmarshal(capabilitiesJSON, &caps) == nil {
		f["package_manager"] = caps.GetPackageManager()
		f["firewall_backend"] = caps.GetFirewallBackend()
	}
	for k, v := range f {
		v = textutil.Clean(v, 0)
		if v == "" {
			delete(f, k)
		} else {
			f[k] = v
		}
	}
	return f
}

// Known reports whether the inventory was available (os_id known).
func (f Facts) Known() bool { return f["os_id"] != "" }

// Eval evaluates a when condition. It returns whether the step runs and, if
// not, the reason.
func (w *When) Eval(f Facts, vals Values) (bool, string) {
	if w == nil {
		return true, ""
	}
	if w.Param != "" {
		if b, _ := vals[w.Param].(bool); !b {
			return false, "parameter " + w.Param + " is false"
		}
	}
	names := make([]string, 0, len(w.Facts))
	for k := range w.Facts {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, name := range names {
		have := f[name]
		ok := false
		for _, want := range w.Facts[name] {
			if strings.EqualFold(have, want) || (name == "os_version" && versionPrefix(have, want)) {
				ok = true
				break
			}
		}
		if !ok {
			if have == "" {
				have = "unknown"
			}
			return false, name + " is " + have + ", not " + strings.Join(w.Facts[name], "/")
		}
	}
	return true, ""
}

// versionPrefix: "12" matches "12.5".
func versionPrefix(have, want string) bool {
	return want != "" && strings.HasPrefix(have, want+".")
}

// jsonFields returns the JSON field names of a struct pointer.
func jsonFields(v any) []string {
	t := reflect.TypeOf(v)
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	var out []string
	for i := range t.NumField() {
		tag := t.Field(i).Tag.Get("json")
		name, _, _ := strings.Cut(tag, ",")
		if name != "" && name != "-" && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}
