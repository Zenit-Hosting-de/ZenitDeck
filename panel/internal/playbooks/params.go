package playbooks

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Values are resolved parameter values: string, int64, bool or []string.
type Values map[string]any

// coerce decodes raw into the Go value of the parameter and validates it.
func (p Parameter) coerce(raw json.RawMessage, lim Limits) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, invalidf("parameter %s: invalid JSON", p.Name)
	}
	return p.check(v, lim)
}

func (p Parameter) check(v any, lim Limits) (any, error) {
	switch p.Type {
	case ParamString, ParamEnum:
		s, ok := v.(string)
		if !ok {
			return nil, invalidf("parameter %s: expected a string", p.Name)
		}
		if p.Type == ParamEnum {
			if !slices.Contains(p.Options, s) {
				return nil, invalidf("parameter %s: %q is not one of %s", p.Name, truncate(s, 40), strings.Join(p.Options, ", "))
			}
			return s, nil
		}
		if err := p.checkString(s, lim); err != nil {
			return nil, err
		}
		return s, nil
	case ParamInt:
		var n int64
		switch x := v.(type) {
		case json.Number:
			i, err := strconv.ParseInt(x.String(), 10, 64)
			if err != nil {
				return nil, invalidf("parameter %s: expected an integer", p.Name)
			}
			n = i
		case int64:
			n = x
		case int:
			n = int64(x)
		case float64:
			if x != float64(int64(x)) {
				return nil, invalidf("parameter %s: expected an integer", p.Name)
			}
			n = int64(x)
		default:
			return nil, invalidf("parameter %s: expected an integer", p.Name)
		}
		if p.Min != nil && n < *p.Min {
			return nil, invalidf("parameter %s: must be >= %d", p.Name, *p.Min)
		}
		if p.Max != nil && n > *p.Max {
			return nil, invalidf("parameter %s: must be <= %d", p.Name, *p.Max)
		}
		return n, nil
	case ParamBool:
		b, ok := v.(bool)
		if !ok {
			return nil, invalidf("parameter %s: expected true or false", p.Name)
		}
		return b, nil
	case ParamList:
		var items []any
		switch x := v.(type) {
		case []any:
			items = x
		case []string:
			for _, s := range x {
				items = append(items, s)
			}
		default:
			return nil, invalidf("parameter %s: expected a list of strings", p.Name)
		}
		limit := lim.MaxListItems
		if p.MaxItems > 0 {
			limit = p.MaxItems
		}
		if len(items) < p.MinItems || len(items) > limit {
			return nil, invalidf("parameter %s: needs %d to %d items", p.Name, p.MinItems, limit)
		}
		out := make([]string, 0, len(items))
		seen := map[string]bool{}
		for _, it := range items {
			s, ok := it.(string)
			if !ok {
				return nil, invalidf("parameter %s: list items must be strings", p.Name)
			}
			if err := p.checkString(s, lim); err != nil {
				return nil, err
			}
			if seen[s] {
				return nil, invalidf("parameter %s: duplicate item %q", p.Name, truncate(s, 40))
			}
			seen[s] = true
			out = append(out, s)
		}
		return out, nil
	}
	return nil, invalidf("parameter %s: unknown type", p.Name)
}

func (p Parameter) checkString(s string, lim Limits) error {
	if !utf8.ValidString(s) {
		return invalidf("parameter %s: not valid UTF-8", p.Name)
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return invalidf("parameter %s: control characters are not allowed", p.Name)
		}
	}
	n := utf8.RuneCountInString(s)
	limit := lim.MaxStringLength
	if p.MaxLength > 0 {
		limit = p.MaxLength
	}
	if n < p.MinLength || n > limit {
		return invalidf("parameter %s: length must be between %d and %d", p.Name, p.MinLength, limit)
	}
	if p.Pattern != "" {
		re, err := regexp.Compile(`^(?:` + p.Pattern + `)$`)
		if err != nil || !re.MatchString(s) {
			return invalidf("parameter %s: %q does not match the pattern", p.Name, truncate(s, 40))
		}
	}
	return nil
}

// ResolveParams validates the given values (JSON object, may be empty) against
// the parameters of d and applies defaults. Unknown names are rejected;
// required parameters without value and default are an error.
func ResolveParams(d Definition, raw []byte, lim Limits) (Values, error) {
	given := map[string]json.RawMessage{}
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &given); err != nil {
			return nil, invalidf("params must be a JSON object")
		}
	}
	known := map[string]bool{}
	out := Values{}
	var errs []error
	for _, p := range d.Parameters {
		known[p.Name] = true
		v, ok := given[p.Name]
		if !ok || string(bytes.TrimSpace(v)) == "null" {
			v = p.Default
		}
		if len(v) == 0 {
			if p.Required {
				errs = append(errs, invalidf("parameter %s is required", p.Name))
				continue
			}
			out[p.Name] = zeroValue(p.Type)
			continue
		}
		val, err := p.coerce(v, lim)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if p.Required && isEmpty(val) {
			errs = append(errs, invalidf("parameter %s is required", p.Name))
			continue
		}
		out[p.Name] = val
	}
	for name := range given {
		if !known[name] {
			errs = append(errs, invalidf("unknown parameter %q", truncate(name, 40)))
		}
	}
	if len(errs) > 0 {
		slices.SortFunc(errs, func(a, b error) int { return strings.Compare(a.Error(), b.Error()) })
		return nil, errors.Join(errs...)
	}
	return out, nil
}

func zeroValue(t ParamType) any {
	switch t {
	case ParamInt:
		return int64(0)
	case ParamBool:
		return false
	case ParamList:
		return []string{}
	}
	return ""
}

func isEmpty(v any) bool {
	switch x := v.(type) {
	case string:
		return x == ""
	case []string:
		return len(x) == 0
	}
	return false
}

// formatValue renders a scalar parameter for string interpolation.
func formatValue(v any) (string, error) {
	switch x := v.(type) {
	case string:
		return x, nil
	case int64:
		return strconv.FormatInt(x, 10), nil
	case bool:
		return strconv.FormatBool(x), nil
	}
	return "", fmt.Errorf("a list cannot be embedded in a string")
}
