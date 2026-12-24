package plugins

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// writePlugin writes a shell plugin whose source emits the contents of a
// file of its own, read only once the file at the config's "until" exists:
// a plugin that opens its files while it runs.
func writePlugin(t *testing.T, name, version string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("needs a POSIX shell")
	}
	dir := t.TempDir()
	script := fmt.Sprintf(`#!/bin/sh
here=$(dirname "$0")
case "$1" in
spec) echo '{"name":"%s","version":"%s"}' ;;
read)
  touch "$PLUGIN_TEST_DIR/started"
  while [ ! -e "$PLUGIN_TEST_DIR/go" ]; do sleep 0.02; done
  echo "{\"type\":\"record\",\"data\":{\"version\":\"$(cat "$here/lib/version")\"}}" ;;
esac
`, name, version)
	for path, f := range map[string]struct {
		text string
		mode os.FileMode
	}{
		"plugin.sh":   {script, 0o755},
		"lib/version": {version, 0o644},
		"manifest.json": {fmt.Sprintf(`{"protocol_version":1,"name":%q,"version":%q,"binary":"./plugin.sh",
			"node_types":[{"type":"source_%s","kind":"source"}]}`, name, version, name), 0o644},
	} {
		path = filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(f.text), f.mode); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func mustInstall(t *testing.T, root, version string) *Manifest {
	t.Helper()
	return mustInstallFrom(t, writePlugin(t, "echo", version), root)
}

func loadManager(t *testing.T, root string) *Manager {
	t.Helper()
	mgr, err := NewManager(root)
	if err != nil {
		t.Fatal(err)
	}
	return mgr
}

// activeVersion is what a server starting now would run, and would roll
// back to.
func activeVersion(t *testing.T, root string) string {
	t.Helper()
	mgr := loadManager(t, root)
	out := "none"
	if m := mgr.Get("echo"); m != nil {
		out = m.Version
		if got := mgr.Resolve("source_echo"); got != m {
			t.Errorf("the node type resolves to %v, not the active version", got)
		}
	}
	if p := mgr.Previous("echo"); p != nil {
		out += " after " + p.Version
	}
	return out
}

func TestUpgradeAndRollback(t *testing.T) {
	root := t.TempDir()
	for _, step := range []struct {
		do   func()
		want string
	}{
		{func() { mustInstall(t, root, "1") }, "1"},
		{func() { mustInstall(t, root, "2") }, "2 after 1"},
		{func() { _, _ = Rollback(root, "echo") }, "1 after 2"},
		{func() { _, _ = Rollback(root, "echo") }, "2 after 1"},
		{func() { mustInstall(t, root, "3") }, "3 after 2"},
	} {
		step.do()
		if got := activeVersion(t, root); got != step.want {
			t.Fatalf("active %q, want %q", got, step.want)
		}
	}
	entries, _ := os.ReadDir(root)
	if len(entries) != keepVersions {
		t.Errorf("%d directories left, want %d: %v", len(entries), keepVersions, entries)
	}

	if err := loadManager(t, root).Remove("echo"); err != nil {
		t.Fatal(err)
	}
	if entries, _ = os.ReadDir(root); len(entries) != 0 {
		t.Errorf("removed, but left %v", entries)
	}
}

func TestRollbackNeedsAPreviousVersion(t *testing.T) {
	root := t.TempDir()
	if _, err := Rollback(root, "echo"); !errors.Is(err, ErrNoPreviousVersion) {
		t.Errorf("not installed: %v", err)
	}
	mustInstall(t, root, "1")
	if _, err := Rollback(root, "echo"); !errors.Is(err, ErrNoPreviousVersion) {
		t.Errorf("never upgraded: %v", err)
	}
	if got := activeVersion(t, root); got != "1" {
		t.Errorf("active %q", got)
	}
}

// An upgrade that fails at any check leaves the working version, and
// nothing else, behind.
func TestAFailedUpgradeChangesNothing(t *testing.T) {
	root := t.TempDir()
	mustInstall(t, root, "1")
	broken := map[string]func(dir string){
		"spec disagrees": func(dir string) {
			_ = os.WriteFile(filepath.Join(dir, "plugin.sh"), []byte("#!/bin/sh\necho '{\"name\":\"echo\",\"version\":\"9\"}'\n"), 0o755)
		},
		"does not start": func(dir string) { _ = os.Remove(filepath.Join(dir, "plugin.sh")) },
		"bad manifest":   func(dir string) { _ = os.WriteFile(filepath.Join(dir, "manifest.json"), []byte("{"), 0o644) },
		"unreadable":     func(dir string) { _ = os.Symlink("nowhere", filepath.Join(dir, "lib", "gone")) },
	}
	for name, breakIt := range broken {
		dir := writePlugin(t, "echo", "2")
		breakIt(dir)
		if _, err := InstallDirectory(dir, root); err == nil {
			t.Errorf("%s: installed", name)
		}
		if got := activeVersion(t, root); got != "1" {
			t.Errorf("%s: active %q, want 1", name, got)
		}
		if entries, _ := os.ReadDir(root); len(entries) != 1 {
			t.Errorf("%s: left %v", name, entries)
		}
	}
}

// An archive goes through the same steps, and the one that is active
// already is not installed again: that would make it its own previous
// version and lose the real one.
func TestArchiveUpgrade(t *testing.T) {
	if !hasPython3(t) {
		t.Skip("python3 not on PATH")
	}
	root := t.TempDir()
	first := buildArchive(t, helloPyEntries(t, nil))
	installed, err := InstallArchive(first, root)
	if err != nil {
		t.Fatal(err)
	}
	if _, sha, ok := SourceArchivePath(installed.Dir()); !ok || sha == "" {
		t.Error("the archive was not kept")
	}
	again, err := InstallArchive(first, root)
	if err != nil || again.Dir() != installed.Dir() {
		t.Errorf("the same archive: %v, %v", again, err)
	}
	second := buildArchive(t, helloPyEntries(t, func(m *Manifest) { m.Description = "repackaged" }))
	upgraded, err := InstallArchive(second, root)
	if err != nil || upgraded.Dir() == installed.Dir() {
		t.Fatalf("another archive: %v, %v", upgraded, err)
	}
	tampered := helloPyEntries(t, nil)
	tampered["payload/main.py"] += "\n# changed\n"
	if _, err := InstallArchive(buildArchive(t, tampered), root); err == nil {
		t.Error("a tampered upgrade was installed")
	}
	if got := loadManager(t, root).Get("hello-py"); got.Description != "repackaged" {
		t.Errorf("active: %+v", got)
	}
}

// A damaged active version falls back to the one before it, and the next
// install is not put in its way.
func TestADamagedUpgradeFallsBack(t *testing.T) {
	root := t.TempDir()
	mustInstall(t, root, "1")
	two := mustInstall(t, root, "2")
	if err := os.WriteFile(filepath.Join(two.Dir(), "manifest.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := activeVersion(t, root); got != "1" {
		t.Fatalf("active %q, want 1", got)
	}
	mustInstall(t, root, "3")
	if got := activeVersion(t, root); got != "3 after 1" {
		t.Errorf("active %q, want 3 after 1", got)
	}
}

// A plugin copied by hand may be in a directory of any name. An install of
// it is an upgrade all the same.
func TestUpgradeOfAHandCopiedPlugin(t *testing.T) {
	root := t.TempDir()
	if err := copyTree(writePlugin(t, "echo", "1"), filepath.Join(root, "my-echo")); err != nil {
		t.Fatal(err)
	}
	mustInstall(t, root, "2")
	if got := activeVersion(t, root); got != "2 after 1" {
		t.Errorf("active %q, want 2 after 1", got)
	}
}

// A plugin running when it is upgraded and rolled back finishes with its
// own files, and the next one uses the new.
func TestARunningPluginKeepsItsFiles(t *testing.T) {
	root, signals := t.TempDir(), t.TempDir()
	t.Setenv("PLUGIN_TEST_DIR", signals)
	t.Setenv("BROKOLI_PLUGIN_PASS_ENV", "PLUGIN_TEST_DIR")
	mustInstall(t, root, "1")
	mgr := loadManager(t, root)
	read := func() (string, error) {
		res, err := mgr.Execute(extensions.ExecutionContext{NodeType: "source_echo", Config: map[string]any{"stream": "s"}})
		if err != nil {
			return "", err
		}
		return fmt.Sprint(res.OutputData.(*common.DataSet).Rows[0]["version"]), nil
	}
	type answer struct {
		version string
		err     error
	}
	done := make(chan answer, 1)
	go func() {
		v, err := read()
		done <- answer{v, err}
	}()
	for deadline := time.Now().Add(20 * time.Second); !exists(filepath.Join(signals, "started")); {
		if time.Now().After(deadline) {
			t.Fatal("the plugin did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	mustInstall(t, root, "2")
	if _, err := Rollback(root, "echo"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(signals, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := <-done; got.err != nil || got.version != "1" {
		t.Errorf("the running plugin answered %q, %v", got.version, got.err)
	}

	// This manager still knows only the first install. Two more upgrades
	// from elsewhere delete it, and the next run finds the active one.
	mustInstall(t, root, "3")
	mustInstall(t, root, "4")
	if got, err := read(); err != nil || got != "4" {
		t.Errorf("after its version was deleted: %q, %v", got, err)
	}
}

func TestInstallKeepsPermissions(t *testing.T) {
	root := t.TempDir()
	src := writePlugin(t, "echo", "1")
	if err := os.Chmod(src, 0o755); err != nil {
		t.Fatal(err)
	}
	m := mustInstallFrom(t, src, root)
	for path, want := range map[string]os.FileMode{".": 0o755, "plugin.sh": 0o755, "manifest.json": 0o644} {
		info, err := os.Stat(filepath.Join(m.Dir(), path))
		if err != nil || info.Mode().Perm() != want {
			t.Errorf("%s: %v %v, want %v", path, info.Mode(), err, want)
		}
	}
	if strings.Contains(filepath.Base(m.Dir()), "@") {
		t.Errorf("the first install is at %s", m.Dir())
	}
}

func mustInstallFrom(t *testing.T, src, root string) *Manifest {
	t.Helper()
	m, err := InstallDirectory(src, root)
	if err != nil {
		t.Fatal(err)
	}
	return m
}
