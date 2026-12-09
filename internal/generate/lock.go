package generate

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"strings"
)

const lockName = "mcpman.lock.json"

type lockFile struct {
	Version  int             `json:"version"`
	Projects []lockedProject `json:"projects"`
}

type lockedProject struct {
	Prefix         string       `json:"prefix"`
	Source         source       `json:"source"`
	Package        string       `json:"package"`
	Netman         netmanSource `json:"netman"`
	Toolchain      string       `json:"toolchain"`
	CatalogVersion int          `json:"catalogVersion"`
	SHA256         string       `json:"sha256"`
}

type source struct {
	Module   string `json:"module"`
	Path     string `json:"path,omitempty"`
	Version  string `json:"version,omitempty"`
	Sum      string `json:"sum,omitempty"`
	GoModSum string `json:"goModSum,omitempty"`
}

type netmanSource struct {
	Version string             `json:"version"`
	Replace *replacementSource `json:"replace,omitempty"`
}

type replacementSource struct {
	Module  string `json:"module,omitempty"`
	Version string `json:"version,omitempty"`
	Path    string `json:"path,omitempty"`
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func catalogPath(prefix string) string {
	return path.Join("catalogos", prefix+".json")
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

func checkOutputs(root *os.Root, lock lockFile, catalogs map[string][]byte, encoded []byte, check bool) error {
	fail := func(format string, args ...any) error {
		return diagnostic("MP005", nil, format, args...)
	}
	oldBytes, err := readRegular(root, lockName)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fail("cannot read %s: %v", lockName, err)
	}
	if check && !bytes.Equal(oldBytes, encoded) {
		return fail("%s is missing or differs; run mcpman generate", lockName)
	}
	owned := map[string]string{}
	order := []string{}
	if oldBytes != nil {
		var old lockFile
		if err := json.Unmarshal(oldBytes, &old); err != nil || old.Version != 1 || len(old.Projects) == 0 {
			return fail("invalid or unsupported %s", lockName)
		}
		for _, p := range old.Projects {
			_, duplicate := owned[p.Prefix]
			sum, err := hex.DecodeString(p.SHA256)
			if !prefixPattern.MatchString(p.Prefix) || duplicate || err != nil || len(sum) != sha256.Size {
				return fail("invalid ownership record in %s", lockName)
			}
			owned[p.Prefix] = p.SHA256
			order = append(order, p.Prefix)
		}
	}
	st, err := root.Lstat("catalogos")
	if err == nil && !st.IsDir() || err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fail("catalogos must be a directory")
	}
	changed := []string{}
	for _, p := range lock.Projects {
		name := catalogPath(p.Prefix)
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
			if !strings.EqualFold(digest(data), previous) {
				return fail("project %q catalog differs from the previous lock", p.Prefix)
			}
		}
		changed = append(changed, p.Prefix)
	}
	entries, err := fs.ReadDir(root.FS(), "catalogos")
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fail("cannot list catalogos: %v", err)
	}
	for _, entry := range entries {
		prefix, ok := strings.CutSuffix(entry.Name(), ".json")
		if ok && prefixPattern.MatchString(prefix) && catalogs[prefix] == nil && owned[prefix] == "" {
			return fail("unexpected unowned catalog %s", entry.Name())
		}
	}
	stale := []string{}
	for _, prefix := range order {
		if catalogs[prefix] != nil {
			continue
		}
		name := catalogPath(prefix)
		data, err := readRegular(root, name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil || !strings.EqualFold(digest(data), owned[prefix]) {
			return fail("refusing to remove changed obsolete catalog %s", name)
		}
		stale = append(stale, name)
	}
	if check || len(changed) == 0 && len(stale) == 0 && bytes.Equal(oldBytes, encoded) {
		return nil
	}
	if err := root.MkdirAll("catalogos", 0755); err != nil {
		return fail("cannot create catalogos: %v", err)
	}
	for _, prefix := range changed {
		if err := writeAtomic(root, catalogPath(prefix), catalogs[prefix]); err != nil {
			return fail("cannot publish project %q catalog: %v", prefix, err)
		}
	}
	for _, name := range stale {
		if err := root.Remove(name); err != nil {
			return fail("cannot remove obsolete catalog %s: %v", name, err)
		}
	}
	if err := writeAtomic(root, lockName, encoded); err != nil {
		return fail("cannot publish %s: %v", lockName, err)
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
