package generate

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"testing"
)

func TestLockAndOutputs(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	data := map[string][]byte{"a": []byte(testCatalog), "b": []byte("{\"version\":1}\n")}
	lock := lockFile{Version: 1, Projects: []lockedProject{
		{Prefix: "a", SHA256: digest(data["a"])},
		{Prefix: "b", SHA256: digest(data["b"])},
	}}
	run := func(check bool) error {
		t.Helper()
		src, err := json.MarshalIndent(lock, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		return checkOutputs(root, lock, data, append(src, '\n'), check)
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
	if got, err := root.ReadFile(catalogPath("a")); err != nil || !bytes.Equal(got, data["a"]) {
		t.Fatalf("catalog bytes including additive fields were changed: %v", err)
	}
	if err := root.WriteFile(catalogPath("a"), []byte("changed"), 0644); err != nil {
		t.Fatal(err)
	}
	drift(run(true))
	if got, err := root.ReadFile(catalogPath("a")); err != nil || string(got) != "changed" {
		t.Fatalf("check wrote output: %q, %v", got, err)
	}
	oldLock, err := root.ReadFile(lockName)
	if err != nil {
		t.Fatal(err)
	}
	assertOldLock := func() {
		t.Helper()
		if got, err := root.ReadFile(lockName); err != nil || !bytes.Equal(got, oldLock) {
			t.Fatalf("lock changed before publication: %q, %v", got, err)
		}
	}
	data["a"] = []byte("{\"version\":1,\"tools\":[]}\n")
	lock.Projects[0].SHA256 = digest(data["a"])
	drift(run(false))
	assertOldLock()
	if got, err := root.ReadFile(catalogPath("a")); err != nil || string(got) != "changed" {
		t.Fatalf("generate overwrote the changed catalog: %q, %v", got, err)
	}

	// Simulate an interruption after publishing a but before publishing the lock.
	if err := root.WriteFile(catalogPath("a"), data["a"], 0644); err != nil {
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

	if err := root.Remove(catalogPath("a")); err != nil {
		t.Fatal(err)
	}
	drift(run(true))
	if _, err := root.Lstat(catalogPath("a")); !os.IsNotExist(err) {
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
	if err := root.Remove(catalogPath("b")); err != nil {
		t.Fatal(err)
	}
	delete(data, "b")
	lock.Projects = lock.Projects[:1]
	drift(run(true))
	if err := run(false); err != nil {
		t.Fatal(err)
	}
	if _, err := root.Stat(catalogPath("b")); !os.IsNotExist(err) {
		t.Fatalf("obsolete output exists: %v", err)
	}
	if err := root.WriteFile(catalogPath("b"), []byte("foreign"), 0644); err != nil {
		t.Fatal(err)
	}
	drift(run(true))
	drift(run(false))
	if got, err := root.ReadFile(catalogPath("b")); err != nil || string(got) != "foreign" {
		t.Fatalf("foreign file changed: %q, %v", got, err)
	}

	data["b"] = obsoleteData
	lock.Projects = append(lock.Projects, obsolete)
	drift(run(false))
	if got, err := root.ReadFile(catalogPath("b")); err != nil || string(got) != "foreign" {
		t.Fatalf("generate overwrote the unowned catalog: %q, %v", got, err)
	}
	if err := root.WriteFile(catalogPath("b"), obsoleteData, 0644); err != nil {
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
	if _, err := root.Lstat(catalogPath("b")); !os.IsNotExist(err) {
		t.Fatalf("obsolete output exists: %v", err)
	}
}
