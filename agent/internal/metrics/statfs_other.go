//go:build !linux

package metrics

import "errors"

func systemStatfs(string) (FSStat, error) {
	return FSStat{}, errors.New("statfs: unsupported platform")
}
