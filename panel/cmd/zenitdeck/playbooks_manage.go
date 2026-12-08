package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"connectrpc.com/connect"
	"sigs.k8s.io/yaml"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

// ---------------------------------------------------------------- definitions

// maxDefinitionFile bounds a definition file; the panel accepts at most
// playbooks.max_definition_bytes (at most 4 MiB, default 256 KiB) and gives
// the exact error.
const maxDefinitionFile = 4 << 20

// readDefinition reads a playbook definition from a file ("-" = stdin) as
// YAML or JSON and returns it as JSON with the name it declares. Files ending
// in .json must be JSON, .yaml/.yml are YAML; otherwise (and for stdin) JSON
// is tried first. YAML is converted strictly (duplicate keys are an error).
// The panel validates the definition; the CLI only checks that it is an
// object with a valid name, so that typos fail before a request is sent.
func (c *cmdCtx) readDefinition(path string) (defJSON, name string, err error) {
	if path == "" {
		return "", "", usagef("--file is required (a YAML or JSON definition, - for stdin)")
	}
	var r io.Reader
	if path == "-" {
		r = c.env.Stdin
	} else {
		f, err := os.Open(path) //nolint:gosec // the user names the file
		if err != nil {
			return "", "", err
		}
		defer f.Close() //nolint:errcheck // read only
		r = f
	}
	data, err := io.ReadAll(io.LimitReader(r, maxDefinitionFile+1))
	if err != nil {
		return "", "", err
	}
	if len(data) > maxDefinitionFile {
		return "", "", usagef("%s: definition larger than %d bytes", path, maxDefinitionFile)
	}
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	if len(bytes.TrimSpace(data)) == 0 {
		return "", "", usagef("%s: empty definition", path)
	}
	ext := strings.ToLower(filepath.Ext(path))
	switch {
	case ext == ".json":
		if !json.Valid(data) {
			var v any
			err := json.Unmarshal(data, &v)
			return "", "", usagef("%s: invalid JSON: %v", path, err)
		}
	case ext == ".yaml" || ext == ".yml" || !json.Valid(data):
		j, err := yaml.YAMLToJSONStrict(data)
		if err != nil {
			return "", "", usagef("%s: invalid YAML: %v", path, err)
		}
		data = j
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil || top == nil {
		return "", "", usagef("%s: a definition must be an object (with name, parameters and steps)", path)
	}
	if raw, ok := top["name"]; !ok || json.Unmarshal(raw, &name) != nil || !playbookNameRE.MatchString(name) {
		return "", "", usagef("%s: the definition needs a name matching %s", path, playbookNameRE)
	}
	return string(data), name, nil
}

// printPlaybookSummary prints the playbook a write returned.
func printPlaybookSummary(w io.Writer, verb string, p *apiv1.Playbook) {
	fmt.Fprintf(w, "Playbook %s %s (id %s, %d steps", safe(p.GetName()), verb, safe(p.GetId()), p.GetStepCount())
	if p.GetDestructive() {
		fmt.Fprint(w, ", destructive")
	}
	fmt.Fprintln(w, ").")
}

func runPlaybooksCreate(c *cmdCtx, args []string) error {
	fs := c.flags()
	file := fs.String("file", "", "definition file, YAML or JSON (- = stdin)")
	fs.StringVar(file, "f", "", "short for --file")
	if _, err := c.parse(fs, args, 0, 0); err != nil {
		return err
	}
	def, _, err := c.readDefinition(*file)
	if err != nil {
		return err
	}
	cl, err := c.api()
	if err != nil {
		return err
	}
	ctx, cancel := c.call()
	defer cancel()
	res, err := cl.Playbooks.CreatePlaybook(ctx, connect.NewRequest(&apiv1.CreatePlaybookRequest{DefinitionJson: def}))
	if err != nil {
		return err
	}
	return c.print(res.Msg, func(w io.Writer) { printPlaybookSummary(w, "created", res.Msg.GetPlaybook()) })
}

// writablePlaybook resolves ref and refuses built-in playbooks (the panel
// refuses them too; this avoids a pointless admin request).
func (c *cmdCtx) writablePlaybook(cl *Clients, ref, verb string) (*apiv1.Playbook, error) {
	pb, err := c.resolvePlaybook(cl, ref)
	if err != nil {
		return nil, err
	}
	if pb.GetBuiltin() {
		return nil, usagef("playbook %s is built in and cannot be %s (copy its definition with \"playbooks show %s --definition\" and create a new one)",
			safe(pb.GetName()), verb, safe(pb.GetName()))
	}
	return pb, nil
}

func runPlaybooksUpdate(c *cmdCtx, args []string) error {
	fs := c.flags()
	file := fs.String("file", "", "definition file, YAML or JSON (- = stdin)")
	fs.StringVar(file, "f", "", "short for --file")
	rename := fs.Bool("allow-rename", false, "allow a definition with another name than the playbook")
	pos, err := c.parse(fs, args, 1, 1)
	if err != nil {
		return err
	}
	if err := checkPlaybookRef(pos[0]); err != nil {
		return err
	}
	def, name, err := c.readDefinition(*file)
	if err != nil {
		return err
	}
	cl, err := c.api()
	if err != nil {
		return err
	}
	pb, err := c.writablePlaybook(cl, pos[0], "changed")
	if err != nil {
		return err
	}
	if name != pb.GetName() && !*rename {
		return usagef("the definition is named %q, the playbook %q: pass --allow-rename to rename it", name, pb.GetName())
	}
	ctx, cancel := c.call()
	defer cancel()
	res, err := cl.Playbooks.UpdatePlaybook(ctx, connect.NewRequest(&apiv1.UpdatePlaybookRequest{Id: pb.GetId(), DefinitionJson: def}))
	if err != nil {
		return err
	}
	return c.print(res.Msg, func(w io.Writer) { printPlaybookSummary(w, "updated", res.Msg.GetPlaybook()) })
}

func runPlaybooksDelete(c *cmdCtx, args []string) error {
	fs := c.flags()
	confirm := fs.String("confirm-name", "", "the playbook name (required)")
	pos, err := c.parse(fs, args, 1, 1)
	if err != nil {
		return err
	}
	if err := checkPlaybookRef(pos[0]); err != nil {
		return err
	}
	if *confirm == "" {
		return usagef("deleting a playbook needs --confirm-name with its name")
	}
	cl, err := c.api()
	if err != nil {
		return err
	}
	pb, err := c.writablePlaybook(cl, pos[0], "deleted")
	if err != nil {
		return err
	}
	if *confirm != pb.GetName() {
		return usagef("--confirm-name %q does not match the playbook name %q", *confirm, pb.GetName())
	}
	ctx, cancel := c.call()
	defer cancel()
	res, err := cl.Playbooks.DeletePlaybook(ctx, connect.NewRequest(&apiv1.DeletePlaybookRequest{Id: pb.GetId()}))
	if err != nil {
		return err
	}
	return c.print(res.Msg, func(w io.Writer) {
		fmt.Fprintf(w, "Playbook %s (%s) deleted.\n", safe(pb.GetName()), safe(pb.GetId()))
	})
}

// checkPlaybookRef rejects references that are neither a UUID nor a valid
// playbook name before anything is read or sent.
func checkPlaybookRef(ref string) error {
	if !playbookNameRE.MatchString(ref) {
		if _, err := validID(ref, "playbook"); err != nil {
			return usagef("invalid playbook %q", ref)
		}
	}
	return nil
}
