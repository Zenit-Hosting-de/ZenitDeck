package playbooks

import (
	"bytes"
	"encoding/json"
	"regexp"
	"sort"
	"strings"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
)

// Parameter references in action fields:
//
//   - a string that is exactly "${name}" is replaced by the typed value of the
//     parameter (string, number, bool or list), so "${ssh_port}" can fill an
//     integer field and "${packages}" a list field;
//   - "${name}" inside a longer string is replaced by the scalar value as
//     text (lists are not allowed there);
//   - "$${" is a literal "${".
//
// Only values are templated, never object keys of the typed action (map keys,
// e.g. sysctl names, are templated like values). After substitution the action
// is decoded strictly into the typed spec of its kind and validated, so a
// parameter can never introduce fields or commands.
var refRe = regexp.MustCompile(`\$\$\{|\$\{([^}]*)\}`)

func decodeTree(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, invalidf("action is not valid JSON")
	}
	return v, nil
}

// references returns the parameter names referenced by an action (sorted,
// unique).
func references(raw []byte) ([]string, error) {
	tree, err := decodeTree(raw)
	if err != nil {
		return nil, err
	}
	set := map[string]bool{}
	var walk func(v any) error
	walk = func(v any) error {
		switch x := v.(type) {
		case string:
			if !textutil.IsClean(x) {
				return invalidf("action must be valid UTF-8 without NUL characters")
			}
			for _, m := range refRe.FindAllStringSubmatch(x, -1) {
				if m[0] == "$${" {
					continue
				}
				if !identRe.MatchString(m[1]) {
					return invalidf("invalid parameter reference %q", truncate(m[0], 40))
				}
				set[m[1]] = true
			}
		case []any:
			for _, e := range x {
				if err := walk(e); err != nil {
					return err
				}
			}
		case map[string]any:
			for k, e := range x {
				if err := walk(k); err != nil {
					return err
				}
				if err := walk(e); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk(tree); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out, nil
}

// substitute replaces the parameter references of an action and returns the
// resulting JSON.
func substitute(raw []byte, vals Values) ([]byte, error) {
	tree, err := decodeTree(raw)
	if err != nil {
		return nil, err
	}
	var walk func(v any) (any, error)
	interp := func(s string) (string, error) {
		var ferr error
		out := refRe.ReplaceAllStringFunc(s, func(m string) string {
			if m == "$${" {
				return "${"
			}
			name := m[2 : len(m)-1]
			v, ok := vals[name]
			if !ok {
				ferr = invalidf("unknown parameter ${%s}", truncate(name, 40))
				return ""
			}
			str, err := formatValue(v)
			if err != nil {
				ferr = invalidf("parameter %s: %v", name, err)
			}
			return str
		})
		return out, ferr
	}
	walk = func(v any) (any, error) {
		switch x := v.(type) {
		case string:
			if m := refRe.FindStringSubmatchIndex(x); m != nil && m[0] == 0 && m[1] == len(x) && x != "$${" {
				name := x[2 : len(x)-1]
				val, ok := vals[name]
				if !ok {
					return nil, invalidf("unknown parameter ${%s}", truncate(name, 40))
				}
				return val, nil
			}
			if !strings.Contains(x, "$") {
				return x, nil
			}
			return interp(x)
		case []any:
			out := make([]any, 0, len(x))
			for _, e := range x {
				r, err := walk(e)
				if err != nil {
					return nil, err
				}
				// A list parameter inside a list is spliced in.
				if l, ok := r.([]string); ok {
					if s, isStr := e.(string); isStr && strings.HasPrefix(s, "${") {
						for _, it := range l {
							out = append(out, it)
						}
						continue
					}
				}
				out = append(out, r)
			}
			return out, nil
		case map[string]any:
			out := make(map[string]any, len(x))
			for k, e := range x {
				nk := k
				if strings.Contains(k, "$") {
					var err error
					if nk, err = interp(k); err != nil {
						return nil, err
					}
				}
				r, err := walk(e)
				if err != nil {
					return nil, err
				}
				if _, dup := out[nk]; dup {
					return nil, invalidf("duplicate key %q after substitution", truncate(nk, 40))
				}
				out[nk] = r
			}
			return out, nil
		}
		return v, nil
	}
	res, err := walk(tree)
	if err != nil {
		return nil, err
	}
	return json.Marshal(res)
}
