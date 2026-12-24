package engine

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/store/storetest"
)

// A node inside a group gets what one outside gets before it runs: its
// ${...} references, its connection, and the connection's max_concurrent.
func TestANodeInAGroupIsPreparedLikeAnyOther(t *testing.T) {
	allowLoopback(t)
	for _, tt := range []struct{ name, groupPool string }{
		{name: "its connection allows one node at a time"},
		// The group holds the only slot: its nodes must not wait for another.
		{name: "the group holds the only slot", groupPool: "hook"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var inUse, peak atomic.Int32
			var mu sync.Mutex
			var got []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if n := inUse.Add(1); n > peak.Load() {
					peak.Store(n)
				}
				defer inUse.Add(-1)
				body, _ := io.ReadAll(r.Body)
				user, password, _ := r.BasicAuth()
				time.Sleep(20 * time.Millisecond)
				mu.Lock()
				defer mu.Unlock()
				got = append(got, user+":"+password+" "+r.Header.Get("X-Day")+" "+string(body))
			}))
			defer srv.Close()

			dir := t.TempDir()
			st, err := storetest.NewSQLiteStore(filepath.Join(dir, "g.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { st.Close() })
			if err := st.CreateConnection(&models.Connection{
				ID: "hook", ConnID: "hook", Type: models.ConnTypeHTTP, Host: "127.0.0.1", Port: srv.Listener.Addr().(*net.TCPAddr).Port, Login: "ana", Password: "s3cret",
				MaxConcurrent: 1, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
			}); err != nil {
				t.Fatal(err)
			}
			p := groupPipeline(t, "prepared", writeCSV(t, dir, "files.csv", "path,n\na,1\nb,2\nc,3\nd,4\n"), "", models.CollectNone)
			group := &p.Nodes[1]
			group.Config["map"].(map[string]any)["max_parallel"] = float64(4)
			if tt.groupPool != "" {
				group.Config["pool"] = tt.groupPool
			}
			group.Edges = nil
			group.Nodes = []models.Node{{ID: "post", Type: models.NodeTypeSinkAPI, Name: "Post", Config: map[string]any{
				"conn_id": "hook", "url": srv.URL, "method": "POST", "headers": map[string]any{"X-Day": "${param.day}"},
			}}}
			if ve := ValidatePipeline(p); ve.HasErrors() {
				t.Fatal(ve)
			}
			if err := st.CreatePipeline(p); err != nil {
				t.Fatal(err)
			}
			eng := drainEngineOnCleanup(t, NewEngine(st))
			run, err := eng.RunPipeline(p.ID, map[string]string{"day": "monday"})
			if err != nil || run.Status != models.RunStatusSuccess {
				t.Fatalf("run = %+v, %v", run, err)
			}
			if len(got) != 4 {
				t.Fatalf("%d requests, want one per item: %v", len(got), got)
			}
			for _, request := range got {
				if !strings.HasPrefix(request, "ana:s3cret monday ") {
					t.Errorf("a request without the connection's login or the run's parameter: %q", request)
				}
			}
			if tt.groupPool == "" && peak.Load() != 1 {
				t.Errorf("%d requests at once on a connection that allows 1", peak.Load())
			}
			// The stored pipeline and the run's log keep no credential.
			logs, err := st.GetLogs(run.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, l := range logs {
				if strings.Contains(l.Message, "s3cret") {
					t.Errorf("the password is in the log: %q", l.Message)
				}
			}
		})
	}
}

func TestAGroupWithAMissingConnectionFails(t *testing.T) {
	dir := t.TempDir()
	st, err := storetest.NewSQLiteStore(filepath.Join(dir, "g.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	p := groupPipeline(t, "missing", writeCSV(t, dir, "files.csv", "path,n\na,1\n"), "", models.CollectNone)
	p.Nodes[1].Nodes[0].Config["pool"] = "nowhere"
	if err := st.CreatePipeline(p); err != nil {
		t.Fatal(err)
	}
	eng := drainEngineOnCleanup(t, NewEngine(st))
	run, err := eng.RunPipeline(p.ID)
	if err == nil && (run == nil || run.Status != models.RunStatusFailed) {
		t.Fatalf("run = %+v, want a failure", run)
	}
	if err != nil && !strings.Contains(err.Error(), "nowhere") {
		t.Errorf("the error does not name the connection: %v", err)
	}
}

func TestANodeInAGroupIsValidatedWhenThePipelineIsSaved(t *testing.T) {
	t.Setenv(DisabledNodeTypesEnv, "bash")
	inner := func(n models.Node) string {
		p := groupPipeline(t, "v", "files.csv", "", models.CollectNone)
		p.Nodes[1].Edges, p.Nodes[1].Nodes = nil, []models.Node{n}
		return ValidatePipeline(p).Error()
	}
	for _, tt := range []struct {
		name, want string
		node       models.Node
	}{
		{"a setting it needs", "'path' is required", models.Node{ID: "f", Type: models.NodeTypeSinkFile, Name: "File", Config: map[string]any{}}},
		{"a disabled type", "bash nodes are disabled", models.Node{ID: "b", Type: models.NodeTypeBash, Name: "Shell", Config: map[string]any{"command": "true"}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := inner(tt.node); !strings.Contains(got, tt.want) || !strings.Contains(got, "Per row") {
				t.Errorf("errors = %q, want the group's name and %q", got, tt.want)
			}
		})
	}
	if got := inner(models.Node{ID: "f", Type: models.NodeTypeSinkFile, Name: "File", Config: map[string]any{"path": "x.csv", "format": "csv"}}); got != "" {
		t.Errorf("a sound node is refused: %s", got)
	}
}

// Page jobs are found by node ID, which every item shares: one item would be
// handed another's pages. So a group fetches its pages in this process.
func TestAGroupFetchesPagesItself(t *testing.T) {
	allowLoopback(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("offset") == "0" {
			_, _ = w.Write([]byte(`[{"id":1}]`))
			return
		}
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()
	dir := t.TempDir()
	st := newExpansionTestStore(t, "pages")
	out := filepath.Join(dir, "out.csv")
	p := groupPipeline(t, "pages", writeCSV(t, dir, "files.csv", "path,n\na,1\nb,2\n"), out, models.CollectUnion)
	p.Nodes[1].Edges, p.Nodes[1].Nodes = nil, []models.Node{{ID: "get", Type: models.NodeTypeSourceAPI, Name: "Get", Config: map[string]any{
		"url": srv.URL, "timeout": float64(2),
		"pagination": map[string]any{"strategy": "offset", "page_size": float64(1)},
		"execution":  map[string]any{"max_concurrency": float64(2)},
	}}}
	if err := st.CreatePipeline(p); err != nil {
		t.Fatal(err)
	}
	eng := drainEngineOnCleanup(t, NewEngine(st))
	queue := &countingInstanceQueue{} // no worker ever takes a job
	eng.InstanceJobQueue = queue
	run, err := eng.RunPipeline(p.ID)
	if err != nil || run.Status != models.RunStatusSuccess {
		t.Fatalf("run = %+v, %v", run, err)
	}
	ds, err := readCSVFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if len(ds.Rows) != 2 {
		t.Errorf("%d rows, want one for each item", len(ds.Rows))
	}
}
