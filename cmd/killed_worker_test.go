package cmd

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/engine"
	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/plugins"
	"github.com/Tnsor-Labs/brokoli/store"
	"github.com/Tnsor-Labs/brokoli/store/storetest"
)

// The proof ADR-015 and ADR-017 ask for (#267): a real `brokoli serve
// --mode worker` process is killed while it runs one item of a node, and
// another worker process finishes that item, without the items that were
// already done running again.
//
// The workers are this test binary, started again to run serveCmd. Only the
// queue between them is the test's own, because core has none that processes
// share.

// claimVisibility is how long a claim outlives its last renewal, and so how
// long the queue takes to notice a dead worker.
const claimVisibility = 2 * time.Second

// fileQueue is a job queue several processes share, in a SQLite file. Like
// the ones in production it hands a claimed job to another consumer when the
// claim is not renewed in time.
type fileQueue struct{ db *sql.DB }

func openFileQueue(path string) (*fileQueue, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS jobs (
		id TEXT PRIMARY KEY, body TEXT NOT NULL,
		claimed_by INTEGER NOT NULL DEFAULT 0, claimed_until INTEGER NOT NULL DEFAULT 0,
		deliveries INTEGER NOT NULL DEFAULT 0, settled_by INTEGER NOT NULL DEFAULT 0)`)
	return &fileQueue{db}, err
}

func (q *fileQueue) Enqueue(job extensions.RunJob) error {
	body, err := json.Marshal(job)
	if err != nil {
		return err
	}
	_, err = q.db.Exec(`INSERT INTO jobs (id, body) VALUES (?, ?) ON CONFLICT DO NOTHING`, job.ID, string(body))
	return err
}

func (q *fileQueue) Dequeue() (extensions.RunJob, error) {
	return q.DequeueForCapabilities(func() []string { return nil })
}

func (q *fileQueue) DequeueForCapabilities(advertised func() []string) (job extensions.RunJob, err error) {
	for {
		var body string
		now := time.Now()
		has, err := json.Marshal(append([]string{}, advertised()...))
		if err != nil {
			return job, err
		}
		err = q.db.QueryRow(`UPDATE jobs SET claimed_by = ?, claimed_until = ?, deliveries = deliveries + 1
			WHERE id = (SELECT id FROM jobs WHERE settled_by = 0 AND claimed_until < ? AND NOT EXISTS (
				SELECT 1 FROM json_each(body, '$.required_capabilities') WHERE value NOT IN (SELECT value FROM json_each(?))
			) ORDER BY rowid LIMIT 1)
			RETURNING body`, os.Getpid(), now.Add(claimVisibility).UnixMilli(), now.UnixMilli(), string(has)).Scan(&body)
		if errors.Is(err, sql.ErrNoRows) {
			time.Sleep(20 * time.Millisecond)
			continue
		}
		if err != nil {
			return job, err
		}
		return job, json.Unmarshal([]byte(body), &job)
	}
}

// own changes the job only while this process holds its claim.
func (q *fileQueue) own(set, id string, args ...any) error {
	res, err := q.db.Exec(`UPDATE jobs SET `+set+` WHERE id = ? AND claimed_by = ? AND settled_by = 0`,
		append(args, id, os.Getpid())...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return fmt.Errorf("job %s is not claimed by this process", id)
	}
	return nil
}

func (q *fileQueue) Ack(id string) error { return q.own(`settled_by = claimed_by`, id) }
func (q *fileQueue) Fail(id string, _ error) error {
	return q.own(`claimed_until = 0`, id)
}

// RenewClaim is a no-op for a job already settled, as JobQueueRenewer says.
func (q *fileQueue) RenewClaim(id string) error {
	_, err := q.db.Exec(`UPDATE jobs SET claimed_until = ? WHERE id = ? AND claimed_by = ? AND settled_by = 0`,
		time.Now().Add(claimVisibility).UnixMilli(), id, os.Getpid())
	return err
}
func (q *fileQueue) Len() int {
	var n int
	_ = q.db.QueryRow(`SELECT COUNT(*) FROM jobs WHERE settled_by = 0`).Scan(&n)
	return n
}
func (q *fileQueue) Close() error { return q.db.Close() }

const (
	killedWorkerDir  = "BROKOLI_TEST_WORKER_DIR"
	killedWorkerPort = "BROKOLI_TEST_WORKER_PORT"
	workerPlugins    = "BROKOLI_TEST_WORKER_PLUGINS"
)

// TestServeWorkerProcess is not a test of its own: it is the worker process
// that the tests with startWorker start.
func TestServeWorkerProcess(t *testing.T) {
	dir := os.Getenv(killedWorkerDir)
	if dir == "" {
		t.Skip("run by the tests that need a worker process")
	}
	queue, err := openFileQueue(filepath.Join(dir, "queue.db"))
	if err != nil {
		t.Fatal(err)
	}
	jobClaimRenewInterval = claimVisibility / 4
	Extensions = extensions.DefaultRegistry()
	Extensions.JobQueue = queue
	if dir := os.Getenv(workerPlugins); dir != "" {
		mgr, err := plugins.NewManager(dir)
		if err != nil {
			t.Fatal(err)
		}
		Extensions.Executors = []extensions.NodeExecutor{mgr}
	}
	rootCmd.SetArgs([]string{"serve", "--mode", "worker", "--db", filepath.Join(dir, "brokoli.db"), "--port", os.Getenv(killedWorkerPort)})
	if err := rootCmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if queue.db.Ping() == nil {
		t.Error("the worker did not close its queue")
	}
}

// A queue may have something to put in order for the workers that go on.
func TestAStoppedWorkerClosesItsQueue(t *testing.T) {
	port := freePort(t)
	worker := startWorker(t, t.TempDir(), port)
	waitFor(t, "the worker to start", func() bool {
		conn, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err == nil {
			_ = conn.Close()
		}
		return err == nil
	})
	time.Sleep(200 * time.Millisecond) // its loop starts just after that
	if err := worker.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := worker.cmd.Wait(); err != nil {
		t.Errorf("the worker ended with %v", err)
	}
}

type workerProcess struct {
	cmd *exec.Cmd
	log bytes.Buffer
}

func startWorker(t *testing.T, dir string, port int, env ...string) *workerProcess {
	t.Helper()
	w := &workerProcess{cmd: exec.Command(os.Args[0], "-test.run=^TestServeWorkerProcess$", "-test.v")}
	w.cmd.Env = append(os.Environ(),
		killedWorkerDir+"="+dir,
		killedWorkerPort+"="+strconv.Itoa(port),
		// One item at a time, so that the item being run when the worker
		// is killed is the only one it holds.
		"BROKOLI_MAX_CONCURRENT_RUNS=1",
		"BROKOLI_INSTANCE_DISPATCH=1",
		"BROKOLI_JWT_SECRET=a-secret-for-this-test-0123456789abcdef",
		"HOME="+dir,
	)
	w.cmd.Env = append(w.cmd.Env, env...)
	w.cmd.Stdout, w.cmd.Stderr = &w.log, &w.log
	if err := w.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = w.cmd.Process.Kill()
		_ = w.cmd.Wait()
		if t.Failed() {
			t.Logf("worker %d:\n%s", w.cmd.Process.Pid, w.log.String())
		}
	})
	return w
}

// itemScript records that it ran an item. The first run of item "b" then
// stays in the middle of its work until the test is over: it is the item
// whose worker is killed. Item "d" takes longer than a claim lasts, so it
// runs once only because its worker, which is alive, renews the claim.
const itemScript = `
import os, time
name = rows[0]["name"]
runs = os.path.join(%q, "runs")
first = not os.path.exists(os.path.join(runs, name))
with open(os.path.join(runs, name), "a") as f:
    f.write("run\n")
while name == "b" and first and os.path.exists(runs):
    time.sleep(0.05)
if name == "d":
    time.sleep(%v)
output_data = {"columns": ["name", "done"], "rows": [{"name": name, "done": 1}]}
`

// killedWorkerTest is a server that runs pipelines and two worker processes
// that share its store and queue.
type killedWorkerTest struct {
	store     *store.SQLiteStore
	queue     *fileQueue
	artifacts engine.ArtifactStore
	engine    *engine.Engine
	workers   map[int]*workerProcess
}

func newKilledWorkerTest(t *testing.T, dir string, env ...string) *killedWorkerTest {
	t.Helper()
	s, err := storetest.NewSQLiteStore(filepath.Join(dir, "brokoli.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	queue, err := openFileQueue(filepath.Join(dir, "queue.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = queue.Close() })
	artifacts, err := engine.NewSQLArtifactStore(s.RawDB().(*sql.DB), "sqlite", "")
	if err != nil {
		t.Fatal(err)
	}
	eng := engine.NewEngine(s)
	eng.ArtifactStore = artifacts
	eng.InstanceJobQueue = queue
	workers := map[int]*workerProcess{}
	for range 2 {
		w := startWorker(t, dir, freePort(t), env...)
		workers[w.cmd.Process.Pid] = w
	}
	return &killedWorkerTest{store: s, queue: queue, artifacts: artifacts, engine: eng, workers: workers}
}

// start runs the pipeline. The function it returns waits for the run, which has
// to succeed.
func (w *killedWorkerTest) start(t *testing.T, pipeline *models.Pipeline) (wait func() *models.Run) {
	t.Helper()
	pipeline.Enabled = true
	pipeline.CreatedAt = time.Now().UTC()
	pipeline.UpdatedAt = pipeline.CreatedAt
	if err := w.store.CreatePipeline(pipeline); err != nil {
		t.Fatal(err)
	}
	type result struct {
		run *models.Run
		err error
	}
	finished := make(chan result, 1)
	go func() {
		run, err := w.engine.RunPipeline(pipeline.ID)
		finished <- result{run, err}
	}()
	return func() *models.Run {
		t.Helper()
		select {
		case got := <-finished:
			if got.err != nil || got.run.Status != models.RunStatusSuccess {
				t.Fatalf("the run ended %+v, %v", got.run, got.err)
			}
			return got.run
		case <-time.After(60 * time.Second):
			t.Fatal("the run did not finish after its worker was killed")
			return nil
		}
	}
}

// killHolder kills the worker that holds the only job that is left.
func (w *killedWorkerTest) killHolder(t *testing.T) (pid int) {
	t.Helper()
	if err := w.queue.db.QueryRow(`SELECT claimed_by FROM jobs WHERE settled_by = 0`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if w.workers[pid] == nil {
		t.Fatalf("the job is held by process %d, which is not a worker", pid)
	}
	if err := w.workers[pid].cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	return pid
}

func TestAKilledWorkersItemIsFinishedByAnother(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("kills a process with SIGKILL")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not on PATH")
	}
	dir := t.TempDir()
	runsDir := filepath.Join(dir, "runs")
	if err := os.Mkdir(runsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Ends the first run of "b", whose worker is gone, before TempDir is
	// removed.
	t.Cleanup(func() { _ = os.RemoveAll(runsDir) })
	input := filepath.Join(dir, "names.csv")
	if err := os.WriteFile(input, []byte("name\na\nb\nc\nd\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	w := newKilledWorkerTest(t, dir)
	s, queue, workers := w.store, w.queue, w.workers

	pipeline := &models.Pipeline{
		ID: "killed-worker", Name: "Killed worker",
		Nodes: []models.Node{
			{ID: "names", Type: models.NodeTypeSourceFile, Name: "Names", Config: map[string]any{"path": input, "format": "csv"}},
			{ID: "work", Type: models.NodeTypeCode, Name: "Work", Config: map[string]any{
				"script":  fmt.Sprintf(itemScript, dir, 1.5*claimVisibility.Seconds()),
				"map":     map[string]any{"over": "names", "key": "name"},
				"timeout": 60,
			}},
		},
		Edges: []models.Edge{{From: "names", To: "work"}},
	}
	wait := w.start(t, pipeline)

	// Everything but "b" is settled, and "b" has begun.
	waitFor(t, "b to be the only item left, and running", func() bool {
		_, err := os.Stat(filepath.Join(runsDir, "b"))
		return err == nil && queue.Len() == 1 && len(settledJobs(t, queue)) == 3
	})
	holder := w.killHolder(t)
	run := wait()

	for name, want := range map[string]int{"a": 1, "b": 2, "c": 1, "d": 1} {
		text, err := os.ReadFile(filepath.Join(runsDir, name))
		if n := strings.Count(string(text), "run"); err != nil || n != want {
			t.Errorf("item %s ran %d times (%v), want %d", name, n, err, want)
		}
	}
	waitFor(t, "every job to be settled", func() bool { return queue.Len() == 0 })
	for _, j := range settledJobs(t, queue) {
		if j.deliveries == 1 {
			continue
		}
		if j.deliveries != 2 || j.settledBy == holder || workers[j.settledBy] == nil {
			t.Errorf("the redelivered job: %+v, killed worker %d", j, holder)
		}
	}

	attempts, err := s.ListExecutionAttemptsByRun(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	items := 0
	for _, a := range attempts {
		if a.NodeID != "work" || a.InstanceKey == "" {
			continue
		}
		items++
		if a.Status != models.AttemptStatusCompleted {
			t.Errorf("item %s ended %s", a.InstanceKey, a.Status)
		}
		out, err := w.artifacts.ReadArtifact(run.ID, "work", a.InstanceKey)
		if err != nil || len(out.Rows) != 1 {
			t.Errorf("item %s has no output: %v, %v", a.InstanceKey, out, err)
		}
	}
	if items != 4 {
		t.Errorf("%d items recorded, want 4", items)
	}
}

// The same for a page of a paginated source (#143): the page that was being
// read when its worker was killed is read again, and the others are not.
func TestAKilledWorkersPageIsReadByAnother(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("kills a process with SIGKILL")
	}
	var mu sync.Mutex
	requests := map[string]int{}
	asked := func(page string) int {
		mu.Lock()
		defer mu.Unlock()
		return requests[page]
	}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page := r.URL.Query().Get("page")
		mu.Lock()
		requests[page]++
		first := requests[page] == 1
		mu.Unlock()
		if page == "2" && first {
			<-r.Context().Done() // until its worker is gone
			return
		}
		_, _ = fmt.Fprintf(w, `{"rows":[{"page":%s}],"pages":4}`, page)
	}))
	t.Cleanup(api.Close)

	w := newKilledWorkerTest(t, t.TempDir(), "BROKOLI_OUTBOUND_ALLOW_LOOPBACK=1")
	wait := w.start(t, &models.Pipeline{
		ID: "killed-page", Name: "Killed page",
		Nodes: []models.Node{{ID: "api", Type: models.NodeTypeSourceAPI, Name: "API", Config: map[string]any{
			"url": api.URL, "records": "rows", "timeout": 60,
			"pagination": map[string]any{"strategy": "numbered", "total_pages_path": "pages"},
			"execution":  map[string]any{"max_concurrency": 4},
		}}},
	})
	waitFor(t, "page 2 to be the only one left, and being read", func() bool {
		return asked("2") == 1 && w.queue.Len() == 1 && len(settledJobs(t, w.queue)) == 3
	})
	w.killHolder(t)
	run := wait()

	for page, want := range map[string]int{"1": 1, "2": 2, "3": 1, "4": 1, "5": 0} {
		if n := asked(page); n != want {
			t.Errorf("page %s was read %d times, want %d", page, n, want)
		}
	}
	out, err := w.artifacts.ReadArtifact(run.ID, "api", "")
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(out.Columns, out.Rows); got != "[page] [map[page:1] map[page:2] map[page:3] map[page:4]]" {
		t.Errorf("the source read %s", got)
	}
}

type settledJob struct{ deliveries, settledBy int }

func settledJobs(t *testing.T, q *fileQueue) []settledJob {
	t.Helper()
	rows, err := q.db.Query(`SELECT deliveries, settled_by FROM jobs WHERE settled_by != 0`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []settledJob
	for rows.Next() {
		var j settledJob
		if err := rows.Scan(&j.deliveries, &j.settledBy); err != nil {
			t.Fatal(err)
		}
		out = append(out, j)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(60 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("waited 60s for %s", what)
		}
	}
}
