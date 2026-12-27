// Package playbooks implements reusable, ordered procedures ("playbooks")
// composed only of the existing typed agent actions (docs/ARCHITECTURE.md
// 2.6, Phase 3 step 2).
//
// A playbook is a JSON definition (schema: schema.json, embedded): typed
// parameters and ordered steps. Every step is exactly one typed action
// (packages, package_upgrade, service, sysctl, time_sync, user, sudo,
// ssh_keys, firewall) whose fields may reference parameters as "${name}".
// There are no free-text shell commands: every rendered action is decoded
// strictly into a typed spec and validated like the dedicated APIs do
// (SECURITY.md 4.3); the agent validates again.
//
// Planning (Planner) resolves parameters and targets and renders the actions
// per server, evaluating "when" conditions on inventory facts (os_family,
// os_id, arch, ...). Execution runs a stored plan as a staged rollout
// (panel/internal/rollout); per server the steps run in order through the job
// kind KindServer (Executor) and their results are stored in
// playbook_run_steps.
package playbooks

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/accounts"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/firewall"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
)

// SchemaJSON is the JSON schema of a playbook definition (for editors; the Go
// validation below is authoritative).
//
//go:embed schema.json
var SchemaJSON []byte

// ParamType is the type of a parameter.
type ParamType string

// Parameter types.
const (
	ParamString ParamType = "string"
	ParamInt    ParamType = "int"
	ParamBool   ParamType = "bool"
	ParamEnum   ParamType = "enum"
	ParamList   ParamType = "list"
)

// Parameter is a typed playbook parameter.
type Parameter struct {
	Name        string          `json:"name"`
	Label       string          `json:"label,omitempty"`
	Description string          `json:"description,omitempty"`
	Type        ParamType       `json:"type"`
	Required    bool            `json:"required,omitempty"`
	Default     json.RawMessage `json:"default,omitempty"`
	// Pattern (string, list items): a regular expression the value must match
	// completely.
	Pattern string `json:"pattern,omitempty"`
	// MinLength/MaxLength (string, list items).
	MinLength int `json:"min_length,omitempty"`
	MaxLength int `json:"max_length,omitempty"`
	// Min/Max (int).
	Min *int64 `json:"min,omitempty"`
	Max *int64 `json:"max,omitempty"`
	// Options (enum).
	Options []string `json:"options,omitempty"`
	// MinItems/MaxItems (list).
	MinItems int `json:"min_items,omitempty"`
	MaxItems int `json:"max_items,omitempty"`
}

// When restricts a step. All conditions must hold.
type When struct {
	// Facts maps a fact name (see Facts) to the accepted values (any of).
	Facts map[string][]string `json:"facts,omitempty"`
	// Param names a bool parameter that must be true.
	Param string `json:"param,omitempty"`
}

// Step is one typed action.
type Step struct {
	ID              string          `json:"id"`
	Name            string          `json:"name"`
	Kind            ActionKind      `json:"kind"`
	Action          json.RawMessage `json:"action"`
	When            *When           `json:"when,omitempty"`
	ContinueOnError bool            `json:"continue_on_error,omitempty"`
}

// Definition is a playbook.
type Definition struct {
	Name        string      `json:"name"`
	Title       string      `json:"title"`
	Description string      `json:"description,omitempty"`
	Destructive bool        `json:"destructive,omitempty"`
	Parameters  []Parameter `json:"parameters,omitempty"`
	Steps       []Step      `json:"steps"`
}

// Limits of a definition.
type Limits struct {
	MaxDefinitionBytes int
	MaxParameters      int
	MaxSteps           int
	MaxListItems       int
	MaxStringLength    int
	// Action validation (defaults from the owning packages).
	MaxPackageNames int
	Firewall        firewall.Limits
	KeyPolicy       accounts.KeyPolicy
	AllowedShells   []string
}

// DefaultLimits returns the default limits.
func DefaultLimits() Limits {
	acc := accounts.DefaultConfig()
	return Limits{MaxDefinitionBytes: 256 << 10, MaxParameters: 32, MaxSteps: 64, MaxListItems: 128, MaxStringLength: 4096,
		MaxPackageNames: 200, Firewall: firewall.DefaultConfig().Limits(), KeyPolicy: acc.KeyPolicy(), AllowedShells: acc.AllowedShells}
}

// ErrInvalid wraps every validation error (mapped to InvalidArgument).
var ErrInvalid = errors.New("invalid playbook")

func invalidf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

var (
	nameRe    = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,62}$`)
	identRe   = regexp.MustCompile(`^[a-z][a-z0-9_]{0,39}$`)
	stepIDRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,39}$`)
	factNames = []string{"os_family", "os_id", "os_version", "arch", "virtualization", "package_manager", "firewall_backend"}
)

// FactNames returns the supported fact names of when conditions.
func FactNames() []string { return slices.Clone(factNames) }

// ValidName reports whether n is a valid playbook name.
func ValidName(n string) bool { return nameRe.MatchString(n) }

func cleanText(field, s string, limit int, multiline bool) error {
	if !utf8.ValidString(s) {
		return invalidf("%s is not valid UTF-8", field)
	}
	if utf8.RuneCountInString(s) > limit {
		return invalidf("%s longer than %d characters", field, limit)
	}
	for _, r := range s {
		if r == '\n' && multiline {
			continue
		}
		if unicode.IsControl(r) {
			return invalidf("%s contains control characters", field)
		}
	}
	return nil
}

// Parse decodes and validates a definition strictly (unknown fields are
// rejected). Step actions are checked for kind, parameter references and,
// when every referenced parameter has a default, fully rendered and
// validated.
func Parse(raw []byte, lim Limits) (Definition, error) {
	if len(raw) > lim.MaxDefinitionBytes {
		return Definition{}, invalidf("definition larger than %d bytes", lim.MaxDefinitionBytes)
	}
	var d Definition
	if err := decodeStrict(raw, &d); err != nil {
		return Definition{}, invalidf("%v", err)
	}
	if err := d.Validate(lim); err != nil {
		return Definition{}, err
	}
	return d, nil
}

func decodeStrict(raw []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	dec.UseNumber()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("trailing data after JSON value")
	}
	return nil
}

// Validate checks the definition.
func (d *Definition) Validate(lim Limits) error {
	if !nameRe.MatchString(d.Name) {
		return invalidf("name must match %s", nameRe)
	}
	d.Title = strings.TrimSpace(d.Title)
	if d.Title == "" {
		return invalidf("title is required")
	}
	if err := cleanText("title", d.Title, 200, false); err != nil {
		return err
	}
	if err := cleanText("description", d.Description, 2000, true); err != nil {
		return err
	}
	if len(d.Parameters) > lim.MaxParameters {
		return invalidf("at most %d parameters", lim.MaxParameters)
	}
	params := map[string]Parameter{}
	for i := range d.Parameters {
		p := &d.Parameters[i]
		if err := p.validate(lim); err != nil {
			return err
		}
		if _, dup := params[p.Name]; dup {
			return invalidf("duplicate parameter %q", p.Name)
		}
		params[p.Name] = *p
	}
	if len(d.Steps) == 0 {
		return invalidf("at least one step is required")
	}
	if len(d.Steps) > lim.MaxSteps {
		return invalidf("at most %d steps", lim.MaxSteps)
	}
	ids := map[string]bool{}
	for i := range d.Steps {
		s := &d.Steps[i]
		if err := s.validate(params, lim); err != nil {
			return fmt.Errorf("step %d (%s): %w", i+1, s.ID, err)
		}
		if ids[s.ID] {
			return invalidf("duplicate step id %q", s.ID)
		}
		ids[s.ID] = true
	}
	return nil
}

func (p *Parameter) validate(lim Limits) error {
	if !identRe.MatchString(p.Name) {
		return invalidf("parameter name %q must match %s", truncate(p.Name, 40), identRe)
	}
	if err := cleanText("parameter label", p.Label, 100, false); err != nil {
		return err
	}
	if err := cleanText("parameter description", p.Description, 500, true); err != nil {
		return err
	}
	if p.MinLength < 0 || p.MaxLength < 0 || p.MinItems < 0 || p.MaxItems < 0 {
		return invalidf("parameter %s: negative limit", p.Name)
	}
	if p.MaxLength > lim.MaxStringLength {
		return invalidf("parameter %s: max_length above %d", p.Name, lim.MaxStringLength)
	}
	if p.MaxLength > 0 && p.MinLength > p.MaxLength {
		return invalidf("parameter %s: min_length > max_length", p.Name)
	}
	if p.Pattern != "" {
		if len(p.Pattern) > 256 {
			return invalidf("parameter %s: pattern too long", p.Name)
		}
		if !textutil.IsClean(p.Pattern) {
			return invalidf("parameter %s: pattern must be valid UTF-8 without NUL characters", p.Name)
		}
		if _, err := regexp.Compile(p.Pattern); err != nil {
			return invalidf("parameter %s: invalid pattern", p.Name)
		}
	}
	strOnly := p.Type == ParamString || p.Type == ParamList
	if !strOnly && (p.Pattern != "" || p.MinLength > 0 || p.MaxLength > 0) {
		return invalidf("parameter %s: pattern/min_length/max_length only for string and list", p.Name)
	}
	if p.Type != ParamInt && (p.Min != nil || p.Max != nil) {
		return invalidf("parameter %s: min/max only for int", p.Name)
	}
	if p.Type != ParamEnum && len(p.Options) > 0 {
		return invalidf("parameter %s: options only for enum", p.Name)
	}
	if p.Type != ParamList && (p.MinItems > 0 || p.MaxItems > 0) {
		return invalidf("parameter %s: min_items/max_items only for list", p.Name)
	}
	switch p.Type {
	case ParamString, ParamBool:
	case ParamInt:
		if p.Min != nil && p.Max != nil && *p.Min > *p.Max {
			return invalidf("parameter %s: min > max", p.Name)
		}
	case ParamEnum:
		if len(p.Options) == 0 || len(p.Options) > 64 {
			return invalidf("parameter %s: enum needs 1 to 64 options", p.Name)
		}
		seen := map[string]bool{}
		for _, o := range p.Options {
			if o == "" || seen[o] {
				return invalidf("parameter %s: empty or duplicate option", p.Name)
			}
			if err := cleanText("option", o, 200, false); err != nil {
				return err
			}
			seen[o] = true
		}
	case ParamList:
		if p.MaxItems > lim.MaxListItems {
			return invalidf("parameter %s: max_items above %d", p.Name, lim.MaxListItems)
		}
		if p.MaxItems > 0 && p.MinItems > p.MaxItems {
			return invalidf("parameter %s: min_items > max_items", p.Name)
		}
	default:
		return invalidf("parameter %s: unknown type %q", p.Name, truncate(string(p.Type), 20))
	}
	if len(p.Default) > 0 {
		if _, err := p.coerce(p.Default, lim); err != nil {
			return invalidf("parameter %s: invalid default: %v", p.Name, errors.Unwrap(err))
		}
	}
	return nil
}

func (s *Step) validate(params map[string]Parameter, lim Limits) error {
	if !stepIDRe.MatchString(s.ID) {
		return invalidf("id must match %s", stepIDRe)
	}
	s.Name = strings.TrimSpace(s.Name)
	if s.Name == "" {
		return invalidf("name is required")
	}
	if err := cleanText("step name", s.Name, 200, false); err != nil {
		return err
	}
	if _, ok := kinds[s.Kind]; !ok {
		return invalidf("unknown action kind %q", truncate(string(s.Kind), 30))
	}
	if len(s.Action) == 0 || s.Action[0] != '{' {
		return invalidf("action must be a JSON object")
	}
	if w := s.When; w != nil {
		if len(w.Facts) == 0 && w.Param == "" {
			return invalidf("when must have facts or param")
		}
		for f, vals := range w.Facts {
			if !slices.Contains(factNames, f) {
				return invalidf("unknown fact %q (known: %s)", truncate(f, 30), strings.Join(factNames, ", "))
			}
			if len(vals) == 0 || len(vals) > 32 {
				return invalidf("fact %s needs 1 to 32 values", f)
			}
			for _, v := range vals {
				if v == "" || len(v) > 64 {
					return invalidf("fact %s: empty or too long value", f)
				}
				if !textutil.IsClean(v) {
					return invalidf("fact %s: value must be valid UTF-8 without NUL characters", f)
				}
			}
		}
		if w.Param != "" {
			p, ok := params[w.Param]
			if !ok || p.Type != ParamBool {
				return invalidf("when.param %q must name a bool parameter", truncate(w.Param, 40))
			}
		}
	}
	refs, err := references(s.Action)
	if err != nil {
		return err
	}
	allDefaults := true
	for _, r := range refs {
		p, ok := params[r]
		if !ok {
			return invalidf("unknown parameter ${%s}", r)
		}
		if len(p.Default) == 0 {
			allDefaults = false
		}
	}
	// Structural check: decode with the defaults (or, if a parameter has no
	// default, only check the kind's field names).
	if allDefaults {
		vals := map[string]any{}
		for _, r := range refs {
			v, _ := params[r].coerce(params[r].Default, lim)
			vals[r] = v
		}
		if _, err := Render(*s, vals, lim); err != nil {
			return err
		}
		return nil
	}
	return checkFields(s.Kind, s.Action)
}

func truncate(s string, n int) string {
	s = textutil.Clean(s, 0)
	if len(s) <= n {
		return s
	}
	return textutil.Truncate(s, n) + "…"
}
