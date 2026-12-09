package generate

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/gucodero/mcpman/internal/pinned"
)

func TestGeneratedTables(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	data := map[string][]byte{"app": []byte(testCatalog)}
	lock := pinned.Lock{Version: 1, Projects: []pinned.Project{{Prefix: "app", SHA256: pinned.Digest(data["app"])}}}
	render := func() []byte {
		t.Helper()
		src, err := renderProgram(lock, data)
		if err != nil {
			t.Fatal(err)
		}
		return src
	}
	src := render()
	if !bytes.HasPrefix(src, []byte(programHeader)) ||
		!bytes.Contains(src, []byte(`{Kind: "tool", ID: "APIRead", Name: "read", URI: ""}`)) ||
		!bytes.Contains(src, []byte(`URI: "test://example/items/{id}"`)) {
		t.Fatalf("tablas generadas inesperadas:\n%s", src)
	}
	var c catalog
	if err := json.Unmarshal(data["app"], &c); err != nil {
		t.Fatal(err)
	}
	c.Operations[0], c.Operations[3] = c.Operations[3], c.Operations[0]
	data["app"], err = json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(src, render()) {
		t.Fatal("el orden de inspección cambió las tablas")
	}
	data["app"] = []byte(testCatalog)
	lock.GeneratedSHA256 = pinned.Digest(src)
	run := func(check bool) error {
		t.Helper()
		encoded, err := json.Marshal(lock)
		if err != nil {
			t.Fatal(err)
		}
		return checkOutputs(root, lock, data, encoded, check, src)
	}
	wantMP005 := func(err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "MP005") {
			t.Fatalf("se esperaba MP005: %v", err)
		}
	}
	if err := run(false); err != nil {
		t.Fatal(err)
	}
	if err := run(true); err != nil {
		t.Fatal(err)
	}
	if err := root.Remove(pinned.ProgramPath); err != nil {
		t.Fatal(err)
	}
	wantMP005(run(true))
	if err := run(false); err != nil {
		t.Fatal(err)
	}
	if err := root.WriteFile(pinned.ProgramPath, []byte(programHeader+"// cambio local"), 0644); err != nil {
		t.Fatal(err)
	}
	wantMP005(run(true))
	wantMP005(run(false))
}

func TestInitRejectsOccupiedDestination(t *testing.T) {
	dir := t.TempDir()
	if err := Init(t.Context(), dir, "example.com/proxy"); err != nil {
		t.Fatal(err)
	}
	if err := Init(t.Context(), dir, "example.com/proxy"); err == nil || !strings.Contains(err.Error(), "MP001") {
		t.Fatalf("destino ocupado: %v", err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	mod, err := root.ReadFile("go.mod")
	if err != nil || !strings.Contains(string(mod), "github.com/modelcontextprotocol/go-sdk v1.9.0") {
		t.Fatalf("go.mod: %s %v", mod, err)
	}
}
