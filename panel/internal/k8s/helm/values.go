package helm

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"helm.sh/helm/v3/pkg/chartutil"
)

// Limits of user supplied values besides the byte size.
const (
	maxValuesDepth = 64
	maxValuesNodes = 100000
	// MaxAuditKeys bounds the key paths recorded in audit entries.
	MaxAuditKeys  = 200
	maxKeyPathLen = 200
)

var yamlLineRe = regexp.MustCompile(`line (\d{1,9})`)

// Values are parsed user supplied values.
type Values struct {
	Map map[string]any
	// Raw is the YAML as given (stored encrypted for the job).
	Raw []byte
	// SHA256 of Raw, hex.
	SHA256 string
	// Keys are the sorted key paths ("a.b", lists as "a[]"), at most
	// MaxAuditKeys (KeysTruncated then).
	Keys          []string
	KeysTruncated bool
}

// AuditDetails returns what may be audited about values: hash, size and key
// paths, never the values themselves.
func (v Values) AuditDetails() map[string]any {
	d := map[string]any{"values_sha256": v.SHA256, "values_bytes": len(v.Raw), "values_keys": strings.Join(v.Keys, ",")}
	if v.KeysTruncated {
		d["values_keys_truncated"] = true
	}
	return d
}

// ParseValues parses user supplied values YAML (a mapping; empty is an empty
// mapping) within maxBytes and structural limits.
func ParseValues(raw string, maxBytes int) (Values, error) {
	if len(raw) > maxBytes {
		return Values{}, fmt.Errorf("%w: values are larger than %d bytes", ErrTooLarge, maxBytes)
	}
	b := []byte(raw)
	sum := sha256.Sum256(b)
	v := Values{Raw: b, SHA256: hex.EncodeToString(sum[:])}
	if strings.TrimSpace(raw) == "" {
		v.Map = map[string]any{}
		return v, nil
	}
	m, err := chartutil.ReadValues(b)
	if err != nil {
		// The parser error may quote the input (secrets): only the line.
		if m := yamlLineRe.FindStringSubmatch(err.Error()); m != nil {
			return Values{}, invalidf("values are not valid YAML (line %s)", m[1])
		}
		return Values{}, invalidf("values are not valid YAML (a mapping is required)")
	}
	if m == nil {
		m = map[string]any{}
	}
	nodes := 0
	if err := checkStructure(map[string]any(m), 0, &nodes); err != nil {
		return Values{}, err
	}
	v.Map = m
	v.Keys, v.KeysTruncated = KeyPaths(m, MaxAuditKeys)
	return v, nil
}

func checkStructure(x any, depth int, nodes *int) error {
	if depth > maxValuesDepth {
		return invalidf("values are nested deeper than %d levels", maxValuesDepth)
	}
	*nodes++
	if *nodes > maxValuesNodes {
		return invalidf("values have more than %d entries", maxValuesNodes)
	}
	switch t := x.(type) {
	case map[string]any:
		for _, c := range t {
			if err := checkStructure(c, depth+1, nodes); err != nil {
				return err
			}
		}
	case []any:
		for _, c := range t {
			if err := checkStructure(c, depth+1, nodes); err != nil {
				return err
			}
		}
	}
	return nil
}

// KeyPaths returns the sorted leaf key paths of values ("a.b.c", list
// elements as "a[]"), at most limit.
func KeyPaths(m map[string]any, limit int) ([]string, bool) {
	set := map[string]struct{}{}
	var walk func(prefix string, x any)
	walk = func(prefix string, x any) {
		if len(set) > limit*4 {
			return
		}
		switch t := x.(type) {
		case map[string]any:
			if len(t) == 0 && prefix != "" {
				set[prefix] = struct{}{}
			}
			for k, c := range t {
				p := k
				if prefix != "" {
					p = prefix + "." + k
				}
				walk(p, c)
			}
		case []any:
			if len(t) == 0 {
				set[prefix+"[]"] = struct{}{}
			}
			for _, c := range t {
				walk(prefix+"[]", c)
			}
		default:
			if prefix != "" {
				set[prefix] = struct{}{}
			}
		}
	}
	walk("", m)
	out := make([]string, 0, len(set))
	for k := range set {
		if len(k) > maxKeyPathLen {
			k = k[:maxKeyPathLen] + "…"
		}
		out = append(out, k)
	}
	sort.Strings(out)
	out = dedupeSorted(out)
	if len(out) > limit {
		return out[:limit], true
	}
	return out, false
}

func dedupeSorted(s []string) []string {
	if len(s) < 2 {
		return s
	}
	j := 1
	for i := 1; i < len(s); i++ {
		if s[i] != s[j-1] {
			s[j] = s[i]
			j++
		}
	}
	return s[:j]
}

// shortErr bounds an error text from a library (it may quote input).
func shortErr(err error) string {
	s := err.Error()
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}
