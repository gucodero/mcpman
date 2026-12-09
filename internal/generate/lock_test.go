package generate

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/gucodero/mcpman/internal/pinned"
)

func TestCheckOutputsRejectsUppercaseLockHashes(t *testing.T) {
	for _, field := range []string{"catalog", "program"} {
		t.Run(field, func(t *testing.T) {
			root, err := os.OpenRoot(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()

			program := []byte("package main\n")
			catalogs := map[string][]byte{"a": []byte(testCatalog)}
			lock := pinned.Lock{
				Version:         pinned.Version,
				GeneratedSHA256: pinned.Digest(program),
				Projects:        []pinned.Project{{Prefix: "a", SHA256: pinned.Digest(catalogs["a"])}},
			}
			encoded, err := json.Marshal(lock)
			if err != nil {
				t.Fatal(err)
			}
			if err := checkOutputs(root, lock, catalogs, encoded, false, program); err != nil {
				t.Fatal(err)
			}
			if _, _, err := pinned.Verify(root.FS()); err != nil {
				t.Fatal(err)
			}

			if field == "catalog" {
				lock.Projects[0].SHA256 = strings.ToUpper(lock.Projects[0].SHA256)
			} else {
				lock.GeneratedSHA256 = strings.ToUpper(lock.GeneratedSHA256)
			}
			invalid, err := json.Marshal(lock)
			if err != nil {
				t.Fatal(err)
			}
			if err := root.WriteFile(pinned.LockPath, invalid, 0644); err != nil {
				t.Fatal(err)
			}
			if _, err := pinned.Decode(invalid); err == nil {
				t.Fatal("Decode accepted an uppercase digest")
			}
			if _, _, err := pinned.Verify(root.FS()); err == nil {
				t.Fatal("Verify accepted an uppercase digest")
			}

			catalogs["a"] = []byte("{\"version\":1}\n")
			lock.Projects[0].SHA256 = pinned.Digest(catalogs["a"])
			lock.GeneratedSHA256 = pinned.Digest(program)
			encoded, err = json.Marshal(lock)
			if err != nil {
				t.Fatal(err)
			}
			var diag *Diagnostic
			if err := checkOutputs(root, lock, catalogs, encoded, false, program); !errors.As(err, &diag) || diag.Code != "MP005" {
				t.Fatalf("expected MP005, got %v", err)
			}
			if got, err := root.ReadFile(pinned.CatalogPath("a")); err != nil || string(got) != testCatalog {
				t.Fatalf("catalog changed with an invalid lock: %q, %v", got, err)
			}
		})
	}
}

func TestLockAndOutputs(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	data := map[string][]byte{"a": []byte(testCatalog), "b": []byte("{\"version\":1}\n")}
	lock := pinned.Lock{Version: 1, Projects: []pinned.Project{
		{Prefix: "a", SHA256: pinned.Digest(data["a"])},
		{Prefix: "b", SHA256: pinned.Digest(data["b"])},
	}}
	run := func(check bool) error {
		t.Helper()
		src, err := json.MarshalIndent(lock, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		return checkOutputs(root, lock, data, append(src, '\n'), check, nil)
	}
	drift := func(err error) {
		t.Helper()
		var diag *Diagnostic
		if !errors.As(err, &diag) || diag.Code != "MP005" {
			t.Fatalf("expected MP005, got %v", err)
		}
	}
	drift(run(true))
	if _, err := root.Stat("catalogos"); !os.IsNotExist(err) {
		t.Fatalf("check created catalogos: %v", err)
	}
	if err := run(false); err != nil {
		t.Fatal(err)
	}
	if err := run(true); err != nil {
		t.Fatal(err)
	}
	if got, err := root.ReadFile(pinned.CatalogPath("a")); err != nil || !bytes.Equal(got, data["a"]) {
		t.Fatalf("catalog bytes including additive fields were changed: %v", err)
	}
	if err := root.WriteFile(pinned.CatalogPath("a"), []byte("changed"), 0644); err != nil {
		t.Fatal(err)
	}
	drift(run(true))
	if got, err := root.ReadFile(pinned.CatalogPath("a")); err != nil || string(got) != "changed" {
		t.Fatalf("check wrote output: %q, %v", got, err)
	}
	oldLock, err := root.ReadFile(pinned.LockPath)
	if err != nil {
		t.Fatal(err)
	}
	assertOldLock := func() {
		t.Helper()
		if got, err := root.ReadFile(pinned.LockPath); err != nil || !bytes.Equal(got, oldLock) {
			t.Fatalf("lock changed before publication: %q, %v", got, err)
		}
	}
	data["a"] = []byte("{\"version\":1,\"tools\":[]}\n")
	lock.Projects[0].SHA256 = pinned.Digest(data["a"])
	drift(run(false))
	assertOldLock()
	if got, err := root.ReadFile(pinned.CatalogPath("a")); err != nil || string(got) != "changed" {
		t.Fatalf("generate overwrote the changed catalog: %q, %v", got, err)
	}

	// Simulate an interruption after publishing a but before publishing the lock.
	if err := root.WriteFile(pinned.CatalogPath("a"), data["a"], 0644); err != nil {
		t.Fatal(err)
	}
	drift(run(true))
	assertOldLock()
	if err := run(false); err != nil {
		t.Fatal(err)
	}
	if err := run(true); err != nil {
		t.Fatal(err)
	}

	if err := root.Remove(pinned.CatalogPath("a")); err != nil {
		t.Fatal(err)
	}
	drift(run(true))
	if _, err := root.Lstat(pinned.CatalogPath("a")); !os.IsNotExist(err) {
		t.Fatalf("check restored the missing catalog: %v", err)
	}
	if err := run(false); err != nil {
		t.Fatal(err)
	}
	if err := run(true); err != nil {
		t.Fatal(err)
	}

	// Simulate an interruption after removing b but before publishing the lock.
	obsolete := lock.Projects[1]
	obsoleteData := data["b"]
	if err := root.Remove(pinned.CatalogPath("b")); err != nil {
		t.Fatal(err)
	}
	delete(data, "b")
	lock.Projects = lock.Projects[:1]
	drift(run(true))
	if err := run(false); err != nil {
		t.Fatal(err)
	}
	if _, err := root.Stat(pinned.CatalogPath("b")); !os.IsNotExist(err) {
		t.Fatalf("obsolete output exists: %v", err)
	}
	if err := root.WriteFile(pinned.CatalogPath("b"), []byte("foreign"), 0644); err != nil {
		t.Fatal(err)
	}
	drift(run(true))
	drift(run(false))
	if got, err := root.ReadFile(pinned.CatalogPath("b")); err != nil || string(got) != "foreign" {
		t.Fatalf("foreign file changed: %q, %v", got, err)
	}

	data["b"] = obsoleteData
	lock.Projects = append(lock.Projects, obsolete)
	drift(run(false))
	if got, err := root.ReadFile(pinned.CatalogPath("b")); err != nil || string(got) != "foreign" {
		t.Fatalf("generate overwrote the unowned catalog: %q, %v", got, err)
	}
	if err := root.WriteFile(pinned.CatalogPath("b"), obsoleteData, 0644); err != nil {
		t.Fatal(err)
	}
	if err := run(false); err != nil {
		t.Fatal(err)
	}
	if err := run(true); err != nil {
		t.Fatal(err)
	}
	delete(data, "b")
	lock.Projects = lock.Projects[:1]
	if err := run(false); err != nil {
		t.Fatal(err)
	}
	if _, err := root.Lstat(pinned.CatalogPath("b")); !os.IsNotExist(err) {
		t.Fatalf("obsolete output exists: %v", err)
	}
}
