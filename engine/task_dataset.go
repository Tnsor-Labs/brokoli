package engine

// Reading a task's dataset output (ADR-033 rollout phase 5a). Phase 2b
// mapped only the "scalar" output kind, which kept `task` nodes out of
// the data plane entirely: a task could return one value, never rows,
// so nothing downstream could consume real data from one.
//
// A dataset output is a file the TASK wrote, named by the candidate
// result manifest, so reading it is the one place in this rollout where
// the worker consumes attacker-shaped input from the sandbox. ADR-033
// section 7 rule 6 says exactly how: open relative to a trusted
// staging-directory descriptor with no-follow/beneath semantics, accept
// regular files only, enforce per-file and aggregate limits, and hash
// from the same held descriptor so a symlink or replacement race cannot
// swap the bytes between the check and the read.
//
// os.Root is that trusted descriptor: it resolves every path component
// beneath the root and refuses symlinks that escape it, which is the
// no-follow/beneath requirement without hand-rolling openat2. The file
// is opened ONCE and everything -- stat, hash, decode -- happens through
// that single handle.

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"iter"
	"math"
	"os"
	"slices"
	"strings"
	"syscall"

	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/taskinterface"
)

// CodecNDJSON is ADR-033 section 8's baseline interoperable dataset
// format ("NDJSON remains the baseline interoperable format"). Arrow IPC
// is named there as the preferred optional transport when both sides
// advertise it; this phase implements the baseline only, and an
// unrecognized codec is refused by name rather than guessed at.
const CodecNDJSON = "ndjson/v1"

// maxTaskDatasetBytes caps a single dataset output file. Sized like
// task-bundle/v2's own archive cap (pkg/taskbundlev2.MaxArchiveBytes)
// rather than invented: both bound "one file a task's own tooling
// produced", and picking a different number for each would be two
// unexplained limits instead of one.
const maxTaskDatasetBytes = 64 << 20 // 64 MiB

// maxTaskDatasetRows bounds decode work independently of byte size,
// because a file of tiny rows can hold far more of them than the byte
// cap suggests -- the same reasoning pkg/taskbundlev2 gives for capping
// archive entries alongside archive bytes.
// A var rather than a const so a benchmark can raise it to measure what
// lies beyond -- the same reason remoteInstanceDispatchMargin is one.
// Production never changes it.
var maxTaskDatasetRows = 1_000_000

// openStagedOutput opens a file the TASK wrote, under ADR-033 section 7
// rule 6's rules, and is the single place those rules live -- dataset and
// artifact outputs both go through it, because "the sandbox named a file
// and we are about to read it" is one problem with one answer, not two.
//
// os.Root gives beneath/no-follow resolution: a path escaping the staging
// dir, or reached through a symlink out of it, fails here rather than
// reading something the task was never allowed to name. The returned
// handle is the ONLY way callers should touch the file -- never a second
// path lookup -- so the bytes they hash are provably the bytes they read
// even if the task replaces the name concurrently.
//
// The caller closes the file. Size is checked against both the server's
// cap and the manifest's own claim, since a task that misreports its
// output's length has already broken the contract the checksum is meant
// to confirm.
func openStagedOutput(stagingDir, rel string, maxBytes int64, wantSize int64) (*os.File, os.FileInfo, error) {
	if rel == "" {
		return nil, nil, fmt.Errorf("task output declares no path")
	}
	root, err := os.OpenRoot(stagingDir)
	if err != nil {
		return nil, nil, fmt.Errorf("open task output staging dir: %w", err)
	}
	defer root.Close()

	// Without blocking: the task may have left a FIFO under this name, and
	// a plain open would wait for a writer forever.
	f, err := root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("open task output %q: %w", rel, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, fmt.Errorf("stat task output %q: %w", rel, err)
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, fmt.Errorf("task output %q is not a regular file", rel)
	}
	if info.Size() > maxBytes {
		_ = f.Close()
		return nil, nil, fmt.Errorf("task output %q is %d bytes, over the %d-byte cap", rel, info.Size(), maxBytes)
	}
	if wantSize != info.Size() {
		_ = f.Close()
		return nil, nil, fmt.Errorf("task output %q is %d bytes, but the result manifest declares %d", rel, info.Size(), wantSize)
	}
	return f, info, nil
}

// stagedDataset is a dataset that a task left in a file, and what the task's
// result says about it.
type stagedDataset struct {
	dir      string // the attempt's own staging folder; path is strictly beneath it
	path     string
	codec    string
	size     int64
	checksum string
}

// open opens the file. The size and the checksum are the task's own claims, and
// a file that is different is an error. That may be known only at its end, so
// nothing that was done with it counts until then.
func (d *stagedDataset) open(maxBytes int64) (io.ReadCloser, error) {
	if _, ok := taskDatasetCodecs[d.codec]; !ok {
		return nil, fmt.Errorf("task dataset output declares codec %q, which this server cannot read (supported: %s, %s)", d.codec, CodecNDJSON, CodecArrowIPC)
	}
	f, _, err := openStagedOutput(d.dir, d.path, maxBytes, d.size)
	if err != nil {
		return nil, err
	}
	// The checksum is of what is read here, and no more than the file had when
	// its size was checked is read.
	return &verifiedFile{Closer: f, content: io.LimitReader(f, d.size), sum: sha256.New(), want: d.checksum}, nil
}

// verifiedFile reads a file whose checksum is known, and fails at its end if it
// is another one.
type verifiedFile struct {
	io.Closer
	content io.Reader
	sum     hash.Hash
	want    string
}

func (f *verifiedFile) Read(p []byte) (int, error) {
	n, err := f.content.Read(p)
	_, _ = f.sum.Write(p[:n])
	if err == io.EOF {
		if got := "sha256:" + hex.EncodeToString(f.sum.Sum(nil)); !strings.EqualFold(got, f.want) {
			return n, fmt.Errorf("failed integrity verification: manifest declares %s, content hashes to %s", f.want, got)
		}
	}
	return n, err
}

// read gives use the rows a batch at a time. Each batch has the columns seen so
// far, and there is always one, if only for its columns.
func (d *stagedDataset) read(maxBytes int64, use func(*common.DataSet) error) error {
	f, err := d.open(maxBytes)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := taskDatasetCodecs[d.codec](f, use); err != nil {
		return fmt.Errorf("task dataset output %q: %w", d.path, err)
	}
	return nil
}

// inMemory returns the dataset, whose size is limited because of it.
func (d *stagedDataset) inMemory() (*common.DataSet, error) {
	ds := &common.DataSet{}
	if err := d.read(maxTaskDatasetBytes, func(batch *common.DataSet) error {
		return appendTaskRows(ds, batch)
	}); err != nil {
		return nil, err
	}
	return ds, nil
}

func appendTaskRows(ds, batch *common.DataSet) error {
	if len(ds.Rows)+len(batch.Rows) > maxTaskDatasetRows {
		return fmt.Errorf("more than %d rows, over this server's cap", maxTaskDatasetRows)
	}
	ds.Columns, ds.Rows = batch.Columns, append(ds.Rows, batch.Rows...)
	return nil
}

// store puts the dataset into outputs without holding it. Only the disk limits
// its size.
func (d *stagedDataset) store(outputs *nodeOutputs, contract *rowContract) (*artifact.DatasetRef, error) {
	f, err := d.open(math.MaxInt64)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var ref *artifact.DatasetRef
	if d.codec == CodecArrowIPC {
		ref, err = storeTable(outputs, f, contract)
	} else {
		ref, err = storeBatches(outputs, taskDatasetCodecs[d.codec], f, contract)
	}
	if err != nil {
		return nil, fmt.Errorf("task dataset output %q: %w", d.path, err)
	}
	return ref, nil
}

// taskDatasetCodecs read the files that a task may write its rows to, up to
// their last byte, since the checksum is of what they read. The codec does not
// change what the rows are (ADR-033 section 8).
var taskDatasetCodecs = map[string]func(io.Reader, func(*common.DataSet) error) error{
	CodecNDJSON:   ndjsonTaskBatches,
	CodecArrowIPC: arrowTaskBatches,
}

func ndjsonTaskBatches(r io.Reader, use func(*common.DataSet) error) error {
	columns := []string{}
	seen := map[string]bool{}
	batch := make([]common.DataRow, 0, streamBatchRows)
	flush := func() error {
		return use(&common.DataSet{Columns: slices.Clone(columns), Rows: batch})
	}
	lines := ndjsonLines{r: r}
	for row, err := range lines.rows() {
		if err != nil {
			return err
		}
		if len(batch) == streamBatchRows {
			if err := flush(); err != nil {
				return err
			}
			batch = batch[:0]
		}
		// The columns are those of all rows, and not only of the first: a
		// later one may have a key that it lacks. They are in the order that
		// the task wrote them in, which a row, being a map, does not have.
		for key := range row {
			if !seen[key] {
				columns = appendNewKeys(columns, seen, lines.line)
				break
			}
		}
		batch = append(batch, row)
	}
	return flush()
}

// appendNewKeys adds the keys of the object in line that are not in seen to
// both, in their order.
func appendNewKeys(columns []string, seen map[string]bool, line []byte) []string {
	dec := json.NewDecoder(bytes.NewReader(line))
	_, _ = dec.Token() // the brace; the line has been read once, without an error
	for dec.More() {
		key, _ := dec.Token()
		if name, ok := key.(string); ok && !seen[name] {
			seen[name] = true
			columns = append(columns, name)
		}
		var value json.RawMessage
		if dec.Decode(&value) != nil {
			break
		}
	}
	return columns
}

func arrowTaskBatches(r io.Reader, use func(*common.DataSet) error) error {
	batches, err := NewArrowBatchReader(r, nil)
	if err != nil {
		return err
	}
	defer batches.Release()
	if err := use(&common.DataSet{Columns: batches.Columns()}); err != nil {
		return err
	}
	for {
		batch, err := batches.Next()
		if err == io.EOF {
			return nil
		}
		if err == nil {
			err = use(batch)
		}
		if err != nil {
			return err
		}
	}
}

func readNDJSONRows(r io.Reader) iter.Seq2[common.DataRow, error] {
	return (&ndjsonLines{r: r}).rows()
}

// ndjsonLines reads newline-delimited JSON objects.
type ndjsonLines struct {
	r    io.Reader
	line []byte // of the row that rows gave last, until the next one
}

// rows reads each line. Blank ones are skipped (a trailing newline is normal);
// anything that is not a JSON object is refused by line number, since "row
// 40000 is a string" is the only form of that error a task author can act on.
func (l *ndjsonLines) rows() iter.Seq2[common.DataRow, error] {
	return func(yield func(common.DataRow, error) bool) {
		var parser rowParser
		sc := bufio.NewScanner(l.r)
		sc.Buffer(make([]byte, 0, 64*1024), maxTaskDatasetBytes)
		for line := 1; sc.Scan(); line++ {
			raw := bytes.TrimSpace(sc.Bytes())
			if len(raw) == 0 {
				continue
			}
			// decodeRow, not json.Unmarshal: plain unmarshalling turns every
			// number into a float64, which cannot hold an integer above
			// 2^53 -- a 64-bit id of 9007199254740993 came back as
			// ...992, altered and unflagged. The spilled-dataset path has
			// always used this decoder; the two disagreeing meant the same
			// bytes decoded differently depending on which path read them.
			row, ok := parser.parse(raw)
			if !ok {
				row = nil
				if err := decodeRow(json.NewDecoder(bytes.NewReader(raw)), &row); err != nil {
					yield(nil, fmt.Errorf("line %d is not a JSON object: %w", line, err))
					return
				}
			}
			if err := common.UntagBytes(row); err != nil {
				yield(nil, fmt.Errorf("line %d: %w", line, err))
				return
			}
			l.line = raw
			if !yield(row, nil) {
				return
			}
		}
		if err := sc.Err(); err != nil {
			yield(nil, fmt.Errorf("read: %w", err))
		}
	}
}

// maxFullValidationRows is where validation switches from
// checking every row to checking a deterministic sample (ADR-032
// section 10's `full` vs `sample` modes). Section 10 makes `sample` the
// default for datasets precisely because validating every row of a
// large one costs more than the guarantee is worth, while `full` stays
// the default for scalars and parameters.
//
// Phase 3 deferred sampling as having "no reachable target" -- true
// then, because a task produced one scalar and consumed nothing. Rows
// exist now, so the mode is real.
const maxFullValidationRows = 1000

// sampleValidationRate is how many rows the sample mode checks out of
// every N after the first maxFullValidationRows: every 10th row,
// deterministically by index rather than randomly, so a retry validates
// exactly the same rows as the attempt before it (section 10: "retries
// validate the same rows").
const sampleValidationRate = 10

// rowContract is what a port declares for its rows: the type of each row of a
// dataset, or that there is one row, which is one value or one file. Nil accepts
// every row: it is what a port has that declares none (ADR-032 section 6's
// "absence is honest").
type rowContract struct {
	row       taskinterface.Type
	one       taskinterface.ValueKind // a scalar or an artifact, for a port of one row
	mode      taskinterface.ValidationMode
	direction taskinterface.Direction
	port      string
	violation error // the sentinel of a row that does not conform
	seen      int64
	checked   int
}

// newRowContract is for a dataset of count rows, or -1 if that is not known.
//
// The count only decides what a report says was checked. The rows are the same
// ones wherever the dataset is: the first maxFullValidationRows and a sample of
// the others.
func newRowContract(port taskinterface.PortValue, count int64, direction taskinterface.Direction, name string, violation error) *rowContract {
	if direction == taskinterface.DirectionInput && (port.Kind == taskinterface.ValueScalar || port.Kind == taskinterface.ValueArtifact) {
		return &rowContract{one: port.Kind, direction: direction, port: name, violation: violation}
	}
	if port.Kind != taskinterface.ValueDataset || port.Row == nil {
		return nil
	}
	mode := taskinterface.ModeFull
	if count < 0 || count > maxFullValidationRows {
		mode = taskinterface.ModeSample
	}
	return &rowContract{row: *port.Row, mode: mode, direction: direction, port: name, violation: violation}
}

// check checks row i, if it is one of those that are.
//
// The report never claims more than was checked (section 10: "Sampling
// never permits the system to claim ... that an entire dataset was
// valid"), which is why CheckedRows and Mode are carried on the failure
// rather than implied.
func (c *rowContract) check(i int64, row common.DataRow) error {
	if c == nil {
		return nil
	}
	if c.one != "" {
		return c.checkOnlyRow(i)
	}
	c.seen++
	if i >= maxFullValidationRows && i%sampleValidationRate != 0 {
		return nil
	}
	c.checked++
	path := fmt.Sprintf("$[%d]", i)
	err := taskinterface.ValidateValue(map[string]any(row), c.row, path)
	if err == nil {
		return nil
	}
	failure := taskinterface.NewValidationFailure(c.direction, c.port, c.row, map[string]any(row), err, path, false)
	failure.CheckedRows, failure.Mode = c.checked, c.mode
	// Both verbs are %w on purpose: callers match the sentinel with errors.Is
	// to classify the fault, and reach the ValidationFailure with errors.As to
	// read what section 10 requires a report to carry (mode, checked row
	// count, contract path).
	return fmt.Errorf("%w: %w", c.violation, failure)
}

// checkOnlyRow refuses a second value or file. A step that runs once per item
// gives one for each item, and a task that takes one would use the first and
// leave out the others without a word.
func (c *rowContract) checkOnlyRow(i int64) error {
	if i == 0 {
		return nil
	}
	what := "value"
	if c.one == taskinterface.ValueArtifact {
		what = "file"
	}
	return fmt.Errorf("%w: %s %q takes one %s and got several: a step that runs once per item gives one for each item",
		c.violation, c.direction, c.port, what)
}

// coverage says which rows were checked, or nothing if all of them were. The log
// of a run has it, since a run that succeeds would otherwise read as if every
// row were known to conform.
func (c *rowContract) coverage() string {
	if c == nil || c.seen == int64(c.checked) {
		return ""
	}
	return fmt.Sprintf("checked %d of the %d rows of the %s %q against its type: the first %d, and every %dth after them",
		c.checked, c.seen, c.direction, c.port, maxFullValidationRows, sampleValidationRate)
}

// checkAll checks the rows of a dataset in memory.
func (c *rowContract) checkAll(rows []common.DataRow) error {
	for i, row := range rows {
		if err := c.check(int64(i), row); err != nil {
			return err
		}
	}
	return nil
}
