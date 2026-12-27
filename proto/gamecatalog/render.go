package gamecatalog

import (
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"
)

// Builtins are the agent-controlled placeholder values.
type Builtins struct {
	InstanceID  string
	InstanceDir string
	InstallDir  string
	DataDir     string
	HomeDir     string
	// Java is the absolute path of the Java runtime (Minecraft); empty when
	// not configured.
	Java string
}

func (b Builtins) vars() (map[string]string, error) {
	m := map[string]string{
		VarInstanceID: b.InstanceID, VarInstanceDir: b.InstanceDir, VarInstallDir: b.InstallDir,
		VarDataDir: b.DataDir, VarHomeDir: b.HomeDir, VarJava: b.Java,
	}
	for k, v := range m {
		if k == VarInstanceID {
			if err := ValidateInstanceID(v); err != nil {
				return nil, err
			}
			continue
		}
		if v == "" && k == VarJava {
			continue
		}
		if !path.IsAbs(v) || path.Clean(v) != v || strings.ContainsAny(v, forbiddenChars+" ") || !printable(v) {
			return nil, fmt.Errorf("builtin %s: %q must be a clean absolute path without special characters", k, v)
		}
	}
	return m, nil
}

// RenderedFile is a config file relative to the install directory.
type RenderedFile struct {
	Path    string
	Content []byte
}

// Rendered is the output of Render.
type Rendered struct {
	// Command is the absolute path of the program.
	Command string
	Args    []string
	// Env sorted by name.
	Env   []EnvVar
	Files []RenderedFile
	Ports []ResolvedPort
}

// EnvVar is one environment variable of the game process.
type EnvVar struct{ Name, Value string }

// Render renders the start command, arguments, environment and config files
// from resolved settings (Resolve). Every setting value is checked again.
func (t *Template) Render(values map[string]string, b Builtins) (*Rendered, error) {
	vars, err := b.vars()
	if err != nil {
		return nil, err
	}
	for i := range t.Settings {
		s := &t.Settings[i]
		v, ok := values[s.Key]
		if !ok {
			return nil, fmt.Errorf("%w: setting %s is not resolved", ErrInvalid, s.Key)
		}
		if v != "" || s.Required {
			if err := s.Check(v); err != nil {
				return nil, err
			}
		}
		vars[s.Key] = v
	}
	ports, err := t.ResolvePorts(values)
	if err != nil {
		return nil, err
	}
	r := &Rendered{Ports: ports}
	cmd, err := t.expand(t.Start.Command, vars, FormatText)
	if err != nil {
		return nil, fmt.Errorf("start.command: %w", err)
	}
	if cmd == "" {
		return nil, errors.New("start.command: empty (is gameservers.java_path configured?)")
	}
	if !path.IsAbs(cmd) || path.Clean(cmd) != cmd || !printable(cmd) || strings.ContainsAny(cmd, forbiddenChars+" \\") {
		return nil, fmt.Errorf("start.command: %q is not a clean absolute path", cmd)
	}
	r.Command = cmd
	for i, a := range t.Start.Args {
		v, err := t.expand(a, vars, FormatText)
		if err != nil {
			return nil, fmt.Errorf("start.args[%d]: %w", i, err)
		}
		if v == "" && isFlagOnly(a) {
			continue
		}
		r.Args = append(r.Args, v)
	}
	names := make([]string, 0, len(t.Start.Env))
	for k := range t.Start.Env {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		v, err := t.expand(t.Start.Env[k], vars, FormatText)
		if err != nil {
			return nil, fmt.Errorf("start.env[%s]: %w", k, err)
		}
		r.Env = append(r.Env, EnvVar{Name: k, Value: v})
	}
	for _, f := range t.ConfigFiles {
		if err := ValidateRelPath(f.Path); err != nil {
			return nil, fmt.Errorf("config file %s: %w", f.Path, err)
		}
		c, err := t.expandFile(f.Content, vars, f.Format)
		if err != nil {
			return nil, fmt.Errorf("config file %s: %w", f.Path, err)
		}
		r.Files = append(r.Files, RenderedFile{Path: f.Path, Content: []byte(c)})
	}
	return r, nil
}

func isFlagOnly(a string) bool {
	m := placeholdRe.FindStringSubmatch(a)
	if m == nil || m[0] != a {
		return false
	}
	_, filter, hasFilter := strings.Cut(m[1], "|")
	return hasFilter && strings.HasPrefix(filter, "flag:")
}

// expandFile renders a multi-line config file: each placeholder value is
// escaped for the format and must stay on its line.
func (t *Template) expandFile(s string, vars map[string]string, format string) (string, error) {
	return t.expand(s, vars, format)
}

func (t *Template) expand(s string, vars map[string]string, format string) (string, error) {
	var firstErr error
	out := placeholdRe.ReplaceAllStringFunc(s, func(m string) string {
		inner := m[2 : len(m)-2]
		name, filter, hasFilter := strings.Cut(inner, "|")
		v, ok := vars[name]
		if !ok {
			if firstErr == nil {
				firstErr = fmt.Errorf("unknown placeholder %q", name)
			}
			return ""
		}
		var err error
		if hasFilter && filter == "" {
			err = errors.New("empty filter")
		} else {
			v, err = applyFilter(filter, v)
		}
		if err == nil {
			v, err = escapeValue(format, v)
		}
		if err != nil && firstErr == nil {
			firstErr = fmt.Errorf("placeholder %q: %w", name, err)
		}
		return v
	})
	if firstErr != nil {
		return "", firstErr
	}
	return out, nil
}

func applyFilter(f, v string) (string, error) {
	switch {
	case f == "":
		return v, nil
	case f == "ue_bool", f == "int01", strings.HasPrefix(f, "flag:"):
		if v != "true" && v != "false" {
			return "", fmt.Errorf("filter %s needs a bool value", f)
		}
		on := v == "true"
		switch f {
		case "ue_bool":
			if on {
				return "True", nil
			}
			return "False", nil
		case "int01":
			if on {
				return "1", nil
			}
			return "0", nil
		default:
			if on {
				return strings.TrimPrefix(f, "flag:"), nil
			}
			return "", nil
		}
	}
	return "", fmt.Errorf("unknown filter %q", f)
}

// escapeValue escapes a value for a config file format. Validation already
// excludes every special character; this is defense in depth: values that
// would still need escaping are rejected rather than rewritten.
func escapeValue(format, v string) (string, error) {
	if strings.ContainsAny(v, "\r\n\x00") || !printable(v) {
		return "", errors.New("value contains a line break or control character")
	}
	switch format {
	case FormatProperties:
		if strings.ContainsRune(v, '\\') {
			return strings.ReplaceAll(v, `\`, `\\`), nil
		}
	case FormatINI:
		if strings.ContainsAny(v, `"\`) {
			return "", errors.New("value contains a quote or backslash")
		}
	}
	return v, nil
}
