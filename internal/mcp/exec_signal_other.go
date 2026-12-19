//go:build !linux

package mcp

import (
	"os"
	"os/exec"
)

// Process sessions are available only on Linux.
func configureSessionStop(cmd *exec.Cmd, status *os.File) func() error {
	return func() error { return nil }
}
