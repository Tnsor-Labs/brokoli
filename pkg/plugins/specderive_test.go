package plugins

// Tests for RunPayloadSpec (#1091): running an uninstalled payload's spec so
// the build CI can derive node types from the plugin itself.

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunPayloadSpecDerivesNodeTypes(t *testing.T) {
	if !hasPython3(t) {
		t.Skip("python3 not on PATH")
	}
	payloadDir := filepath.Join("testdata", "hello-py", "payload")
	out, err := RunPayloadSpec(context.Background(), payloadDir, RuntimePython, "main.py", nil, map[string]string{"python": ">=3.8"})
	if err != nil {
		t.Fatalf("run spec: %v", err)
	}
	var spec struct {
		Name      string `json:"name"`
		NodeTypes []struct {
			Type string `json:"type"`
		} `json:"node_types"`
	}
	if err := json.Unmarshal(out, &spec); err != nil {
		t.Fatalf("spec output not JSON: %v\n%s", err, out)
	}
	if spec.Name != "hello-py" {
		t.Fatalf("spec name = %q, want hello-py", spec.Name)
	}
	found := false
	for _, nt := range spec.NodeTypes {
		if nt.Type == "source_hello_py" {
			found = true
		}
	}
	if !found {
		t.Fatalf("derived node types missing source_hello_py: %s", out)
	}
}

func TestRunPayloadSpecRejectsUnknownRuntime(t *testing.T) {
	_, err := RunPayloadSpec(context.Background(), t.TempDir(), "rust", "main", nil, nil)
	if err == nil || !strings.Contains(err.Error(), "unknown runtime") {
		t.Fatalf("want unknown-runtime error, got %v", err)
	}
}

func TestRunPayloadSpecRequiresEntrypoint(t *testing.T) {
	_, err := RunPayloadSpec(context.Background(), t.TempDir(), RuntimePython, "", nil, nil)
	if err == nil || !strings.Contains(err.Error(), "entrypoint") {
		t.Fatalf("want entrypoint-required error, got %v", err)
	}
}
