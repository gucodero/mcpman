package generate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/gucodero/mcpman/internal/goprocess"
	"github.com/gucodero/mcpman/internal/pinned"
	"golang.org/x/mod/modfile"
)

const netmanModule = "github.com/gucodero/netman"

type moduleInfo struct {
	Path     string
	Version  string
	Dir      string
	Sum      string
	GoModSum string
	Replace  *moduleInfo
	Error    string
}

type goRunner struct {
	exe  string
	env  []string
	temp string
}

func newGoRunner(temp string) (goRunner, error) {
	temp, err := filepath.EvalSymlinks(temp)
	if err != nil {
		return goRunner{}, fmt.Errorf("cannot resolve inspection directory")
	}
	exe, err := exec.LookPath("go")
	if err != nil {
		return goRunner{}, fmt.Errorf("cannot find go in PATH")
	}
	exe, err = filepath.Abs(exe)
	if err != nil {
		return goRunner{}, err
	}
	env := []string{
		"GOENV=off", "GOWORK=off", "GOFLAGS=-mod=readonly", "GOTOOLCHAIN=local",
		"CGO_ENABLED=0", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_TERMINAL_PROMPT=0", "GOAUTH=off", "GOPATH=" + temp,
		"HOME=" + temp, "USERPROFILE=" + temp, "XDG_CONFIG_HOME=" + temp,
	}
	env = append(env, "PATH="+filepath.Dir(exe)+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, key := range []string{"GOCACHE", "GOMODCACHE", "SYSTEMROOT", "TMPDIR", "TEMP", "TMP"} {
		if value := os.Getenv(key); filepath.IsAbs(value) {
			env = append(env, key+"="+value)
		}
	}
	if os.Getenv("GOCACHE") == "" {
		if dir, err := os.UserCacheDir(); err == nil {
			env = append(env, "GOCACHE="+filepath.Join(dir, "go-build"))
		}
	}
	if os.Getenv("GOMODCACHE") == "" {
		if dir, err := os.UserHomeDir(); err == nil {
			env = append(env, "GOMODCACHE="+filepath.Join(dir, "go", "pkg", "mod"))
		}
	}
	return goRunner{exe: exe, env: env, temp: temp}, nil
}

type limitedBuffer struct {
	buffer    bytes.Buffer
	limit     int
	truncated bool
}

func (b *limitedBuffer) Write(data []byte) (int, error) {
	n := len(data)
	if remaining := b.limit - b.buffer.Len(); len(data) > remaining {
		data = data[:remaining]
		b.truncated = true
	}
	b.buffer.Write(data)
	return n, nil
}

var (
	diagnosticURL    = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://[^\s"'<>]+`)
	terminalSequence = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]`)
)

func sanitizeDiagnostic(s string, paths ...string) string {
	for i, dir := range paths {
		if dir != "" && dir != string(filepath.Separator) {
			replacement := "<temporary>"
			if i == 0 {
				replacement = "."
			}
			s = strings.ReplaceAll(s, dir, replacement)
		}
	}
	s = terminalSequence.ReplaceAllString(s, "")
	s = diagnosticURL.ReplaceAllStringFunc(s, func(value string) string {
		if strings.ContainsAny(value, "@?#") {
			return "<url>"
		}
		return value
	})
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' || unicode.IsPrint(r) {
			return r
		}
		return -1
	}, s))
}

func (g goRunner) run(ctx context.Context, dir string, args ...string) ([]byte, string, error) {
	cmd := exec.CommandContext(ctx, g.exe, args...)
	cmd.Dir = dir
	cmd.Env = g.env
	cmd.WaitDelay = 2 * time.Second
	goprocess.Bind(cmd)
	out := limitedBuffer{limit: 32 << 20}
	log := limitedBuffer{limit: 64 << 10}
	cmd.Stdout, cmd.Stderr = &out, &log
	err := cmd.Run()
	if ctx.Err() != nil {
		err = ctx.Err()
	} else if err == nil && out.truncated {
		err = errors.New("subprocess output exceeds 32 MiB")
	}
	home, _ := os.UserHomeDir()
	details := sanitizeDiagnostic(log.buffer.String(), dir, g.temp, home)
	if log.truncated {
		details += "\n[diagnostics truncated]"
	}
	return out.buffer.Bytes(), details, err
}

func (g goRunner) getModule(ctx context.Context, dir string, args ...string) (moduleInfo, error) {
	var info moduleInfo
	data, details, err := g.run(ctx, dir, args...)
	decodeErr := json.Unmarshal(data, &info)
	if err != nil {
		if details == "" && decodeErr == nil {
			home, _ := os.UserHomeDir()
			details = sanitizeDiagnostic(info.Error, dir, g.temp, home)
		}
		return info, commandError(err, details)
	}
	if decodeErr != nil || info.Path == "" {
		return info, errors.New("invalid module information from go")
	}
	return info, nil
}

func commandError(err error, details string) error {
	if details == "" {
		return err
	}
	return fmt.Errorf("%v\n%s", err, details)
}

func readModuleFile(dir string) (*modfile.File, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, errors.New("cannot open module directory")
	}
	defer root.Close()
	data, err := root.ReadFile("go.mod")
	if err != nil {
		return nil, errors.New("cannot read go.mod within the module")
	}
	mod, err := modfile.Parse("go.mod", data, nil)
	if err != nil || mod.Module == nil {
		return nil, errors.New("invalid go.mod")
	}
	return mod, nil
}

var errPackageEscape = errors.New("package escapes the module")

// resolvePackagePath follows links one component at a time so an escaping link
// is detected before looking up any missing component outside the module.
func resolvePackagePath(dir, pkg string) (string, error) {
	unresolved := strings.Split(filepath.FromSlash(pkg), string(filepath.Separator))
	target := dir
	links := 0
	for len(unresolved) > 0 {
		part := unresolved[0]
		unresolved = unresolved[1:]
		switch part {
		case "", ".":
			continue
		case "..":
			if target == dir {
				return "", errPackageEscape
			}
			target = filepath.Dir(target)
			continue
		}
		next := filepath.Join(target, part)
		info, err := os.Lstat(next)
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			if !info.IsDir() && len(unresolved) > 0 {
				return "", errors.New("package component is not a directory")
			}
			target = next
			continue
		}
		links++
		if links > 255 {
			return "", errors.New("too many package symbolic links")
		}
		link, err := os.Readlink(next)
		if err != nil {
			return "", err
		}
		parts := strings.Split(link, string(filepath.Separator))
		if filepath.IsAbs(link) {
			parts, err = absolutePackageLink(dir, link)
			if err != nil {
				return "", err
			}
			target = dir
		}
		unresolved = append(parts, unresolved...)
	}
	return target, nil
}

// absolutePackageLink resolves the longest existing prefix, including aliases
// of the module, and leaves the unresolved suffix for the component walker.
func absolutePackageLink(dir, link string) ([]string, error) {
	volume := filepath.VolumeName(link)
	separator := string(filepath.Separator)
	root := volume + separator
	parts := strings.Split(strings.TrimPrefix(link[len(volume):], separator), separator)
	for n := len(parts); n >= 0; n-- {
		resolved, err := filepath.EvalSymlinks(root + strings.Join(parts[:n], separator))
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(dir, resolved)
		if err != nil || !filepath.IsLocal(rel) {
			return nil, errPackageEscape
		}
		if rel == "." {
			return parts[n:], nil
		}
		return append(strings.Split(rel, separator), parts[n:]...), nil
	}
	return nil, errPackageEscape
}

func resolvePackage(dir, pkg string) (string, error) {
	target, err := resolvePackagePath(dir, pkg)
	if errors.Is(err, errPackageEscape) {
		return "", err
	}
	if err != nil {
		return "", errors.New("cannot resolve package directory")
	}
	rel, err := filepath.Rel(dir, target)
	if err != nil || !filepath.IsLocal(rel) {
		return "", errPackageEscape
	}
	if info, err := os.Stat(target); err != nil || !info.IsDir() {
		return "", errors.New("package is not a directory")
	}
	for parent := target; parent != dir; parent = filepath.Dir(parent) {
		if _, err := os.Lstat(filepath.Join(parent, "go.mod")); !errors.Is(err, os.ErrNotExist) {
			return "", errors.New("package is inside another module or its source is not readable")
		}
	}
	entries, err := os.ReadDir(target)
	if err != nil {
		return "", errors.New("cannot read package directory")
	}
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		if info, err := os.Stat(filepath.Join(target, entry.Name())); err == nil && info.Mode().IsRegular() {
			if rel == "." {
				return rel, nil
			}
			return "./" + filepath.ToSlash(rel), nil
		}
	}
	return "", errors.New("package contains no Go source")
}

func (g goRunner) inspect(ctx context.Context, root string, p project, remote bool, toolchain string, warnings io.Writer) (pinned.Project, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	entry := pinned.Project{Prefix: p.prefix, Package: p.pkg, Toolchain: toolchain}
	var dir string
	var err error
	remoteSource := p.path == "" || remote && p.module != ""
	if p.path != "" {
		dir, err = filepath.EvalSymlinks(filepath.Join(root, filepath.FromSlash(p.path)))
		if err != nil {
			return entry, nil, p.fail("MP002", "path", "cannot resolve source directory")
		}
		if remoteSource {
			mod, err := readModuleFile(dir)
			if err != nil {
				return entry, nil, p.fail("MP002", "path", "%v", err)
			}
			if mod.Module.Mod.Path != p.module {
				return entry, nil, p.fail("MP002", "module", "local go.mod module does not match the declared module")
			}
		}
	}
	field := "path"
	if remoteSource {
		field = "module"
		download, err := g.getModule(ctx, g.temp, "mod", "download", "-json", p.module+"@"+p.version)
		if err != nil {
			return entry, nil, p.fail("MP002", "module", "cannot download source module: %v", err)
		}
		if download.Path != p.module || download.Version != p.version || download.Dir == "" || download.Sum == "" || download.GoModSum == "" {
			return entry, nil, p.fail("MP002", "module", "go returned incomplete or inconsistent download information")
		}
		dir, err = filepath.EvalSymlinks(download.Dir)
		if err != nil {
			return entry, nil, p.fail("MP002", field, "cannot resolve downloaded module")
		}
		entry.Source = pinned.Source{Module: download.Path, Version: download.Version, Sum: download.Sum, GoModSum: download.GoModSum}
	} else {
		entry.Source.Path = filepath.ToSlash(filepath.Clean(p.path))
	}
	entry.Package, err = resolvePackage(dir, p.pkg)
	if err != nil {
		code := "MP002"
		if errors.Is(err, errPackageEscape) {
			code = "MP001"
		}
		return entry, nil, p.fail(code, "package", "%v", err)
	}
	snapshot, err := os.MkdirTemp(g.temp, "module-")
	if err != nil {
		return entry, nil, p.fail("MP002", field, "cannot create module copy")
	}
	defer os.RemoveAll(snapshot)
	if err := copyModule(ctx, dir, snapshot); err != nil {
		return entry, nil, p.fail("MP002", field, "cannot copy module: %v", sanitizeDiagnostic(err.Error(), dir, snapshot, g.temp))
	}
	dir = snapshot
	mod, err := readModuleFile(dir)
	if err != nil {
		return entry, nil, p.fail("MP002", field, "%v", err)
	}
	if p.module != "" && mod.Module.Mod.Path != p.module {
		return entry, nil, p.fail("MP002", "module", "go.mod module does not match the declared module")
	}
	entry.Source.Module = mod.Module.Mod.Path
	for _, replace := range mod.Replace {
		if replace.New.Version != "" {
			continue
		}
		if remoteSource || !localReplacement(dir, replace.New.Path) {
			return entry, nil, p.fail("MP002", field, "directory replacements require a relative path within the local module")
		}
	}
	if _, err := resolvePackage(dir, entry.Package); err != nil {
		return entry, nil, p.fail("MP002", "package", "%v", err)
	}
	netman, err := g.getModule(ctx, dir, "list", "-m", "-json", netmanModule)
	if err != nil {
		return entry, nil, p.fail("MP002", "netman", "cannot resolve netman: %v", err)
	}
	if netman.Path != netmanModule || netman.Version == "" {
		return entry, nil, p.fail("MP002", "netman", "expected a netman dependency with a version")
	}
	entry.Netman.Version = netman.Version
	if replacement := netman.Replace; replacement != nil {
		entry.Netman.Replace = &pinned.ReplacementSource{Module: replacement.Path, Version: replacement.Version}
		if replacement.Version == "" {
			entry.Netman.Replace = &pinned.ReplacementSource{Path: filepath.ToSlash(filepath.Clean(replacement.Path))}
		}
	}
	command := netmanModule + "/cmd/netman"
	if _, details, err := g.run(ctx, dir, "list", "-find", command); err != nil {
		return entry, nil, p.fail("MP002", "netman", "cannot load the effective netman command: %v", commandError(err, details))
	}
	data, details, err := g.run(ctx, dir, "run", "-mod=readonly", command, "mcp", "inspect", entry.Package)
	if err != nil {
		return entry, nil, p.fail("MP003", "inspect", "netman inspection failed: %v", commandError(err, details))
	}
	if details != "" {
		fmt.Fprintf(warnings, "mcpman: project %q, inspect:\n%s\n", p.prefix, details)
	}
	c, err := readCatalog(data, entry.Source.Module, entry.Package, p.prefix)
	if err != nil {
		return entry, nil, p.fail("MP004", "catalog", "%v", err)
	}
	entry.CatalogVersion = c.Version
	entry.SHA256 = pinned.Digest(data)
	return entry, data, nil
}

func (g goRunner) toolchain(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, details, err := g.run(ctx, g.temp, "env", "GOVERSION")
	if err != nil {
		return "", commandError(err, details)
	}
	version := strings.TrimSpace(string(out))
	if strings.ContainsAny(version, "/\\\n\r") || version == "" {
		return "", errors.New("invalid Go toolchain version")
	}
	return version, nil
}
