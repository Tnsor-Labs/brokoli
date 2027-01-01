package api

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/pkg/plugins"
)

const jobDoc = `{"name":"jobs","nodes":[{"id":"load","type":"acme_job","name":"Load","config":{"job":"nightly"}}],"edges":[]}`

// checkedJobs gives the server a plugin with a node type that it validates.
// The file it returns has a line for each time the plugin was started.
func checkedJobs(t *testing.T, b *agentBed, script string) (calls string) {
	t.Helper()
	dir := t.TempDir()
	calls = filepath.Join(dir, "calls")
	home := filepath.Join(dir, "plugins", "acme")
	if err := plugins.WriteManifest(home, &plugins.Manifest{
		ProtocolVersion: plugins.ProtocolVersion, Name: "acme", Version: "1.0.0", Binary: "plugin.sh",
		NodeTypes: []plugins.NodeTypeDecl{{Type: "acme_job", Kind: plugins.KindAction, Validates: true}},
	}); err != nil {
		t.Fatal(err)
	}
	script = "#!/bin/sh\necho \"$1\" >> '" + calls + "'\ncat >/dev/null\n" + script
	if err := os.WriteFile(filepath.Join(home, "plugin.sh"), []byte(script), 0o700); err != nil { //nolint:gosec // the host runs it
		t.Fatal(err)
	}
	mgr, err := plugins.NewManager(filepath.Dir(home))
	if err != nil {
		t.Fatal(err)
	}
	b.eng.Executors = append(b.eng.Executors, mgr)
	close(b.srv.evictDone) // the bed closes the next one
	b.srv = NewServer(0, b.s, b.eng, nil, nil, b.users, nil, nil)
	return calls
}

func (b *agentBed) validation(method, path, who, body string) validation {
	b.t.Helper()
	code, _, raw := b.do(method, path, b.tokens[who], body)
	var v validation
	if err := json.Unmarshal([]byte(raw), &v); err != nil || code != http.StatusOK {
		b.t.Fatalf("%s %s: %d %s", method, path, code, raw)
	}
	return v
}

func started(t *testing.T, calls string) int {
	t.Helper()
	raw, err := os.ReadFile(calls)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return strings.Count(string(raw), "\n")
}

func TestValidatingAPipelineAsksItsPlugins(t *testing.T) {
	b := newAgentBed(t)
	calls := checkedJobs(t, b, `echo '{"type":"problem","node_id":"load","message":"there is no job nightly"}'
echo '{"type":"problem","node_id":"load","level":"warn","message":"jobs are going away"}'`)
	want := validation{
		Errors:   []string{`Node "Load" (load): there is no job nightly`},
		Warnings: []string{`Node "Load" (load): jobs are going away`},
	}

	// Saving does not wait for a plugin.
	code, p, raw := b.do(http.MethodPost, "/api/pipelines", b.tokens["eve"], jobDoc)
	if code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, raw)
	}
	if n := started(t, calls); n != 0 {
		t.Errorf("saving started the plugin %d times", n)
	}

	saved := "/api/pipelines/" + p["id"].(string) + "/validate"
	if got := b.validation(http.MethodPost, "/api/pipelines/validate", "eve", jobDoc); !reflect.DeepEqual(got, want) {
		t.Errorf("a document: %+v, want %+v", got, want)
	}
	if got := b.validation(http.MethodGet, saved, "eve", ""); !reflect.DeepEqual(got, want) {
		t.Errorf("a saved pipeline: %+v, want %+v", got, want)
	}
	if n := started(t, calls); n != 2 {
		t.Errorf("the plugin was started %d times, want 2", n)
	}

	// Who can only look learns what the server knows itself, and that this
	// is not all.
	for _, got := range []validation{
		b.validation(http.MethodPost, "/api/pipelines/validate", "vic", jobDoc),
		b.validation(http.MethodGet, saved, "vic", ""),
	} {
		if !got.Valid || len(got.Errors) != 0 || len(got.Warnings) != 1 || !strings.Contains(got.Warnings[0], "permission") {
			t.Errorf("a viewer got %+v", got)
		}
	}
	if n := started(t, calls); n != 2 {
		t.Error("a viewer started the plugin")
	}
}

// The warning is not an error, and a viewer gets it too.
func TestValidatingNamesACredentialInAStep(t *testing.T) {
	b := newAgentBed(t)
	doc := strings.Replace(jobDoc, `"config":{`, `"config":{"api_token":"s3cr3t-Value",`, 1)
	if doc == jobDoc {
		t.Fatal("the document has no config to add a credential to")
	}
	for _, who := range []string{"eve", "vic"} {
		got := b.validation(http.MethodPost, "/api/pipelines/validate", who, doc)
		text := strings.Join(got.Warnings, "\n")
		if !strings.Contains(text, "'api_token' has a credential") || strings.Contains(text, "s3cr3t-Value") {
			t.Errorf("%s got %q", who, got.Warnings)
		}
	}
}

func TestAPluginThatDoesNotAnswerDoesNotMakeAPipelineInvalid(t *testing.T) {
	b := newAgentBed(t)
	checkedJobs(t, b, "exit 3")
	got := b.validation(http.MethodPost, "/api/pipelines/validate", "eve", jobDoc)
	if !got.Valid || len(got.Warnings) != 1 || !strings.Contains(got.Warnings[0], "could not be validated") {
		t.Errorf("got %+v", got)
	}
}

func TestOnlySoManyRequestsAskPluginsAtOnce(t *testing.T) {
	b := newAgentBed(t)
	calls := checkedJobs(t, b, "")
	for range maxNodeAnswers {
		nodeAnswers <- struct{}{}
	}
	got := make(chan validation, 1)
	go func() { got <- b.validation(http.MethodPost, "/api/pipelines/validate", "eve", jobDoc) }()
	select {
	case v := <-got:
		t.Errorf("it did not wait for its turn: %+v", v)
	case <-time.After(300 * time.Millisecond):
	}
	if n := started(t, calls); n != 0 {
		t.Error("the plugin was started")
	}
	for range maxNodeAnswers {
		<-nodeAnswers
	}
	if v := <-got; !v.Valid || len(v.Warnings) != 0 {
		t.Errorf("after its turn came: %+v", v)
	}
}
