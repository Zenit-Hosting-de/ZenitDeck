package containers

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"
	"unicode/utf8"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

var (
	containerIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	projectRe     = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)
	envNameRe     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
	platformRe    = regexp.MustCompile(`^[a-z0-9]{1,32}/[a-z0-9_]{1,32}(/[a-z0-9]{1,16})?$`)
	execUserRe    = regexp.MustCompile(`^([a-z_][a-z0-9_.-]{0,31}|[0-9]{1,10})(:([a-z_][a-z0-9_.-]{0,31}|[0-9]{1,10}))?$`)

	// Docker reference grammar (github.com/distribution/reference), without
	// IPv6 registry hosts.
	refDomainComponent = `(?:[a-zA-Z0-9]|[a-zA-Z0-9][a-zA-Z0-9-]*[a-zA-Z0-9])`
	refDomain          = refDomainComponent + `(?:\.` + refDomainComponent + `)*(?::[0-9]{1,5})?`
	refPathComponent   = `[a-z0-9]+(?:(?:[._]|__|[-]+)[a-z0-9]+)*`
	refName            = `(?:` + refDomain + `/)?` + refPathComponent + `(?:/` + refPathComponent + `)*`
	imageRefRe         = regexp.MustCompile(`^` + refName + `(?::[\w][\w.-]{0,127})?(?:@sha256:[a-f0-9]{64})?$`)
	hex64Re            = regexp.MustCompile(`^[a-f0-9]{64}$`)
	imageIDRe          = regexp.MustCompile(`^(?:sha256:)?[a-f0-9]{12,64}$`)
)

// ValidateContainerID checks a container id or name.
func ValidateContainerID(id string) error {
	if !containerIDRe.MatchString(id) {
		return fmt.Errorf("invalid container id %q", truncate(id, 64))
	}
	return nil
}

// ValidateImageRef checks an image reference (name[:tag][@digest]) or an
// image id (sha256:<hex> or a hex prefix of at least 12 digits).
func ValidateImageRef(ref string) error {
	if len(ref) > 255 || (!imageRefRe.MatchString(ref) && !imageIDRe.MatchString(ref)) {
		return fmt.Errorf("invalid image reference %q", truncate(ref, 64))
	}
	return nil
}

// ValidatePullRef checks a reference to pull (no bare image ids).
func ValidatePullRef(ref string) error {
	if len(ref) > 255 || !imageRefRe.MatchString(ref) || hex64Re.MatchString(ref) {
		return fmt.Errorf("invalid image reference %q", truncate(ref, 64))
	}
	return nil
}

// ValidatePlatform checks an optional "os/arch[/variant]".
func ValidatePlatform(p string) error {
	if p != "" && !platformRe.MatchString(p) {
		return fmt.Errorf("invalid platform %q", truncate(p, 64))
	}
	return nil
}

// ValidateProject checks a compose project name.
func ValidateProject(p string) error {
	if !projectRe.MatchString(p) {
		return fmt.Errorf("invalid compose project name %q (lowercase letters, digits, _ and -, at most 63)", truncate(p, 64))
	}
	return nil
}

// ValidateEnv checks .env entries. Error messages never include values.
func ValidateEnv(env []*agentv1.ComposeEnvEntry, limit int) error {
	if len(env) > limit {
		return fmt.Errorf("too many env entries (%d, max %d)", len(env), limit)
	}
	seen := map[string]bool{}
	for i, e := range env {
		if !envNameRe.MatchString(e.GetName()) {
			return fmt.Errorf("env[%d]: invalid name %q", i, truncate(e.GetName(), 64))
		}
		if seen[e.GetName()] {
			return fmt.Errorf("env[%d]: duplicate name %q", i, e.GetName())
		}
		seen[e.GetName()] = true
		v := e.GetValue()
		if len(v) > MaxEnvValueBytes || !utf8.ValidString(v) || strings.ContainsAny(v, "\x00\r\n'") {
			return fmt.Errorf("env[%d] (%s): invalid value (at most %d bytes UTF-8, no NUL, newline or single quote)", i, e.GetName(), MaxEnvValueBytes)
		}
	}
	return nil
}

func validateTimeout(t uint32) error {
	if t > MaxTimeoutSeconds {
		return fmt.Errorf("timeout_seconds must be at most %d", MaxTimeoutSeconds)
	}
	return nil
}

// ValidateExec checks a ContainerExec request.
func ValidateExec(e *agentv1.ContainerExec) error {
	if err := ValidateContainerID(e.GetId()); err != nil {
		return err
	}
	if n := len(e.GetCmd()); n < 1 || n > MaxExecArgs {
		return fmt.Errorf("cmd must have 1 to %d arguments", MaxExecArgs)
	}
	for i, a := range e.GetCmd() {
		if len(a) > MaxExecArgBytes || !utf8.ValidString(a) || strings.ContainsRune(a, 0) || (i == 0 && a == "") {
			return fmt.Errorf("cmd[%d]: invalid argument", i)
		}
	}
	if u := e.GetUser(); u != "" && !execUserRe.MatchString(u) {
		return fmt.Errorf("invalid user %q", truncate(u, 64))
	}
	if w := e.GetWorkdir(); w != "" && (!path.IsAbs(w) || path.Clean(w) != w || len(w) > 1024 || strings.ContainsAny(w, "\x00\n")) {
		return errors.New("workdir must be an absolute, clean path")
	}
	if e.GetCols() > 1000 || e.GetRows() > 1000 {
		return errors.New("terminal size out of range")
	}
	return nil
}

// ValidateLogs checks a ContainerLogs request.
func ValidateLogs(l *agentv1.ContainerLogs) error {
	if err := ValidateContainerID(l.GetId()); err != nil {
		return err
	}
	if l.GetTail() > MaxLogTail {
		return fmt.Errorf("tail must be at most %d", MaxLogTail)
	}
	if l.GetSince() != nil {
		if err := l.GetSince().CheckValid(); err != nil {
			return fmt.Errorf("since: %w", err)
		}
	}
	return nil
}

// ValidateAction checks a ContainerAction without side effects. Compose
// documents are checked against the compose policy here as well.
func (s *Service) ValidateAction(a *agentv1.ContainerAction) error {
	switch op := a.GetOp().(type) {
	case *agentv1.ContainerAction_Detect, *agentv1.ContainerAction_ListNetworks,
		*agentv1.ContainerAction_ListVolumes, *agentv1.ContainerAction_ComposeList,
		*agentv1.ContainerAction_ListImages, *agentv1.ContainerAction_PruneImages,
		*agentv1.ContainerAction_ListContainers:
		return nil
	case *agentv1.ContainerAction_InspectContainer:
		return ValidateContainerID(op.InspectContainer.GetId())
	case *agentv1.ContainerAction_Control:
		c := op.Control
		if c.GetOp() == agentv1.ContainerOperation_CONTAINER_OPERATION_UNSPECIFIED {
			return errors.New("container operation unspecified")
		}
		if _, ok := agentv1.ContainerOperation_name[int32(c.GetOp())]; !ok {
			return fmt.Errorf("unknown container operation %d", c.GetOp())
		}
		return errors.Join(ValidateContainerID(c.GetId()), validateTimeout(c.GetTimeoutSeconds()))
	case *agentv1.ContainerAction_PullImage:
		return errors.Join(ValidatePullRef(op.PullImage.GetRef()), ValidatePlatform(op.PullImage.GetPlatform()))
	case *agentv1.ContainerAction_RemoveImage:
		return ValidateImageRef(op.RemoveImage.GetRef())
	case *agentv1.ContainerAction_ComposeUp:
		u := op.ComposeUp
		if err := ValidateProject(u.GetProject()); err != nil {
			return err
		}
		if s.projectProtected(u.GetProject()) {
			return fmt.Errorf("compose project %q is protected", u.GetProject())
		}
		if err := ValidateEnv(u.GetEnv(), s.cfg.MaxEnvEntries); err != nil {
			return err
		}
		if len(u.GetComposeYaml()) > s.cfg.MaxComposeBytes {
			return fmt.Errorf("compose document too large (%d bytes, max %d)", len(u.GetComposeYaml()), s.cfg.MaxComposeBytes)
		}
		return CheckComposePolicy([]byte(u.GetComposeYaml()), s.cfg.ComposePolicy, s.projectDir(u.GetProject()), s.cfg.SocketPath)
	case *agentv1.ContainerAction_ComposeDown:
		if err := ValidateProject(op.ComposeDown.GetProject()); err != nil {
			return err
		}
		if s.projectProtected(op.ComposeDown.GetProject()) {
			return fmt.Errorf("compose project %q is protected", op.ComposeDown.GetProject())
		}
		return nil
	case *agentv1.ContainerAction_ComposePs:
		return ValidateProject(op.ComposePs.GetProject())
	case *agentv1.ContainerAction_Stats:
		if len(op.Stats.GetIds()) > MaxStatsIDs {
			return fmt.Errorf("at most %d ids", MaxStatsIDs)
		}
		for _, id := range op.Stats.GetIds() {
			if err := ValidateContainerID(id); err != nil {
				return err
			}
		}
		return nil
	case *agentv1.ContainerAction_Logs:
		return ValidateLogs(op.Logs)
	case *agentv1.ContainerAction_Exec:
		return ValidateExec(op.Exec)
	}
	return errors.New("container action without operation")
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) { // do not split a UTF-8 sequence
		n--
	}
	return s[:n] + "..."
}
