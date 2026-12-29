package plugins

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
)

var checkedJob = NodeTypeDecl{Type: "acme_job", Kind: KindAction, Validates: true}

func jobs(ids ...string) []extensions.NodeConfig {
	var nodes []extensions.NodeConfig
	for _, id := range ids {
		nodes = append(nodes, extensions.NodeConfig{ID: id, Name: "Job " + id, Type: "acme_job", Config: map[string]any{"job": id}})
	}
	return nodes
}

func TestAPluginIsAskedOnceAboutAllOfItsNodes(t *testing.T) {
	calls := filepath.Join(t.TempDir(), "calls")
	// A source needs no stream to be asked about.
	mgr := scriptManager(t, `
[ "$1" = validate ] || exit 9
read -r line; echo "$line" >> '`+calls+`'
echo '{"type":"problem","node_id":"a","message":"no job a"}'
echo '{"type":"problem","node_id":"b","level":"warn","message":"b is old"}'`,
		checkedJob, NodeTypeDecl{Type: "source_acme", Kind: KindSource, Validates: true})

	nodes := append([]extensions.NodeConfig{{ID: "c", Name: "Read", Type: "source_acme"}}, jobs("a", "b")...)
	got, err := mgr.ValidateNodes(t.Context(), nodes)
	if err != nil {
		t.Fatal(err)
	}
	want := []extensions.NodeProblem{{NodeID: "a", Message: "no job a"}, {NodeID: "b", Message: "b is old", Warning: true}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("problems %+v, want %+v", got, want)
	}
	raw, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"nodes":[{"id":"c","name":"Read","type":"source_acme","config":null},{"id":"a","name":"Job a","type":"acme_job","config":{"job":"a"}},{"id":"b","name":"Job b","type":"acme_job","config":{"job":"b"}}]}` + "\n"; string(raw) != want {
		t.Errorf("the plugin got\n%swant\n%s", raw, want)
	}
}

func TestOnlyATypeThatDeclaresItIsValidated(t *testing.T) {
	mgr := scriptManager(t, "exit 9", checkedJob, NodeTypeDecl{Type: "acme_old", Kind: KindAction})
	for nodeType, want := range map[string]bool{"acme_job": true, "acme_old": false, "not_here": false} {
		if got := mgr.ValidatesNodes(nodeType); got != want {
			t.Errorf("%s: %v, want %v", nodeType, got, want)
		}
	}
}

func TestAPluginThatCannotAnswerIsAnError(t *testing.T) {
	const problem = `echo '{"type":"problem","node_id":"a","message":"no job a"}'; `
	for name, tc := range map[string]struct{ script, says string }{
		"it fails":            {problem + "echo broken >&2; exit 3", "exit status 3"},
		"it reports an error": {problem + `echo '{"type":"error","message":"no licence"}'`, "no licence"},
		"its status is error": {problem + `echo '{"type":"status","status":"error","message":"not today"}'`, "not today"},
	} {
		t.Run(name, func(t *testing.T) {
			problems, err := scriptManager(t, "cat >/dev/null; "+tc.script, checkedJob).ValidateNodes(t.Context(), jobs("a"))
			if err == nil || !strings.Contains(err.Error(), tc.says) {
				t.Errorf("got %v, want an error with %q", err, tc.says)
			}
			if len(problems) != 1 {
				t.Errorf("what it had found before is lost: %+v", problems)
			}
		})
	}
	t.Run("it takes too long", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()
		start := time.Now()
		if _, err := scriptManager(t, "exec sleep 60", checkedJob).ValidateNodes(ctx, jobs("a")); err == nil {
			t.Error("no error")
		}
		if took := time.Since(start); took > 20*time.Second {
			t.Errorf("it took %v", took)
		}
	})
}

// A host that runs plugins in a sandbox must get this call too.
func TestValidationGoesThroughLaunch(t *testing.T) {
	mgr := scriptManager(t, "exit 9", checkedJob)
	var got Call
	mgr.Launch = func(_ context.Context, call Call) (*RunResult, error) {
		got = call
		return &RunResult{Problems: []extensions.NodeProblem{{NodeID: "a", Message: "from the sandbox"}}}, nil
	}
	problems, err := mgr.ValidateNodes(t.Context(), jobs("a"))
	if err != nil || len(problems) != 1 || problems[0].Message != "from the sandbox" {
		t.Errorf("got %+v, %v", problems, err)
	}
	if got.Command != CmdValidate || got.Manifest.Name != "acme" || !strings.Contains(string(got.Input), `"id":"a"`) {
		t.Errorf("call %+v", got)
	}
}

func TestASourceOrSinkIsNotStartedWithoutAStream(t *testing.T) {
	mgr := scriptManager(t, "exit 9", NodeTypeDecl{Type: "source_acme", Kind: KindSource}, NodeTypeDecl{Type: "sink_acme", Kind: KindSink})
	for _, nodeType := range []string{"source_acme", "sink_acme"} {
		node := acmeNode(nodeType, "r1")
		node.Config = map[string]any{}
		if _, err := mgr.Execute(node); err == nil || !strings.Contains(err.Error(), "missing required 'stream'") {
			t.Errorf("%s: %v", nodeType, err)
		}
	}
}
