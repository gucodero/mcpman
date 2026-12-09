//go:build !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd

package generate

import (
	"context"
	"errors"
	"os"
	"os/exec"
)

func lockDirectory(_ context.Context, _ *os.Root, _ bool) (func(), error) {
	return nil, errors.New("output directory locking is unavailable on this platform")
}

func boundProcess(_ *exec.Cmd) {}
