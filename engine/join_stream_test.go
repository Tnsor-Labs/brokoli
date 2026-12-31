package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

func joinTestOutputs(t testing.TB) *nodeOutputs {
	t.Helper()
	return newNodeOutputs(artifact.NewLocalDiskStore(t.TempDir()), "join-test", 1)
}

// putCounter counts what is stored.
type putCounter struct {
	artifact.Store
	puts int
}

func (c *putCounter) Put(ctx context.Context, namespace string, r io.Reader, opts artifact.PutOptions) (*artifact.ArtifactRef, error) {
	c.puts++
	return c.Store.Put(ctx, namespace, r, opts)
}

// storedSide puts a dataset in the store, as a large upstream output is.
func storedSide(t testing.TB, outputs *nodeOutputs, ds *common.DataSet) joinSide {
	t.Helper()
	ref, err := outputs.spill(ds, "")
	if err != nil {
		t.Fatal(err)
	}
	return joinSide{ref: ref}
}

// streamedSide is storedSide for an output that is written batch by batch.
func streamedSide(t testing.TB, outputs *nodeOutputs, ds *common.DataSet) joinSide {
	t.Helper()
	ref, err := outputs.PutStream(emitBatches(ds), func() []string { return ds.Columns })
	if err != nil {
		t.Fatal(err)
	}
	return joinSide{ref: ref}
}

// joinTestSide has repeated keys, keys the other side lacks, null keys, and
// numbers spelled as int64 and float64.
func joinTestSide(rng *rand.Rand, name string, rows int) *common.DataSet {
	ds := &common.DataSet{Columns: []string{"id", "label", name}}
	for i := range rows {
		var id any = int64(rng.IntN(rows))
		switch rng.IntN(10) {
		case 0:
			id = nil
		case 1:
			id = float64(id.(int64)) + 0.5
		}
		ds.Rows = append(ds.Rows, common.DataRow{"id": id, "label": fmt.Sprintf("%s-%d", name, i), name: float64(i) / 4})
	}
	return ds
}

func materialize(t testing.TB, outputs *nodeOutputs, ref *artifact.DatasetRef) *common.DataSet {
	t.Helper()
	outputs.PutRef("result", ref)
	ds, _, err := outputs.Get("result")
	if err != nil {
		t.Fatal(err)
	}
	return ds
}

// The streamed join is the in-memory one: same rows, same order, whether or
// not it goes to disk.
func TestStreamJoinMatchesTheJoinInMemory(t *testing.T) {
	rng := rand.New(rand.NewPCG(328, 1))
	left, right := joinTestSide(rng, "l", 700), joinTestSide(rng, "r", 900)
	outputs := joinTestOutputs(t)
	counter := &putCounter{Store: outputs.blobs}
	outputs.blobs = counter
	stored := [2]joinSide{storedSide(t, outputs, left), storedSide(t, outputs, right)}
	t.Setenv("BROKOLI_STREAM_CODEC", "ndjson")
	asText := [2]joinSide{streamedSide(t, outputs, left), streamedSide(t, outputs, right)}
	t.Setenv("BROKOLI_STREAM_CODEC", "")
	if stored[1].ref.Format != artifact.FormatArrowIPC || asText[1].ref.Format != artifact.FormatNDJSON {
		t.Fatalf("stored as %s and %s", stored[1].ref.Format, asText[1].ref.Format)
	}

	for _, joinType := range []JoinType{JoinInner, JoinLeft, JoinRight, JoinFull} {
		for _, options := range []JoinOptions{{}, {CollisionPolicy: JoinCollisionAlias, RightAlias: "x"}} {
			for _, rightKey := range []string{"id", "r"} {
				want, err := JoinDatasetsWithOptions(left, right, "id", rightKey, joinType, options)
				if err != nil {
					t.Fatal(err)
				}
				// The in-memory result, once through the same encoding.
				want = materialize(t, outputs, storedSide(t, outputs, want).ref)
				for name, c := range map[string]struct {
					left, right joinSide
					memory      int64
					onDisk      bool
					onColumns   bool
				}{
					"on columns":        {stored[0], stored[1], 1 << 30, false, true},
					"in memory":         {asText[0], asText[1], 1 << 30, false, false},
					"left is text":      {asText[0], stored[1], 1 << 30, false, false},
					"on disk":           {stored[0], stored[1], 20 << 10, true, true},
					"text on disk":      {asText[0], asText[1], 20 << 10, true, false},
					"one side inline":   {joinSide{data: left}, stored[1], 1 << 30, false, true},
					"inline on disk":    {joinSide{data: left}, stored[1], 20 << 10, true, true},
					"other side inline": {stored[0], joinSide{data: right}, 1 << 30, false, true},
					"other on disk":     {stored[0], joinSide{data: right}, 20 << 10, true, true},
				} {
					t.Run(fmt.Sprintf("%s/%s/%s/%s", joinType, options.CollisionPolicy, rightKey, name), func(t *testing.T) {
						plan, err := newJoinPlan(left.Columns, right.Columns, "id", rightKey, joinType, options)
						if err != nil {
							t.Fatal(err)
						}
						if ref, _, err := joinOnColumns(t.Context(), outputs, c.left, c.right, plan, c.memory); err != nil || (ref != nil) != c.onColumns {
							t.Fatalf("on columns: %v, %v", ref != nil, err)
						}
						counter.puts = 0
						ref, partitions, err := streamJoin(t.Context(), outputs, c.left, c.right, plan, c.memory)
						if err != nil {
							t.Fatal(err)
						}
						if counter.puts != 1 {
							t.Errorf("joined %d times", counter.puts)
						}
						if (partitions > 1) != c.onDisk {
							t.Fatalf("split into %d partitions", partitions)
						}
						got := materialize(t, outputs, ref)
						if !reflect.DeepEqual(got.Columns, want.Columns) || len(got.Rows) != len(want.Rows) || ref.RowCount != int64(len(want.Rows)) {
							t.Fatalf("got %d rows of %v, want %d of %v", len(got.Rows), got.Columns, len(want.Rows), want.Columns)
						}
						for i := range want.Rows {
							if !reflect.DeepEqual(got.Rows[i], want.Rows[i]) {
								t.Fatalf("row %d is %v, want %v", i, got.Rows[i], want.Rows[i])
							}
						}
					})
				}
			}
		}
	}
}

func TestStreamJoinCleansUp(t *testing.T) {
	for _, format := range []string{artifact.FormatArrowIPC, artifact.FormatNDJSON} { // on columns, and on rows
		t.Run(format, func(t *testing.T) { testStreamJoinCleansUp(t, format) })
	}
}

func testStreamJoinCleansUp(t *testing.T, format string) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	rng := rand.New(rand.NewPCG(328, 2))
	left, right := joinTestSide(rng, "l", 500), joinTestSide(rng, "r", 500)
	outputs := joinTestOutputs(t)
	plan, err := newJoinPlan(left.Columns, right.Columns, "id", "id", JoinFull, JoinOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if format == artifact.FormatNDJSON {
		t.Setenv("BROKOLI_STREAM_CODEC", "ndjson")
	}
	sides := [2]joinSide{streamedSide(t, outputs, left), streamedSide(t, outputs, right)}
	if sides[0].ref.Format != format {
		t.Fatalf("stored as %s", sides[0].ref.Format)
	}
	leftovers := func() []string {
		found, _ := filepath.Glob(filepath.Join(tmp, "brokoli-join-*"))
		return found
	}

	if _, partitions, err := streamJoin(t.Context(), outputs, sides[0], sides[1], plan, 10<<10); err != nil || partitions == 0 {
		t.Fatalf("%d partitions, %v", partitions, err)
	}
	if found := leftovers(); len(found) > 0 {
		t.Errorf("a finished join left %v", found)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := streamJoin(ctx, outputs, sides[0], sides[1], plan, 10<<10); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled join returned %v", err)
	}

	// One key on every row cannot be split, so the limit has to say so.
	for _, row := range right.Rows {
		row["id"] = int64(1)
	}
	t.Setenv("BROKOLI_DATASET_MEMORY_BUDGET", "20000")
	_, _, err = streamJoin(t.Context(), outputs, sides[0], joinSide{data: right}, plan, 10<<10)
	if err == nil || !strings.Contains(err.Error(), "share few values") {
		t.Errorf("a join over the memory budget returned %v", err)
	}
	if found := leftovers(); len(found) > 0 {
		t.Errorf("failed joins left %v", found)
	}
}

func TestRowSpoolKeepsTypes(t *testing.T) {
	columns := []string{"v", "missing", "null"}
	spool, err := newRowSpool(t.TempDir(), columns)
	if err != nil {
		t.Fatal(err)
	}
	defer spool.discard()
	values := []any{
		true, false, int64(math.MinInt64), int64(math.MaxInt64), 5.0, -0.1, math.Inf(1), "", "<nil>", "a\x00b\n",
		[]byte{0, 255}, common.Binary("\x00\xff"), time.Date(2026, 12, 23, 1, 2, 3, 4, time.UTC), map[string]any{"n": int64(1) << 60, "l": []any{"x", nil}},
	}
	for i, v := range values {
		if err := spool.write(joinInput{ordinal: int64(i), key: "k", hasKey: i%2 == 0, row: common.DataRow{"v": v, "null": nil}}); err != nil {
			t.Fatal(err)
		}
	}
	r, err := spool.rewind()
	if err != nil {
		t.Fatal(err)
	}
	for i, v := range values {
		in, err := r.next()
		if err != nil {
			t.Fatal(err)
		}
		if want := (common.DataRow{"v": v, "null": nil}); !reflect.DeepEqual(in.row, want) {
			t.Errorf("row %d came back as %#v, want %#v", i, in.row, want)
		}
		if in.ordinal != int64(i) || in.hasKey != (i%2 == 0) {
			t.Errorf("row %d came back as %+v", i, in)
		}
	}
	if _, err := r.next(); err != io.EOF {
		t.Errorf("after the last row: %v", err)
	}
}

func TestATruncatedRowSpoolIsAnError(t *testing.T) {
	spool, err := newRowSpool(t.TempDir(), []string{"v"})
	if err != nil {
		t.Fatal(err)
	}
	defer spool.discard()
	for range 3 {
		if err := spool.write(joinInput{row: common.DataRow{"v": "text"}}); err != nil {
			t.Fatal(err)
		}
	}
	r, err := spool.rewind()
	if err != nil {
		t.Fatal(err)
	}
	info, err := spool.file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(spool.file.Name(), info.Size()*2/3); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := r.next(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.next(); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("a file cut short read as %v", err)
	}
}

// The same pipeline with streaming on and off writes the same file.
func TestAJoinOfStoredInputsStreams(t *testing.T) {
	run := func(streaming bool) (file, log string) {
		eng, s := newExecCtxTestEngine(t)
		eng.ArtifactStore = NewLocalDiskArtifactStore(filepath.Join(t.TempDir(), "artifacts"))
		eng.StreamThresholdBytes = -1
		if streaming {
			eng.SpillThresholdBytes, eng.StreamThresholdBytes = 1, 1
		}
		source := func(id, script string) models.Node {
			return models.Node{ID: id, Type: models.NodeTypeCode, Name: id,
				Capabilities: []string{models.CapabilitySource, models.CapabilityDatasetOutput},
				Config:       map[string]any{"script": script}}
		}
		out := filepath.Join(t.TempDir(), "out.csv")
		pipeline := &models.Pipeline{
			ID: "p-join", Name: "Join", Enabled: true,
			Nodes: []models.Node{
				source("orders", `output_data = {"columns": ["id", "customer"], "rows": [{"id": i, "customer": i % 70} for i in range(2000)]}`),
				source("customers", `output_data = {"columns": ["customer", "name"], "rows": [{"customer": i, "name": f"c{i}"} for i in range(50, 90)]}`),
				{ID: "join", Type: models.NodeTypeJoin, Name: "Join", Config: map[string]any{"left_key": "customer", "join_type": "full"}},
				{ID: "sink", Type: models.NodeTypeSinkFile, Name: "Sink", Config: map[string]any{"path": out, "format": "csv"}},
			},
			Edges: []models.Edge{{From: "orders", To: "join"}, {From: "customers", To: "join"}, {From: "join", To: "sink"}},
		}
		if err := s.CreatePipeline(pipeline); err != nil {
			t.Fatal(err)
		}
		result, err := eng.RunPipeline(pipeline.ID)
		if err != nil || result.Status != models.RunStatusSuccess {
			t.Fatalf("run = %+v, %v", result, err)
		}
		written, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		logs, err := s.GetLogs(result.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range logs {
			if strings.HasPrefix(l.Message, "full join on") {
				log = l.Message
			}
		}
		return string(written), log
	}
	batch, _ := run(false)
	streamed, log := run(true)
	if streamed != batch || strings.Count(batch, "\n") != 2021 {
		t.Errorf("streamed %d lines, in memory %d", strings.Count(streamed, "\n"), strings.Count(batch, "\n"))
	}
	if !strings.HasSuffix(log, "2000 + 40 -> 2020 rows, streamed with the right side in memory") {
		t.Errorf("the join logged %q", log)
	}
}
