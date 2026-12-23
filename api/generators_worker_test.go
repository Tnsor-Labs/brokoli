package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/engine"
	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/store"
)

// Generators whose runs execute on a worker (#1149): the worker sends what
// they returned, and the server applies it.

// remoteBed adds the server's endpoint for workers.
type remoteBed struct {
	*generatorBed
	url string
	// answered is called after each apply, before the worker hears of it,
	// and reports whether the answer gets there.
	answered func() bool
}

func newRemoteBed(t *testing.T, mode string) *remoteBed {
	t.Helper()
	b := &remoteBed{generatorBed: newGeneratorBed(t, mode), answered: func() bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := httptest.NewRecorder()
		ApplyForWorker(rec, r, b.eng, r.URL.Query().Get("run"))
		if !b.answered() {
			panic(http.ErrAbortHandler)
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	}))
	t.Cleanup(srv.Close)
	b.url = srv.URL
	return b
}

func (b *remoteBed) post(runID, body string) (int, string) {
	b.t.Helper()
	resp, err := http.Post(b.url+"/?run="+runID, "application/json", strings.NewReader(body))
	if err != nil {
		b.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		b.t.Fatal(err)
	}
	return resp.StatusCode, string(raw)
}

// worker is an engine that saves nothing itself.
func (b *remoteBed) worker() *engine.Engine {
	w := engine.NewEngine(b.s)
	w.PipelineApplier = engine.ServerApplier{Wait: []time.Duration{time.Millisecond, time.Millisecond}, Send: func(ctx context.Context, runID string, result []byte) ([]byte, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.url+"/?run="+runID, strings.NewReader(string(result)))
		if err != nil {
			return nil, err
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		answer, err := io.ReadAll(resp.Body)
		if err == nil && resp.StatusCode != http.StatusOK {
			err = fmt.Errorf("%d %s", resp.StatusCode, answer)
			if resp.StatusCode < 500 {
				err = errors.Join(extensions.ErrResultRefused, err)
			}
		}
		return answer, err
	}}
	b.t.Cleanup(func() { _ = w.Close(context.Background()) })
	return w
}

// running is a run of pipeline id that a worker is executing.
func (b *remoteBed) running(pipelineID string) string {
	b.t.Helper()
	versions, err := b.s.ListPipelineVersions(pipelineID)
	if err != nil || len(versions) == 0 {
		b.t.Fatalf("versions: %v, %v", versions, err)
	}
	now := time.Now().UTC()
	run := &models.Run{ID: common.NewID(), PipelineID: pipelineID, Status: models.RunStatusRunning, StartedAt: &now, PipelineVersion: versions[0].Version}
	if err := b.s.CreateRun(run); err != nil {
		b.t.Fatal(err)
	}
	return run.ID
}

func (b *remoteBed) returns(pipelines ...engine.GeneratedPipeline) {
	b.t.Helper()
	rows := []map[string]any{}
	for _, p := range pipelines {
		rows = append(rows, map[string]any{"key": p.Key, "pipeline": p.Definition})
	}
	data, err := json.Marshal(rows)
	if err != nil {
		b.t.Fatal(err)
	}
	if err := os.WriteFile(b.file, data, 0o600); err != nil {
		b.t.Fatal(err)
	}
}

func body(pipelines ...engine.GeneratedPipeline) string {
	data, _ := json.Marshal(map[string]any{"pipelines": pipelines})
	return string(data)
}

func TestAWorkersGeneratorMakesUpdatesAndRetires(t *testing.T) {
	b := newRemoteBed(t, "auto")
	w := b.worker()
	run := func(want models.RunStatus) *models.Run {
		t.Helper()
		run, err := w.RunPipeline(b.id)
		if run == nil || run.Status != want {
			t.Fatalf("run = %+v, %v; want %s", run, err, want)
		}
		return run
	}

	b.returns(site("a", "https://a.example.com"), site("b", "https://b.example.com"))
	run(models.RunStatusSuccess)
	if !b.made("a").Enabled || b.made("b").Source != models.PipelineSourceGenerated {
		t.Fatalf("made %+v", b.made("a"))
	}

	b.returns(site("a", "https://a2.example.com"))
	run(models.RunStatusSuccess)
	if url := b.made("a").Nodes[0].Config["url"]; url != "https://a2.example.com" {
		t.Fatalf("a reads %v after the update", url)
	}
	if b.made("b").Enabled {
		t.Fatal("b was not retired")
	}

	// What the server refuses fails the run, in the server's words.
	b.returns(site("a", "https://a2.example.com"), engine.GeneratedPipeline{Key: "bad", Definition: json.RawMessage(`{"name":"","nodes":[],"edges":[]}`)})
	if failed := run(models.RunStatusFailed); !strings.Contains(failed.Error, "nothing was applied") {
		t.Fatalf("error = %q", failed.Error)
	}
}

func TestALostAnswerIsGivenAgain(t *testing.T) {
	b := newRemoteBed(t, "auto")
	b.returns(site("a", "https://a.example.com"))
	asked := 0
	b.answered = func() bool { asked++; return asked > 2 }
	run, err := b.worker().RunPipeline(b.id)
	if err != nil || run.Status != models.RunStatusSuccess || asked != 3 {
		t.Fatalf("run = %+v, %v after %d requests", run, err, asked)
	}
	if n := b.versions("a"); n != 1 {
		t.Fatalf("a has %d versions, want 1", n)
	}

	b.answered = func() bool { return true }
	id := b.running(b.id)
	_, first := b.post(id, body(site("a", "https://a.example.com"), site("b", "https://b.example.com")))
	if _, again := b.post(id, body(site("a", "https://a.example.com"), site("b", "https://b.example.com"))); again != first || !strings.Contains(first, engine.GeneratedCreated) {
		t.Fatalf("first %s\nagain %s", first, again)
	}
	// Another result is another question.
	if _, other := b.post(id, body(site("a", "https://a.example.com"))); !strings.Contains(other, engine.GeneratedRetired) {
		t.Fatalf("another result: %s", other)
	}

	// The author's access is checked each time, also for an old answer.
	if err := b.eng.PipelineApplier.(*generators).gs.setAuthor(b.id, generatorAuthor{UserID: "gone", Kind: UserKindPerson}); err != nil {
		t.Fatal(err)
	}
	if _, refused := b.post(id, body(site("a", "https://a.example.com"))); !strings.Contains(refused, "error") {
		t.Fatalf("after the author changed: %s", refused)
	}
}

func TestTheServerBelievesOnlyTheReturnedPipelines(t *testing.T) {
	b := newRemoteBed(t, "review")
	b.apply(b.request(true, site("a", "https://a.example.com")), "a=created")
	id := b.running(b.id)

	// The generator reviews its changes, whatever the worker says.
	claim := strings.Replace(body(site("a", "https://a2.example.com")), "{", `{"Review":false,"review":false,"generator":{"id":"other"},"max_nodes":500,`, 1)
	if code, reply := b.post(id, claim); code != http.StatusOK || !strings.Contains(reply, engine.GeneratedProposed) {
		t.Fatalf("%d %s", code, reply)
	}
	// The worker's checks are made again.
	for name, tc := range map[string]struct{ body, want string }{
		"nothing":       {body(), "allow_empty"},
		"the same key":  {body(site("a", "https://a.example.com"), site("a", "https://b.example.com")), "same key"},
		"no key":        {body(site(" ", "https://a.example.com")), "empty"},
		"no definition": {`{"pipelines":[{"key":"x"}]}`, "must be an object"},
	} {
		if code, reply := b.post(id, tc.body); code != http.StatusOK || !strings.Contains(reply, tc.want) {
			t.Errorf("%s: %d %s, want it to say %q", name, code, reply, tc.want)
		}
	}
}

func TestAWorkerCannotApplyForJustAnyRun(t *testing.T) {
	b := newRemoteBed(t, "auto")
	b.save("eve", http.MethodPost, "/api/pipelines", map[string]any{
		"name": "Plain", "pipeline_id": "plain", "enabled": true,
		"nodes": []any{map[string]any{"id": "read", "type": "source_file", "name": "Read", "config": map[string]any{"path": b.file, "format": "json"}}},
		"edges": []any{},
	})
	finished := b.running(b.id)
	run, err := b.s.GetRun(finished)
	if err != nil {
		t.Fatal(err)
	}
	run.Status = models.RunStatusCancelled
	if err := b.s.UpdateRun(run); err != nil {
		t.Fatal(err)
	}
	before := b.count()
	good := body(site("a", "https://a.example.com"))
	for name, tc := range map[string]struct {
		run, body string
		want      int
	}{
		"an unknown run":     {"nope", good, http.StatusConflict},
		"a finished run":     {finished, good, http.StatusConflict},
		"an ordinary run":    {b.running(b.pipelineID("Plain")), good, http.StatusConflict},
		"not JSON":           {b.running(b.id), "{", http.StatusBadRequest},
		"more than is taken": {b.running(b.id), `{"pipelines":[{"key":"` + strings.Repeat("x", engine.MaxGeneratorResult) + `"}]}`, http.StatusRequestEntityTooLarge},
	} {
		if code, reply := b.post(tc.run, tc.body); code != tc.want {
			t.Errorf("%s: %d %s, want %d", name, code, reply, tc.want)
		}
	}
	if after := b.count(); after != before {
		t.Fatalf("%d pipelines, there were %d", after, before)
	}

	// The run executes the version it started with. Once the generator has
	// changed, that is not what its author stands for.
	id := b.running(b.id)
	def := b.definition("auto")
	def["description"] = "changed"
	def["nodes"].([]any)[0].(map[string]any)["name"] = "Read again"
	b.save("eve", http.MethodPut, "/api/pipelines/"+b.id, def)
	if _, reply := b.post(id, good); !strings.Contains(reply, "changed since this run started") {
		t.Fatalf("reply = %s", reply)
	}
}

// A worker that stops waiting does not stop what it asked for.
func TestAnApplyOutlivesTheWorkersConnection(t *testing.T) {
	b := newRemoteBed(t, "auto")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/", strings.NewReader(body(site("a", "https://a.example.com"))))
	ApplyForWorker(rec, req, b.eng, b.running(b.id))
	if !strings.Contains(rec.Body.String(), engine.GeneratedCreated) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

// Several servers may be asked at once. On Postgres the lock is the
// database's, so it also keeps out other processes.
func TestTheGeneratorLockOnPostgres(t *testing.T) {
	uri := os.Getenv("BROKOLI_TEST_POSTGRES_URL")
	if uri == "" {
		t.Skip("BROKOLI_TEST_POSTGRES_URL not set")
	}
	var stores [2]*GeneratorStore
	for i := range stores {
		s, err := store.NewPostgresStore(uri)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		if stores[i], err = NewGeneratorStore(s.RawDB().(*sql.DB)); err != nil {
			t.Fatal(err)
		}
	}
	id := common.NewID()
	var wg sync.WaitGroup
	var mu sync.Mutex
	held, most := 0, 0
	for i := range 10 {
		wg.Go(func() {
			unlock, err := stores[i%2].lock(t.Context(), id)
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			held++
			most = max(most, held)
			mu.Unlock()
			time.Sleep(5 * time.Millisecond)
			mu.Lock()
			held--
			mu.Unlock()
			unlock()
		})
	}
	wg.Wait()
	if most != 1 {
		t.Fatalf("%d held the lock at once", most)
	}

	unlock, err := stores[0].lock(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := stores[1].lock(ctx, id); err == nil {
		t.Fatal("a held lock was taken")
	}
	other, err := stores[1].lock(t.Context(), common.NewID())
	if err != nil {
		t.Fatal(err)
	}
	other()

	if err := stores[0].saveAnswer(id, "r", "q", []engine.GeneratedChange{{Key: "a", Action: "created"}}); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := stores[1].answer(id, "r", "q"); err != nil || !ok || len(got) != 1 || got[0].Key != "a" {
		t.Fatalf("answer = %v, %v, %v", got, ok, err)
	}
	if _, ok, err := stores[1].answer(id, "r2", "q"); err != nil || ok {
		t.Fatalf("another run's answer = %v, %v", ok, err)
	}
}
