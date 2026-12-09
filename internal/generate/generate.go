// Package generate fixes and verifies netman catalogs and their provenance.
package generate

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

func Run(ctx context.Context, dir string, check, remote bool, warnings io.Writer) error {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return diagnostic("MP001", nil, "cannot resolve manifest directory")
	}
	projects, err := readManifest(dir)
	if err != nil {
		return err
	}
	slices.SortFunc(projects, func(a, b project) int { return strings.Compare(a.prefix, b.prefix) })
	root, err := os.OpenRoot(dir)
	if err != nil {
		return diagnostic("MP005", nil, "cannot open output directory: %v", err)
	}
	defer root.Close()
	unlock, err := lockDirectory(ctx, root, check)
	if err != nil {
		return diagnostic("MP005", nil, "cannot lock output directory: %v", err)
	}
	defer unlock()
	temp, err := os.MkdirTemp("", "mcpman-")
	if err != nil {
		return diagnostic("MP002", nil, "cannot create inspection directory")
	}
	defer os.RemoveAll(temp)
	goCommand, err := newGoRunner(temp)
	if err != nil {
		return diagnostic("MP002", nil, "%v", err)
	}
	toolchain, err := goCommand.toolchain(ctx)
	if err != nil {
		return diagnostic("MP002", nil, "cannot resolve Go toolchain: %v", err)
	}
	lock := lockFile{Version: 1}
	catalogs := make(map[string][]byte, len(projects))
	for _, p := range projects {
		entry, data, err := goCommand.inspect(ctx, dir, p, remote, toolchain, warnings)
		if err != nil {
			return err
		}
		lock.Projects = append(lock.Projects, entry)
		catalogs[p.prefix] = data
	}
	encoded, err := json.MarshalIndent(lock, "", "  ")
	if err != nil {
		return diagnostic("MP005", nil, "cannot encode lock: %v", err)
	}
	return checkOutputs(root, lock, catalogs, append(encoded, '\n'), check)
}
