package cmd

// Test for `brokoli plugins package` (#1091): the CLI over PackageDir, plus the
// --verify smoke path. PackageDir itself is covered in pkg/plugins.

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/Tnsor-Labs/brokoli/pkg/plugins"
)

// stageHelloPy builds a staging directory (manifest.json + payload) from the
// plugins package testdata, one directory up from cmd.
func stageHelloPy(t *testing.T) string {
	t.Helper()
	staging := t.TempDir()
	src := filepath.Join("..", "pkg", "plugins", "testdata", "hello-py", "payload")
	if err := os.CopyFS(filepath.Join(staging, "payloads", "py"), os.DirFS(src)); err != nil {
		t.Fatalf("stage payload: %v", err)
	}
	m := plugins.Manifest{
		ProtocolVersion: 1,
		Name:            "hello-py",
		Version:         "0.1.0",
		NodeTypes: []plugins.NodeTypeDecl{
			{Type: "source_hello_py", Kind: plugins.KindSource, DisplayName: "Hello Py Source"},
		},
		Payloads: []plugins.Payload{{
			Runtime:    plugins.RuntimePython,
			OS:         "any",
			Arch:       "any",
			Path:       "payloads/py",
			Entrypoint: "main.py",
			Requires:   map[string]string{"python": ">=3.8"},
		}},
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

func TestRunPackageBuildsArchive(t *testing.T) {
	staging := stageHelloPy(t)
	out := filepath.Join(t.TempDir(), "hello.bkg")
	if err := runPackage(staging, out, false); err != nil {
		t.Fatalf("package: %v", err)
	}
	if fi, err := os.Stat(out); err != nil || fi.Size() == 0 {
		t.Fatalf("archive not written: err=%v", err)
	}
}

func TestRunPackageVerify(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not on PATH")
	}
	staging := stageHelloPy(t)
	out := filepath.Join(t.TempDir(), "hello.bkg")
	// A host that would not install the package still lets its author test it.
	plugins.Admission = func(string, *plugins.Manifest) error { return errors.New("not reviewed") }
	t.Cleanup(func() { plugins.Admission = nil })
	if err := runPackage(staging, out, true); err != nil {
		t.Fatalf("package --verify: %v", err)
	}
}
