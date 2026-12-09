//go:build !linux

package main

import "errors"

// dropPrivileges is only implemented on Linux (systemd installations).
func dropPrivileges(string) error {
	return errors.New("--run-as is only supported on Linux")
}
