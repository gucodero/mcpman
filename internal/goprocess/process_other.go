//go:build !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd

package goprocess

import "os/exec"

func Bind(_ *exec.Cmd) {}
