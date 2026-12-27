package containers

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// ErrInvalid wraps every validation error (maps to InvalidArgument).
var ErrInvalid = errors.New("invalid argument")

func invalidf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

// Every parameter that ends up in an agent action is validated here, before
// it is signed (SECURITY.md 4.3); the agent validates again and passes the
// values as argument arrays, never through a shell.
var (
	// Container id (hex, 12..64) or name.
	containerRefRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)
	// Image id: "sha256:<64 hex>" or a (short) hex id.
	imageIDRe = regexp.MustCompile(`^(sha256:[a-f0-9]{64}|[a-f0-9]{12,64})$`)
	// Image reference: [registry[:port]/]path[:tag][@sha256:digest]
	// (lowercase path components as in the distribution reference grammar).
	imageRefRe = regexp.MustCompile(`^` +
		`(?:[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?(?:\.[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?)*(?::[0-9]{1,5})?/)?` +
		`[a-z0-9]+(?:(?:\.|_|__|-+)[a-z0-9]+)*(?:/[a-z0-9]+(?:(?:\.|_|__|-+)[a-z0-9]+)*)*` +
		`(?::[A-Za-z0-9_][A-Za-z0-9_.-]{0,127})?` +
		`(?:@sha256:[a-f0-9]{64})?$`)
	// Compose project / stack name.
	projectRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)
	// Environment variable name.
	envKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
	// Exec user: name or uid[:gid].
	execUserRe = regexp.MustCompile(`^([a-z_][a-z0-9_-]{0,31}|[0-9]{1,10})(:([a-z_][a-z0-9_-]{0,31}|[0-9]{1,10}))?$`)
)

// ValidateContainerRef checks a container id or name.
func ValidateContainerRef(s string) error {
	if !containerRefRe.MatchString(s) {
		return invalidf("container id or name %q is invalid", truncate(s, 80))
	}
	return nil
}

// ValidateImageID checks an image id.
func ValidateImageID(s string) error {
	if !imageIDRe.MatchString(s) {
		// Removing by reference (repo:tag) is allowed as well.
		if !strings.HasPrefix(s, "sha256:") && ValidateImageRef(s) == nil {
			return nil
		}
		return invalidf("image id %q is invalid", truncate(s, 80))
	}
	return nil
}

// ValidateImageRef checks an image reference.
func ValidateImageRef(s string) error {
	if len(s) == 0 || len(s) > 255 || !imageRefRe.MatchString(s) {
		return invalidf("image reference %q is invalid", truncate(s, 80))
	}
	return nil
}

// ValidateProjectName checks a compose project (stack) name.
func ValidateProjectName(s string) error {
	if !projectRe.MatchString(s) {
		return invalidf("stack name %q must match ^[a-z0-9][a-z0-9_-]{0,62}$", truncate(s, 80))
	}
	return nil
}

// ValidateDescription checks a stack description.
func ValidateDescription(s string) error {
	if utf8.RuneCountInString(s) > 1000 || !utf8.ValidString(s) || strings.ContainsRune(s, 0) {
		return invalidf("description must be valid text of at most 1000 characters")
	}
	return nil
}

// ValidateEnv checks stack environment variables.
func ValidateEnv(env map[string]string, maxVars, maxValueBytes int) error {
	if len(env) > maxVars {
		return invalidf("at most %d environment variables are allowed", maxVars)
	}
	for k, v := range env {
		if !envKeyRe.MatchString(k) {
			return invalidf("environment variable name %q is invalid", truncate(k, 80))
		}
		// The agent writes the values to the project's .env file: no NUL,
		// line breaks or single quotes.
		if len(v) > maxValueBytes || !utf8.ValidString(v) || strings.ContainsAny(v, "\x00\r\n'") {
			return invalidf("value of environment variable %s must be at most %d bytes without line breaks, NUL or single quotes", k, maxValueBytes)
		}
	}
	return nil
}

// ValidateEnvKey checks a single variable name.
func ValidateEnvKey(k string) error {
	if !envKeyRe.MatchString(k) {
		return invalidf("environment variable name %q is invalid", truncate(k, 80))
	}
	return nil
}

// ValidateExecCommand checks an exec command (argument array).
func ValidateExecCommand(cmd []string) error {
	if len(cmd) == 0 || len(cmd) > 64 {
		return invalidf("command must have 1 to 64 arguments")
	}
	total := 0
	for _, a := range cmd {
		total += len(a)
		if !utf8.ValidString(a) || strings.ContainsRune(a, 0) || len(a) > 4096 {
			return invalidf("command argument is invalid")
		}
	}
	if cmd[0] == "" || total > 16384 {
		return invalidf("command is empty or too long")
	}
	return nil
}

// ValidateExecUser checks the exec user ("" = container default).
func ValidateExecUser(u string) error {
	if u != "" && !execUserRe.MatchString(u) {
		return invalidf("user %q is invalid", truncate(u, 40))
	}
	return nil
}

// RedactEnv returns only the names of "KEY=value" entries, sorted.
func RedactEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, e := range env {
		k, _, _ := strings.Cut(e, "=")
		if k != "" {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func stripNUL(s string) string {
	if strings.IndexByte(s, 0) < 0 {
		return s
	}
	return strings.ReplaceAll(s, "\x00", "")
}

func truncate(s string, n int) string {
	s = stripNUL(s)
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}
