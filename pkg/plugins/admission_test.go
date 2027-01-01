package plugins

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// admission sets Admission for a test.
func admission(t *testing.T, f func(src string, m *Manifest) error) {
	t.Helper()
	Admission = f
	t.Cleanup(func() { Admission = nil })
}

func TestARefusedDirectoryIsNeverRun(t *testing.T) {
	root, ran := t.TempDir(), filepath.Join(t.TempDir(), "ran")
	mustInstall(t, root, "1")
	src := writePlugin(t, "echo", "2")
	script, err := os.ReadFile(filepath.Join(src, "plugin.sh"))
	if err != nil {
		t.Fatal(err)
	}
	script = append([]byte("#!/bin/sh\ntouch "+ran+"\n"), script...)
	if err := os.WriteFile(filepath.Join(src, "plugin.sh"), script, 0o755); err != nil {
		t.Fatal(err)
	}

	unknown := errors.New("nobody vouches for it")
	admission(t, func(dir string, m *Manifest) error {
		if dir == src || m.Version != "2" {
			t.Errorf("asked about %s of %s, want the copy that would be installed", m.Version, dir)
		}
		return unknown
	})
	if _, err := InstallDirectory(src, root); !errors.Is(err, ErrNotAdmitted) || !errors.Is(err, unknown) {
		t.Errorf("install: %v", err)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("the refused plugin ran")
	}
	if got := activeVersion(t, root); got != "1" {
		t.Errorf("active %q, want 1", got)
	}

	Admission = nil
	if _, err := InstallDirectory(src, root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(ran); err != nil {
		t.Error("an admitted plugin is asked for its spec, which this test relies on")
	}

	// What a rollback returns to was admitted when it was installed.
	admission(t, func(string, *Manifest) error { return unknown })
	if _, err := Rollback(root, "echo"); err != nil {
		t.Errorf("rollback: %v", err)
	}
}

func TestARefusedArchiveIsNotInstalled(t *testing.T) {
	if !hasPython3(t) {
		t.Skip("python3 not on PATH")
	}
	root, archive := t.TempDir(), buildArchive(t, helloPyEntries(t, nil))
	admission(t, func(src string, m *Manifest) error {
		if src != archive || m.Name != "hello-py" {
			t.Errorf("asked about %s from %s", m.Name, src)
		}
		return errors.New("no")
	})
	if _, err := InstallArchive(archive, root); !errors.Is(err, ErrNotAdmitted) {
		t.Errorf("install: %v", err)
	}
	if left, _ := os.ReadDir(root); len(left) != 0 {
		t.Errorf("the refusal left %v", left)
	}
}
