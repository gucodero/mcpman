//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package generate

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// Lock the directory descriptor so -check never creates a lock file and
// interruption releases the lock even when publication is incomplete.
func lockDirectory(ctx context.Context, root *os.Root, check bool) (func(), error) {
	dir, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	mode := syscall.LOCK_EX
	if check {
		mode = syscall.LOCK_SH
	}
	for {
		err := syscall.Flock(int(dir.Fd()), mode|syscall.LOCK_NB)
		switch {
		case err == nil:
			return func() { dir.Close() }, nil
		case !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR):
			dir.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			dir.Close()
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// Cancel the Go driver and the inspector and compiler processes it started.
func boundProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
}
