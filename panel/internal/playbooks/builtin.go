package playbooks

import (
	"embed"
	"fmt"
	"io/fs"
	"sort"
	"time"

	"github.com/google/uuid"
)

//go:embed builtin/*.json
var builtinFS embed.FS

// builtinNS is the namespace of the deterministic built-in playbook ids.
var builtinNS = uuid.MustParse("6f1d7a52-3c0e-4b9a-9a57-2f4c1f6d0b11")

// BuiltinID returns the id of the built-in playbook name.
func BuiltinID(name string) uuid.UUID { return uuid.NewSHA1(builtinNS, []byte("builtin:"+name)) }

// Playbook is a stored or built-in playbook.
type Playbook struct {
	ID         uuid.UUID
	Builtin    bool
	Definition Definition
	// Raw is the definition JSON as stored.
	Raw       []byte
	CreatedBy string
	UpdatedBy string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// Builtins parses the embedded built-in playbooks (sorted by name).
func Builtins(lim Limits) ([]Playbook, error) {
	files, err := fs.Glob(builtinFS, "builtin/*.json")
	if err != nil {
		return nil, err
	}
	var out []Playbook
	for _, f := range files {
		raw, err := builtinFS.ReadFile(f)
		if err != nil {
			return nil, err
		}
		d, err := Parse(raw, lim)
		if err != nil {
			return nil, fmt.Errorf("built-in playbook %s: %w", f, err)
		}
		out = append(out, Playbook{ID: BuiltinID(d.Name), Builtin: true, Definition: d, Raw: raw, CreatedBy: "system", UpdatedBy: "system"})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Definition.Name < out[j].Definition.Name })
	return out, nil
}
