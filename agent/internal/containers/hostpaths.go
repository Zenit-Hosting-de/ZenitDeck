package containers

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// CheckComposeHostPaths runs the compose policy (CheckComposePolicy) and
// then checks every host path of the document again after resolving
// symlinks on this host. It runs right before "compose up", when the project
// directory exists.
//
// The lexical policy allows binding the project directory and paths below
// the allowed bind roots. Containers can write there, so a container could
// plant a symlink (./evil -> /etc, /srv/data/x -> /) that a later deploy
// binds: the engine follows the link and mounts the protected host path. To
// close that, every bind source (relative ones resolved against the project
// directory) and every file compose reads itself (env_file, label_file,
// secrets/configs file, build context) is resolved with filepath.EvalSymlinks
// (paths that do not exist yet through their deepest existing ancestor) and
// the resolved path must still satisfy the policy: it must not touch a
// denied host path, the engine socket or the parent of the project
// directory, and it must lie inside the project directory or, for bind
// sources, below an allowed bind root. A dangling symlink is rejected (the
// engine would create its target). Violations are a *PolicyError.
func CheckComposeHostPaths(doc []byte, pol ComposePolicy, projectDir, socketPath string) error {
	_, err := checkComposeHostPaths(doc, pol, projectDir, socketPath)
	return err
}

func checkComposeHostPaths(doc []byte, pol ComposePolicy, projectDir, socketPath string) (map[string]bool, error) {
	c, err := checkCompose(doc, pol, projectDir, socketPath)
	if err != nil {
		return nil, err
	}
	if err := c.resolvePaths(socketPath); err != nil {
		return nil, err
	}
	return c.services, nil
}

func (c *checker) resolvePaths(socketPath string) error {
	if len(c.paths) == 0 {
		return nil
	}
	project, err := resolveExisting(c.projectDir)
	if err != nil {
		return fmt.Errorf("resolve project directory: %w", err)
	}
	denied := make([]string, 0, 2*len(c.pol.DeniedHostPaths)+4)
	addDenied := func(p string) {
		if p == "" {
			return
		}
		p = filepath.Clean(p)
		denied = append(denied, normHostPath(p))
		if r, err := resolveExisting(p); err == nil && r != p {
			denied = append(denied, normHostPath(r))
		}
	}
	for _, d := range c.pol.DeniedHostPaths {
		addDenied(d)
	}
	addDenied(socketPath)
	addDenied(filepath.Dir(c.projectDir))
	addDenied(filepath.Dir(project))
	roots := make([]string, 0, 2*len(c.pol.AllowedBindRoots))
	for _, r := range c.pol.AllowedBindRoots {
		r = filepath.Clean(r)
		roots = append(roots, normHostPath(r))
		if rr, err := resolveExisting(r); err == nil {
			roots = append(roots, normHostPath(rr))
		}
	}

	var violations []string
	for _, ref := range c.paths {
		src := ref.src
		if !filepath.IsAbs(src) {
			src = filepath.Join(c.projectDir, src)
		}
		resolved, err := resolveExisting(filepath.Clean(src))
		if err != nil {
			violations = append(violations, fmt.Sprintf("%s: %q cannot be resolved: %v", ref.where, ref.src, err))
			continue
		}
		if msg := checkResolved(ref, resolved, project, denied, roots); msg != "" {
			violations = append(violations, msg)
		}
	}
	if len(violations) > 0 {
		return &PolicyError{Violations: violations}
	}
	return nil
}

// checkResolved checks one resolved host path; it returns the violation or "".
func checkResolved(ref hostPathRef, resolved, project string, denied, roots []string) string {
	p := normHostPath(resolved)
	inProject := within(p, project)
	for _, d := range denied {
		// The project directory lies below its (denied) parent; only the
		// parent itself and other projects are protected from it.
		if inProject && within(project, d) {
			continue
		}
		if p == d || within(p, d) || d == "/" || p == "/" || within(d, p) {
			return fmt.Sprintf("%s: %q resolves to %q, which touches the protected host path %s", ref.where, ref.src, resolved, d)
		}
	}
	if inProject {
		return ""
	}
	if ref.kind == pathProjectFile {
		return fmt.Sprintf("%s: %q resolves to %q outside the project directory", ref.where, ref.src, resolved)
	}
	for _, r := range roots {
		if within(p, r) {
			return ""
		}
	}
	return fmt.Sprintf("%s: %q resolves to %q, which is outside the allowed bind roots", ref.where, ref.src, resolved)
}

// within reports whether p equals dir or lies below it.
func within(p, dir string) bool {
	return p == dir || strings.HasPrefix(p, strings.TrimSuffix(dir, "/")+"/")
}

// resolveExisting resolves symlinks in the absolute, clean path p. If p does
// not exist, its deepest existing ancestor is resolved and the missing rest
// is appended. A dangling symlink is an error.
func resolveExisting(p string) (string, error) {
	var rest []string
	cur := p
	for {
		r, err := filepath.EvalSymlinks(cur)
		if err == nil {
			for i := len(rest) - 1; i >= 0; i-- {
				r = filepath.Join(r, rest[i])
			}
			return r, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		if _, lerr := os.Lstat(cur); lerr == nil {
			// cur exists but its target does not: a dangling symlink.
			return "", fmt.Errorf("%s is a dangling symlink", cur)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", err
		}
		rest = append(rest, filepath.Base(cur))
		cur = parent
	}
}
