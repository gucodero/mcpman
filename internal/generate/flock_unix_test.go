//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package generate

import (
	"context"
	"errors"
	"os"
	"testing"
)

func TestOutputDirectoryLock(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	unlock, err := lockDirectory(t.Context(), root, false)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if release, err := lockDirectory(ctx, root, true); !errors.Is(err, context.Canceled) {
		if release != nil {
			release()
		}
		unlock()
		t.Fatalf("check acquired a lock during generation: %v", err)
	}
	unlock()
	unlock, err = lockDirectory(t.Context(), root, true)
	if err != nil {
		t.Fatal(err)
	}
	unlock()
}
