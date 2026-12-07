// Package version holds build information injected via -ldflags, e.g.
//
//	go build -ldflags "-X github.com/zenit-hosting-de/zenitdeck/agent/internal/version.Version=1.2.3 \
//	  -X github.com/zenit-hosting-de/zenitdeck/agent/internal/version.Commit=abc123"
package version

import (
	"fmt"
	"runtime"
)

var (
	// Version is the semantic version of the build ("dev" for local builds).
	Version = "dev"
	// Commit is the VCS revision the binary was built from.
	Commit = "unknown"
	// Date is the build date (RFC 3339).
	Date = "unknown"
)

// String returns a human readable one-line description of the build.
func String() string {
	return fmt.Sprintf("%s (commit %s, built %s, %s %s/%s)", Version, Commit, Date, runtime.Version(), runtime.GOOS, runtime.GOARCH)
}
