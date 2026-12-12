package plugins

// Tests for PackageDir (#1091): the .bkg producer. Round-trips through
// InstallArchive (the consumer), proves reproducibility, and checks the
// staging validations.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// stageHelloPy writes a staging directory: a manifest.json (no sha256 — the
// packager fills it) plus the hello-py payload under payloads/py. Returns the
// staging dir.
func stageHelloPy(t *testing.T, mutate func(m *Manifest)) string {
	t.Helper()
	staging := t.TempDir()
	payloadDst := filepath.Join(staging, "payloads", "py")
	if err := copyTreeInternal(filepath.Join("testdata", "hello-py", "payload"), payloadDst); err != nil {
		t.Fatalf("stage payload: %v", err)
	}
	m := Manifest{
		ProtocolVersion: 1,
		Name:            "hello-py",
		Version:         "0.1.0",
		Description:     "hello",
		NodeTypes: []NodeTypeDecl{
			{Type: "source_hello_py", Kind: KindSource, DisplayName: "Hello Py Source"},
		},
		Payloads: []Payload{{
			Runtime:    RuntimePython,
			OS:         "any",
			Arch:       "any",
			Path:       "payloads/py",
			Entrypoint: "main.py",
			Requires:   map[string]string{"python": ">=3.8"},
		}},
	}
	if mutate != nil {
		mutate(&m)
	}
	b, err := json.MarshalIndent(&m, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staging, "manifest.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	return staging
}

func TestPackageDirRoundTrips(t *testing.T) {
	if !hasPython3(t) {
		t.Skip("python3 not on PATH")
	}
	staging := stageHelloPy(t, nil)
	out := filepath.Join(t.TempDir(), "hello.bkg")

	m, outPath, sha, err := PackageDir(staging, out)
	if err != nil {
		t.Fatalf("package: %v", err)
	}
	if outPath != out {
		t.Fatalf("outPath = %q, want %q", outPath, out)
	}
	if len(sha) != 64 {
		t.Fatalf("archive sha not 64 hex: %q", sha)
	}
	if len(m.Payloads[0].SHA256) != 64 {
		t.Fatalf("payload sha not filled: %q", m.Payloads[0].SHA256)
	}

	// The produced package installs through the normal consumer path, which
	// re-verifies the tree hash and runs spec.
	dest := t.TempDir()
	installed, err := InstallArchive(out, dest)
	if err != nil {
		t.Fatalf("install produced package: %v", err)
	}
	mgr, err := NewManager(dest)
	if err != nil {
		t.Fatal(err)
	}
	if !mgr.CanHandle("source_hello_py") {
		t.Fatal("packaged plugin's node type not registered after install")
	}
	runner := NewRunner(installed, 30*time.Second)
	if out, err := runner.Spec(context.Background()); err != nil || !strings.Contains(string(out), "hello-py") {
		t.Fatalf("spec after install: out=%s err=%v", out, err)
	}
}

func TestPackageDirDefaultsOutputName(t *testing.T) {
	staging := stageHelloPy(t, nil)
	t.Chdir(t.TempDir()) // auto-restored at test end

	_, outPath, _, err := PackageDir(staging, "")
	if err != nil {
		t.Fatalf("package: %v", err)
	}
	if outPath != "hello-py-0.1.0.bkg" {
		t.Fatalf("default out = %q, want hello-py-0.1.0.bkg", outPath)
	}
	if _, err := os.Stat(outPath); err != nil {
		t.Fatalf("default output not written: %v", err)
	}
}

func TestPackageDirIsReproducible(t *testing.T) {
	staging := stageHelloPy(t, nil)
	a := filepath.Join(t.TempDir(), "a.bkg")
	b := filepath.Join(t.TempDir(), "b.bkg")
	_, _, shaA, err := PackageDir(staging, a)
	if err != nil {
		t.Fatal(err)
	}
	_, _, shaB, err := PackageDir(staging, b)
	if err != nil {
		t.Fatal(err)
	}
	if shaA != shaB {
		t.Fatalf("archive digests differ across builds: %s vs %s", shaA, shaB)
	}
	ba, _ := os.ReadFile(a)
	bb, _ := os.ReadFile(b)
	if string(ba) != string(bb) {
		t.Fatalf("archive bytes differ across builds (%d vs %d)", len(ba), len(bb))
	}
}

func TestPackageDirRejectsMissingPayloadDir(t *testing.T) {
	staging := stageHelloPy(t, func(m *Manifest) { m.Payloads[0].Path = "payloads/nope" })
	_, _, _, err := PackageDir(staging, filepath.Join(t.TempDir(), "x.bkg"))
	if err == nil || !strings.Contains(err.Error(), "not found in staging") {
		t.Fatalf("want missing-dir error, got %v", err)
	}
}

func TestPackageDirRejectsMissingEntrypoint(t *testing.T) {
	staging := stageHelloPy(t, func(m *Manifest) { m.Payloads[0].Entrypoint = "ghost.py" })
	_, _, _, err := PackageDir(staging, filepath.Join(t.TempDir(), "x.bkg"))
	if err == nil || !strings.Contains(err.Error(), "entrypoint") {
		t.Fatalf("want missing-entrypoint error, got %v", err)
	}
}

func TestPackageDirRejectsBadManifest(t *testing.T) {
	// No node types -> manifest validation must fail.
	staging := stageHelloPy(t, func(m *Manifest) { m.NodeTypes = nil })
	_, _, _, err := PackageDir(staging, filepath.Join(t.TempDir(), "x.bkg"))
	if err == nil || !strings.Contains(err.Error(), "node types") {
		t.Fatalf("want manifest validation error, got %v", err)
	}
}
