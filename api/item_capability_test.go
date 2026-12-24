package api

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/engine"
	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/taskbundlev2"
	"github.com/Tnsor-Labs/brokoli/store"
	"github.com/Tnsor-Labs/brokoli/store/storetest"
)

// The grants of a mapped node's items (#977): each item stores its files
// under a grant of its own.

// itemAttempts has an attempt, with its own fencing generation, per item.
type itemAttempts struct {
	store.Store
	store.ExecutionAttemptStore
	generations map[string]int64
}

func (s *itemAttempts) GetExecutionAttempt(_, _, instanceKey string, _ int) (*models.ExecutionAttempt, error) {
	generation, ok := s.generations[instanceKey]
	if !ok {
		return nil, nil
	}
	return &models.ExecutionAttempt{InstanceKey: instanceKey, FencingGeneration: generation}, nil
}

func TestAnItemsGrantIsForThatItem(t *testing.T) {
	const awkward = `key:a/b?c=d&e #%2F "ü"`
	rig := newBlobRig(t, 0)
	attempts := &itemAttempts{generations: map[string]int64{"": 7, "key:a": 7, "key:b": 7, awkward: 7}}
	rig.h.store = attempts
	server := httptest.NewServer(rig.router)
	t.Cleanup(server.Close)

	store := func(grantFor, sentAs string) error {
		grant := anyObjectWriteCap()
		grant.InstanceKey = grantFor
		_, err := (&artifact.CapabilityStore{
			BaseURL: server.URL, RunID: "run-1", NodeID: "task", InstanceKey: sentAs,
			WriteCapability: rig.token(t, grant),
			HTTPClient:      &http.Client{Transport: orgInjector{org: "org-1", base: http.DefaultTransport}},
		}).Put(context.Background(), "", strings.NewReader("a file"), artifact.PutOptions{})
		return err
	}

	for _, key := range []string{"", "key:a", awkward} {
		if err := store(key, key); err != nil {
			t.Errorf("the grant of item %q was refused for it: %v", key, err)
		}
	}
	for _, c := range []struct{ grantFor, sentAs string }{
		{"key:a", "key:b"},
		{"key:a", ""},
		{"", "key:a"},
		{"key:a", "key:unknown"},
	} {
		if err := store(c.grantFor, c.sentAs); err == nil || !strings.Contains(err.Error(), "403") {
			t.Errorf("the grant of item %q, used for %q: %v, want 403", c.grantFor, c.sentAs, err)
		}
	}

	attempts.generations["key:a"] = 8
	if err := store("key:a", "key:a"); err == nil || !strings.Contains(err.Error(), "403") {
		t.Errorf("a grant whose item was claimed again: %v, want 403", err)
	}
	if err := store("key:b", "key:b"); err != nil {
		t.Errorf("claiming one item again fenced off another: %v", err)
	}
}

// workerQueue runs each job as a remote worker does, one that has no blob
// store and so can only store a file through the server.
type workerQueue struct {
	store     *store.SQLiteStore
	artifacts engine.ArtifactStore
}

func (q *workerQueue) Enqueue(job extensions.RunJob) error {
	go func() {
		out, err := engine.ExecuteTaskWorkOrderContext(context.Background(), q.store, job.RunID, job.NodeID, job.WorkOrder)
		if err == nil {
			err = q.artifacts.WriteArtifact(job.RunID, job.NodeID, job.InstanceKey, out)
		}
		if err != nil {
			_ = q.store.FailAttempt(job.RunID, job.NodeID, job.InstanceKey, job.Attempt, job.FencingGeneration, err.Error())
			return
		}
		_ = q.store.CompleteAttempt(job.RunID, job.NodeID, job.InstanceKey, job.Attempt, job.FencingGeneration)
	}()
	return nil
}

func (q *workerQueue) Dequeue() (extensions.RunJob, error) {
	return extensions.RunJob{}, extensions.ErrQueueClosed
}
func (q *workerQueue) Ack(string) error         { return nil }
func (q *workerQueue) Fail(string, error) error { return nil }
func (q *workerQueue) Len() int                 { return 0 }
func (q *workerQueue) Close() error             { return nil }

func TestARemoteMappedTaskStoresEveryItemsFile(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not on PATH")
	}
	const org = "org-1"
	dir := t.TempDir()
	s, err := storetest.NewSQLiteStore(filepath.Join(dir, "brokoli.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	zero := "sha256:" + strings.Repeat("0", 64)
	bundle, err := taskbundlev2.Assemble(
		map[string]string{"report.py": "def run(input):\n    return ('report ' + list(input)[0]['name']).encode()\n"},
		&taskbundlev2.Manifest{
			Format: taskbundlev2.Format, Name: "report", InterfaceDigest: zero, SourceDigest: zero,
			Payloads: []taskbundlev2.Payload{{
				ID: "python-any", Runtime: taskbundlev2.RuntimePython, OS: "any", Arch: "any",
				Entrypoint: taskbundlev2.Entrypoint{Module: "report", Symbol: "run"},
				Effects:    taskbundlev2.EffectPure, PayloadDigest: zero,
			}},
		})
	if err != nil {
		t.Fatal(err)
	}
	digest := taskbundlev2.DigestOf(bundle)
	if _, err := s.PutTaskBundleV2(org, digest, bundle); err != nil {
		t.Fatal(err)
	}
	names := filepath.Join(dir, "names.csv")
	if err := os.WriteFile(names, []byte("name\nnorth/1\nsouth & west\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	pipeline := &models.Pipeline{
		ID: "reports", Name: "Reports", Enabled: true, OrgID: org, CreatedAt: now, UpdatedAt: now,
		Nodes: []models.Node{
			{ID: "names", Type: models.NodeTypeSourceFile, Name: "Names", Config: map[string]any{"path": names, "format": "csv"}},
			{ID: "report", Type: models.NodeTypeTask, Name: "Report", Config: map[string]any{
				"task_bundle": map[string]any{"digest": digest, "format": taskbundlev2.Format},
				"map":         map[string]any{"over": "names", "key": "name"},
			}, Interface: map[string]any{
				"contract": "brokoli.task-interface/v1",
				"inputs":   map[string]any{"input": map[string]any{"value": map[string]any{"kind": "dataset"}}},
				"outputs":  map[string]any{"result": map[string]any{"value": map[string]any{"kind": "artifact"}}},
			}},
		},
		Edges: []models.Edge{{From: "names", To: "report"}},
	}
	if err := s.CreatePipeline(pipeline); err != nil {
		t.Fatal(err)
	}

	artifacts := engine.NewLocalDiskArtifactStore(filepath.Join(dir, "artifacts"))
	rig := newBlobRig(t, 0)
	rig.h.store, rig.h.blobs = s, artifacts.Blobs()
	var mu sync.Mutex
	var items []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		items = append(items, r.URL.Query().Get(artifact.InstanceParam))
		mu.Unlock()
		r.Header.Set("X-Test-Org", org)
		rig.router.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	t.Setenv("BROKOLI_SERVER_URL", server.URL)

	eng := engine.NewEngine(s)
	eng.ArtifactStore = artifacts
	eng.DataCapIssuer = rig.issuer
	eng.InstanceJobQueue = &workerQueue{store: s, artifacts: artifacts}
	run, err := eng.RunPipeline(pipeline.ID)
	if err != nil || run.Status != models.RunStatusSuccess {
		t.Fatalf("run = %+v, %v", run, err)
	}

	slices.Sort(items)
	if want := []string{"key:north/1", "key:south & west"}; !slices.Equal(items, want) {
		t.Errorf("files were stored for %q, want %q", items, want)
	}
	out, err := artifacts.ReadArtifact(run.ID, "report", "")
	if err != nil || len(out.Rows) != 2 {
		t.Fatalf("output = %v, %v", out, err)
	}
	for _, row := range out.Rows {
		want := "report " + row[engine.MapKeyColumn].(string)
		if row["checksum"] != fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(want))) {
			t.Errorf("item %v refers to %v, want the file %q", row[engine.MapKeyColumn], row["checksum"], want)
		}
	}
}
