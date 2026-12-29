package engine

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
)

// An output that was spilled is stored once: the blob the next node reads
// is the artifact a resume reads. It was encoded and written twice, once as
// Arrow and once as NDJSON. A resume, and a resume of that one, get the
// same rows back in the same order and with the same types.
func TestASpilledOutputIsStoredOnceAndResumesFromThatBlob(t *testing.T) {
	eng, s, dir := newBlobReclaimEngine(t)
	artifacts := NewLocalDiskArtifactStore(filepath.Join(dir, "artifacts"))
	written := &countingBlobs{Store: artifacts.blobs}
	artifacts.blobs = written
	eng.ArtifactStore = artifacts

	in, out := filepath.Join(dir, "in.csv"), filepath.Join(dir, "missing", "out.csv")
	if err := os.WriteFile(in, []byte("zeta,amount,active\nb,2.5,true\nc,30,false\na,9007199254740993,true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The sink's directory is a file, so the run fails after the sort.
	if err := os.WriteFile(filepath.Dir(out), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	node := func(id string, typ models.NodeType, config map[string]any) models.Node {
		config["max_retries"] = float64(0)
		return models.Node{ID: id, Name: id, Type: typ, Config: config}
	}
	pipe := &models.Pipeline{
		ID: "p-once", Name: "Once", Enabled: true,
		Nodes: []models.Node{
			node("src", models.NodeTypeSourceFile, map[string]any{"path": in, "format": "csv"}),
			node("sorted", models.NodeTypeTransform, map[string]any{"rules": []any{map[string]any{"type": "sort", "columns": []any{"zeta"}, "ascending": true}}}),
			node("out", models.NodeTypeSinkFile, map[string]any{"path": out, "format": "csv"}),
		},
		Edges: []models.Edge{{From: "src", To: "sorted"}, {From: "sorted", To: "out"}},
	}
	if err := s.CreatePipeline(pipe); err != nil {
		t.Fatal(err)
	}

	run, _ := eng.RunPipeline(pipe.ID)
	if run == nil || run.Status != models.RunStatusFailed {
		t.Fatalf("first run: %+v, want it to fail at the sink", run)
	}
	// Counted as writes and not as files: the store is content-addressed,
	// so encoding the same rows twice can leave one file.
	if n := written.puts.Load(); n != 2 {
		t.Errorf("the run wrote %d blobs, want one for each of the two outputs", n)
	}

	for attempt := 1; attempt <= 2; attempt++ {
		if attempt == 2 {
			if err := os.Remove(filepath.Dir(out)); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(filepath.Dir(out), 0o750); err != nil {
				t.Fatal(err)
			}
		}
		resumed, err := resumeAndWait(t, eng, run.ID, "")
		if resumed == nil {
			t.Fatalf("resume %d: %v", attempt, err)
		}
		run = resumed // the first one fails at the sink again
		ds, err := artifacts.ReadArtifact(run.ID, "sorted", "")
		if err != nil {
			t.Fatalf("resume %d carries no output of the sort: %v", attempt, err)
		}
		if len(ds.Rows) != 3 || strings.Join(ds.Columns, " ") != "zeta amount active" || ds.Rows[0]["zeta"] != "a" {
			t.Errorf("resume %d restored %v %v", attempt, ds.Columns, ds.Rows)
		}
	}
	if run.Status != models.RunStatusSuccess {
		t.Fatalf("the last resume ended %s: %s", run.Status, run.Error)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if want := "zeta,amount,active\na,9007199254740993,true\nb,2.5,true\nc,30,false\n"; string(got) != want {
		t.Errorf("the resumed sink wrote\n%s\nwant\n%s", got, want)
	}
}

// countingBlobs counts the blobs written.
type countingBlobs struct {
	artifact.Store
	puts atomic.Int64
}

func (c *countingBlobs) Put(ctx context.Context, namespace string, r io.Reader, opts artifact.PutOptions) (*artifact.ArtifactRef, error) {
	c.puts.Add(1)
	return c.Store.Put(ctx, namespace, r, opts)
}

// scratchBlobStore keeps its artifacts apart from its blobs, as the SQL
// store does, and counts how each arrives.
type scratchBlobStore struct {
	*LocalDiskArtifactStore
	refs int
}

func (s *scratchBlobStore) DeleteTransientBlobs(string) error { return nil }

func (s *scratchBlobStore) WriteArtifactRef(runID, nodeID, instanceKey string, ref *artifact.DatasetRef) error {
	s.refs++
	return s.LocalDiskArtifactStore.WriteArtifactRef(runID, nodeID, instanceKey, ref)
}

// A store whose blobs are scratch gets the rows the runner has in memory:
// from a reference it would have to read them back and convert them.
func TestAStoreWithScratchBlobsGetsTheRowsAndNotAReference(t *testing.T) {
	eng, s, dir := newBlobReclaimEngine(t)
	artifacts := &scratchBlobStore{LocalDiskArtifactStore: NewLocalDiskArtifactStore(filepath.Join(dir, "artifacts"))}
	eng.ArtifactStore = artifacts
	if keepsArtifactsAsBlobs(artifacts) || !keepsArtifactsAsBlobs(artifacts.LocalDiskArtifactStore) {
		t.Fatal("the two stores are told apart the wrong way round")
	}
	in := filepath.Join(dir, "in.csv")
	if err := os.WriteFile(in, []byte("a\n2\n1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pipe := &models.Pipeline{ID: "p-scratch", Name: "Scratch", Enabled: true, Nodes: []models.Node{
		{ID: "one", Name: "one", Type: models.NodeTypeSourceFile, Config: map[string]any{"path": in, "format": "csv"}},
		{ID: "two", Name: "two", Type: models.NodeTypeSourceFile, Config: map[string]any{"path": in, "format": "csv"}},
		{ID: "union", Name: "union", Type: models.NodeTypeUnion, Config: map[string]any{}},
	}, Edges: []models.Edge{{From: "one", To: "union"}, {From: "two", To: "union"}}}
	if err := s.CreatePipeline(pipe); err != nil {
		t.Fatal(err)
	}
	run, err := eng.RunPipeline(pipe.ID)
	if err != nil || run.Status != models.RunStatusSuccess {
		t.Fatalf("run %+v: %v", run, err)
	}
	ds, err := artifacts.ReadArtifact(run.ID, "union", "")
	if err != nil || len(ds.Rows) != 4 {
		t.Fatalf("artifact of the union: %+v, %v", ds, err)
	}
	// The sources stream, so their rows exist only as blobs.
	if artifacts.refs != 2 {
		t.Errorf("%d references written, want only those of the two sources", artifacts.refs)
	}
}
