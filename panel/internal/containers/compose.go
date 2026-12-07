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
// files outside the stack (build contexts, env_file, extends/include with
// files) and detects privileged features:
//
//   - privileged: true, cap_add, devices, device_cgroup_rules
//   - network_mode/pid/ipc/uts/userns_mode: host (or another container's
//     namespace via "container:"), volumes_from "container:" (mounts every
//     volume and bind of another container)
//   - security_opt disabling confinement (apparmor/seccomp unconfined,
//     label disable)
//   - bind mounts (service volumes, local volume driver_opts device, file
//     based secrets/configs) of a sensitive host path, of a path escaping
//     the project directory ("..", "~") or whose source uses variables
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
	if _, ok := doc["include"]; ok {
		return Analysis{}, invalidf("include is not supported (a stack is a single compose file)")
	}
	services, ok := doc["services"].(map[string]any)
	if !ok || len(services) == 0 {
		return Analysis{}, invalidf("compose file must define at least one service")
	}
	a := &analyzer{cfg: cfg}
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
	if vols, ok := doc["volumes"].(map[string]any); ok {
		for _, name := range sortedKeys(vols) {
			v, _ := vols[name].(map[string]any)
			opts, _ := v["driver_opts"].(map[string]any)
			if dev, ok := opts["device"].(string); ok {
				a.volumeDevice(name, v["driver"], opts, dev)
			}
		}
	}
	for _, section := range []string{"secrets", "configs"} {
		m, _ := doc[section].(map[string]any)
		for _, name := range sortedKeys(m) {
			e, _ := m[name].(map[string]any)
			if f, ok := e["file"].(string); ok {
				a.hostPath(fmt.Sprintf("%s %s: file", section, name), f)
			}
		}
	}
	slices.Sort(a.out.Reasons)
	a.out.Reasons = slices.Compact(a.out.Reasons)
	a.out.Privileged = len(a.out.Reasons) > 0
	return a.out, nil
}

type analyzer struct {
	cfg Config
	out Analysis
}

func (a *analyzer) flag(format string, args ...any) {
	a.out.Reasons = append(a.out.Reasons, fmt.Sprintf(format, args...))
}

func (a *analyzer) service(name string, svc map[string]any) error {
	for _, k := range []string{"build", "env_file", "extends"} {
		if _, ok := svc[k]; ok {
			return invalidf("service %s: %s is not supported (stacks consist of the compose file and the stack environment only)", name, k)
		}
	}
	if truthy(svc["privileged"]) {
		a.flag("service %s: privileged", name)
	}
	for _, k := range []string{"network_mode", "pid", "ipc", "uts", "userns_mode", "cgroup"} {
		if v, ok := svc[k].(string); ok && (v == "host" || strings.HasPrefix(v, "container:") || strings.Contains(v, "$")) {
			a.flag("service %s: %s: %s", name, k, truncate(v, 60))
		}
	}
	if l, ok := svc["volumes_from"].([]any); ok {
		for _, e := range l {
			if s, _ := e.(string); strings.HasPrefix(s, "container:") || strings.Contains(s, "$") {
				a.flag("service %s: volumes_from %s", name, truncate(s, 60))
			}
		}
	}
	for _, k := range []string{"cap_add", "devices", "device_cgroup_rules"} {
		if l, ok := svc[k].([]any); ok && len(l) > 0 {
			a.flag("service %s: %s", name, k)
		}
	}
	if l, ok := svc["security_opt"].([]any); ok {
		for _, o := range l {
			s, _ := o.(string)
			ls := strings.ToLower(s)
			if strings.Contains(ls, "unconfined") || strings.Contains(ls, "label:disable") || strings.Contains(ls, "label=disable") ||
				strings.Contains(ls, "no-new-privileges:false") || strings.Contains(ls, "no-new-privileges=false") {
				a.flag("service %s: security_opt %s", name, truncate(s, 60))
			}
		}
	}
	if l, ok := svc["volumes"].([]any); ok {
		for _, v := range l {
			switch x := v.(type) {
			case string:
				src, _, hasTarget := strings.Cut(x, ":")
				if hasTarget && isPathSource(src) {
					a.hostPath(fmt.Sprintf("service %s: volume", name), src)
				}
			case map[string]any:
				t, _ := x["type"].(string)
				src, _ := x["source"].(string)
				if t == "bind" || (t == "" && isPathSource(src)) {
					a.hostPath(fmt.Sprintf("service %s: volume", name), src)
				}
			}
		}
	}
	return nil
}

// volumeDevice flags driver_opts.device of a top-level volume. With the
// local driver the device is passed to mount(2) unchanged: a relative device
// of a bind mount or block file system resolves against dockerd's working
// directory ("/"), not the project directory.
func (a *analyzer) volumeDevice(name string, driver any, opts map[string]any, dev string) {
	what := fmt.Sprintf("volume %s: driver_opts.device", name)
	d, _ := driver.(string)
	typ, _ := opts["type"].(string)
	o, _ := opts["o"].(string)
	typ = strings.ToLower(typ)
	bind := typ == "none" || typ == "bind" || typ == "rbind"
	for _, opt := range strings.Split(strings.ToLower(o), ",") {
		if opt = strings.TrimSpace(opt); opt == "bind" || opt == "rbind" {
			bind = true
		}
	}
	local := d == "" || d == "local"
	remote := slices.Contains([]string{"nfs", "nfs4", "cifs", "smb3", "tmpfs"}, typ)
	switch {
	case local && (bind || !remote) && !strings.HasPrefix(dev, "/"):
		a.flag("%s: %s is not an absolute host path", what, truncate(dev, 80))
	case local && remote && !bind:
		// Remote share or tmpfs: the device is no host path.
	default:
		a.hostPath(what, dev)
	}
}

// isPathSource reports whether a short-syntax volume source is a host path
// (not a named volume).
func isPathSource(s string) bool {
	return strings.HasPrefix(s, "/") || strings.HasPrefix(s, ".") || strings.HasPrefix(s, "~") || strings.Contains(s, "$")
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
		for _, p := range a.cfg.SensitiveHostPaths {
			if c == p || isUnder(c, p) && p != "/" || isUnder(p, c) {
				a.flag("%s: bind mount of sensitive host path %s", what, truncate(c, 80))
				return
			}
		}
	}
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
	case bool:
		return x
	case string:
		l := strings.ToLower(strings.TrimSpace(x))
		return l != "" && l != "false" && l != "no" && l != "0"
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
