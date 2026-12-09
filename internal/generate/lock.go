package generate

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"strings"

	"github.com/gucodero/mcpman/internal/contract"
	"github.com/gucodero/mcpman/internal/pinned"
)

// regularOutputs rejects symlinks when verifying files on disk before building.
type regularOutputs struct {
	fs.FS
	root *os.Root
}

func (f regularOutputs) ReadFile(name string) ([]byte, error) {
	return readRegular(f.root, name)
}

func readRegular(root *os.Root, name string) ([]byte, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", name)
	}
	return root.ReadFile(name)
}

func checkOutputs(root *os.Root, lock pinned.Lock, catalogs map[string][]byte, encoded []byte, check bool, program []byte) error {
	fail := func(format string, args ...any) error {
		return diagnostic("MP005", nil, format, args...)
	}
	oldBytes, err := readRegular(root, pinned.LockPath)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fail("cannot read %s: %v", pinned.LockPath, err)
	}
	if check && !bytes.Equal(oldBytes, encoded) {
		return fail("%s is missing or differs; run mcpman generate", pinned.LockPath)
	}
	var old pinned.Lock
	owned := map[string]string{}
	order := []string{}
	if oldBytes != nil {
		old, err = pinned.Decode(oldBytes)
		if err != nil {
			return fail("invalid or unsupported %s", pinned.LockPath)
		}
		for _, p := range old.Projects {
			_, duplicate := owned[p.Prefix]
			if !contract.ValidPrefix(p.Prefix) || duplicate {
				return fail("invalid ownership record in %s", pinned.LockPath)
			}
			owned[p.Prefix] = p.SHA256
			order = append(order, p.Prefix)
		}
	}
	var publishProgram bool
	if len(program) != 0 {
		for _, dir := range []string{"cmd", "cmd/mcp"} {
			if info, err := root.Lstat(dir); err == nil && !info.IsDir() || err != nil && !errors.Is(err, fs.ErrNotExist) {
				return fail("destino inválido: %s", dir)
			}
		}
		data, err := readRegular(root, pinned.ProgramPath)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fail("no se pudo leer %s: %v", pinned.ProgramPath, err)
		}
		publishProgram = !bytes.Equal(data, program)
		if publishProgram && (check || err == nil && !pinned.MatchesDigest(data, old.GeneratedSHA256)) {
			return fail("%s falta o difiere de la salida fijada", pinned.ProgramPath)
		}
	}
	st, err := root.Lstat(pinned.CatalogDir)
	if err == nil && !st.IsDir() || err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fail("catalogos must be a directory")
	}
	changed := []string{}
	for _, p := range lock.Projects {
		name := pinned.CatalogPath(p.Prefix)
		data, err := readRegular(root, name)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fail("cannot read project %q catalog: %v", p.Prefix, err)
		}
		if err == nil && bytes.Equal(data, catalogs[p.Prefix]) {
			continue
		}
		if check {
			return fail("project %q catalog is missing or differs; run mcpman generate", p.Prefix)
		}
		if err == nil {
			previous, ok := owned[p.Prefix]
			if !ok {
				return fail("refusing to overwrite unowned catalog %s", name)
			}
			if !pinned.MatchesDigest(data, previous) {
				return fail("project %q catalog differs from the previous lock", p.Prefix)
			}
		}
		changed = append(changed, p.Prefix)
	}
	entries, err := fs.ReadDir(root.FS(), pinned.CatalogDir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fail("cannot list catalogos: %v", err)
	}
	for _, entry := range entries {
		prefix, ok := strings.CutSuffix(entry.Name(), ".json")
		if ok && contract.ValidPrefix(prefix) && catalogs[prefix] == nil && owned[prefix] == "" {
			return fail("unexpected unowned catalog %s", entry.Name())
		}
	}
	stale := []string{}
	for _, prefix := range order {
		if catalogs[prefix] != nil {
			continue
		}
		name := pinned.CatalogPath(prefix)
		data, err := readRegular(root, name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil || !pinned.MatchesDigest(data, owned[prefix]) {
			return fail("refusing to remove changed obsolete catalog %s", name)
		}
		stale = append(stale, name)
	}
	if check || !publishProgram && len(changed) == 0 && len(stale) == 0 && bytes.Equal(oldBytes, encoded) {
		return nil
	}
	if err := root.MkdirAll(pinned.CatalogDir, 0755); err != nil {
		return fail("cannot create catalogos: %v", err)
	}
	for _, prefix := range changed {
		if err := writeAtomic(root, pinned.CatalogPath(prefix), catalogs[prefix]); err != nil {
			return fail("cannot publish project %q catalog: %v", prefix, err)
		}
	}
	for _, name := range stale {
		if err := root.Remove(name); err != nil {
			return fail("cannot remove obsolete catalog %s: %v", name, err)
		}
	}
	if publishProgram {
		if err := root.MkdirAll("cmd/mcp", 0755); err != nil {
			return fail("no se pudo crear cmd/mcp: %v", err)
		}
		if err := writeAtomic(root, pinned.ProgramPath, program); err != nil {
			return fail("no se pudieron publicar las tablas: %v", err)
		}
	}
	if err := writeAtomic(root, pinned.LockPath, encoded); err != nil {
		return fail("cannot publish %s: %v", pinned.LockPath, err)
	}
	return nil
}

func writeAtomic(root *os.Root, name string, data []byte) error {
	dir := path.Dir(name)
	f, err := os.CreateTemp(path.Join(root.Name(), dir), ".mcpman-*")
	if err != nil {
		return err
	}
	tmp := path.Join(dir, path.Base(f.Name()))
	defer root.Remove(tmp)
	err = f.Chmod(0644)
	if err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return root.Rename(tmp, name)
}
