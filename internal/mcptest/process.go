package mcptest

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// StartProcess returns the address reported on stderr and a function that stops
// the process with an interrupt. Test cleanup cancels any process still running.
func StartProcess(t *testing.T, ctx context.Context, dir, binary string, startupTimeout, shutdownTimeout time.Duration, detectAddress func(string) string, env []string, args ...string) (string, func()) {
	t.Helper()
	procCtx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(procCtx, binary, args...)
	cmd.Dir, cmd.Env = dir, append(os.Environ(), env...)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	addresses := make(chan string, 1)
	scanned := make(chan string, 1)
	go func() {
		defer close(addresses)
		var log strings.Builder
		scanner := bufio.NewScanner(stderr)
		reported := false
		for scanner.Scan() {
			line := scanner.Text()
			fmt.Fprintln(&log, line)
			if !reported {
				if address := detectAddress(line); address != "" {
					addresses <- address
					reported = true
				}
			}
		}
		scanned <- log.String()
	}()
	var waited bool
	wait := func() (string, error) {
		log := <-scanned
		waited = true
		return log, cmd.Wait()
	}
	t.Cleanup(func() {
		cancel()
		if !waited {
			_, _ = wait()
		}
	})
	startup := time.NewTimer(startupTimeout)
	defer startup.Stop()
	select {
	case address, ok := <-addresses:
		if !ok {
			log, err := wait()
			t.Fatalf("%s terminó antes de escuchar: %v\n%s", binary, err, log)
		}
		return address, func() {
			t.Helper()
			if err := cmd.Process.Signal(os.Interrupt); err != nil {
				t.Fatal(err)
			}
			timer := time.AfterFunc(shutdownTimeout, cancel)
			defer timer.Stop()
			if log, err := wait(); err != nil {
				t.Fatalf("apagado de %s: %v\n%s", binary, err, log)
			}
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
		return "", nil
	case <-startup.C:
		cancel()
		log, err := wait()
		t.Fatalf("%s no abrió el listener: %v\n%s", binary, err, log)
		return "", nil
	}
}

// DetectAddress extracts a space-delimited address from a matching log line.
func DetectAddress(ready, key string) func(string) string {
	return func(line string) string {
		if !strings.Contains(line, ready) {
			return ""
		}
		_, rest, _ := strings.Cut(line, key)
		address, _, _ := strings.Cut(rest, " ")
		return address
	}
}
