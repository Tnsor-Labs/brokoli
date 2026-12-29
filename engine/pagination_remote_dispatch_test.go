package engine

import (
	"database/sql"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/fetchers"
	"github.com/Tnsor-Labs/brokoli/store"
)

func TestBuildRemotePageSpecNumbered(t *testing.T) {
	spec := buildRemotePageSpec("numbered", map[string]any{
		"start":      float64(3),
		"page_param": "page_number",
	}, 2)
	if spec.instanceKey != "page-5" || spec.params["page_number"] != "5" || spec.number != 3 {
		t.Fatalf("spec = %+v, want page-5 with page_number=5, the third to be read", spec)
	}
}

func TestPipeline_SourceAPIPaginationRemoteDispatch(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		w.Header().Set("Content-Type", "application/json")
		switch offset {
		case 0:
			_, _ = w.Write([]byte(`{"results":[{"id":1},{"id":2}]}`))
		case 2:
			_, _ = w.Write([]byte(`{"results":[{"id":3,"note":"late"}]}`))
		case 4, 6:
			_, _ = w.Write([]byte(`{"results":[]}`))
		default:
			t.Errorf("unexpected offset %d", offset)
			_, _ = w.Write([]byte(`{"results":[]}`))
		}
	}))
	defer server.Close()

	eng, s := newResumeTestEngine(t)
	dir := t.TempDir()
	outPath := filepath.Join(dir, "out.csv")
	pipeline := &models.Pipeline{
		ID: "remote-pagination-pipeline", Name: "Remote pagination", Enabled: true,
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		Nodes: []models.Node{
			{
				ID: "source", Type: models.NodeTypeSourceAPI, Name: "Source",
				Config: map[string]any{
					"url":     server.URL,
					"records": "results",
					"pagination": map[string]any{
						"strategy":  "offset",
						"page_size": float64(2),
					},
					"execution": map[string]any{"max_concurrency": float64(2)},
				},
			},
			{ID: "sink", Type: models.NodeTypeSinkFile, Name: "Sink", Config: map[string]any{"path": outPath, "format": "csv"}},
		},
		Edges: []models.Edge{{From: "source", To: "sink"}},
	}
	if err := s.CreatePipeline(pipeline); err != nil {
		t.Fatalf("CreatePipeline: %v", err)
	}

	eng.InstanceJobQueue = newChannelJobQueue()
	go runFakeInstanceWorkerLoop(t, eng.InstanceJobQueue.(*channelJobQueue), s, eng.ArtifactStore)
	t.Cleanup(func() { _ = eng.InstanceJobQueue.Close() })

	run, err := eng.RunPipeline(pipeline.ID)
	if err != nil {
		t.Fatalf("RunPipeline: %v", err)
	}
	if run.Status != models.RunStatusSuccess {
		t.Fatalf("run status = %s, want success (error: %s)", run.Status, run.Error)
	}

	output, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read output: %v", err)
	}
	// "note" is first seen on the second page.
	if want := "id,note\n1,\n2,\n3,late\n"; string(output) != want {
		t.Errorf("output = %q, want %q", output, want)
	}
	for _, key := range []string{"page-0", "page-1", "page-2", "page-3"} {
		attempt, err := s.GetExecutionAttempt(run.ID, "source", key, 0)
		if err != nil {
			t.Fatalf("GetExecutionAttempt(%s): %v", key, err)
		}
		if attempt.Status != models.AttemptStatusCompleted {
			t.Errorf("attempt %s status = %s, want completed", key, attempt.Status)
		}
	}
}

// pagesRead runs a source over server, with its pages read by a worker or by
// the server itself, and returns the rows and the queries of the requests.
func pagesRead(t *testing.T, byWorker bool, sqlArtifacts bool, body func(url.Values) string, config map[string]any, change func(*extensions.RunJob)) (rows string, asked []string) {
	t.Helper()
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asked = append(asked, r.URL.RawQuery)
		mu.Unlock()
		if page := body(r.URL.Query()); page != "" {
			_, _ = w.Write([]byte(page))
			return
		}
		http.Error(w, "no such page", http.StatusNotFound)
	}))
	defer server.Close()

	eng, s := newResumeTestEngine(t)
	if sqlArtifacts {
		artifacts, err := NewSQLArtifactStore(s.RawDB().(*sql.DB), "sqlite", t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		eng.ArtifactStore = artifacts
	}
	if byWorker {
		eng.InstanceJobQueue = &pageWorker{engine: &Engine{store: s, ArtifactStore: eng.ArtifactStore}, change: change}
	}
	config = maps.Clone(config)
	config["url"], config["max_retries"] = server.URL, float64(0)
	pipeline := &models.Pipeline{
		ID: "pages", Name: "Pages", Enabled: true, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		Nodes: []models.Node{{ID: "source", Type: models.NodeTypeSourceAPI, Name: "Source", Config: config}},
	}
	if err := s.CreatePipeline(pipeline); err != nil {
		t.Fatalf("CreatePipeline: %v", err)
	}
	run, err := eng.RunPipeline(pipeline.ID)
	if err != nil {
		t.Fatalf("by a worker %v: RunPipeline: %v", byWorker, err)
	}
	ds, err := eng.ArtifactStore.ReadArtifact(run.ID, "source", "")
	if err != nil {
		t.Fatalf("by a worker %v: ReadArtifact: %v", byWorker, err)
	}
	slices.Sort(asked)
	table := []string{strings.Join(ds.Columns, " ")}
	for _, row := range ds.Rows {
		values := make([]string, len(ds.Columns))
		for i, column := range ds.Columns {
			values[i] = fmt.Sprint(row[column])
		}
		table = append(table, strings.Join(values, " "))
	}
	return strings.Join(table, "\n"), asked
}

// pageWorker is a queue whose jobs a worker runs at once.
type pageWorker struct {
	sourcePageRetryQueue
	engine *Engine
	change func(*extensions.RunJob)
}

func (q *pageWorker) Enqueue(job extensions.RunJob) error {
	if q.change != nil {
		q.change(&job)
	}
	go func() { _ = q.engine.ExecuteInstanceJob(job) }()
	return nil
}

// A worker reads the same pages as the server does, and as many of them.
func TestPipeline_SourceAPIPagesReadByWorkersMatchLocalOnes(t *testing.T) {
	numbered := func(pages map[string]string) func(url.Values) string {
		return func(q url.Values) string { return pages[q.Get("page")] }
	}
	withTotal := map[string]any{"strategy": "numbered", "total_pages_path": "meta.pages"}
	for _, c := range []struct {
		name       string
		body       func(url.Values) string
		pagination map[string]any
		records    string
		parallel   int
		want       string
		requests   int
	}{
		{"plain lists with an empty one at the end", numbered(map[string]string{"1": `[{"id":1},{"id":2}]`, "2": `[{"id":3}]`, "3": " [] \n"}),
			map[string]any{"strategy": "numbered"}, "", 1, "id\n1\n2\n3", 3},
		{"no page has rows", numbered(map[string]string{"1": `[]`}),
			map[string]any{"strategy": "numbered"}, "", 1, "", 1},
		{"a number of pages", numbered(map[string]string{
			"1": `{"d":[{"id":1}],"meta":{"pages":3}}`, "2": `{"d":[{"id":2,"b":7}],"meta":{"pages":3}}`, "3": `{"d":[{"id":3}],"meta":{"pages":3}}`,
		}), withTotal, "d", 1, "id b\n1 <nil>\n2 7\n3 <nil>", 3},
		{"no request past the number of pages", numbered(map[string]string{
			"1": `{"d":[{"id":1}],"meta":{"pages":3}}`, "2": `{"d":[{"id":2}],"meta":{"pages":3}}`, "3": `{"d":[{"id":3}],"meta":{"pages":3}}`,
		}), withTotal, "d", 2, "id\n1\n2\n3", 3},
		{"a number of pages that grows", numbered(map[string]string{
			"1": `{"d":[{"id":1}],"meta":{"pages":2}}`, "2": `{"d":[{"id":2}],"meta":{"pages":3}}`, "3": `{"d":[{"id":3}],"meta":{"pages":3}}`,
		}), withTotal, "d", 1, "id\n1\n2\n3", 3},
		{"zero pages", numbered(map[string]string{"1": `{"d":[],"meta":{"pages":0}}`}), withTotal, "d", 1, "", 1},
		{"zero pages, and yet one with rows", numbered(map[string]string{"1": `{"d":[{"id":1}],"meta":{"pages":0}}`}), withTotal, "d", 1, "id\n1", 1},
		{"a page that does not tell", numbered(map[string]string{
			"1": `{"d":[{"id":1}]}`, "2": `{"d":[{"id":2}],"meta":{"pages":2}}`,
		}), withTotal, "d", 1, "id\n1\n2", 2},
		{"an end flag", func(q url.Values) string {
			return map[string]string{"0": `{"d":[{"id":1}],"done":false}`, "1": `{"d":[{"id":2}],"done":true}`}[q.Get("offset")]
		}, map[string]any{"strategy": "offset", "page_size": float64(1), "end_flag": "done"}, "d", 1, "id\n1\n2", 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			config := map[string]any{"pagination": c.pagination, "execution": map[string]any{"max_concurrency": float64(c.parallel)}}
			if c.records != "" {
				config["records"] = c.records
			}
			rows, local := pagesRead(t, false, false, c.body, config, nil)
			if rows != c.want || len(local) != c.requests {
				t.Errorf("the server read %q with %d requests, want %q with %d", rows, len(local), c.want, c.requests)
			}
			for _, sqlArtifacts := range []bool{false, true} {
				var jobs atomic.Int32
				rows, asked := pagesRead(t, true, sqlArtifacts, c.body, config, func(*extensions.RunJob) { jobs.Add(1) })
				if rows != c.want || !slices.Equal(asked, local) || int(jobs.Load()) != c.requests {
					t.Errorf("results in SQL %v: a worker read %q with requests %v in %d jobs, want %q with %v",
						sqlArtifacts, rows, asked, jobs.Load(), c.want, local)
				}
			}
		})
	}
}

// While a deployment is updated, a worker may still be of a version that
// returns only the rows. Reading on until an empty page would not be what the
// source says, so the server reads the pages.
func TestPipeline_SourceAPIPagesOfAWorkerThatCannotTellTheirCount(t *testing.T) {
	body := func(q url.Values) string {
		return map[string]string{
			"1": `{"d":[{"id":1}],"pages":2}`, "2": `{"d":[{"id":2}],"pages":2}`, "3": `{"d":[{"id":1}],"pages":2}`,
		}[q.Get("page")]
	}
	rows, asked := pagesRead(t, true, false, body, map[string]any{
		"records": "d", "pagination": map[string]any{"strategy": "numbered", "total_pages_path": "pages"},
	}, func(job *extensions.RunJob) { job.WorkOrder.PageNumber = 0 })
	if want := "id\n1\n2"; rows != want {
		t.Errorf("read %q, want %q", rows, want)
	}
	if want := []string{"page=1", "page=1", "page=2"}; !slices.Equal(asked, want) {
		t.Errorf("requests %v, want one of the worker and then all of the server's: %v", asked, want)
	}
}

func TestTakePageCount(t *testing.T) {
	page := &common.DataSet{Columns: []string{"id"}, Rows: []common.DataRow{{"id": 1}}}
	if count, told := takePageCount(page); told || count != fetchers.UnknownPageCount || len(page.Columns) != 1 {
		t.Errorf("a page without a count gave %d, %v and has the columns %v", count, told, page.Columns)
	}
	addPageCount(page, 7)
	page.Rows[0][page.Columns[1]] = nil // as a store that fills every column does
	if count, told := takePageCount(page); !told || count != 7 {
		t.Errorf("count = %d, %v, want 7", count, told)
	}
	if len(page.Columns) != 1 || len(page.Rows[0]) != 1 {
		t.Errorf("the count is still in the page: %v", page)
	}
	if _, told := takePageCount(&common.DataSet{}); told {
		t.Error("a page with no columns has a count")
	}
}

type sourcePageRetryQueue struct {
	store     store.Store
	artifacts ArtifactStore
}

func (q *sourcePageRetryQueue) Enqueue(job extensions.RunJob) error {
	go func() { _ = (&Engine{store: q.store, ArtifactStore: q.artifacts}).ExecuteInstanceJob(job) }()
	return nil
}
func (q *sourcePageRetryQueue) Dequeue() (extensions.RunJob, error) {
	return extensions.RunJob{}, extensions.ErrQueueClosed
}
func (q *sourcePageRetryQueue) Ack(string) error         { return nil }
func (q *sourcePageRetryQueue) Fail(string, error) error { return nil }
func (q *sourcePageRetryQueue) Len() int                 { return 0 }
func (q *sourcePageRetryQueue) Close() error             { return nil }

func TestPipeline_SourceAPIPaginationRemoteDispatchRetriesPage(t *testing.T) {
	var firstRequest atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		offset := r.URL.Query().Get("offset")
		if offset == "0" && firstRequest.CompareAndSwap(false, true) {
			http.Error(w, "transient page failure", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if offset == "0" {
			_, _ = w.Write([]byte(`{"results":[{"id":1}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"results":[]}`))
	}))
	defer server.Close()

	eng, s := newResumeTestEngine(t)
	dir := t.TempDir()
	outPath := filepath.Join(dir, "out.csv")
	pipeline := &models.Pipeline{
		ID: "remote-pagination-retry", Name: "Remote pagination retry", Enabled: true,
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		Nodes: []models.Node{
			{ID: "source", Type: models.NodeTypeSourceAPI, Name: "Source", Config: map[string]any{
				"url": server.URL, "records": "results", "max_retries": float64(0),
				"pagination": map[string]any{"strategy": "offset", "page_size": float64(1)},
				"execution":  map[string]any{"page_max_retries": float64(1)},
			}},
			{ID: "sink", Type: models.NodeTypeSinkFile, Name: "Sink", Config: map[string]any{"path": outPath, "format": "csv"}},
		},
		Edges: []models.Edge{{From: "source", To: "sink"}},
	}
	if err := s.CreatePipeline(pipeline); err != nil {
		t.Fatalf("CreatePipeline: %v", err)
	}

	eng.InstanceJobQueue = &sourcePageRetryQueue{store: s, artifacts: eng.ArtifactStore}
	run, err := eng.RunPipeline(pipeline.ID)
	if err != nil {
		t.Fatalf("RunPipeline: %v", err)
	}
	if run.Status != models.RunStatusSuccess {
		t.Fatalf("run status = %s, want success (error: %s)", run.Status, run.Error)
	}

	failed, err := s.GetExecutionAttempt(run.ID, "source", "page-0", 0)
	if err != nil {
		t.Fatalf("GetExecutionAttempt(page-0): %v", err)
	}
	if failed.Status != models.AttemptStatusFailed {
		t.Errorf("first page attempt status = %s, want failed", failed.Status)
	}
	succeeded, err := s.GetExecutionAttempt(run.ID, "source", "page-0", 1)
	if err != nil {
		t.Fatalf("GetExecutionAttempt(page-0 retry): %v", err)
	}
	if succeeded.Status != models.AttemptStatusCompleted {
		t.Errorf("retry page attempt status = %s, want completed", succeeded.Status)
	}
}
