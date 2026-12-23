//go:build !windows

package plugins

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A stderr line too long to log must not stop the read: nobody else empties
// the pipe, so the plugin blocked on it until its time ran out.
func TestAPluginMayWriteAVeryLongStderrLine(t *testing.T) {
	dir := t.TempDir()
	script := `#!/bin/sh
head -c 3000000 /dev/zero | tr '\0' x >&2
echo '{"type":"record","data":{"id":1}}'
`
	manifest, err := os.ReadFile(filepath.Join("testdata", "slow-plugin", "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string][]byte{"manifest.json": manifest, "bin": []byte(script)} {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	man, err := LoadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	runner := NewRunner(man, 10*time.Second)
	var logs []string
	runner.LogHandler = func(_ LogLevel, msg string) { logs = append(logs, msg) }

	res, err := runner.Read(context.Background(), Config{}, "s", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Records) != 1 {
		t.Errorf("%d records, want 1", len(res.Records))
	}
	if len(logs) != 1 || !strings.Contains(logs[0], "not logged") {
		t.Errorf("logs = %.200q, want one saying the rest is not logged", logs)
	}
}
