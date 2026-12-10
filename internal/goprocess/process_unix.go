//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package goprocess

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// Bind cancels the subprocess and its process group.
func Bind(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
}
