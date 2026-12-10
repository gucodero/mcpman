package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestUsageAndManifestExitCodes(t *testing.T) {
	dir := t.TempDir()
	for _, tt := range []struct {
		args    []string
		code    int
		message string
	}{
		{nil, 2, "usage:"},
		{[]string{"generate", "-h"}, 0, "usage:"},
		{[]string{"generate", "-extra"}, 2, "flag provided"},
		{[]string{"generate", "-check"}, 2, "mcpman.yaml:1:1: mcpman: MP001:"},
	} {
		var stderr bytes.Buffer
		if code := run(t.Context(), dir, tt.args, &stderr); code != tt.code || !strings.Contains(stderr.String(), tt.message) {
			t.Errorf("run(%v) = %d, %q", tt.args, code, stderr.String())
		}
	}
}

func TestGenerateNetmanProjects(t *testing.T) {
	if testing.Short() {
		t.Skip("downloads netman v0.13.0 and initializes two modules")
	}
	ctx := t.Context()
	t.Setenv("GOWORK", "off")
	dir := t.TempDir()
	pedidos, almacen := filepath.Join(dir, "pedidos"), filepath.Join(dir, "almacen")
	for _, p := range []struct{ path, module string }{
		{pedidos, "example.com/pedidos"},
		{almacen, "example.com/almacen"},
	} {
		cmd := exec.CommandContext(ctx, "go", "run", "github.com/gucodero/netman/cmd/netman@v0.13.0", "init", "-dir", p.path, p.module)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("netman init: %v\n%s", err, out)
		}
	}
	op := filepath.Join(pedidos, "internal/hello/api/extra_mcp.go")
	write(t, op, `package api

import "context"

type ExtraMCP struct{}

type ExtraIn struct {
	Name string `+"`json:\"name\" validate:\"required\"`"+`
}

//netman:tool extra_read
func (*ExtraMCP) Read(_ context.Context, in ExtraIn) (string, error) { return in.Name, nil }

//netman:resource hello://DEMO/greetings/{name}?vista=corta mime=text/plain
func (*ExtraMCP) Greeting(_ context.Context, in ExtraIn) (string, error) { return in.Name, nil }

//netman:prompt extra_welcome
func (*ExtraMCP) Welcome(_ context.Context, in ExtraIn) (string, error) { return in.Name, nil }
`)
	write(t, filepath.Join(dir, "mcpman.yaml"), `version: 1
projects:
  - prefix: pedidos
    path: pedidos
    url: ${PEDIDOS_MCP_URL}
  - prefix: almacen
    path: almacen
    url: https://example.com/mcp
`)
	before := sourceHashes(t, pedidos, almacen)
	call := func(ctx context.Context, want int, args ...string) string {
		t.Helper()
		var stderr bytes.Buffer
		if code := run(ctx, dir, append([]string{"generate"}, args...), &stderr); code != want {
			t.Fatalf("generate %v returned %d, want %d\n%s", args, code, want, stderr.String())
		}
		return stderr.String()
	}
	call(ctx, 0)
	lockPath := filepath.Join(dir, "mcpman.lock.json")
	fixed := read(t, lockPath)
	var lock struct {
		Version  int
		Projects []struct {
			Prefix, SHA256, Package string
			CatalogVersion          int
			Netman                  struct{ Version string }
			Source                  struct{ Module, Path string }
		}
	}
	if err := json.Unmarshal(fixed, &lock); err != nil || lock.Version != 1 ||
		len(lock.Projects) != 2 || lock.Projects[0].Prefix != "almacen" || lock.Projects[1].Prefix != "pedidos" {
		t.Fatalf("lock = %s, %v", fixed, err)
	}
	for _, project := range lock.Projects {
		raw := read(t, filepath.Join(dir, "catalogos", project.Prefix+".json"))
		hash := sha256.Sum256(raw)
		if project.SHA256 != hex.EncodeToString(hash[:]) || project.Package != "./cmd/mcp" ||
			project.CatalogVersion != 1 || project.Netman.Version != "v0.13.0" ||
			project.Source.Module != "example.com/"+project.Prefix || project.Source.Path != project.Prefix {
			t.Fatalf("invalid lock entry: %+v", project)
		}
		var catalog struct {
			Module     string
			Operations []struct{ Kind, Name, URI string }
		}
		if err := json.Unmarshal(raw, &catalog); err != nil || catalog.Module != project.Source.Module {
			t.Fatalf("invalid catalog: %s, %v", raw, err)
		}
		found := map[string]bool{}
		for _, op := range catalog.Operations {
			found[op.Kind+" "+op.Name+op.URI] = true
		}
		if !found["tool hello_greet"] {
			t.Fatalf("missing route tool: %s", raw)
		}
		if project.Prefix == "pedidos" {
			for _, want := range []string{"tool extra_read", "prompt extra_welcome", "resource_template hello://DEMO/greetings/{name}?vista=corta"} {
				if !found[want] {
					t.Errorf("missing %s in %s", want, raw)
				}
			}
		}
	}
	call(ctx, 0, "-check")
	if !maps.Equal(before, sourceHashes(t, pedidos, almacen)) {
		t.Fatal("generation or check changed a source module")
	}
	raw := read(t, op)
	write(t, op, strings.Replace(string(raw), "extra_read", "extra_changed", 1))
	before = sourceHashes(t, pedidos, almacen)
	catalogPath := filepath.Join(dir, "catalogos", "pedidos.json")
	oldCatalog := read(t, catalogPath)
	if msg := call(ctx, 1, "-check"); !strings.Contains(msg, "MP005") {
		t.Fatalf("expected MP005: %s", msg)
	}
	if !bytes.Equal(fixed, read(t, lockPath)) || !bytes.Equal(oldCatalog, read(t, catalogPath)) ||
		!maps.Equal(before, sourceHashes(t, pedidos, almacen)) {
		t.Fatal("check rewrote the lock, catalog or source")
	}
}

func write(t *testing.T, name, content string) {
	t.Helper()
	if err := os.WriteFile(name, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func sourceHashes(t *testing.T, dirs ...string) map[string][32]byte {
	t.Helper()
	hashes := map[string][32]byte{}
	for _, dir := range dirs {
		err := filepath.WalkDir(dir, func(name string, entry fs.DirEntry, err error) error {
			if err == nil && !entry.IsDir() {
				hashes[name] = sha256.Sum256(read(t, name))
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return hashes
}

func TestLocalInspectionUsesCopy(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "app")
	netman := filepath.Join(src, "netman")
	for _, path := range []string{filepath.Join(src, "cmd/mcp"), filepath.Join(netman, "cmd/netman"), filepath.Join(src, ".git"), filepath.Join(src, "vendor/example.com/dep")} {
		if err := os.MkdirAll(path, 0755); err != nil {
			t.Fatal(err)
		}
	}
	const mod = "module example.com/app\ngo 1.26.0\nrequire github.com/gucodero/netman v0.13.0\n"
	write(t, filepath.Join(src, "go.mod"), mod+"replace github.com/gucodero/netman => ./netman\n")
	write(t, filepath.Join(src, "cmd/mcp/main.go"), "package main\nfunc main() {}\n")
	write(t, filepath.Join(src, ".git/config"), "original git metadata")
	write(t, filepath.Join(dir, "outside"), "untouched")
	write(t, filepath.Join(src, "inside"), "copied")
	for name, target := range map[string]string{"outside-link": "../outside", "inside-link": filepath.Join(src, "inside")} {
		if err := os.Symlink(target, filepath.Join(src, name)); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(netman, "go.mod"), "module github.com/gucodero/netman\ngo 1.26.0\n")
	write(t, filepath.Join(src, "vendor/example.com/dep/data.txt"), "vendored data")
	write(t, filepath.Join(netman, "cmd/netman/data.txt"), "embedded data")
	const raw = "{ \"version\":1,\"module\":\"example.com/app\",\"package\":\"example.com/app/cmd/mcp\",\"mount\":\"/mcp\",\"operations\":[] }\n"
	inspector := filepath.Join(netman, "cmd/netman/main.go")
	const inspectorSource = `package main
import (
	_ "embed"
	"fmt"
	"os"
)

//go:embed data.txt
var data string

func main() {
	vendored, err := os.ReadFile("vendor/example.com/dep/data.txt")
	if data != "embedded data" || err != nil || string(vendored) != "vendored data" {
		panic("missing copied assets")
	}
	for _, name := range []string{".git", "outside-link"} {
		if _, err := os.Lstat(name); !os.IsNotExist(err) {
			panic(name + " was copied")
		}
	}
	if err := os.WriteFile("inside-link", []byte("modified in copy"), 0644); err != nil {
		panic(err)
	}
	if err := os.WriteFile("go.mod", []byte("modified in copy"), 0644); err != nil {
		panic(err)
	}
	%s
}
`
	write(t, inspector, strings.Replace(inspectorSource, "%s", "fmt.Print("+strconv.Quote(raw)+")", 1))
	manifest := filepath.Join(dir, "mcpman.yaml")
	write(t, manifest, "version: 1\nprojects:\n  - prefix: app\n    path: app\n    url: https://example.com/mcp\n")
	before := sourceHashes(t, src)
	for _, args := range [][]string{{"generate"}, {"generate", "-check"}} {
		runWant(t, dir, 0, "", args...)
		// Read the external symlink through the original project as part of the source comparison.
		if !maps.Equal(before, sourceHashes(t, src)) {
			t.Fatalf("%v changed the original source", args)
		}
	}
	alias := filepath.Join(t.TempDir(), "access")
	if err := os.Symlink(src, alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(alias, "cmd/mcp"), filepath.Join(src, "linked-package")); err != nil {
		t.Fatal(err)
	}
	write(t, manifest, string(read(t, manifest))+"    package: linked-package\n")
	runWant(t, dir, 0, "", "generate", "-check")
	if got := read(t, filepath.Join(dir, "catalogos/app.json")); string(got) != raw {
		t.Fatalf("catalog bytes = %q", got)
	}
	if lock := read(t, filepath.Join(dir, "mcpman.lock.json")); bytes.Contains(lock, []byte(`"tags"`)) {
		t.Fatalf("unexpected tags in lock: %s", lock)
	}
	bad := strings.Replace(raw, `"operations"`, `"Operations"`, 1)
	write(t, inspector, strings.Replace(inspectorSource, "%s", "fmt.Print("+strconv.Quote(bad)+")", 1))
	runWant(t, dir, 1, "MP004: project \"app\", catalog:", "generate")

	write(t, inspector, strings.Replace(inspectorSource, "%s", `fmt.Fprintln(os.Stderr, "\x1b[31mnetman: inspect failed\x1b[0m at https://example.test/mcp?token=fixture")
	os.Exit(7)`, 1))
	var stderr bytes.Buffer
	code := run(t.Context(), dir, []string{"generate"}, &stderr)
	diagnostic := stderr.String()
	if code != 1 ||
		!strings.Contains(diagnostic, "MP003: project \"app\", inspect: netman inspection failed:") ||
		!strings.Contains(diagnostic, "netman: inspect failed at <url>") ||
		strings.Contains(diagnostic, "\x1b") || strings.Contains(diagnostic, "token=fixture") {
		t.Fatalf("generate = %d, %q; want exit 1 with MP003 and sanitized netman diagnostic", code, diagnostic)
	}

	write(t, filepath.Join(src, "go.mod"), mod+"replace github.com/gucodero/netman => ../netman\n")
	runWant(t, dir, 1, "MP002: project \"app\", path: directory replacements", "generate")
}

func TestPackageSymlinkExitCode(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "app")
	outside := filepath.Join(dir, "outside")
	for _, path := range []string{src, outside} {
		if err := os.Mkdir(path, 0755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(src, "go.mod"), "module example.com/app\ngo 1.26.0\n")
	write(t, filepath.Join(outside, "main.go"), "package main\nfunc main() {}\n")
	for name, target := range map[string]string{
		"linked": outside, "dangling": "../unused",
		"alias": "hop/missing", "hop": "../outside", "broken": "internal-missing",
		"absolute-escape":  filepath.Join(src, "hop", "missing"),
		"absolute-missing": filepath.Join(src, "internal-missing", "mcp"),
	} {
		if err := os.Symlink(target, filepath.Join(src, name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, tt := range []struct {
		pkg, diagnostic string
		code            int
	}{
		{"linked", "MP001: project \"app\", package: package escapes", 2},
		{"linked/missing", "MP001: project \"app\", package: package escapes", 2},
		{"dangling", "MP001: project \"app\", package: package escapes", 2},
		{"alias", "MP001: project \"app\", package: package escapes", 2},
		{"absolute-escape", "MP001: project \"app\", package: package escapes", 2},
		{"absolute-missing", "MP002: project \"app\", package: cannot resolve", 1},
		{"broken", "MP002: project \"app\", package: cannot resolve", 1},
		{"missing", "MP002: project \"app\", package: cannot resolve", 1},
	} {
		write(t, filepath.Join(dir, "mcpman.yaml"), "version: 1\nprojects:\n  - prefix: app\n    path: app\n    url: https://example.com/mcp\n    package: "+tt.pkg+"\n")
		runWant(t, dir, tt.code, tt.diagnostic, "generate")
	}
}

func TestInvalidEndpointPortExitCode(t *testing.T) {
	dir := t.TempDir()
	for _, port := range []string{"", "0", "443:444", "65536", "9999999999999999999999", "-1", "abc"} {
		write(t, filepath.Join(dir, "mcpman.yaml"), "version: 1\nprojects:\n  - prefix: app\n    path: app\n    url: https://example.com:"+port+"/mcp\n")
		runWant(t, dir, 2, "MP001: project \"app\", url:", "generate")
	}
}

func runWant(t *testing.T, dir string, want int, msg string, args ...string) {
	t.Helper()
	runWantContext(t, t.Context(), dir, want, msg, args...)
}

func runWantContext(t *testing.T, ctx context.Context, dir string, want int, msg string, args ...string) {
	t.Helper()
	var stderr bytes.Buffer
	if code := run(ctx, dir, args, &stderr); code != want || !strings.Contains(stderr.String(), msg) {
		t.Fatalf("run(%v) = %d, %q; want %d with %q", args, code, stderr.String(), want, msg)
	}
}
