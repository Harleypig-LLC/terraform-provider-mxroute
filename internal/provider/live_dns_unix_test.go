//go:build unix

package provider

import (
	"os/exec"
	"syscall"
)

// detach keeps the terminal away from cmd: a key pressed there must not kill
// it halfway, and it must fail rather than wait for an answer.
func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	// All of its process group, because the child of a wrapper would go on, and
	// create its record after the cleanup.
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
}
