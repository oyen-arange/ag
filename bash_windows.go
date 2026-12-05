//go:build windows

package tools

import "os/exec"

// setProcAttrs is a no-op on Windows; exec's default cancellation is used.
func setProcAttrs(c *exec.Cmd) {}
