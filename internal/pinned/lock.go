package pinned

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"path"

	"github.com/gucodero/mcpman/internal/contract"
)

const LockPath = "mcpman.lock.json"
const ProgramPath = "cmd/mcp/catalogo_gen.go"
const CatalogDir = "catalogos"
const Version = 1

type Lock struct {
	Version         int       `json:"version"`
	GeneratedSHA256 string    `json:"generatedSHA256,omitempty"`
	Projects        []Project `json:"projects"`
}

type Project struct {
	Prefix         string       `json:"prefix"`
	Source         Source       `json:"source"`
	Package        string       `json:"package"`
	Netman         NetmanSource `json:"netman"`
	Toolchain      string       `json:"toolchain"`
	CatalogVersion int          `json:"catalogVersion"`
	SHA256         string       `json:"sha256"`
}

type Source struct {
	Module   string `json:"module"`
	Path     string `json:"path,omitempty"`
	Version  string `json:"version,omitempty"`
	Sum      string `json:"sum,omitempty"`
	GoModSum string `json:"goModSum,omitempty"`
}

type NetmanSource struct {
	Version string             `json:"version"`
	Replace *ReplacementSource `json:"replace,omitempty"`
}

type ReplacementSource struct {
	Module  string `json:"module,omitempty"`
	Version string `json:"version,omitempty"`
	Path    string `json:"path,omitempty"`
}

func Digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// MatchesDigest reports whether expected is the exact SHA-256 digest of data.
func MatchesDigest(data []byte, expected string) bool {
	return Digest(data) == expected
}

func validDigest(digest string) bool {
	if len(digest) != hex.EncodedLen(sha256.Size) {
		return false
	}
	for _, c := range digest {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func CatalogPath(prefix string) string {
	return path.Join(CatalogDir, prefix+".json")
}

// Decode parses a lock and validates the format of its recorded digests.
func Decode(raw []byte) (Lock, error) {
	var lock Lock
	if json.Unmarshal(raw, &lock) != nil || lock.Version != Version || len(lock.Projects) == 0 {
		return Lock{}, fmt.Errorf("MP005: lock inválido")
	}
	if lock.GeneratedSHA256 != "" && !validDigest(lock.GeneratedSHA256) {
		return Lock{}, fmt.Errorf("MP005: SHA-256 inválido para las tablas generadas")
	}
	for _, entry := range lock.Projects {
		if !validDigest(entry.SHA256) {
			return Lock{}, fmt.Errorf("MP005: SHA-256 inválido para el catálogo %q", entry.Prefix)
		}
	}
	return lock, nil
}

// Verify reads the lock and returns its catalogs after checking all pinned hashes.
func Verify(files fs.FS) (Lock, map[string][]byte, error) {
	raw, err := fs.ReadFile(files, LockPath)
	if err != nil {
		return Lock{}, nil, fmt.Errorf("MP005: no se pudo leer %s: %w", LockPath, err)
	}
	lock, err := Decode(raw)
	if err != nil {
		return Lock{}, nil, err
	}
	raw, err = fs.ReadFile(files, ProgramPath)
	if err != nil || !MatchesDigest(raw, lock.GeneratedSHA256) {
		return Lock{}, nil, fmt.Errorf("MP005: tablas generadas incoherentes")
	}
	catalogs := make(map[string][]byte, len(lock.Projects))
	for i, entry := range lock.Projects {
		if !contract.ValidPrefix(entry.Prefix) || i > 0 && lock.Projects[i-1].Prefix >= entry.Prefix {
			return Lock{}, nil, fmt.Errorf("MP005: prefijos inválidos o desordenados en el lock")
		}
		data, err := fs.ReadFile(files, CatalogPath(entry.Prefix))
		if err != nil || !MatchesDigest(data, entry.SHA256) {
			return Lock{}, nil, fmt.Errorf("MP005: catálogo incoherente para %q", entry.Prefix)
		}
		catalogs[entry.Prefix] = data
	}
	return lock, catalogs, nil
}
