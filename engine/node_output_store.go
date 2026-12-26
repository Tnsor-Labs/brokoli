package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// DefaultSpillThresholdBytes is the estimated encoded size at which a node's
// output stops being held in memory for the rest of the run and is written
// to the artifact store instead.
//
// Deliberately high. The problem being solved is a pipeline whose memory use
// scales with the largest result it ever touches; a few megabytes of rows is
// not that, and paying disk I/O for them would make ordinary pipelines
// slower to fix a problem they do not have. Below this, behaviour is exactly
// what it was.
const DefaultSpillThresholdBytes int64 = 64 << 20 // 64 MiB

// sizeEstimateSampleRows is how many rows are encoded to estimate the size
// of a whole dataset.
//
// Encoding every row to decide whether to encode every row would cost the
// serialization twice for datasets that never spill, which is all of them in
// a normal pipeline. Sampling makes the check proportional to the sample
// rather than the data. It is an estimate and named as one: rows with wildly
// uneven sizes will be misjudged, and the consequence of misjudging is
// holding a dataset in memory that could have spilled, or spilling one that
// need not have — never incorrect data.
const sizeEstimateSampleRows = 32

// nodeOutputs holds each node's result for the rest of the run and decides
// whether to keep it in memory.
//
// It exists so that spilling lives in one place. ADR-012 anticipated that
// every node handler would have to learn that its input might be a reference
// to resolve; it does not, because a handler never sees this type. Outputs
// enter and leave as *common.DataSet, and whether the bytes in between sat
// in memory or on disk is not something a handler can observe. One
// implementation to get right, and no change to the node contract.
//
// A spilled output is read back once per consumer. For a fan-out that is
// more reads than holding it in memory would be, which is the trade being
// made: the point is that memory stops scaling with the largest result, and
// re-reading is what that costs.
type nodeOutputs struct {
	mu      sync.Mutex
	inline  map[string]*common.DataSet
	spilled map[string]*artifact.DatasetRef
	// tables holds ADR-023 TableRefs: outputs that were never read out of
	// the database at all. They are run-scoped and never persisted — a
	// barrier materialises to a blob, which is where durability lives.
	tables map[string]*TableRef
	// schemas holds what a node could say about its output columns' real
	// types (#363), for consumers that would otherwise guess them from
	// values. Run-scoped and never persisted, for the same reason tables
	// are: a schema that outlived the run would be a wire format, and
	// absence already means "infer it".
	schemas map[string]columnSchema

	// blobs is where spilled outputs go. Nil disables spilling entirely,
	// which is the case for any runner without an artifact store behind it.
	blobs artifact.Store
	// namespace scopes spilled outputs to this run, so they are reclaimed
	// by the same DeleteRunArtifacts call as everything else the run wrote.
	namespace string
	// threshold is the estimated encoded size at or above which an output
	// spills. Zero or negative disables spilling.
	threshold int64
	// streamThreshold is the encoded size at or above which ADR-019's
	// reference-passing paths engage (see Engine.StreamThresholdBytes) —
	// resolved here alongside threshold so the two knobs travel together.
	// Zero or negative disables reference-passing.
	streamThreshold int64

	// onSpill, when set, is called after an output is spilled. Used for
	// logging; kept as a hook so this type does not need a logger.
	onSpill func(nodeID string, estimatedBytes int64, ref *artifact.DatasetRef)
}

func newNodeOutputs(blobs artifact.Store, namespace string, threshold int64) *nodeOutputs {
	return &nodeOutputs{
		inline:    make(map[string]*common.DataSet),
		spilled:   make(map[string]*artifact.DatasetRef),
		schemas:   make(map[string]columnSchema),
		blobs:     blobs,
		namespace: namespace,
		threshold: threshold,
	}
}

// spillEnabled reports whether this store can spill at all.
func (o *nodeOutputs) spillEnabled() bool {
	return o.blobs != nil && o.namespace != "" && o.threshold > 0
}

// Put records a node's output, spilling it if it is large enough to be worth
// getting out of memory.
//
// A spill failure is not fatal: the output is kept in memory instead. The
// dataset is already in hand and correct, and refusing to continue because
// an optimisation could not be applied would turn a full disk into a failed
// pipeline. The error is returned so the caller can log it.
func (o *nodeOutputs) Put(nodeID string, ds *common.DataSet) error {
	return o.PutPreferring(nodeID, ds, "")
}

// PutPreferring is Put with the format the dataset should be stored in if
// it spills, when the caller has a reason to want one.
//
// The reason that exists today: a node's single input was stored in some
// format, and storing the node's output in the same one keeps a node that
// changed nothing byte-identical, which is what an attested lineage edge
// rests on (#641). Left to itself, spill picks Arrow whenever the whole
// dataset allows, while the stream writer that stored the input may have
// picked NDJSON from its first batch or from BROKOLI_STREAM_CODEC -- the
// same rows in two formats, and no digest could match.
//
// Only a preference for NDJSON changes anything: Arrow is already chosen
// whenever the dataset can be represented in it, and a preference for
// Arrow on a dataset that cannot be is ignored rather than honoured with a
// lossy encoding.
func (o *nodeOutputs) PutPreferring(nodeID string, ds *common.DataSet, preferred string) error {
	if ds == nil {
		return nil
	}
	if !o.spillEnabled() {
		o.putInline(nodeID, ds)
		return nil
	}

	estimate := estimateEncodedSize(ds)
	if estimate < o.threshold {
		o.putInline(nodeID, ds)
		return nil
	}

	ref, err := o.spill(ds, preferred)
	if err != nil {
		o.putInline(nodeID, ds)
		return fmt.Errorf("spill node %s output (%d bytes estimated): %w", nodeID, estimate, err)
	}

	o.mu.Lock()
	delete(o.inline, nodeID)
	o.spilled[nodeID] = ref
	o.mu.Unlock()

	if o.onSpill != nil {
		o.onSpill(nodeID, estimate, ref)
	}
	return nil
}

func (o *nodeOutputs) putInline(nodeID string, ds *common.DataSet) {
	o.mu.Lock()
	o.inline[nodeID] = ds
	delete(o.spilled, nodeID)
	o.mu.Unlock()
}

// spill writes the dataset to the artifact store and returns a reference.
func (o *nodeOutputs) spill(ds *common.DataSet, preferred string) (*artifact.DatasetRef, error) {
	return putDataset(o.blobs, o.namespace, ds, preferred)
}

// putDataset streams ds into a blob and returns the reference to it.
//
// Arrow when the dataset is exactly representable as typed columns,
// NDJSON otherwise. The choice is per dataset and recorded on the ref,
// so a reader never has to guess, and a dataset that cannot round-trip
// through Arrow keeps the encoding that can, and the log says why once
// per cause (see arrowSchemaFor for what disqualifies one).
//
// Worth the branch because the read side is where datasets are paid
// for: a spilled dataset is written once and may be read many times,
// and Arrow decodes 6-8x faster with a quarter of the allocations.
func putDataset(blobs artifact.Store, namespace string, ds *common.DataSet, preferred string) (*artifact.DatasetRef, error) {
	format := artifact.FormatNDJSON
	mediaType := artifact.MediaTypeNDJSON
	encode := func(w io.Writer) error {
		marked, err := encodeNDJSONKeepingBytes(w, ds)
		if marked {
			format = artifact.FormatNDJSONBytes
		}
		return err
	}
	if preferred != artifact.FormatNDJSON {
		if schema, reason := arrowSchemaFor(ds); schema != nil {
			format = artifact.FormatArrowIPC
			mediaType = artifact.MediaTypeArrowIPC
			encode = func(w io.Writer) error { return EncodeArrowIPC(w, ds) }
		} else {
			announceArrowFallback(reason)
		}
	}

	// io.Pipe so the encoder and the store run concurrently and neither
	// holds the encoded form. CloseWithError(nil) behaves as Close, and a
	// failed encode surfaces as a failed Put and not as a truncated blob.
	pr, pw := io.Pipe()
	encoded := make(chan struct{})
	go func() {
		defer close(encoded)
		pw.CloseWithError(encode(pw))
	}()

	ref, err := blobs.Put(context.Background(), namespace, pr, artifact.PutOptions{
		MediaType: mediaType,
	})
	if err != nil {
		_ = pr.CloseWithError(err)
		return nil, err
	}

	_ = pr.Close() // ends the encoder, had the store stopped early
	<-encoded      // and now the format is known

	// Recorded because NDJSON rows do not preserve the order of columns.
	cols, rowCount := []string{}, 0
	if ds != nil {
		if ds.Columns != nil {
			cols = ds.Columns
		}
		rowCount = len(ds.Rows)
	}
	return &artifact.DatasetRef{
		ArtifactRef: *ref,
		Format:      format,
		Columns:     cols,
		RowCount:    int64(rowCount),
	}, nil
}

// PutStream writes a node's output to the blob store as it is produced,
// without the whole dataset ever existing.
//
// spill takes a *common.DataSet, which means the dataset had to fit in
// memory before it could be got out of memory — fine for a node whose
// result is already in hand, useless for a source reading a table larger
// than the worker. produce is handed an emit function instead and calls it
// per batch; the rows are encoded and streamed into the blob as they
// arrive, so the resident set is one batch no matter how many rows pass
// through.
//
// The returned ref carries the row count produce actually emitted, counted
// here rather than trusted from the caller, since it is what every
// downstream consumer reports as the node's row count. columns is called
// after production finishes, because a source does not learn its column
// list until the query has begun returning rows.
//
// Arrow or NDJSON, decided from the first batch the same way spill decides
// from the whole dataset. This wrote NDJSON unconditionally, which meant
// the largest outputs in the product were the only ones that never got the
// faster codec. See arrow_stream_encode.go for why the decision has to
// happen before the first byte and what happens if a later batch disagrees
// with it.
func (o *nodeOutputs) PutStream(produce func(emit func(*common.DataSet) error) error, columns func() []string) (*artifact.DatasetRef, error) {
	if !o.spillEnabled() {
		return nil, fmt.Errorf("stream output: spilling is not enabled")
	}

	pr, pw := io.Pipe()
	type produced struct {
		rows int64
		err  error
	}
	// The producer reports through a channel rather than shared variables:
	// on the error path Put can return before the goroutine has finished,
	// and reading its results then would be a data race.
	done := make(chan produced, 1)

	// The codec is chosen from the first batch and has to be known here,
	// before Put, because the media type labelling the blob is an
	// argument to it. The producer therefore reports its decision on a
	// second channel before writing a byte. Buffered so the producer
	// never blocks on it, and sent exactly once on every path including
	// a producer that fails before its first batch, so the receive below
	// cannot hang.
	writer := newDatasetStreamWriter(pw, streamCodecFromEnv())
	type decision struct {
		mediaType string
		err       error
	}
	decided := make(chan decision, 1)

	go func() {
		decide := func(first *common.DataSet) error {
			mediaType, derr := writer.Decide(first)
			decided <- decision{mediaType: mediaType, err: derr}
			return derr
		}
		sentFirst := false
		err := produce(func(batch *common.DataSet) error {
			if !sentFirst {
				sentFirst = true
				if derr := decide(batch); derr != nil {
					return derr
				}
			}
			return writer.WriteBatch(batch)
		})
		if !sentFirst {
			// No batch ever arrived, so nothing chose a codec. An empty
			// output is NDJSON's "[]" sentinel, which is what every other
			// empty output in the product is.
			if derr := decide(nil); derr != nil && err == nil {
				err = derr
			}
		}
		rows, closeErr := writer.Close()
		if err == nil {
			err = closeErr
		}
		_ = pw.CloseWithError(err)
		done <- produced{rows: rows, err: err}
	}()

	choice := <-decided
	if choice.err != nil {
		// Unblock the producer, which is either already returning this
		// same error or about to block writing into a pipe nobody reads.
		_ = pr.CloseWithError(choice.err)
		<-done
		return nil, choice.err
	}

	ref, putErr := o.blobs.Put(context.Background(), o.namespace, pr, artifact.PutOptions{
		MediaType: choice.mediaType,
	})
	if putErr != nil {
		// Unblock the producer so the wait below cannot hang.
		_ = pr.CloseWithError(putErr)
	}
	res := <-done

	// A genuine producer error (a failing query, a bad row) is the root
	// cause even though it also surfaces as a Put error through the closed
	// pipe. But a producer error that IS a pipe error means the consumer
	// died first, and Put's own error is the root cause there.
	if res.err != nil && !errors.Is(res.err, io.ErrClosedPipe) {
		return nil, res.err
	}
	if putErr != nil {
		return nil, putErr
	}

	cols := []string{}
	if columns != nil {
		if c := columns(); c != nil {
			cols = c
		}
	}
	return &artifact.DatasetRef{
		ArtifactRef: *ref,
		Format:      writer.Format(),
		Columns:     cols,
		RowCount:    res.rows,
	}, nil
}

// Get returns a node's output, reading it back from the artifact store if it
// was spilled. The second return reports whether the node has an output at
// all, matching the map lookup this replaced.
func (o *nodeOutputs) Get(nodeID string) (*common.DataSet, bool, error) {
	o.mu.Lock()
	if ds, ok := o.inline[nodeID]; ok {
		o.mu.Unlock()
		return ds, true, nil
	}
	ref, ok := o.spilled[nodeID]
	o.mu.Unlock()
	if !ok {
		return nil, false, nil
	}

	// Materializing is the one place a reference can still exhaust the
	// worker: streaming consumers read a batch at a time, but a consumer
	// that cannot stream decodes the whole blob into Go maps here. Left
	// unchecked that is an OOM kill, which takes down every other run on
	// the worker and leaves this one to be failed later by recovery with
	// "interrupted mid-execution" — telling the author nothing. Refusing
	// up front costs one run and says exactly what happened.
	if budget := datasetMemoryBudget(); budget > 0 && ref.SizeBytes > budget {
		return nil, true, fmt.Errorf(
			"output of node %s is too large to materialize: %s encoded (budget %s) across %d rows. "+
				"The node consuming it cannot stream, so the whole dataset has to be decoded into memory. "+
				"Narrow the data upstream, send it to a sink that streams (postgres append/overwrite, csv, json), "+
				"or give the worker more memory (BROKOLI_DATASET_MEMORY_BUDGET overrides the budget)",
			nodeID, humanBytes(ref.SizeBytes), humanBytes(budget), ref.RowCount)
	}

	rc, err := o.blobs.Open(context.Background(), &ref.ArtifactRef)
	if err != nil {
		// A spilled output that cannot be read back is a hard failure. The
		// data is not somewhere else — this was the only copy, and handing
		// a downstream node an empty dataset instead is the exact data-loss
		// shape Tnsor-Labs/brokoli#8 exists to prevent.
		return nil, true, fmt.Errorf("read spilled output for node %s: %w", nodeID, err)
	}
	defer rc.Close()

	// Dispatch on the ref's own format, exactly as OpenBatches does.
	// Feeding an Arrow blob to the NDJSON decoder does not error -- it
	// returns ZERO ROWS, which is the silent data loss the comment above
	// exists to prevent, so this must never be assumed rather than read.
	ds, err := decodeDatasetRef(rc, ref)
	if err != nil {
		return nil, true, fmt.Errorf("decode spilled output for node %s: %w", nodeID, err)
	}
	return ds, true, nil
}

// decodeDatasetRef materializes a whole dataset ref in whichever
// encoding it names. The streaming counterpart is OpenBatches; both
// must agree about formats, so both read ref.Format rather than
// assuming one.
func decodeDatasetRef(r io.Reader, ref *artifact.DatasetRef) (*common.DataSet, error) {
	switch ref.Format {
	case artifact.FormatArrowIPC:
		br, err := NewArrowBatchReader(r, ref.Columns)
		if err != nil {
			return nil, err
		}
		defer br.Release()
		out := &common.DataSet{Columns: br.Columns()}
		for {
			batch, err := br.Next()
			if err == io.EOF {
				return out, nil
			}
			if err != nil {
				return nil, err
			}
			out.Rows = append(out.Rows, batch.Rows...)
		}
	case artifact.FormatNDJSON, "":
		return DecodeNDJSON(r, ref.Columns)
	case artifact.FormatNDJSONBytes:
		return newKeptBytesReader(r, ref.Columns).all()
	default:
		return nil, errUnknownFormat(ref)
	}
}

// estimateEncodedSize approximates how many bytes ds would occupy in the
// NDJSON encoding, without encoding all of it.
//
// Rows are sampled and the average is multiplied out. For a dataset whose
// rows are similar — which is what a tabular result usually is — this is
// close enough to decide a threshold, and it costs the sample rather than
// the whole dataset.
func estimateEncodedSize(ds *common.DataSet) int64 {
	if ds == nil || len(ds.Rows) == 0 {
		return 0
	}
	sample := min(len(ds.Rows), sizeEstimateSampleRows)

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false) // match EncodeNDJSON, so the estimate tracks the real encoding
	for i := range sample {
		if err := common.WriteJSON(ds.Rows[i], enc.Encode); err != nil {
			// A row that will not encode here will not encode when spilled
			// either. Report zero so the caller keeps it in memory and the
			// real failure surfaces where it can be reported properly.
			return 0
		}
	}
	if sample == len(ds.Rows) {
		return int64(buf.Len())
	}
	avg := float64(buf.Len()) / float64(sample)
	return int64(avg * float64(len(ds.Rows)))
}

// newOutputs builds this run's output store, spilling to the same artifact
// store and the same per-run namespace everything else in the run uses.
//
// Spilling is off when the runner has no artifact store, when there is no
// run to scope blobs to (a dry run), or when the store cannot hold arbitrary
// bytes. In each case outputs stay in memory, which is exactly the behaviour
// that existed before spilling.
func (r *Runner) newOutputs() *nodeOutputs {
	threshold := r.spillThreshold
	if threshold == 0 {
		threshold = DefaultSpillThresholdBytes
	}
	streamThreshold := r.streamThreshold
	if streamThreshold == 0 {
		streamThreshold = DefaultStreamThresholdBytes
	}

	var blobs artifact.Store
	namespace := ""
	// Dry runs never spill, unconditionally. Today they cannot anyway —
	// Engine.DryRun builds its Runner without an artifact store — but that
	// is an accident of wiring, not a guarantee. A dry run is not persisted
	// as a run, so nothing would ever call DeleteRunArtifacts for its
	// namespace, and every spilled preview would be an orphaned blob on
	// disk until someone deleted it by hand.
	if provider, ok := r.artifactStore.(BlobStoreProvider); ok && !r.dryRun && r.run != nil && r.run.ID != "" {
		blobs = provider.Blobs()
		namespace = r.run.ID
	}

	out := newNodeOutputs(blobs, namespace, threshold)
	out.streamThreshold = streamThreshold
	out.onSpill = func(nodeID string, estimatedBytes int64, ref *artifact.DatasetRef) {
		r.log(nodeID, models.LogLevelInfo,
			"Spilled %d row(s) (~%d bytes) to the artifact store; held by reference for the rest of the run",
			ref.RowCount, estimatedBytes)
	}
	return out
}

// PutRef records a node's output that already lives in the blob store as a
// reference, without any in-memory dataset ever having existed
// (docs/adr/019-execution-segments-and-streaming.md, Milestone 1:
// ref-producing handlers hand their output straight here). The consumer
// side is unchanged — Get materializes it exactly like any spilled
// output, and GetRef serves stream-capable consumers.
// PutTable records a node's output as still being in its database.
func (o *nodeOutputs) PutTable(nodeID string, ref *TableRef) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.tables == nil {
		o.tables = make(map[string]*TableRef)
	}
	o.tables[nodeID] = ref
}

// PutSchema records what a node could say about its output column types
// (#363). Recording nothing is normal: most nodes cannot say.
func (o *nodeOutputs) PutSchema(nodeID string, schema columnSchema) {
	if len(schema) == 0 {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.schemas == nil {
		o.schemas = make(map[string]columnSchema)
	}
	o.schemas[nodeID] = schema
}

// Schema returns what a node said about its output column types, or nil.
// Nil is not an error -- it means a consumer has to infer, which is what
// every consumer did before this existed.
func (o *nodeOutputs) Schema(nodeID string) columnSchema {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.schemas[nodeID]
}

// GetTable returns a node's TableRef, if its output stayed in the database.
func (o *nodeOutputs) GetTable(nodeID string) (*TableRef, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	ref, ok := o.tables[nodeID]
	return ref, ok
}

func (o *nodeOutputs) PutRef(nodeID string, ref *artifact.DatasetRef) {
	o.mu.Lock()
	delete(o.inline, nodeID)
	o.spilled[nodeID] = ref
	o.mu.Unlock()
}

// GetRef returns the blob reference behind a node's output, if it is held
// by reference (spilled by Put, or produced as a ref via PutRef). An
// inline output returns (nil, false): it is already materialized, and a
// stream-capable consumer gains nothing from re-reading it off disk —
// per ADR-019's engagement rule, small data takes the batch path.
func (o *nodeOutputs) GetRef(nodeID string) (*artifact.DatasetRef, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	ref, ok := o.spilled[nodeID]
	return ref, ok
}

// inlineOutput returns a node's output if it is held in memory.
func (o *nodeOutputs) inlineOutput(nodeID string) (*common.DataSet, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	ds, ok := o.inline[nodeID]
	return ds, ok
}

// OpenBatches opens a batch reader over a reference previously returned by
// GetRef, using the ref's own recorded column order. Caller closes the
// returned closer when done (also on error paths — the reader holds an
// open blob).
func (o *nodeOutputs) OpenBatches(ref *artifact.DatasetRef) (DatasetBatchReader, io.Closer, error) {
	rc, err := o.blobs.Open(context.Background(), &ref.ArtifactRef)
	if err != nil {
		return nil, nil, err
	}
	// The ref names its own format, so a dataset written before Arrow
	// existed keeps saying "ndjson" and keeps being read as NDJSON. An
	// empty format means the same thing, since that is what every ref
	// predating the field's second value carries.
	switch ref.Format {
	case artifact.FormatArrowIPC:
		br, err := NewArrowBatchReader(rc, ref.Columns)
		if err != nil {
			_ = rc.Close()
			return nil, nil, err
		}
		return br, rc, nil
	case artifact.FormatNDJSON, "":
		return NewNDJSONBatchReader(rc, ref.Columns, 0), rc, nil
	case artifact.FormatNDJSONBytes:
		return newKeptBytesReader(rc, ref.Columns), rc, nil
	default:
		_ = rc.Close()
		return nil, nil, errUnknownFormat(ref)
	}
}

func errUnknownFormat(ref *artifact.DatasetRef) error {
	return fmt.Errorf("dataset ref declares format %q, which this server cannot read (supported: %s, %s, %s)",
		ref.Format, artifact.FormatNDJSON, artifact.FormatNDJSONBytes, artifact.FormatArrowIPC)
}
