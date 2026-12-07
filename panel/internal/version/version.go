// Package version holds build information injected via -ldflags (see the
// Makefile and deploy/docker/panel.Dockerfile), e.g.
//
//	go build -ldflags "-X github.com/zenit-hosting-de/zenitdeck/panel/internal/version.Version=v1.2.3 \
//	  -X github.com/zenit-hosting-de/zenitdeck/panel/internal/version.Commit=abc123"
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
)

// String returns a human readable one-line description of the build.
func String() string {
	return fmt.Sprintf("%s (commit %s, %s %s/%s)", Version, Commit, runtime.Version(), runtime.GOOS, runtime.GOARCH)
}
