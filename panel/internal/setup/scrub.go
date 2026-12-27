package setup

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
	"syscall"
)

var (
	postgresURLRe    = regexp.MustCompile(`(?i)\b(postgres(?:ql)?://)[^\s'"\)]+`)
	urlUserinfoRe    = regexp.MustCompile(`\b([a-zA-Z][a-zA-Z0-9+.-]*://)([^\s/?#'"]+)@`)
	urlQuerySecretRe = regexp.MustCompile(`(?i)([?&;])(password|pass|pwd|sslpassword|secret|token|key|master_key|access_token|api_key|auth_token)=([^&\s#'")]*)`)
	kvSecretRe       = regexp.MustCompile(`(?i)\b(ZENITDECK_(?:MIGRATION_)?DATABASE_URL|ZENITDECK_MASTER_KEY|PGPASSWORD|sslpassword|password|passwd|pwd|client_secret|api_key|access_token|auth_token|master_key|secret)[ \t]*([=:][ \t]*)('(?:[^'\\]|\\.)*'|"(?:[^"\\]|\\.)*"|[^\s,;)]+)`)
)

// scrubSecrets redacts database URLs, URL userinfo, sensitive query parameters,
// and credential key-value assignments from diagnostic text.
func scrubSecrets(s string) string {
	if s == "" {
		return ""
	}
	s = postgresURLRe.ReplaceAllString(s, "${1}[redacted]")
	s = urlUserinfoRe.ReplaceAllString(s, "${1}[redacted]@")
	s = urlQuerySecretRe.ReplaceAllString(s, "${1}${2}=[redacted]")
	s = kvSecretRe.ReplaceAllString(s, "${1}${2}[redacted]")
	return s
}

func scrubError(err error) string {
	if err == nil {
		return ""
	}
	return scrubSecrets(err.Error())
}

// scrubURL removes credentials, query values, and fragments from a URL before
// placing it in warnings or errors.
func scrubURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" {
		return scrubSecrets(raw)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme == "postgres" || scheme == "postgresql" {
		return scheme + "://[redacted]"
	}
	if u.User == nil && u.RawQuery == "" && u.Fragment == "" {
		return scrubSecrets(raw)
	}
	var b strings.Builder
	b.WriteString(u.Scheme)
	b.WriteString("://")
	if u.User != nil {
		b.WriteString("[redacted]@")
	}
	b.WriteString(u.Host)
	b.WriteString(u.EscapedPath())
	if u.RawQuery != "" {
		q := u.Query()
		keys := make([]string, 0, len(q))
		for k := range q {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		b.WriteByte('?')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte('&')
			}
			b.WriteString(url.QueryEscape(k))
			b.WriteString("=[redacted]")
		}
	}
	return scrubSecrets(b.String())
}

// readNoFollow opens path without following symlinks or blocking on FIFOs,
// verifies it is a regular file, and reads at most maxBytes.
func readNoFollow(path string, maxBytes int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) // #nosec G304 -- configured path
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, fmt.Errorf("%s is a symlink (refusing to follow)", path)
		}
		return nil, err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	b, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		clear(b)
		return nil, err
	}
	if int64(len(b)) > maxBytes {
		clear(b)
		return nil, fmt.Errorf("%s is larger than %d bytes", path, maxBytes)
	}
	return b, nil
}
