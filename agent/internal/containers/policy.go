package containers

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"
)

// The compose policy is enforced on the compose document exactly as the
// agent writes it to disk. The document must be JSON (which compose reads as
// YAML unchanged), so no YAML parser differential can hide a field from the
// check; duplicate keys are rejected. Values that the policy inspects must
// not use compose interpolation ("$VAR"), since the effective value would
// only be known to compose.

// PolicyError is a compose policy violation.
type PolicyError struct {
	Violations []string
}

func (e *PolicyError) Error() string {
	return "compose policy: " + strings.Join(e.Violations, "; ")
}

var allowedTopLevel = map[string]bool{
	"name": true, "version": true, "services": true, "networks": true,
	"volumes": true, "secrets": true, "configs": true,
}

// allowedServiceKeys is an allowlist: unknown (e.g. future) keys are
// rejected so a new compose feature cannot bypass the policy. Notably absent:
// provider (runs a host plugin), use_api_socket (exposes the engine socket),
// models, credential_spec.
var allowedServiceKeys = map[string]bool{
	"annotations": true, "attach": true, "blkio_config": true, "build": true,
	"cap_add": true, "cap_drop": true, "cgroup": true, "cgroup_parent": true,
	"command": true, "configs": true, "container_name": true, "cpu_count": true,
	"cpu_percent": true, "cpu_period": true, "cpu_quota": true, "cpu_rt_period": true,
	"cpu_rt_runtime": true, "cpu_shares": true, "cpus": true, "cpuset": true,
	"depends_on": true, "deploy": true, "develop": true, "device_cgroup_rules": true,
	"devices": true, "dns": true, "dns_opt": true, "dns_search": true,
	"domainname": true, "entrypoint": true, "env_file": true, "environment": true,
	"expose": true, "extends": true, "external_links": true, "extra_hosts": true,
	"gpus": true, "group_add": true, "healthcheck": true, "hostname": true,
	"image": true, "init": true, "ipc": true, "isolation": true, "label_file": true,
	"labels": true, "links": true, "logging": true, "mac_address": true,
	"mem_limit": true, "mem_reservation": true, "mem_swappiness": true,
	"memswap_limit": true, "network_mode": true, "networks": true,
	"oom_kill_disable": true, "oom_score_adj": true, "pid": true, "pids_limit": true,
	"platform": true, "ports": true, "post_start": true, "pre_stop": true,
	"privileged": true, "profiles": true, "pull_policy": true, "read_only": true,
	"restart": true, "runtime": true, "scale": true, "secrets": true,
	"security_opt": true, "shm_size": true, "stdin_open": true,
	"stop_grace_period": true, "stop_signal": true, "storage_opt": true,
	"sysctls": true, "tmpfs": true, "tty": true, "ulimits": true, "user": true,
	"userns_mode": true, "uts": true, "volumes": true, "volumes_from": true,
	"working_dir": true,
}

var alwaysAllowedSecurityOpts = []string{"no-new-privileges", "no-new-privileges:true", "no-new-privileges=true"}

// CheckComposePolicy parses doc (JSON) and returns a *PolicyError listing
// all violations, or a parse error. projectDir is the managed directory the
// document will live in (relative paths resolve against it); socketPath is
// the engine socket, which is always denied.
func CheckComposePolicy(doc []byte, pol ComposePolicy, projectDir, socketPath string) error {
	_, err := checkCompose(doc, pol, projectDir, socketPath)
	return err
}

// checkCompose runs the lexical policy check and returns the checker with
// the accepted host paths.
func checkCompose(doc []byte, pol ComposePolicy, projectDir, socketPath string) (*checker, error) {
	if len(bytes.TrimSpace(doc)) == 0 {
		return nil, errors.New("compose document is empty")
	}
	if !utf8.Valid(doc) || bytes.IndexByte(doc, 0) >= 0 {
		return nil, errors.New("compose document must be valid UTF-8 without NUL")
	}
	if bytes.ContainsRune(doc, '\t') {
		// Tabs are valid JSON whitespace but not YAML indentation; reject
		// to keep JSON and YAML readings identical.
		return nil, errors.New("compose document must not contain tab characters")
	}
	v, err := decodeStrictJSON(doc)
	if err != nil {
		return nil, fmt.Errorf("compose document must be JSON: %w", err)
	}
	root, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("compose document must be an object")
	}
	c := &checker{pol: pol, projectDir: filepath.Clean(projectDir)}
	c.denied = append(c.denied, pol.DeniedHostPaths...)
	c.denied = append(c.denied, socketPath, filepath.Dir(c.projectDir))
	c.check(root)
	if len(c.violations) > 0 {
		return nil, &PolicyError{Violations: c.violations}
	}
	return c, nil
}

type checker struct {
	pol        ComposePolicy
	services   map[string]bool // service names of the project
	projectDir string
	denied     []string
	violations []string
	// paths are the host paths that passed the lexical check; ResolveComposeHostPaths
	// checks them again after resolving symlinks.
	paths []hostPathRef
}

// hostPathKind tells how a host path of the compose document is used.
type hostPathKind int

const (
	// pathBind is a bind mount source (relative to the project directory
	// or absolute below an allowed bind root).
	pathBind hostPathKind = iota
	// pathProjectFile is a file compose reads itself (env_file, label_file,
	// secrets/configs file, build context): it must stay in the project.
	pathProjectFile
)

type hostPathRef struct {
	where string
	src   string
	kind  hostPathKind
}

func (c *checker) fail(format string, a ...any) {
	c.violations = append(c.violations, fmt.Sprintf(format, a...))
}

func (c *checker) check(root map[string]any) {
	for _, k := range sortedKeys(root) {
		if !allowedTopLevel[k] && !strings.HasPrefix(k, "x-") {
			c.fail("top-level key %q is not allowed", k)
		}
	}
	services, ok := root["services"].(map[string]any)
	if !ok {
		c.fail("services must be an object")
	}
	c.services = make(map[string]bool, len(services))
	for name := range services {
		c.services[name] = true
	}
	for _, name := range sortedKeys(services) {
		svc, ok := services[name].(map[string]any)
		if !ok {
			c.fail("service %q must be an object", name)
			continue
		}
		c.service(name, svc)
	}
	if nets, ok := root["networks"].(map[string]any); ok {
		for _, n := range sortedKeys(nets) {
			net, _ := nets[n].(map[string]any)
			if net == nil {
				continue
			}
			extName := ""
			extTrue := false
			switch ext := net["external"].(type) {
			case bool:
				extTrue = ext
			case string:
				extTrue = strings.EqualFold(strings.TrimSpace(ext), "true") || strings.EqualFold(strings.TrimSpace(ext), "yes") || strings.TrimSpace(ext) == "1"
			case map[string]any:
				extTrue = true
				extName = str(ext["name"])
				c.noInterpolation("network "+n+" external.name", ext["name"])
			}
			c.noInterpolation("network "+n, net["driver"], net["name"], net["external"])
			drv := strings.ToLower(strings.TrimSpace(str(net["driver"])))
			netName := strings.ToLower(strings.TrimSpace(str(net["name"])))
			if !c.pol.AllowHostNetwork && (drv == "host" || netName == "host" || strings.ToLower(strings.TrimSpace(extName)) == "host" || (extTrue && netName == "" && extName == "" && strings.ToLower(strings.TrimSpace(n)) == "host")) {
				c.fail("network %q: host network is not allowed", n)
			}
		}
	}
	if vols, ok := root["volumes"].(map[string]any); ok {
		for _, n := range sortedKeys(vols) {
			vol, _ := vols[n].(map[string]any)
			if vol == nil {
				continue
			}
			if drv, exists := vol["driver"]; exists && drv != nil {
				c.noInterpolation("volume "+n+" driver", drv)
				if _, ok := drv.(string); !ok {
					c.fail("volume %q: driver must be a string", n)
					continue
				}
			}
			if rawOpts, exists := vol["driver_opts"]; exists && rawOpts != nil {
				opts, ok := rawOpts.(map[string]any)
				if !ok {
					c.fail("volume %q: driver_opts must be an object", n)
					continue
				}
				bad := false
				for _, k := range sortedKeys(opts) {
					switch opts[k].(type) {
					case string, bool, json.Number, nil:
					default:
						c.fail("volume %q: driver_opts.%s must be a scalar value", n, k)
						bad = true
						continue
					}
					if strings.Contains(str(opts[k]), "$") {
						c.fail("volume %q: driver_opts.%s must not use interpolation", n, k)
					}
				}
				if bad {
					continue
				}
				c.volumeDevice(n, str(vol["driver"]), opts)
			}
		}
	}
	for _, sect := range []string{"secrets", "configs"} {
		m, _ := root[sect].(map[string]any)
		for _, n := range sortedKeys(m) {
			e, _ := m[n].(map[string]any)
			if f, ok := e["file"]; ok {
				c.projectFile(fmt.Sprintf("%s %q file", sect, n), f)
			}
		}
	}
}

func (c *checker) service(name string, svc map[string]any) {
	where := "service " + name
	for _, k := range sortedKeys(svc) {
		if !allowedServiceKeys[k] && !strings.HasPrefix(k, "x-") {
			c.fail("%s: key %q is not allowed", where, k)
		}
	}
	c.privileged(where, svc["privileged"])
	if nm, ok := svc["network_mode"]; ok && nm != nil {
		c.noInterpolation(where+" network_mode", nm)
		if s, ok := nm.(string); !ok {
			c.fail("%s: network_mode must be a string", where)
		} else {
			if !c.pol.AllowHostNetwork && strings.ToLower(strings.TrimSpace(s)) == "host" {
				c.fail("%s: network_mode host is not allowed", where)
			}
			c.namespaceRef(where, "network_mode", s, c.pol.AllowHostNetwork)
		}
	}
	for _, k := range []string{"pid", "ipc", "uts", "userns_mode", "cgroup"} {
		v, ok := svc[k]
		if !ok || v == nil {
			continue
		}
		c.noInterpolation(where+" "+k, v)
		s, ok := v.(string)
		if !ok {
			c.fail("%s: %s must be a string", where, k)
			continue
		}
		if !c.pol.AllowHostNamespaces && strings.ToLower(strings.TrimSpace(s)) == "host" {
			c.fail("%s: %s host is not allowed", where, k)
		}
		c.namespaceRef(where, k, s, c.pol.AllowHostNamespaces)
	}
	if vf, ok := svc["volumes_from"]; ok {
		c.volumesFrom(where, vf)
	}
	if !c.pol.AllowDevices {
		for _, k := range []string{"devices", "device_cgroup_rules", "gpus"} {
			if _, ok := svc[k]; ok {
				c.fail("%s: %s is not allowed", where, k)
			}
		}
		if dep, ok := svc["deploy"].(map[string]any); ok {
			if res, ok := dep["resources"].(map[string]any); ok {
				if rsv, ok := res["reservations"].(map[string]any); ok {
					if _, ok := rsv["devices"]; ok {
						c.fail("%s: deploy.resources.reservations.devices is not allowed", where)
					}
				}
			}
		}
	}
	if caps, ok := svc["cap_add"]; ok {
		list, ok := caps.([]any)
		if !ok {
			c.fail("%s: cap_add must be a list", where)
		}
		for _, cp := range list {
			c.noInterpolation(where+" cap_add", cp)
			s, ok := cp.(string)
			if !ok {
				c.fail("%s: cap_add entries must be strings", where)
				continue
			}
			if strings.Contains(s, "$") {
				continue
			}
			norm := strings.TrimPrefix(strings.ToUpper(s), "CAP_")
			if !slices.ContainsFunc(c.pol.AllowedCapabilities, func(a string) bool {
				return strings.TrimPrefix(strings.ToUpper(a), "CAP_") == norm
			}) {
				c.fail("%s: cap_add %q is not allowed", where, s)
			}
		}
	}
	if so, ok := svc["security_opt"]; ok {
		list, ok := so.([]any)
		if !ok {
			c.fail("%s: security_opt must be a list", where)
		}
		for _, o := range list {
			c.noInterpolation(where+" security_opt", o)
			s, ok := o.(string)
			if !ok {
				c.fail("%s: security_opt entries must be strings", where)
				continue
			}
			if strings.Contains(s, "$") {
				continue
			}
			if !slices.Contains(alwaysAllowedSecurityOpts, s) && !slices.Contains(c.pol.AllowedSecurityOpts, s) {
				c.fail("%s: security_opt %q is not allowed", where, s)
			}
		}
	}
	if b, ok := svc["build"]; ok {
		if !c.pol.AllowBuild {
			c.fail("%s: build is not allowed", where)
		} else if m, ok := b.(map[string]any); ok {
			if _, ok := m["additional_contexts"]; ok {
				c.fail("%s: build.additional_contexts is not allowed", where)
			}
			c.privileged(where+" build", m["privileged"])
			if _, ok := m["secrets"]; ok {
				c.fail("%s: build.secrets is not allowed", where)
			}
			if _, ok := m["ssh"]; ok {
				c.fail("%s: build.ssh is not allowed", where)
			}
			if _, ok := m["entitlements"]; ok {
				c.fail("%s: build.entitlements is not allowed", where)
			}
			if net, ok := m["network"]; ok && net != nil {
				c.noInterpolation(where+" build.network", net)
				if ns, ok := net.(string); !ok {
					c.fail("%s: build.network must be a string", where)
				} else {
					if !c.pol.AllowHostNetwork && strings.ToLower(strings.TrimSpace(ns)) == "host" {
						c.fail("%s: build.network host is not allowed", where)
					}
					c.namespaceRef(where, "build.network", ns, c.pol.AllowHostNetwork)
				}
			}
			ctxDir := ""
			if ctx, exists := m["context"]; exists && ctx != nil {
				if s, ok := c.checkProjectFile(where+" build context", ctx); ok {
					ctxDir = s
					c.paths = append(c.paths, hostPathRef{where: where + " build context", src: s, kind: pathProjectFile})
				}
			}
			if df, exists := m["dockerfile"]; exists && df != nil {
				if s, ok := c.checkProjectFile(where+" build dockerfile", df); ok {
					target := s
					if ctxDir != "" {
						target = filepath.Join(ctxDir, s)
						if !c.inProject(target) {
							c.fail("%s: build.dockerfile %q leaves the project directory", where, s)
						}
					}
					c.paths = append(c.paths, hostPathRef{where: where + " build dockerfile", src: target, kind: pathProjectFile})
				}
			}
		} else if b != nil {
			c.projectFile(where+" build context", b)
		}
	}
	if ext, ok := svc["extends"]; ok {
		if m, ok := ext.(map[string]any); ok {
			if _, ok := m["file"]; ok {
				c.fail("%s: extends.file is not allowed", where)
			}
			c.noInterpolation(where+" extends", m["service"])
		} else {
			c.noInterpolation(where+" extends", ext)
		}
	}
	for _, k := range []string{"env_file", "label_file"} {
		v, ok := svc[k]
		if !ok {
			continue
		}
		switch t := v.(type) {
		case []any:
			for _, e := range t {
				if m, ok := e.(map[string]any); ok {
					c.projectFile(where+" "+k, m["path"])
				} else {
					c.projectFile(where+" "+k, e)
				}
			}
		default:
			c.projectFile(where+" "+k, v)
		}
	}
	if vols, ok := svc["volumes"]; ok {
		list, ok := vols.([]any)
		if !ok {
			c.fail("%s: volumes must be a list", where)
		}
		for _, v := range list {
			c.volume(where, v)
		}
	}
	for _, hk := range []string{"post_start", "pre_stop"} {
		hooks, _ := svc[hk].([]any)
		for _, h := range hooks {
			if m, ok := h.(map[string]any); ok {
				c.privileged(where+" "+hk, m["privileged"])
			}
		}
	}
}

// namespaceRef checks a namespace reference. Joining the namespace of a
// container outside the project ("container:<name>") or a host namespace path
// ("ns:<path>", supported by Podman) is treated like "host" (allowed only
// with the matching policy switch): the other container or namespace may hold
// host binds or the engine socket, reachable for example through
// /proc/<pid>/root of a shared PID namespace. A "service:<name>" reference
// must name a service of the same project (checked by this policy itself).
// Any other scheme containing ":" is rejected.
func (c *checker) namespaceRef(where, key, v string, allowed bool) {
	scheme, rest, hasColon := strings.Cut(v, ":")
	if !hasColon {
		return
	}
	switch strings.ToLower(strings.TrimSpace(scheme)) {
	case "container":
		if !allowed {
			c.fail("%s: %s %q joins a container outside the project, which is not allowed", where, key, v)
		}
	case "ns":
		if !allowed {
			c.fail("%s: %s %q joins a host namespace path, which is not allowed", where, key, v)
		}
	case "service":
		if !c.services[rest] {
			c.fail("%s: %s %q does not name a service of this project", where, key, v)
		}
	default:
		c.fail("%s: %s %q uses an unsupported namespace scheme", where, key, v)
	}
}

// volumesFrom allows only services of the same project: "container:<name>"
// would mount every volume and bind mount of an arbitrary container (for
// example one holding the engine socket), bypassing the bind policy. It is
// only allowed with allow_privileged.
func (c *checker) volumesFrom(where string, v any) {
	list, ok := v.([]any)
	if !ok {
		c.fail("%s: volumes_from must be a list", where)
		return
	}
	for _, e := range list {
		s, ok := e.(string)
		if !ok {
			c.fail("%s: volumes_from entries must be strings", where)
			continue
		}
		c.noInterpolation(where+" volumes_from", s)
		if strings.HasPrefix(s, "container:") {
			if !c.pol.AllowPrivileged {
				c.fail("%s: volumes_from %q mounts the volumes of a container outside the project, which is not allowed", where, s)
			}
			continue
		}
		name, _, _ := strings.Cut(strings.TrimPrefix(s, "service:"), ":")
		if !c.services[name] {
			c.fail("%s: volumes_from %q does not name a service of this project", where, s)
		}
	}
}

// networkFSTypes are local-driver mount types whose device is not a host
// path (remote shares, tmpfs).
var networkFSTypes = []string{"nfs", "nfs4", "cifs", "smb3", "tmpfs"}

// volumeDevice checks driver, driver_opts.type, driver_opts.o and
// driver_opts.device of a top-level volume even when device is absent. With
// the local driver, type is restricted to an explicit allowlist (overlay and
// kernel pseudo/block filesystems are rejected), mount options in o cannot
// carry path-bearing keys, and bind/rbind requires an absolute device path
// that passes the bind policy.
func (c *checker) volumeDevice(name, driver string, opts map[string]any) {
	where := "volume " + name + " driver_opts"
	drv := strings.ToLower(strings.TrimSpace(driver))
	isLocal := drv == "" || drv == "local"

	var typRaw, oRaw, devRaw string
	var hasDev bool
	seenKeys := map[string]string{}
	for _, k := range sortedKeys(opts) {
		lk := strings.ToLower(strings.TrimSpace(k))
		if prev, dup := seenKeys[lk]; dup {
			c.fail("%s: duplicate option %q (conflicts with %q)", where, k, prev)
			return
		}
		seenKeys[lk] = k
		switch lk {
		case "type":
			typRaw = str(opts[k])
		case "o":
			oRaw = str(opts[k])
		case "device":
			devRaw = str(opts[k])
			hasDev = true
		}
	}

	typ := strings.ToLower(strings.TrimSpace(typRaw))
	if isLocal {
		safeType := typ == "" || typ == "none" || typ == "bind" || typ == "rbind" || slices.Contains(networkFSTypes, typ)
		if !safeType {
			c.fail("%s: filesystem type %q is not allowed", where, typRaw)
			return
		}
	}

	if strings.ContainsAny(oRaw, "\r\n") {
		c.fail("%s.o: must not contain newlines", where)
		return
	}
	bind := isLocal && (typ == "none" || typ == "bind" || typ == "rbind")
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
			c.fail("%s.o: option %q is not allowed", where, k)
			return
		case "credentials", "cred":
			if hasVal {
				c.fail("%s.o: option %q is not allowed", where, k)
				return
			}
		}
	}

	devWhere := where + ".device"
	if bind {
		if !hasDev {
			c.fail("%s: bind mount requires an explicit absolute host path", devWhere)
			return
		}
		if !strings.HasPrefix(devRaw, "/") {
			c.fail("%s: %q must be an absolute host path", devWhere, devRaw)
			return
		}
		c.hostPath(devWhere, devRaw)
		return
	}
	if !hasDev {
		return
	}
	if !isLocal || slices.Contains(networkFSTypes, typ) {
		if isVolumeHostPath(devRaw, typ, isLocal) {
			if isLocal && !strings.HasPrefix(devRaw, "/") {
				c.fail("%s: %q must be an absolute host path", devWhere, devRaw)
				return
			}
			c.hostPath(devWhere, devRaw)
		}
		return
	}
	if !strings.HasPrefix(devRaw, "/") {
		c.fail("%s: %q must be an absolute host path", devWhere, devRaw)
		return
	}
	c.hostPath(devWhere, devRaw)
}

func isVolumeHostPath(s, typ string, isLocal bool) bool {
	if strings.HasPrefix(s, ".") || strings.HasPrefix(s, "~") || strings.HasPrefix(s, "$") {
		return true
	}
	if !strings.Contains(s, "/") {
		return false
	}
	// Remote share specs (e.g. ":/export/data" or "10.0.0.1:/export/data")
	// and non-local driver URIs place ":" before the first "/".
	if (!isLocal || (typ != "" && typ != "tmpfs")) && !strings.HasPrefix(s, "/") {
		if colon := strings.IndexByte(s, ':'); colon >= 0 && colon < strings.IndexByte(s, '/') {
			return false
		}
	}
	return true
}

func (c *checker) privileged(where string, v any) {
	if v == nil {
		return
	}
	c.noInterpolation(where+" privileged", v)
	if c.pol.AllowPrivileged {
		return
	}
	switch t := v.(type) {
	case bool:
		if !t {
			return
		}
	case string:
		if s := strings.ToLower(t); s == "false" || s == "no" || s == "0" || s == "" {
			return
		}
	}
	c.fail("%s: privileged is not allowed", where)
}

func (c *checker) volume(where string, v any) {
	switch t := v.(type) {
	case string:
		c.noInterpolation(where+" volume", t)
		src, _, hasTarget := strings.Cut(t, ":")
		if !hasTarget {
			return // anonymous volume
		}
		if isPathLike(src) {
			c.hostPath(where+" volume", src)
		}
	case map[string]any:
		c.noInterpolation(where+" volume", t["type"], t["source"])
		typ := str(t["type"])
		switch typ {
		case "bind":
			c.hostPath(where+" volume", str(t["source"]))
		case "volume":
			if s := str(t["source"]); isPathLike(s) {
				c.fail("%s: volume source %q must be a volume name, not a path", where, s)
			}
		case "tmpfs", "image":
		case "":
			if s := str(t["source"]); isPathLike(s) {
				c.hostPath(where+" volume", s)
			}
		default:
			c.fail("%s: volume type %q is not allowed", where, typ)
		}
	default:
		c.fail("%s: invalid volume entry", where)
	}
}

func isPathLike(s string) bool {
	return strings.HasPrefix(s, ".") || strings.HasPrefix(s, "~") || strings.HasPrefix(s, "$") || strings.Contains(s, "/")
}

// noInterpolation rejects interpolated values in policy-relevant fields.
func (c *checker) noInterpolation(where string, vals ...any) {
	for _, v := range vals {
		switch t := v.(type) {
		case nil, bool:
		case string:
			if strings.Contains(t, "$") {
				c.fail("%s: interpolation (\"$\") is not allowed here", where)
				return
			}
		default:
			if strings.Contains(str(t), "$") {
				c.fail("%s: interpolation (\"$\") is not allowed here", where)
				return
			}
		}
	}
}

// checkProjectFile validates that v is a relative path staying inside the
// project directory without interpolation or URL schemes.
func (c *checker) checkProjectFile(where string, v any) (string, bool) {
	s, ok := v.(string)
	if !ok || s == "" {
		c.fail("%s: must be a relative path", where)
		return "", false
	}
	if strings.Contains(s, "$") {
		c.fail("%s: interpolation (\"$\") is not allowed here", where)
		return "", false
	}
	if strings.Contains(s, "://") || strings.HasPrefix(s, "/") || strings.HasPrefix(s, "~") || !c.inProject(s) {
		c.fail("%s: %q must be a relative path inside the project directory", where, s)
		return "", false
	}
	return s, true
}

// projectFile allows only relative paths that stay inside the project
// directory.
func (c *checker) projectFile(where string, v any) {
	if s, ok := c.checkProjectFile(where, v); ok {
		c.paths = append(c.paths, hostPathRef{where: where, src: s, kind: pathProjectFile})
	}
}

func (c *checker) inProject(rel string) bool {
	j := filepath.Clean(filepath.Join(c.projectDir, rel))
	return j == c.projectDir || strings.HasPrefix(j, c.projectDir+"/")
}

// hostPath checks a bind mount source.
func (c *checker) hostPath(where, src string) {
	switch {
	case src == "":
		c.fail("%s: empty bind source", where)
		return
	case strings.Contains(src, "$"):
		c.fail("%s: interpolation (\"$\") is not allowed in bind sources", where)
		return
	case strings.HasPrefix(src, "~"):
		c.fail("%s: home-relative bind %q is not allowed", where, src)
		return
	case !strings.HasPrefix(src, "/"):
		if !c.inProject(src) {
			c.fail("%s: relative bind %q leaves the project directory", where, src)
			return
		}
		c.paths = append(c.paths, hostPathRef{where: where, src: src, kind: pathBind})
		return
	}
	p := normHostPath(filepath.Clean(src))
	for _, d := range c.denied {
		if d == "" {
			continue
		}
		d = normHostPath(filepath.Clean(d))
		if p == d || strings.HasPrefix(p, d+"/") || d == "/" || p == "/" || strings.HasPrefix(d, p+"/") {
			c.fail("%s: bind mount of %q is not allowed (protected host path %s)", where, src, d)
			return
		}
	}
	for _, r := range c.pol.AllowedBindRoots {
		r = normHostPath(r)
		if p == r || strings.HasPrefix(p, r+"/") {
			c.paths = append(c.paths, hostPathRef{where: where, src: src, kind: pathBind})
			return
		}
	}
	c.fail("%s: bind mount of %q is outside the allowed bind roots", where, src)
}

// normHostPath maps /var/run to /run (the usual symlink).
func normHostPath(p string) string {
	if p == "/var/run" || strings.HasPrefix(p, "/var/run/") {
		return "/run" + strings.TrimPrefix(p, "/var/run")
	}
	return p
}

func str(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case bool:
		if t {
			return "true"
		}
		return "false"
	case json.Number:
		return t.String()
	case nil:
		return ""
	}
	return fmt.Sprint(v)
}

func sortedKeys(m map[string]any) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

// maxJSONDepth bounds nesting of the compose document.
const maxJSONDepth = 64

// decodeStrictJSON decodes a single JSON value, rejecting duplicate object
// keys, excessive nesting and trailing data.
func decodeStrictJSON(b []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	v, err := decodeValue(dec, 0)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("trailing data after document")
	}
	return v, nil
}

func decodeValue(dec *json.Decoder, depth int) (any, error) {
	if depth > maxJSONDepth {
		return nil, errors.New("document nested too deeply")
	}
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			m := map[string]any{}
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return nil, err
				}
				k, ok := kt.(string)
				if !ok {
					return nil, errors.New("invalid object key")
				}
				if _, dup := m[k]; dup {
					return nil, fmt.Errorf("duplicate key %q", k)
				}
				v, err := decodeValue(dec, depth+1)
				if err != nil {
					return nil, err
				}
				m[k] = v
			}
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
			return m, nil
		case '[':
			var l []any
			for dec.More() {
				v, err := decodeValue(dec, depth+1)
				if err != nil {
					return nil, err
				}
				l = append(l, v)
			}
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
			if l == nil {
				l = []any{}
			}
			return l, nil
		}
		return nil, fmt.Errorf("unexpected %v", t)
	default:
		return t, nil
	}
}
