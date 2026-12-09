package generate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gucodero/mcpman/internal/pinned"
	"golang.org/x/mod/module"
	"golang.org/x/mod/zip"
)

func TestPublishedSource(t *testing.T) {
	dir := t.TempDir()
	g, err := newGoRunner(dir)
	if err != nil {
		t.Fatal(err)
	}
	proxy := filepath.Join(dir, "proxy")
	proxyURL := url.URL{Scheme: "file", Path: proxy}
	g.env = append(g.env, "GOPROXY="+proxyURL.String(), "GOSUMDB=off",
		"GOFLAGS=-mod=readonly -modcacherw", "GOMODCACHE="+filepath.Join(dir, "cache"))

	const netmanVersion = "v0.13.0"
	const remoteModule = "example.com/app"
	fakeNetman := `package main

import (
	"fmt"
	"os"
	"path/filepath"
)

func main() {
	if len(os.Args) != 4 || os.Args[1] != "mcp" || os.Args[2] != "inspect" ||
		os.Args[3] != "./cmd/mcp" || os.Getenv("GOWORK") != "off" {
		os.Exit(2)
	}
	dir, err := os.Getwd()
	if err != nil || filepath.Dir(dir) != os.Getenv("GOPATH") {
		os.Exit(3)
	}
	fmt.Println(` + fmt.Sprintf("%q", testCatalog) + `)
}
`
	publishFixture(t, proxy, netmanModule, netmanVersion, map[string]string{
		"go.mod":             "module " + netmanModule + "\n\ngo 1.26.0\n",
		"cmd/netman/main.go": fakeNetman,
	})
	dependency, err := g.getModule(t.Context(), dir, "mod", "download", "-json", netmanModule+"@"+netmanVersion)
	if err != nil {
		t.Fatal(err)
	}
	const remoteVersion = "v1.2.3"
	moduleFile := "module " + remoteModule + "\n\ngo 1.26.0\n\nrequire " + netmanModule + " " + netmanVersion + "\n"
	publishFixture(t, proxy, remoteModule, remoteVersion, map[string]string{
		"go.mod":          moduleFile,
		"go.sum":          fmt.Sprintf("%s %s %s\n%s %s/go.mod %s\n", netmanModule, netmanVersion, dependency.Sum, netmanModule, netmanVersion, dependency.GoModSum),
		"cmd/mcp/main.go": "package main\n\nfunc main() {}\n",
	})
	manifest := localManifest + "    module: " + remoteModule + "@" + remoteVersion + "\n"
	projects, err := parseManifest(strings.NewReader(manifest))
	if err != nil {
		t.Fatal(err)
	}
	p := projects[0]
	p.path = ""
	entry, catalog, err := g.inspect(t.Context(), dir, p, false, "go1.26.4", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if entry.Source.Module != remoteModule || entry.Source.Version != remoteVersion || entry.Source.Path != "" ||
		entry.Source.Sum == "" || entry.Source.GoModSum == "" || entry.Netman.Version != netmanVersion ||
		entry.SHA256 != pinned.Digest(catalog) || string(catalog) != testCatalog+"\n" {
		t.Fatalf("unexpected published provenance or catalog: %+v", entry)
	}

	assertNoModuleCopies(t, g)

	for i, replacement := range []string{
		netmanModule + " => ../other",
		"example.com/unrelated => ./inside",
	} {
		rejectedVersion := fmt.Sprintf("v1.2.%d", i+4)
		files := map[string]string{
			"go.mod":          moduleFile + "replace " + replacement + "\n",
			"cmd/mcp/main.go": "package main\nfunc main() {}\n",
		}
		publishFixture(t, proxy, remoteModule, rejectedVersion, files)
		rejected := p
		rejected.version = rejectedVersion
		var diag *Diagnostic
		if _, _, err := g.inspect(t.Context(), dir, rejected, false, "go1.26.4", io.Discard); !errors.As(err, &diag) ||
			diag.Code != "MP002" || !strings.Contains(diag.Message, "module: directory replacements") {
			t.Fatalf("expected rejection before resolving dependencies or inspecting %q: %v", replacement, err)
		}
	}

	p.path = "working"
	writeFixture(t, filepath.Join(dir, p.path, "go.mod"), moduleFile)
	if selected, _, err := g.inspect(t.Context(), dir, p, true, "go1.26.4", io.Discard); err != nil || selected.Source != entry.Source {
		t.Fatalf("remote selection = %+v, %v", selected, err)
	}
	var diag *Diagnostic
	if _, _, err := g.inspect(t.Context(), dir, p, false, "go1.26.4", io.Discard); !errors.As(err, &diag) || diag.Code != "MP002" {
		t.Fatalf("expected local package error, got %v", err)
	}
}

func TestModuleCopyLimitAndCleanup(t *testing.T) {
	dir := t.TempDir()
	g, err := newGoRunner(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(dir, "app/go.mod"), "module example.com/app\ngo 1.26.0\n")
	writeFixture(t, filepath.Join(dir, "app/cmd/mcp/main.go"), "package main\nfunc main() {}\n")
	// This sparse file fits on its own but exceeds the aggregate limit.
	big := filepath.Join(dir, "app/z-large")
	writeFixture(t, big, "")
	if err := os.Truncate(big, maxModuleCopyBytes); err != nil {
		t.Fatal(err)
	}
	projects, err := parseManifest(strings.NewReader(strings.Replace(localManifest, "../pedidos", "app", 1)))
	if err != nil {
		t.Fatal(err)
	}
	var diag *Diagnostic
	if _, _, err := g.inspect(t.Context(), dir, projects[0], false, "go1.26.4", io.Discard); !errors.As(err, &diag) ||
		diag.Code != "MP002" || !strings.Contains(diag.Message, "module copy exceeds 512 MiB") {
		t.Fatalf("expected MP002 for copy limit, got %v", err)
	}
	assertNoModuleCopies(t, g)
}

func assertNoModuleCopies(t *testing.T, g goRunner) {
	t.Helper()
	copies, err := filepath.Glob(filepath.Join(g.temp, "module-*"))
	if err != nil || len(copies) != 0 {
		t.Fatalf("module copies after inspection: %v, %v", copies, err)
	}
}

func TestModuleCopyCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	src, dest := t.TempDir(), t.TempDir()
	writeFixture(t, filepath.Join(src, "main.go"), "package main\n")
	if err := copyModule(ctx, src, dest); !errors.Is(err, context.Canceled) {
		t.Fatalf("copy with canceled context: %v", err)
	}
	reader := moduleCopyReader{ctx, strings.NewReader("data")}
	if n, err := reader.Read(make([]byte, 4)); n != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("read with canceled context: %d, %v", n, err)
	}
}

func publishFixture(t *testing.T, proxy, path, version string, files map[string]string) {
	t.Helper()
	src := t.TempDir()
	for name, data := range files {
		writeFixture(t, filepath.Join(src, name), data)
	}
	versionBase := filepath.Join(proxy, path, "@v", version)
	writeFixture(t, versionBase+".mod", files["go.mod"])
	writeFixture(t, versionBase+".info", fmt.Sprintf(`{"Version":%q,"Time":%q}`, version, time.Unix(0, 0).UTC().Format(time.RFC3339)))
	f, err := os.Create(versionBase + ".zip")
	if err != nil {
		t.Fatal(err)
	}
	err = zip.CreateFromDir(f, module.Version{Path: path, Version: version}, src)
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("create module zip: %v, %v", err, closeErr)
	}
}

func writeFixture(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0644); err != nil {
		t.Fatal(err)
	}
}
