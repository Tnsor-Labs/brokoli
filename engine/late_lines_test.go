package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
)

// A plugin that is told to stop says so with its token in the line, after
// the run was reported as cancelled.
func TestWhatAPluginSaysAfterACancelIsMasked(t *testing.T) {
	const token = "late-s3cret-value"
	f := newSourceFixture(t, false, "a")
	f.eng.VarStore = NewVarStoreAdapter(f.st, nil)
	if err := f.st.SetVariable(&models.Variable{Key: "token", Value: token, Type: models.VarTypeSecret}); err != nil {
		t.Fatal(err)
	}
	reading := filepath.Join(f.src, "reading")
	bins, err := filepath.Glob(filepath.Join(filepath.Dir(f.src), "*", "units", "bin"))
	if err != nil || len(bins) != 1 {
		t.Fatalf("plugin at %v, %v", bins, err)
	}
	if err := os.WriteFile(bins[0], []byte(`#!/bin/sh
read -r params
token=$(echo "$params" | sed -n 's/.*"token":"\([^"]*\)".*/\1/p')
trap 'sleep 1; echo "closing the session of $token" >&2; exit 1' TERM
touch '`+reading+`'
while true; do sleep 0.05; done
`), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := f.st.CreatePipeline(f.pipeline(map[string]any{"token": "${var.token}"})); err != nil {
		t.Fatal(err)
	}
	id, err := f.eng.RunPipelineAsync("units")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the plugin to read", func() bool { _, err := os.Stat(reading); return err == nil })
	if err := f.eng.CancelRun(id); err != nil {
		t.Fatal(err)
	}
	if run := waitForRun(t, f.st, id); run.Status != models.RunStatusCancelled {
		t.Fatalf("run %s", run.Status)
	}
	const said = "closing the session of "
	if strings.Contains(messages(t, f.st, id), said) {
		t.Fatal("the plugin ended before the run did, so this tests nothing")
	}
	waitFor(t, "the plugin's last line", func() bool { return strings.Contains(messages(t, f.st, id), said) })
	if got := messages(t, f.st, id); strings.Contains(got, token) || !strings.Contains(got, said+recordedSecretMask) {
		t.Errorf("the log:\n%s", got)
	}
	if _, kept := runRedactions.Load(id); kept {
		t.Error("the process still knows the run's secrets")
	}
}
