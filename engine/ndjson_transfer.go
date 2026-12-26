package engine

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// TransferMode indicates the data transfer format: JSON over stdin for
// small datasets, or CSV/NDJSON files for large ones.
type TransferMode string

const (
	TransferJSON   TransferMode = "json"
	TransferCSV    TransferMode = "csv"
	TransferNDJSON TransferMode = "ndjson"
)

// WriteNDJSON writes data as NDJSON (newline-delimited JSON) — 2-3x faster than regular JSON
// for large datasets because pyarrow/pandas can stream-parse it line by line.
// Cells of bytes are marked (see common.MarkBytes); ReadNDJSON and the wrappers of the
// code node know the mark.
func WriteNDJSON(path string, ds *common.DataSet) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	_, err = encodeNDJSONKeepingBytes(f, ds)
	return errors.Join(err, f.Close())
}

// EncodeNDJSON writes ds to w in the same NDJSON encoding WriteNDJSON
// produces on disk, so that a stream and a file of rows without bytes are
// identical.
//
// Split out so the artifact store can hand rows straight to a store without
// staging them in a second file first — and so there is one definition of
// this format rather than two that can drift. The empty-dataset encoding is
// "[]" rather than zero bytes, which ReadNDJSON/DecodeNDJSON both
// recognize; that distinguishes "this node produced no rows" from "nothing
// was ever written here", a difference resume depends on.
//
// A cell of bytes is written as text, for whatever reads the file as plain
// JSON. encodeNDJSONKeepingBytes is for a reader that knows the mark.
func EncodeNDJSON(w io.Writer, ds *common.DataSet) error {
	return encodeNDJSON(w, ds, func(row common.DataRow) common.DataRow { return row })
}

// encodeNDJSONKeepingBytes is EncodeNDJSON with each cell of bytes marked as
// one (see common.MarkBytes). It reports whether there was any.
func encodeNDJSONKeepingBytes(w io.Writer, ds *common.DataSet) (marked bool, err error) {
	err = encodeNDJSON(w, ds, func(row common.DataRow) common.DataRow {
		row, any := common.MarkBytes(row)
		marked = marked || any
		return row
	})
	return marked, err
}

func encodeNDJSON(w io.Writer, ds *common.DataSet, spell func(common.DataRow) common.DataRow) error {
	if ds == nil || len(ds.Rows) == 0 {
		_, err := w.Write([]byte("[]"))
		return err
	}
	// Buffered because two of the three callers hand this an io.Pipe, and
	// a pipe write blocks until the reader consumes it — so encoding
	// row-by-row costs one scheduler round-trip per row. For a 25k-row
	// dataset that was 160ms of handoffs against 70ms buffered. The
	// remaining callers write to a file or a bytes.Buffer, where the
	// buffer is at worst free.
	buf := bufio.NewWriterSize(w, encodeBufferSize)
	enc := json.NewEncoder(buf)
	enc.SetEscapeHTML(false) // Faster serialization
	encode := enc.Encode     // once, since each use of a method as a value allocates
	for _, row := range ds.Rows {
		if err := common.WriteJSON(spell(row), encode); err != nil {
			return err
		}
	}
	return buf.Flush()
}

// encodeBufferSize is the chunk size handed to the underlying writer.
const encodeBufferSize = 256 << 10

// DecodeNDJSON reads the NDJSON encoding EncodeNDJSON produces.
//
// columns, when non-empty, is used verbatim as the dataset's column order.
// ReadNDJSON has to recover columns by iterating the first row's map,
// which loses the original ordering; a caller that recorded the order when
// writing can pass it here and get the dataset back as it was.
func DecodeNDJSON(r io.Reader, columns []string) (*common.DataSet, error) {
	return NewNDJSONBatchReader(r, columns, 0).all()
}

// all returns the rows that are left as one dataset.
func (b *NDJSONBatchReader) all() (*common.DataSet, error) {
	ds := &common.DataSet{Columns: b.columns, Rows: []common.DataRow{}}
	for {
		row, err := b.row()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("ndjson decode: %w", err)
		}
		ds.Rows = append(ds.Rows, row)
	}
	if len(ds.Columns) == 0 {
		ds.Columns = []string{}
		if len(ds.Rows) > 0 {
			ds.Columns = slices.Collect(maps.Keys(ds.Rows[0]))
		}
	}
	return ds, nil
}

// markedRows is the few rows of ds as a script gets them outside a file, with
// each cell of bytes marked and each NaN as text.
func markedRows(ds *common.DataSet) []map[string]any {
	rows := make([]map[string]any, len(ds.Rows))
	for i, row := range ds.Rows {
		row, _ = common.MarkBytes(row)
		rows[i] = common.FloatsAsText(map[string]any(row)).(map[string]any)
	}
	return rows
}

// ReadNDJSON reads what WriteNDJSON or a script wrote.
func ReadNDJSON(path string) (*common.DataSet, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	ds, err := newKeptBytesReader(f, nil).all()
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return ds, nil
}

// streamBatchRows is how many rows NDJSONBatchReader yields per batch —
// the unit of memory a streamed operator holds at once
// (docs/adr/019-execution-segments-and-streaming.md, Milestone 1). Big
// enough that per-batch overhead (function calls, slice growth) is
// noise; small enough that a batch of even very wide rows stays in
// single-digit MiB.
const streamBatchRows = 1000

// NDJSONBatchReader is the incremental counterpart of DecodeNDJSON: it
// yields the same rows the same way, batchSize rows at a time, without
// ever holding the whole dataset. This is the primitive ADR-019's
// reference-passing dataflow is built on — a spilled/artifact blob can
// flow through a streamable operator in bounded memory.
//
// An error ends the stream, and every later call returns it again. That includes an error from the reader underneath: a
// store reports a lost connection, or content that does not match its
// checksum, there.
type NDJSONBatchReader struct {
	br        *bufio.Reader
	parser    rowParser
	dec       *json.Decoder // of what is left, once that is not one row per line
	started   bool
	columns   []string
	batchSize int
	rows      int
	err       error

	keptBytes bool // written by encodeNDJSONKeepingBytes
}

// newKeptBytesReader is NewNDJSONBatchReader for what
// encodeNDJSONKeepingBytes wrote.
func newKeptBytesReader(r io.Reader, columns []string) *NDJSONBatchReader {
	b := NewNDJSONBatchReader(r, columns, 0)
	b.keptBytes = true
	return b
}

// NewNDJSONBatchReader wraps r, which must contain EncodeNDJSON
// output. columns is used verbatim as every batch's column order when
// non-empty (same contract as DecodeNDJSON); otherwise it is recovered
// from the first row's map, losing the original order. batchSize <= 0
// uses streamBatchRows.
func NewNDJSONBatchReader(r io.Reader, columns []string, batchSize int) *NDJSONBatchReader {
	if batchSize <= 0 {
		batchSize = streamBatchRows
	}
	return &NDJSONBatchReader{br: bufio.NewReaderSize(r, encodeBufferSize), columns: columns, batchSize: batchSize}
}

// row returns the next row, or io.EOF only if the input ended after a whole
// one. json.Decoder.More cannot tell: it answers false for any read error.
func (b *NDJSONBatchReader) row() (common.DataRow, error) {
	if b.err != nil {
		return nil, b.err
	}
	if !b.started {
		if b.err = b.skipEmptyMark(); b.err != nil {
			return nil, b.err
		}
		b.started = true
	}
	row, err := b.decode()
	if err != nil {
		if err != io.EOF {
			err = fmt.Errorf("row %d: %w", b.rows+1, err)
		}
		b.err = err
		return nil, err
	}
	b.rows++
	if b.keptBytes {
		if b.err = common.UnmarkBytes(row); b.err != nil {
			b.err = fmt.Errorf("row %d: %w", b.rows, b.err)
			return nil, b.err
		}
	}
	return row, nil
}

// decode reads the next row. The input is one row per line in practice. For
// what is not, the rest of it goes to a json.Decoder, which also has the say
// on every error.
func (b *NDJSONBatchReader) decode() (row common.DataRow, err error) {
	if b.dec == nil {
		line, readErr := b.line()
		if readErr == nil || readErr == io.EOF {
			if isBlankJSON(line) {
				return nil, io.EOF
			}
			if row, ok := b.parser.parse(line); ok {
				return row, nil
			}
		}
		// The line is in the buffer of b.br, which is read only after it.
		b.dec = json.NewDecoder(io.MultiReader(bytes.NewReader(line), failingReader{readErr}, b.br))
	}
	err = decodeRow(b.dec, &row)
	return row, err
}

// line returns the next line that is not blank, until the next call, or
// what is left at the end. It gives up on one that is longer than the buffer:
// the error is bufio.ErrBufferFull.
func (b *NDJSONBatchReader) line() ([]byte, error) {
	for {
		line, err := b.br.ReadSlice('\n')
		if err != nil || !isBlankJSON(line) {
			return line, err
		}
	}
}

// isBlankJSON says that line holds only what JSON calls space, which is less
// than bytes.TrimSpace does.
func isBlankJSON(line []byte) bool { return len(bytes.Trim(line, " \t\r\n")) == 0 }

// failingReader is an empty reader that ends with the error that ReadSlice
// gave, which bufio.Reader does not report again.
type failingReader struct{ err error }

func (r failingReader) Read([]byte) (int, error) {
	if r.err == nil || r.err == bufio.ErrBufferFull {
		return 0, io.EOF
	}
	return 0, r.err
}

// skipEmptyMark reads past "[]", which EncodeNDJSON writes for a dataset
// without rows. Whatever follows is still read, so that a read error after
// it is seen.
func (b *NDJSONBatchReader) skipEmptyMark() error {
	head, err := b.br.Peek(2)
	if err != nil && err != io.EOF {
		return err // Peek forgets it, so the next read would not report it
	}
	if string(head) == "[]" {
		_, err := b.br.Discard(2)
		return err
	}
	return nil
}

// Next returns the next batch, or (nil, io.EOF) once the stream is
// exhausted. A returned batch always has at least one row.
func (b *NDJSONBatchReader) Next() (*common.DataSet, error) {
	if b.err != nil {
		return nil, b.err
	}
	rows := make([]common.DataRow, 0, b.batchSize)
	for len(rows) < b.batchSize {
		row, err := b.row()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("ndjson batch decode: %w", err)
		}
		rows = append(rows, row)
	}
	if len(rows) == 0 {
		return nil, io.EOF
	}
	if len(b.columns) == 0 {
		b.columns = slices.Collect(maps.Keys(rows[0]))
	}
	return &common.DataSet{Columns: b.columns, Rows: rows}, nil
}

// Columns reports the column order this reader is using — the caller's,
// or the recovered one once the first batch has been read.
func (b *NDJSONBatchReader) Columns() []string { return b.columns }

// decodeRow reads one NDJSON row with numbers preserved as written.
//
// encoding/json decodes every JSON number into a float64 unless asked
// otherwise, and a float64 rendered with %v is not the text that went in:
// 1000000 comes back as "1e+06", and anything above 2^53 comes back changed.
// A streamed pipeline therefore disagreed with a materialising one about what
// an integer is — a bigint id crossing a streamed node boundary arrived at the
// write as "1e+06" and Postgres rejected it, and a text destination accepted
// it and stored the wrong value.
//
// UseNumber keeps the original text, and normalizeJSONNumbers then converts it
// to the same Go type the materialising path produces: int64 for an integer,
// float64 otherwise. Downstream code sees the types it already handled, and
// the two paths agree about values, which is the property that matters.
func decodeRow(dec *json.Decoder, row *common.DataRow) error {
	dec.UseNumber()
	if err := dec.Decode(row); err != nil {
		return err
	}
	for k, v := range *row {
		(*row)[k] = common.NormalizeJSONNumbers(v)
	}
	return nil
}

// ndjsonStreamEncoder is EncodeNDJSON for a dataset that arrives batch at
// a time, producing bytes identical to what EncodeNDJSON would have
// written for the concatenation of those batches.
//
// Identical matters: a blob written by a streaming producer and one
// written by a batch producer are read back by the same decoder, and the
// empty-dataset sentinel below is part of that contract. Both streaming
// producers had their own copy of this loop; this is that copy, once.
type ndjsonStreamEncoder struct {
	buf    *bufio.Writer
	encode func(any) error // of a JSON encoder over buf

	keepBytes bool // write as encodeNDJSONKeepingBytes does
	marked    bool // and there were bytes to keep
}

func newNDJSONStreamEncoder(w io.Writer) *ndjsonStreamEncoder {
	// Buffered for the reason given on EncodeNDJSON: this writes into a
	// pipe, and an unbuffered write per row costs a scheduler round-trip
	// per row.
	buf := bufio.NewWriterSize(w, encodeBufferSize)
	enc := json.NewEncoder(buf)
	enc.SetEscapeHTML(false) // match EncodeNDJSON byte-for-byte
	return &ndjsonStreamEncoder{buf: buf, encode: enc.Encode}
}

// WriteBatch returns how many rows it wrote, so a caller counting rows
// counts what reached the blob rather than what it was handed.
func (n *ndjsonStreamEncoder) WriteBatch(ds *common.DataSet) (int64, error) {
	if ds == nil {
		return 0, nil
	}
	written := int64(0)
	for _, row := range ds.Rows {
		if n.keepBytes {
			var marked bool
			row, marked = common.MarkBytes(row)
			n.marked = n.marked || marked
		}
		if err := common.WriteJSON(row, n.encode); err != nil {
			return written, err
		}
		written++
	}
	return written, nil
}

// Close flushes, writing EncodeNDJSON's empty-dataset sentinel first when
// nothing was produced, so an empty streamed output decodes identically
// to an empty batch-written one.
func (n *ndjsonStreamEncoder) Close(empty bool) error {
	if empty {
		if _, err := n.buf.Write([]byte("[]")); err != nil {
			return err
		}
	}
	return n.buf.Flush()
}
