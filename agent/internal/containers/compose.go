package containers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Managed project files.
const (
	ComposeFileName = "compose.yaml"
	EnvFileName     = ".env"
)

// RunResult is the outcome of a command.
type RunResult struct {
	Output    string
	Truncated bool
}

// Runner runs a command given as argument array (never through a shell).
type Runner interface {
	Run(ctx context.Context, argv, env []string, dir string, maxOutput int) (RunResult, error)
}

// ExecRunner runs commands with os/exec.
type ExecRunner struct{}

// Run implements Runner. stdout and stderr are combined and truncated to
// maxOutput bytes.
func (ExecRunner) Run(ctx context.Context, argv, env []string, dir string, maxOutput int) (RunResult, error) {
	if len(argv) == 0 {
		return RunResult{}, errors.New("empty command")
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...) //nolint:gosec // G204: configured compose command, validated argument array
	cmd.Env = env
	cmd.Dir = dir
	cmd.WaitDelay = 10 * time.Second
	w := &limitedBuffer{max: maxOutput}
	cmd.Stdout, cmd.Stderr = w, w
	err := cmd.Run()
	res := RunResult{Output: w.buf.String(), Truncated: w.truncated}
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			last := lastLine(res.Output)
			return res, fmt.Errorf("%s exited with code %d: %s", filepath.Base(argv[0]), ee.ExitCode(), last)
		}
		return res, err
	}
	return res, nil
}

type limitedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	max       int
	truncated bool
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if room := l.max - l.buf.Len(); room < len(p) {
		if room > 0 {
			l.buf.Write(p[:room])
		}
		l.truncated = true
		return len(p), nil
	}
	l.buf.Write(p)
	return len(p), nil
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		s = s[i+1:]
	}
	return truncate(s, 512)
}

func (s *Service) projectDir(p string) string { return filepath.Join(s.cfg.ComposeDir, p) }

// composeEnv is the complete environment of compose processes: the agent's
// own environment is not inherited (no accidental interpolation sources).
func (s *Service) composeEnv(runtime string) []string {
	home := os.Getenv("HOME")
	if home == "" || !filepath.IsAbs(home) {
		home = "/root"
	}
	env := []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME=" + home,
		"LANG=C.UTF-8",
		"DOCKER_HOST=unix://" + s.cfg.SocketPath,
	}
	if runtime == RuntimePodman {
		env = append(env, "CONTAINER_HOST=unix://"+s.cfg.SocketPath)
	}
	return env
}

func (s *Service) composeArgs(rt, project string, sub ...string) []string {
	dir := s.projectDir(project)
	args := s.cfg.composeCommand(rt)
	args = append(args,
		"--project-name", project,
		"--project-directory", dir,
		"--file", filepath.Join(dir, ComposeFileName),
		"--env-file", filepath.Join(dir, EnvFileName),
	)
	return append(args, sub...)
}

// ComposeUp writes the project files and starts the stack. The compose
// policy was checked in ValidateAction; it is checked again here because the
// configuration is authoritative at execution time, and once more with all
// host paths resolved (CheckComposeHostPaths) right before compose runs.
func (s *Service) ComposeUp(ctx context.Context, u *agentv1.ComposeUp, progress func(string)) (*agentv1.ComposeResult, error) {
	if err := s.ValidateAction(&agentv1.ContainerAction{Op: &agentv1.ContainerAction_ComposeUp{ComposeUp: u}}); err != nil {
		return nil, err
	}
	dir, err := s.ensureProjectDir(u.GetProject())
	if err != nil {
		return nil, err
	}
	// Host paths are checked again with symlinks resolved: a container may
	// have planted a symlink in the project directory or below an allowed
	// bind root since the last deploy.
	services, err := checkComposeHostPaths([]byte(u.GetComposeYaml()), s.cfg.ComposePolicy, dir, s.cfg.SocketPath)
	if err != nil {
		return nil, err
	}
	// Refuse before overwriting project files if --remove-orphans would
	// remove a protected container belonging to this project.
	rctx, rcancel := s.reqCtx(ctx)
	raw, err := s.listRaw(rctx, true, map[string][]string{"label": {LabelComposeProject + "=" + u.GetProject()}})
	rcancel()
	if err != nil {
		return nil, err
	}
	for _, c := range raw {
		if c.Labels[LabelComposeProject] != u.GetProject() {
			continue
		}
		if !s.toContainer(c).Protected {
			continue
		}
		svc := c.Labels[LabelComposeService]
		if svc == "" || !services[svc] {
			name := ""
			if len(c.Names) > 0 {
				name = strings.TrimPrefix(c.Names[0], "/")
			}
			return nil, fmt.Errorf("compose project %q would remove protected orphan container %q: %w", u.GetProject(), name, ErrProtected)
		}
	}
	if err := writeFileAtomic(filepath.Join(dir, ComposeFileName), []byte(u.GetComposeYaml())); err != nil {
		return nil, err
	}
	if err := writeFileAtomic(filepath.Join(dir, EnvFileName), envFile(u.GetEnv())); err != nil {
		return nil, err
	}
	pull := "missing"
	if u.GetPull() {
		pull = "always"
	}
	if progress != nil {
		progress("compose up " + u.GetProject())
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(s.cfg.ComposeTimeoutSeconds)*time.Second)
	defer cancel()
	rt := s.currentRuntime(ctx)
	run, err := s.runner.Run(ctx, s.composeArgs(rt, u.GetProject(), "up", "--detach", "--remove-orphans", "--pull", pull), s.composeEnv(rt), dir, s.cfg.MaxOutputBytes)
	s.log.Info("compose up", "project", u.GetProject(), "err", err) // never log env values
	if err != nil {
		return nil, err
	}
	res, perr := s.ComposePs(ctx, u.GetProject())
	if perr != nil {
		res = &agentv1.ComposeResult{Project: u.GetProject()}
	}
	res.Output, res.OutputTruncated = run.Output, run.Truncated
	return res, nil
}

// ComposeDown stops and removes an agent-managed project.
func (s *Service) ComposeDown(ctx context.Context, d *agentv1.ComposeDown) (*agentv1.ComposeResult, error) {
	if err := s.ValidateAction(&agentv1.ContainerAction{Op: &agentv1.ContainerAction_ComposeDown{ComposeDown: d}}); err != nil {
		return nil, err
	}
	dir := s.projectDir(d.GetProject())
	if !s.isManaged(d.GetProject()) {
		return nil, fmt.Errorf("compose project %q is not managed by the agent", d.GetProject())
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(s.cfg.ComposeTimeoutSeconds)*time.Second)
	defer cancel()
	// Refuse if any container of the project is protected (labels).
	if raw, err := s.listRaw(ctx, true, map[string][]string{"label": {LabelComposeProject + "=" + d.GetProject()}}); err == nil {
		for _, c := range raw {
			if s.toContainer(c).Protected {
				return nil, fmt.Errorf("compose project %q contains a protected container: %w", d.GetProject(), ErrProtected)
			}
		}
	} else {
		return nil, err
	}
	sub := []string{"down", "--remove-orphans"}
	if d.GetRemoveVolumes() {
		sub = append(sub, "--volumes")
	}
	rt := s.currentRuntime(ctx)
	run, err := s.runner.Run(ctx, s.composeArgs(rt, d.GetProject(), sub...), s.composeEnv(rt), dir, s.cfg.MaxOutputBytes)
	s.log.Info("compose down", "project", d.GetProject(), "remove_volumes", d.GetRemoveVolumes(), "err", err)
	if err != nil {
		return nil, err
	}
	if d.GetRemoveFiles() {
		if err := os.RemoveAll(dir); err != nil {
			return nil, fmt.Errorf("remove project directory: %w", err)
		}
	}
	return &agentv1.ComposeResult{Project: d.GetProject(), Output: run.Output, OutputTruncated: run.Truncated}, nil
}

// ComposePs lists the project's containers via the engine (labels).
func (s *Service) ComposePs(ctx context.Context, project string) (*agentv1.ComposeResult, error) {
	ctx, cancel := s.reqCtx(ctx)
	defer cancel()
	raw, err := s.listRaw(ctx, true, map[string][]string{"label": {LabelComposeProject + "=" + project}})
	if err != nil {
		return nil, err
	}
	res := &agentv1.ComposeResult{Project: project}
	for _, c := range raw {
		if c.Labels[LabelComposeProject] != project {
			continue
		}
		name := ""
		if len(c.Names) > 0 {
			name = strings.TrimPrefix(c.Names[0], "/")
		}
		res.Services = append(res.Services, &agentv1.ComposeService{
			Service: c.Labels[LabelComposeService], ContainerId: c.ID, ContainerName: name,
			Image: c.Image, State: c.State, Status: c.Status,
		})
	}
	sort.Slice(res.Services, func(i, j int) bool {
		if res.Services[i].Service != res.Services[j].Service {
			return res.Services[i].Service < res.Services[j].Service
		}
		return res.Services[i].ContainerName < res.Services[j].ContainerName
	})
	return res, nil
}

// ComposeList returns all projects known from labels plus managed dirs.
func (s *Service) ComposeList(ctx context.Context) (*agentv1.ComposeProjectList, error) {
	ctx, cancel := s.reqCtx(ctx)
	defer cancel()
	raw, err := s.listRaw(ctx, true, map[string][]string{"label": {LabelComposeProject}})
	if err != nil {
		return nil, err
	}
	type agg struct {
		p      *agentv1.ComposeProject
		states map[string]int
	}
	m := map[string]*agg{}
	get := func(name string) *agg {
		a := m[name]
		if a == nil {
			a = &agg{p: &agentv1.ComposeProject{Name: name}, states: map[string]int{}}
			m[name] = a
		}
		return a
	}
	for _, c := range raw {
		name := c.Labels[LabelComposeProject]
		if name == "" {
			continue
		}
		a := get(name)
		a.p.ContainersTotal++
		if c.State == "running" {
			a.p.ContainersRunning++
		}
		a.states[c.State]++
		if a.p.WorkingDir == "" {
			a.p.WorkingDir = c.Labels[LabelComposeWorkingDir]
		}
	}
	if ents, err := os.ReadDir(s.cfg.ComposeDir); err == nil {
		for _, e := range ents {
			if e.IsDir() && ValidateProject(e.Name()) == nil && s.isManaged(e.Name()) {
				get(e.Name())
			}
		}
	}
	out := &agentv1.ComposeProjectList{}
	for name, a := range m {
		a.p.Managed = s.isManaged(name)
		if a.p.Managed && a.p.WorkingDir == "" {
			a.p.WorkingDir = s.projectDir(name)
		}
		var parts []string
		for st, n := range a.states {
			parts = append(parts, fmt.Sprintf("%s(%d)", st, n))
		}
		sort.Strings(parts)
		a.p.Status = strings.Join(parts, ", ")
		out.Projects = append(out.Projects, a.p)
	}
	sort.Slice(out.Projects, func(i, j int) bool { return out.Projects[i].Name < out.Projects[j].Name })
	return out, nil
}

// isManaged reports whether the project has a regular compose file in the
// managed directory (symlinks are not followed).
func (s *Service) isManaged(project string) bool {
	if ValidateProject(project) != nil {
		return false
	}
	fi, err := os.Lstat(filepath.Join(s.projectDir(project), ComposeFileName))
	return err == nil && fi.Mode().IsRegular()
}

// ensureProjectDir creates <compose_dir>/<project> (0700) and refuses
// symlinks or non-directories in the way.
func (s *Service) ensureProjectDir(project string) (string, error) {
	if err := ValidateProject(project); err != nil {
		return "", err
	}
	if err := os.MkdirAll(s.cfg.ComposeDir, 0o700); err != nil {
		return "", fmt.Errorf("create compose directory: %w", err)
	}
	if fi, err := os.Lstat(s.cfg.ComposeDir); err != nil || !fi.IsDir() {
		return "", fmt.Errorf("compose directory %s is not a directory", s.cfg.ComposeDir)
	}
	dir := s.projectDir(project)
	err := os.Mkdir(dir, 0o700)
	if err != nil && !errors.Is(err, fs.ErrExist) {
		return "", fmt.Errorf("create project directory: %w", err)
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("project path %s is not a directory", dir)
	}
	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // G302: directory, owner only
		return "", err
	}
	return dir, nil
}

// writeFileAtomic writes data with mode 0600 via a temporary file + rename.
func writeFileAtomic(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// envFile renders .env entries. Values were validated (no quotes, newlines,
// NUL) and are written single-quoted, which compose reads literally (no
// interpolation, no escapes).
func envFile(env []*agentv1.ComposeEnvEntry) []byte {
	var b bytes.Buffer
	b.WriteString("# Managed by ZenitDeck. Do not edit.\n")
	for _, e := range env {
		fmt.Fprintf(&b, "%s='%s'\n", e.GetName(), e.GetValue())
	}
	return b.Bytes()
}
