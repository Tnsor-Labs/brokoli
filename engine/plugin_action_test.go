package engine

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/plugins"
)

const actionPassword = "action-password-1"

// actionFixture has a plugin whose action answers with what it got: the
// parameters, and how many records followed them. The connection that the
// parameters name goes to the file got.
func actionFixture(t *testing.T) (f *sftpFixture, mgr *plugins.Manager, got string) {
	t.Helper()
	dir := t.TempDir()
	got = filepath.Join(dir, "got")
	home := filepath.Join(dir, "acme")
	if err := plugins.WriteManifest(home, &plugins.Manifest{
		ProtocolVersion: plugins.ProtocolVersion, Name: "acme", Version: "1.0.0", Binary: "plugin.sh",
		NodeTypes: []plugins.NodeTypeDecl{
			{Type: "acme_run", Kind: plugins.KindAction, Connections: true},
			{Type: "acme_blind", Kind: plugins.KindAction},
		},
	}); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
[ "$1" = run ] || exit 9
read -r header
echo "$header" >> "` + got + `"
echo "$header" >&2
echo '{"type":"record","data":{"records":'$(grep -c record)'}}'
`
	if err := os.WriteFile(filepath.Join(home, "plugin.sh"), []byte(script), 0o700); err != nil { //nolint:gosec // the host runs it
		t.Fatal(err)
	}
	mgr, err := plugins.NewManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	f = newSFTPFixture(t, false, nil)
	f.eng.Executors = []extensions.NodeExecutor{mgr}
	for _, workspace := range []string{"default", "other"} {
		if err := f.st.CreateConnection(&models.Connection{
			ID: "c-" + workspace, ConnID: "job-" + workspace, WorkspaceID: workspace, Type: "http", Host: "jobs.invalid", Port: 8443,
			Login: "loader", Password: actionPassword, Extra: `{"region":"eu"}`,
			CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}
	}
	return f, mgr, got
}

func actionPipeline(id string, nodes ...models.Node) *models.Pipeline {
	p := &models.Pipeline{ID: id, PipelineID: id, Name: id, WorkspaceID: "default", Enabled: true, Nodes: nodes}
	for i := 1; i < len(nodes); i++ {
		p.Edges = append(p.Edges, models.Edge{From: nodes[i-1].ID, To: nodes[i].ID})
	}
	return p
}

// An action does its work with or without an input, so a pipeline may start
// with one and have another after it.
func TestAPluginsActionRunsWithAndWithoutInput(t *testing.T) {
	f, mgr, got := actionFixture(t)
	out := filepath.Join(f.dir, "out.csv")
	p := actionPipeline("actions",
		models.Node{ID: "first", Name: "First", Type: "acme_run", Config: map[string]any{"job": "load"}},
		models.Node{ID: "second", Name: "Second", Type: "acme_run", Config: map[string]any{}},
		models.Node{ID: "save", Name: "Save", Type: models.NodeTypeSinkFile, Config: map[string]any{"path": out, "format": "csv"}},
	)
	if ve := ValidatePipeline(p, mgr); ve.HasErrors() {
		t.Fatal(ve.Errors)
	}
	// The SDKs that know no actions declare one as a transform.
	p.Nodes[0].Capabilities = []string{models.CapabilityCompute, models.CapabilityDatasetOutput}
	if ve := ValidatePipeline(p, mgr); ve.HasErrors() {
		t.Fatal(ve.Errors)
	}
	run, logs := f.run(t, p)
	if run.Status != models.RunStatusSuccess {
		t.Fatalf("run %s\n%s", run.Status, logs)
	}
	if b, err := os.ReadFile(out); err != nil || string(b) != "records\n1\n" { //nolint:gosec // the test's own file
		t.Errorf("wrote %q, %v", b, err)
	}
	headers := readLines(t, got)
	if len(headers) != 2 {
		t.Fatalf("calls %q", headers)
	}
	for _, want := range []string{`"config":{"job":"load"}`, `"id":"` + run.ID + `"`, `"node_id":"first"`, `"pipeline_id":"actions"`, `"attempt":0`, `"idempotency_key":"`} {
		if !strings.Contains(headers[0], want) {
			t.Errorf("no %s in %s", want, headers[0])
		}
	}
}

func readLines(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

// A plugin gets the connections its node names if it asks for them, and what
// is secret in one does not show in the log of the run.
func TestAPluginGetsTheConnectionsItsNodeNames(t *testing.T) {
	const sent = `"connections":{"job-default":{"type":"http","host":"jobs.invalid","port":8443,"login":"loader","password":"` + actionPassword + `","extra":{"region":"eu"}}}`
	for name, tc := range map[string]struct {
		node   models.NodeType
		config map[string]any
		sent   bool
		fails  string
	}{
		"conn_id":           {"acme_run", map[string]any{"conn_id": "job-default"}, true, ""},
		"connections":       {"acme_run", map[string]any{"connections": []any{"job-default", "job-default"}}, true, ""},
		"none named":        {"acme_run", map[string]any{"job": "job-default"}, false, ""},
		"not asked for":     {"acme_blind", map[string]any{"connections": []any{"job-default"}}, false, ""},
		"missing":           {"acme_run", map[string]any{"connections": []any{"job-nowhere"}}, false, `conn_id "job-nowhere" not found`},
		"another workspace": {"acme_run", map[string]any{"connections": []any{"job-other"}}, false, `conn_id "job-other" not found`},
	} {
		t.Run(name, func(t *testing.T) {
			f, _, got := actionFixture(t)
			run, logs := f.run(t, actionPipeline("conns", models.Node{ID: "do", Name: "Do", Type: tc.node, Config: tc.config}))
			if strings.Contains(logs, actionPassword) {
				t.Errorf("the password is in the log:\n%s", logs)
			}
			if tc.fails != "" {
				if run.Status != models.RunStatusFailed || !strings.Contains(logs, tc.fails) {
					t.Errorf("run %s\n%s", run.Status, logs)
				}
				return
			}
			if run.Status != models.RunStatusSuccess {
				t.Fatalf("run %s\n%s", run.Status, logs)
			}
			header := readLines(t, got)[0]
			if strings.Contains(header, sent) != tc.sent || strings.Contains(header, actionPassword) != tc.sent {
				t.Errorf("the plugin got %s", header)
			}
		})
	}
}

// A connection in a plugin's list counts as used, and its budget holds.
func TestAPluginsConnectionsAreUsedConnections(t *testing.T) {
	n := models.Node{ID: "do", Type: "acme_run", Config: map[string]any{"connections": []any{"b", "a"}, "conn_id": "c"}}
	for id, want := range map[string]bool{"a": true, "b": true, "c": true, "d": false} {
		if NodeUsesConnection(n, id) != want {
			t.Errorf("uses %q: %v", id, !want)
		}
	}
	p, err := (&Runner{}).prepareNode(n)
	if err != nil || !slices.Equal(p.pools, []string{"a", "b", "c"}) {
		t.Errorf("pools %v, %v", p.pools, err)
	}
}
