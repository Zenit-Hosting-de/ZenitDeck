package containers

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"

	"sigs.k8s.io/yaml"
)

// Analysis is the result of AnalyzeCompose.
type Analysis struct {
	Services []string
	// Privileged is true when the stack uses features that give containers
	// control over the host; Reasons lists them.
	Privileged bool
	Reasons    []string
}

var serviceNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,62}$`)

// AnalyzeCompose parses a compose file, rejects features that reference
// files outside the stack (build contexts, env_file, label_file,
// extends/include with files) and detects privileged features:
//
//   - privileged: true (including hooks in post_start/pre_stop), cap_add,
//     devices, device_cgroup_rules, gpus, deploy.resources.reservations.devices
//   - network_mode/pid/ipc/uts/userns_mode/cgroup: host, another container's
//     namespace via "container:", Podman "ns:", or unsupported schemes
//   - volumes_from "container:" (mounts every volume and bind of another
//     container) or containers not defined as a service in the stack
//   - security_opt other than no-new-privileges(:true|=true)
//   - bind mounts (service volumes, local volume driver_opts, file based
//     secrets/configs) of a sensitive host path, of a path escaping the
//     project directory ("..", "~") or using compose interpolation ("$")
//   - interpolation ("$") or unexpected types in any policy-relevant field
//
// The panel only analyzes; the agent runs "compose up" with the file as is.
func AnalyzeCompose(src string, cfg Config) (Analysis, error) {
	if len(src) == 0 {
		return Analysis{}, invalidf("compose file is empty")
	}
	if len(src) > cfg.MaxComposeBytes {
		return Analysis{}, invalidf("compose file is larger than %d bytes", cfg.MaxComposeBytes)
	}
	if strings.ContainsRune(src, 0) {
		return Analysis{}, invalidf("compose file contains NUL bytes")
	}
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(src), &doc); err != nil {
		return Analysis{}, invalidf("compose file is not valid YAML: %s", truncate(err.Error(), 300))
	}
	if doc == nil {
		return Analysis{}, invalidf("compose file is empty")
	}
	if containsNUL(doc) {
		return Analysis{}, invalidf("compose file contains NUL bytes")
	}
	if _, ok := doc["include"]; ok {
		return Analysis{}, invalidf("include is not supported (a stack is a single compose file)")
	}
	services, ok := doc["services"].(map[string]any)
	if !ok || len(services) == 0 {
		return Analysis{}, invalidf("compose file must define at least one service")
	}
	svcNames := make(map[string]bool, len(services))
	for name := range services {
		svcNames[name] = true
	}
	a := &analyzer{cfg: cfg, services: svcNames}
	for _, name := range sortedKeys(services) {
		if !serviceNameRe.MatchString(name) {
			return Analysis{}, invalidf("service name %q is invalid", truncate(name, 80))
		}
		svc, ok := services[name].(map[string]any)
		if !ok {
			return Analysis{}, invalidf("service %s must be a mapping", name)
		}
		if err := a.service(name, svc); err != nil {
			return Analysis{}, err
		}
		a.out.Services = append(a.out.Services, name)
	}
	if rawVols, ok := doc["volumes"]; ok && rawVols != nil {
		vols, ok := rawVols.(map[string]any)
		if !ok {
			a.flag("volumes must be a mapping")
		} else {
			for _, name := range sortedKeys(vols) {
				if vols[name] == nil {
					continue
				}
				v, ok := vols[name].(map[string]any)
				if !ok {
					a.flag("volume %s: must be a mapping", truncate(name, 60))
					continue
				}
				a.topLevelVolume(name, v)
			}
		}
	}
	for _, section := range []string{"secrets", "configs"} {
		rawSec, ok := doc[section]
		if !ok || rawSec == nil {
			continue
		}
		m, ok := rawSec.(map[string]any)
		if !ok {
			a.flag("%s must be a mapping", section)
			continue
		}
		for _, name := range sortedKeys(m) {
			if m[name] == nil {
				continue
			}
			e, ok := m[name].(map[string]any)
			if !ok {
				a.flag("%s %s: must be a mapping", section, truncate(name, 60))
				continue
			}
			if rawFile, exists := e["file"]; exists && rawFile != nil {
				if f, ok := rawFile.(string); ok {
					a.hostPath(fmt.Sprintf("%s %s: file", section, name), f)
				} else {
					a.flag("%s %s: file must be a string", section, truncate(name, 60))
				}
			}
		}
	}
	slices.Sort(a.out.Reasons)
	a.out.Reasons = slices.Compact(a.out.Reasons)
	a.out.Privileged = len(a.out.Reasons) > 0
	return a.out, nil
}

type analyzer struct {
	cfg      Config
	services map[string]bool
	out      Analysis
}

func (a *analyzer) flag(format string, args ...any) {
	a.out.Reasons = append(a.out.Reasons, stripNUL(fmt.Sprintf(format, args...)))
}

var alwaysAllowedSecurityOpts = []string{"no-new-privileges", "no-new-privileges:true", "no-new-privileges=true"}

var remoteFSTypes = []string{"nfs", "nfs4", "cifs", "smb3", "tmpfs"}

func (a *analyzer) service(name string, svc map[string]any) error {
	for _, k := range []string{"build", "env_file", "extends", "label_file"} {
		if _, ok := svc[k]; ok {
			return invalidf("service %s: %s is not supported (stacks consist of the compose file and the stack environment only)", name, k)
		}
	}
	if truthy(svc["privileged"]) {
		a.flag("service %s: privileged", name)
	}
	for _, hk := range []string{"post_start", "pre_stop"} {
		raw, ok := svc[hk]
		if !ok || raw == nil {
			continue
		}
		hooks, ok := raw.([]any)
		if !ok {
			a.flag("service %s: %s must be a list", name, hk)
			continue
		}
		for _, h := range hooks {
			if m, ok := h.(map[string]any); ok {
				if truthy(m["privileged"]) {
					a.flag("service %s: %s privileged", name, hk)
				}
			} else if h != nil {
				a.flag("service %s: invalid %s entry", name, hk)
			}
		}
	}
	for _, k := range []string{"network_mode", "pid", "ipc", "uts", "userns_mode", "cgroup"} {
		raw, ok := svc[k]
		if !ok || raw == nil {
			continue
		}
		v, ok := raw.(string)
		if !ok {
			a.flag("service %s: %s must be a string", name, k)
			continue
		}
		a.checkNamespace(name, k, v)
	}
	if rawVF, ok := svc["volumes_from"]; ok && rawVF != nil {
		l, ok := rawVF.([]any)
		if !ok {
			a.flag("service %s: volumes_from must be a list", name)
		} else {
			for _, e := range l {
				s, ok := e.(string)
				if !ok {
					a.flag("service %s: volumes_from entry must be a string", name)
					continue
				}
				if strings.Contains(s, "$") {
					a.flag("service %s: volumes_from %s uses variables", name, truncate(s, 60))
					continue
				}
				ls := strings.ToLower(strings.TrimSpace(s))
				if strings.HasPrefix(ls, "container:") {
					a.flag("service %s: volumes_from %s", name, truncate(s, 60))
					continue
				}
				ref := strings.TrimSpace(s)
				if strings.HasPrefix(ls, "service:") {
					ref = ref[len("service:"):]
				}
				svcName, _, _ := strings.Cut(ref, ":")
				if !a.services[svcName] {
					a.flag("service %s: volumes_from %s", name, truncate(s, 60))
				}
			}
		}
	}
	for _, k := range []string{"cap_add", "devices", "device_cgroup_rules", "gpus"} {
		raw, ok := svc[k]
		if !ok || raw == nil {
			continue
		}
		switch x := raw.(type) {
		case []any:
			if len(x) > 0 {
				a.flag("service %s: %s", name, k)
			}
		case string:
			if strings.TrimSpace(x) != "" {
				a.flag("service %s: %s", name, k)
			}
		default:
			a.flag("service %s: %s", name, k)
		}
	}
	if rawDep, ok := svc["deploy"]; ok && rawDep != nil {
		dep, ok := rawDep.(map[string]any)
		if !ok {
			if hasInterpolation(rawDep) {
				a.flag("service %s: deploy uses variables", name)
			}
		} else if rawRes, ok := dep["resources"]; ok && rawRes != nil {
			res, ok := rawRes.(map[string]any)
			if !ok {
				if hasInterpolation(rawRes) {
					a.flag("service %s: deploy.resources uses variables", name)
				}
			} else if rawRsv, ok := res["reservations"]; ok && rawRsv != nil {
				rsv, ok := rawRsv.(map[string]any)
				if !ok {
					if hasInterpolation(rawRsv) {
						a.flag("service %s: deploy.resources.reservations uses variables", name)
					}
				} else if dv, ok := rsv["devices"]; ok && dv != nil {
					if l, ok := dv.([]any); !ok || len(l) > 0 {
						a.flag("service %s: deploy.resources.reservations.devices", name)
					}
				}
			}
		}
	}
	if rawSO, ok := svc["security_opt"]; ok && rawSO != nil {
		l, ok := rawSO.([]any)
		if !ok {
			a.flag("service %s: security_opt must be a list", name)
		} else {
			for _, o := range l {
				s, ok := o.(string)
				if !ok {
					a.flag("service %s: security_opt entry must be a string", name)
					continue
				}
				if strings.Contains(s, "$") {
					a.flag("service %s: security_opt %s uses variables", name, truncate(s, 60))
					continue
				}
				ls := strings.ToLower(strings.TrimSpace(s))
				if !slices.Contains(alwaysAllowedSecurityOpts, ls) {
					a.flag("service %s: security_opt %s", name, truncate(s, 60))
				}
			}
		}
	}
	if rawVols, ok := svc["volumes"]; ok && rawVols != nil {
		l, ok := rawVols.([]any)
		if !ok {
			a.flag("service %s: volumes must be a list", name)
		} else {
			for _, v := range l {
				switch x := v.(type) {
				case string:
					if strings.Contains(x, "$") {
						a.flag("service %s: volume %s uses variables", name, truncate(x, 80))
						continue
					}
					src, _, hasTarget := strings.Cut(x, ":")
					if hasTarget && isPathSource(src) {
						a.hostPath(fmt.Sprintf("service %s: volume", name), src)
					}
				case map[string]any:
					what := fmt.Sprintf("service %s: volume", name)
					badType, badSrc := false, false
					if rawType, exists := x["type"]; exists && rawType != nil {
						if ts, ok := rawType.(string); !ok {
							a.flag("%s: type must be a string", what)
							badType = true
						} else if strings.Contains(ts, "$") {
							a.flag("%s: type %s uses variables", what, truncate(ts, 60))
							badType = true
						}
					}
					if rawSrc, exists := x["source"]; exists && rawSrc != nil {
						if ss, ok := rawSrc.(string); !ok {
							a.flag("%s: source must be a string", what)
							badSrc = true
						} else if strings.Contains(ss, "$") {
							a.flag("%s: bind mount source %s uses variables", what, truncate(ss, 80))
							badSrc = true
						}
					}
					if badType || badSrc {
						continue
					}
					t := strings.ToLower(strings.TrimSpace(scalarString(x["type"])))
					src := scalarString(x["source"])
					switch t {
					case "bind":
						a.hostPath(what, src)
					case "volume":
						if isPathSource(src) {
							a.flag("%s: volume source %s is a host path", what, truncate(src, 80))
						}
					case "tmpfs", "image":
					case "":
						if isPathSource(src) {
							a.hostPath(what, src)
						}
					default:
						a.flag("%s: unsupported volume type %s", what, truncate(t, 40))
					}
				default:
					a.flag("service %s: invalid volume entry", name)
				}
			}
		}
	}
	return nil
}

func (a *analyzer) checkNamespace(name, key, v string) {
	if strings.Contains(v, "$") {
		a.flag("service %s: %s: %s uses variables", name, key, truncate(v, 60))
		return
	}
	lv := strings.ToLower(strings.TrimSpace(v))
	if lv == "host" {
		a.flag("service %s: %s: %s", name, key, truncate(v, 60))
		return
	}
	scheme, rest, hasColon := strings.Cut(v, ":")
	if !hasColon {
		return
	}
	switch strings.ToLower(strings.TrimSpace(scheme)) {
	case "container", "ns":
		a.flag("service %s: %s: %s", name, key, truncate(v, 60))
	case "service":
		if !a.services[strings.TrimSpace(rest)] {
			a.flag("service %s: %s: %s", name, key, truncate(v, 60))
		}
	default:
		a.flag("service %s: %s: %s uses unsupported namespace scheme", name, key, truncate(v, 60))
	}
}

// topLevelVolume validates driver and driver_opts of a top-level volume,
// including interpolation checks on driver, type, o, device and all other
// driver_opts values, even when device is absent.
func (a *analyzer) topLevelVolume(name string, v map[string]any) {
	drvRaw, hasDrv := v["driver"]
	drv := ""
	drvInterp := false
	if hasDrv && drvRaw != nil {
		if hasInterpolation(drvRaw) {
			a.flag("volume %s: driver uses variables", name)
			drvInterp = true
		} else if s, ok := drvRaw.(string); !ok {
			a.flag("volume %s: driver must be a string", name)
			drvInterp = true
		} else {
			drv = s
		}
	}
	rawOpts, hasOpts := v["driver_opts"]
	if !hasOpts || rawOpts == nil {
		return
	}
	opts, ok := rawOpts.(map[string]any)
	if !ok {
		a.flag("volume %s: driver_opts must be a mapping", name)
		return
	}
	var typRaw, oRaw, devRaw string
	var hasDev, devInterp bool
	seenKeys := map[string]string{}
	for _, k := range sortedKeys(opts) {
		lk := strings.ToLower(strings.TrimSpace(k))
		if prev, dup := seenKeys[lk]; dup {
			a.flag("volume %s: driver_opts duplicate key %s (conflicts with %s)", name, truncate(k, 40), truncate(prev, 40))
			continue
		}
		seenKeys[lk] = k
		val := opts[k]
		if !isScalarOrNil(val) {
			a.flag("volume %s: driver_opts.%s must be a scalar value", name, truncate(k, 40))
			continue
		}
		s := scalarString(val)
		if strings.Contains(s, "$") {
			a.flag("volume %s: driver_opts.%s uses variables", name, truncate(k, 40))
			if lk == "device" {
				devInterp = true
			}
		}
		switch lk {
		case "type":
			typRaw = s
		case "o":
			oRaw = s
		case "device":
			devRaw = s
			hasDev = true
		}
	}
	if devInterp {
		return
	}
	d := strings.ToLower(strings.TrimSpace(drv))
	local := drvInterp || d == "" || d == "local"
	typ := strings.ToLower(strings.TrimSpace(typRaw))
	bind := typ == "none" || typ == "bind" || typ == "rbind"
	remote := slices.Contains(remoteFSTypes, typ)
	if local && typ != "" && !bind && !remote && !strings.Contains(typ, "$") {
		a.flag("volume %s: driver_opts.type %s is not allowed", name, truncate(typRaw, 40))
	}
	if strings.ContainsAny(oRaw, "\r\n") {
		a.flag("volume %s: driver_opts.o must not contain newlines", name)
	}
	for _, tok := range strings.Split(oRaw, ",") {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			continue
		}
		k, _, hasVal := strings.Cut(tok, "=")
		k = strings.ToLower(strings.TrimSpace(k))
		kNoPlus := strings.TrimSuffix(k, "+")
		switch kNoPlus {
		case "bind", "rbind":
			bind = true
		case "lowerdir", "upperdir", "workdir", "datadir", "device", "source":
			a.flag("volume %s: driver_opts.o option %s is not allowed", name, truncate(k, 40))
		case "credentials":
			if hasVal {
				a.flag("volume %s: driver_opts.o option %s is not allowed", name, truncate(k, 40))
			}
		}
	}
	if bind && !hasDev {
		a.flag("volume %s: driver_opts.device: bind mount requires an explicit absolute host path", name)
		return
	}
	if !hasDev {
		return
	}
	a.volumeDevice(name, local, bind, remote, devRaw)
}

// volumeDevice flags driver_opts.device of a top-level volume. With the
// local driver the device is passed to mount(2) unchanged: a relative device
// of a bind mount or block file system resolves against dockerd's working
// directory ("/"), not the project directory.
func (a *analyzer) volumeDevice(name string, local, bind, remote bool, dev string) {
	what := fmt.Sprintf("volume %s: driver_opts.device", name)
	switch {
	case local && (bind || !remote) && !strings.HasPrefix(dev, "/"):
		a.flag("%s: %s is not an absolute host path", what, truncate(dev, 80))
	case local && remote && !bind:
		// Remote share or tmpfs: the device is no host path.
	default:
		a.hostPath(what, dev)
	}
}

// isPathSource reports whether a volume source is a host path (not a named
// volume).
func isPathSource(s string) bool {
	return strings.HasPrefix(s, ".") || strings.HasPrefix(s, "~") || strings.Contains(s, "$") || strings.Contains(s, "/")
}

// hostPath flags bind mount sources that are sensitive.
func (a *analyzer) hostPath(what, src string) {
	switch {
	case src == "":
		a.flag("%s: empty bind mount source", what)
	case strings.Contains(src, "$"):
		a.flag("%s: bind mount source %s uses variables", what, truncate(src, 80))
	case strings.HasPrefix(src, "~"):
		a.flag("%s: bind mount of a home directory (%s)", what, truncate(src, 80))
	case !strings.HasPrefix(src, "/"):
		// Relative to the project directory chosen by the agent.
		if c := path.Clean(src); c == ".." || strings.HasPrefix(c, "../") {
			a.flag("%s: bind mount source %s leaves the project directory", what, truncate(src, 80))
		}
	default:
		c := path.Clean(src)
		nc := normHostPath(c)
		for _, p := range a.cfg.SensitiveHostPaths {
			np := normHostPath(p)
			if c == p || isUnder(c, p) && p != "/" || isUnder(p, c) ||
				nc == np || isUnder(nc, np) && np != "/" || isUnder(np, nc) {
				a.flag("%s: bind mount of sensitive host path %s", what, truncate(c, 80))
				return
			}
		}
	}
}

// normHostPath maps /var/run to /run (the usual symlink) for comparisons.
func normHostPath(p string) string {
	if p == "/var/run" || strings.HasPrefix(p, "/var/run/") {
		return "/run" + strings.TrimPrefix(p, "/var/run")
	}
	return p
}

// isUnder reports whether p is strictly below dir.
func isUnder(p, dir string) bool {
	if dir == "/" {
		return p != "/"
	}
	return strings.HasPrefix(p, dir+"/")
}

func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		if strings.Contains(x, "$") {
			return true
		}
		l := strings.ToLower(strings.TrimSpace(x))
		return l != "" && l != "false" && l != "no" && l != "0"
	case float64:
		return x != 0
	case int:
		return x != 0
	case int64:
		return x != 0
	case uint64:
		return x != 0
	}
	return true
}

func isScalarOrNil(v any) bool {
	switch v.(type) {
	case nil, bool, string, float64, int, int64, uint64:
		return true
	}
	return false
}

func scalarString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case bool:
		if x {
			return "true"
		}
		return "false"
	default:
		return fmt.Sprint(x)
	}
}

func hasInterpolation(v any) bool {
	if v == nil {
		return false
	}
	return strings.Contains(scalarString(v), "$")
}

func containsNUL(v any) bool {
	switch x := v.(type) {
	case string:
		return strings.ContainsRune(x, 0)
	case []any:
		for _, e := range x {
			if containsNUL(e) {
				return true
			}
		}
	case map[string]any:
		for k, e := range x {
			if strings.ContainsRune(k, 0) || containsNUL(e) {
				return true
			}
		}
	}
	return false
}

func sortedKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
