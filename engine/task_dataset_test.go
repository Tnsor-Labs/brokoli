package engine

// Reading a task's dataset output (ADR-033 phase 5a). These are the
// worker's defenses against a candidate result manifest describing
// something other than what is really on disk -- the one place in this
// rollout where the worker consumes a file the sandbox wrote, so the
// negative cases matter as much as the happy path.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/taskinterface"
)

// stageNDJSON writes content into a fresh staging dir and returns the
// dir plus the size and checksum a truthful manifest would declare.
func stageNDJSON(t *testing.T, name, content string) (stagingDir string, size int64, checksum string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(content))
	return dir, int64(len(content)), "sha256:" + hex.EncodeToString(sum[:])
}

func TestReadTaskDatasetOutput_DecodesRowsAndUnionsColumns(t *testing.T) {
	// The second row carries a key the first omits: NDJSON rows are
	// independent objects, so the column list is their union, in the order
	// that the task wrote them in.
	content := `{"b":2,"a":1}` + "\n" + `{"a":3,"c":4}` + "\n"
	dir, size, checksum := stageNDJSON(t, "result.ndjson", content)

	ds, err := (&stagedDataset{dir, "result.ndjson", CodecNDJSON, size, checksum}).inMemory()
	if err != nil {
		t.Fatalf("readTaskDatasetOutput: %v", err)
	}
	if len(ds.Rows) != 2 {
		t.Fatalf("rows = %v, want 2", ds.Rows)
	}
	if strings.Join(ds.Columns, ",") != "b,a,c" {
		t.Errorf("columns = %v, want [b a c]", ds.Columns)
	}
	// int64, not float64: whole numbers decode exactly, so an integer
	// larger than 2^53 survives instead of being silently rounded.
	if ds.Rows[0]["a"] != int64(1) || ds.Rows[1]["c"] != int64(4) {
		t.Errorf("rows decoded wrong: %v", ds.Rows)
	}
}

func TestReadTaskDatasetOutput_BlankLinesAreSkipped(t *testing.T) {
	content := `{"a":1}` + "\n\n" + `{"a":2}` + "\n"
	dir, size, checksum := stageNDJSON(t, "result.ndjson", content)
	ds, err := (&stagedDataset{dir, "result.ndjson", CodecNDJSON, size, checksum}).inMemory()
	if err != nil {
		t.Fatalf("readTaskDatasetOutput: %v", err)
	}
	if len(ds.Rows) != 2 {
		t.Errorf("rows = %v, want 2 (a blank line is not a row)", ds.Rows)
	}
}

// The manifest is the task's own claim about bytes the task itself
// wrote. A mismatch means the claim is wrong, and accepting it would
// defeat the point of declaring a checksum at all.
func TestReadTaskDatasetOutput_ChecksumMismatchIsRefused(t *testing.T) {
	dir, size, _ := stageNDJSON(t, "result.ndjson", `{"a":1}`+"\n")
	wrong := "sha256:" + strings.Repeat("0", 64)
	_, err := (&stagedDataset{dir, "result.ndjson", CodecNDJSON, size, wrong}).inMemory()
	if err == nil || !strings.Contains(err.Error(), "integrity") {
		t.Fatalf("err = %v, want an integrity failure", err)
	}
}

func TestReadTaskDatasetOutput_SizeMismatchIsRefused(t *testing.T) {
	dir, size, checksum := stageNDJSON(t, "result.ndjson", `{"a":1}`+"\n")
	_, err := (&stagedDataset{dir, "result.ndjson", CodecNDJSON, size + 1, checksum}).inMemory()
	if err == nil || !strings.Contains(err.Error(), "declares") {
		t.Fatalf("err = %v, want a size mismatch failure", err)
	}
}

// ADR-033 section 7 rule 6's beneath semantics: a path climbing out of
// the staging dir must not resolve, even though the file it names is
// perfectly readable by this process.
func TestReadTaskDatasetOutput_PathTraversalIsRefused(t *testing.T) {
	dir, size, checksum := stageNDJSON(t, "result.ndjson", `{"a":1}`+"\n")
	outside := filepath.Join(filepath.Dir(dir), "outside.ndjson")
	if err := os.WriteFile(outside, []byte(`{"a":1}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := (&stagedDataset{dir, "../outside.ndjson", CodecNDJSON, size, checksum}).inMemory(); err == nil {
		t.Fatal("a path escaping the staging dir was accepted")
	}
}

// The same rule's no-follow half: a symlink inside the staging dir
// pointing out of it is the classic way to make a worker read a file the
// sandbox could never have written.
func TestReadTaskDatasetOutput_SymlinkEscapeIsRefused(t *testing.T) {
	dir, size, checksum := stageNDJSON(t, "unused.ndjson", `{"a":1}`+"\n")
	secret := filepath.Join(t.TempDir(), "secret.ndjson")
	if err := os.WriteFile(secret, []byte(`{"a":1}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(dir, "result.ndjson")); err != nil {
		t.Skipf("symlinks unavailable here: %v", err)
	}
	if _, err := (&stagedDataset{dir, "result.ndjson", CodecNDJSON, size, checksum}).inMemory(); err == nil {
		t.Fatal("a symlink out of the staging dir was followed")
	}
}

func TestReadTaskDatasetOutput_NonRegularFileIsRefused(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "result.ndjson"), 0o750); err != nil {
		t.Fatal(err)
	}
	_, err := (&stagedDataset{dir, "result.ndjson", CodecNDJSON, 0, "sha256:" + strings.Repeat("0", 64)}).inMemory()
	if err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Fatalf("err = %v, want a not-a-regular-file failure", err)
	}
}

// An unknown codec must be named, never guessed at as if it were the
// baseline. This used arrow-ipc/v1 as its example until Arrow gained a
// real reader; the fuller version of this assertion, which also checks
// that the message names every codec this server DOES support, lives in
// TestUnknownCodecNamesWhatIsSupported (task_dataset_arrow_test.go).
func TestReadTaskDatasetOutput_UnknownCodecIsRefusedByName(t *testing.T) {
	dir, size, checksum := stageNDJSON(t, "result.ndjson", `{"a":1}`+"\n")
	_, err := (&stagedDataset{dir, "result.ndjson", "parquet/v1", size, checksum}).inMemory()
	if err == nil || !strings.Contains(err.Error(), "parquet/v1") {
		t.Fatalf("err = %v, want the unsupported codec named", err)
	}
}

func TestReadTaskDatasetOutput_NonObjectLineNamesTheLine(t *testing.T) {
	content := `{"a":1}` + "\n" + `"just a string"` + "\n"
	dir, size, checksum := stageNDJSON(t, "result.ndjson", content)
	_, err := (&stagedDataset{dir, "result.ndjson", CodecNDJSON, size, checksum}).inMemory()
	if err == nil || !strings.Contains(err.Error(), "line 2") {
		t.Fatalf("err = %v, want the offending line number named", err)
	}
}

// Input-boundary validation (ADR-032 section 10: "Input validation
// occurs before user code observes a value").

func datasetPortWithRow(t *testing.T, rowJSON string) taskinterface.PortValue {
	t.Helper()
	var raw any
	if err := json.Unmarshal([]byte(`{"kind":"dataset","row":`+rowJSON+`}`), &raw); err != nil {
		t.Fatal(err)
	}
	pv, err := taskinterface.ParsePortValue(raw)
	if err != nil {
		t.Fatal(err)
	}
	return pv
}

// decodeNDJSONRows reads the rows that a task wrote as NDJSON.
func decodeNDJSONRows(r io.Reader) ([]common.DataRow, error) {
	ds, err := decodeTaskRows(r, CodecNDJSON)
	return ds.Rows, err
}

// decodeArrowIPCRows reads the rows that a task wrote as Arrow.
func decodeArrowIPCRows(r io.Reader) ([]common.DataRow, []string, error) {
	ds, err := decodeTaskRows(r, CodecArrowIPC)
	return ds.Rows, ds.Columns, err
}

func decodeTaskRows(r io.Reader, codec string) (*common.DataSet, error) {
	ds := &common.DataSet{}
	err := taskDatasetCodecs[codec](r, func(batch *common.DataSet) error { return appendTaskRows(ds, batch) })
	return ds, err
}

// acceptsRows makes contracts for an input with such a port.
func acceptsRows(port taskinterface.PortValue) func() *rowContract {
	return func() *rowContract {
		return newRowContract(port, -1, taskinterface.DirectionInput, "input", ErrTaskInputContractViolation)
	}
}

func noContract() *rowContract { return nil }

// stageTaskRows writes rows for a task with such a port.
func stageTaskRows(t *testing.T, port taskinterface.PortValue, ds *common.DataSet) error {
	t.Helper()
	_, err := inputInMemory(ds).stage(t.Context(), t.TempDir(), acceptsRows(port))
	return err
}

func TestValidateTaskInputDataset_AcceptsConformingRows(t *testing.T) {
	port := datasetPortWithRow(t, `{"kind":"record","fields":[{"name":"n","type":{"kind":"int64"},"required":true}]}`)
	ds := &common.DataSet{Rows: []common.DataRow{{"n": float64(1)}, {"n": float64(2)}}}
	if err := stageTaskRows(t, port, ds); err != nil {
		t.Fatalf("conforming rows rejected: %v", err)
	}
}

func TestValidateTaskInputDataset_RejectsAndBlamesTheInput(t *testing.T) {
	port := datasetPortWithRow(t, `{"kind":"record","fields":[{"name":"n","type":{"kind":"int64"},"required":true}]}`)
	ds := &common.DataSet{Rows: []common.DataRow{{"n": float64(1)}, {"n": "not-an-int"}}}
	err := stageTaskRows(t, port, ds)
	if err == nil {
		t.Fatal("a row violating the declared input type was accepted")
	}
	if !errors.Is(err, ErrTaskInputContractViolation) {
		t.Fatalf("err = %v, want ErrTaskInputContractViolation", err)
	}
	// The offending row's index has to be nameable, or an author of a
	// 900-row upstream has nothing to go on.
	if !strings.Contains(err.Error(), "$[1]") {
		t.Errorf("err = %v, want the offending row index named", err)
	}
	// An input violation is the UPSTREAM's fault; conflating it with the
	// output sentinel would send an author to the wrong file.
	if errors.Is(err, ErrTaskOutputContractViolation) {
		t.Error("an input violation also matched the output sentinel")
	}
}

// A dataset port that declares no row shape accepts any row: ADR-032
// section 6's "absence is honest" -- inventing a constraint the contract
// never stated would reject data the author meant to allow.
func TestValidateTaskInputDataset_NoDeclaredRowAcceptsAnything(t *testing.T) {
	var raw any
	if err := json.Unmarshal([]byte(`{"kind":"dataset"}`), &raw); err != nil {
		t.Fatal(err)
	}
	port, err := taskinterface.ParsePortValue(raw)
	if err != nil {
		t.Fatal(err)
	}
	ds := &common.DataSet{Rows: []common.DataRow{{"anything": []any{1, "two"}}}}
	if err := stageTaskRows(t, port, ds); err != nil {
		t.Fatalf("an undeclared row shape rejected rows: %v", err)
	}
}

// Section 10: sampling "never permits the system to claim ... that an
// entire dataset was valid", so the failure has to carry what was
// actually checked and under which mode.
func TestValidateTaskInputDataset_LargeInputSamplesAndReportsHonestly(t *testing.T) {
	port := datasetPortWithRow(t, `{"kind":"record","fields":[{"name":"n","type":{"kind":"int64"},"required":true}]}`)
	rows := make([]common.DataRow, maxFullValidationRows+sampleValidationRate+1)
	for i := range rows {
		rows[i] = common.DataRow{"n": float64(i)}
	}
	// Index 10 is on the sampled stride; index 11 is not.
	rows[10] = common.DataRow{"n": "bad"}
	err := stageTaskRows(t, port, &common.DataSet{Rows: rows})
	if err == nil {
		t.Fatal("a bad row on the sampled stride was missed")
	}
	var failure *taskinterface.ValidationFailure
	if !errors.As(err, &failure) {
		t.Fatalf("err = %v, want a structured ValidationFailure", err)
	}
	if failure.Mode != taskinterface.ModeSample {
		t.Errorf("Mode = %q, want sample for a dataset over the full-validation cap", failure.Mode)
	}
	if failure.CheckedRows >= len(rows) {
		t.Errorf("CheckedRows = %d, which claims more than sampling actually checked (%d rows)", failure.CheckedRows, len(rows))
	}
}

// "Retries validate the same rows" (section 10): selection is by index,
// never random, so the same input yields the same verdict every time.
func TestValidateTaskInputDataset_SamplingIsDeterministicAcrossRetries(t *testing.T) {
	port := datasetPortWithRow(t, `{"kind":"record","fields":[{"name":"n","type":{"kind":"int64"},"required":true}]}`)
	rows := make([]common.DataRow, maxFullValidationRows*2)
	for i := range rows {
		rows[i] = common.DataRow{"n": float64(i)}
	}
	// Deliberately OFF the sampled stride: a sampling scheme that drifted
	// between runs would sometimes catch this and sometimes not, which is
	// exactly the nondeterminism the rule forbids.
	rows[maxFullValidationRows+1] = common.DataRow{"n": "bad"}
	ds := &common.DataSet{Rows: rows}

	first := stageTaskRows(t, port, ds)
	for i := range 5 {
		if got := stageTaskRows(t, port, ds); (got == nil) != (first == nil) {
			t.Fatalf("run %d disagreed with the first: %v vs %v", i, got, first)
		}
	}
}

// The bug the decoder unification fixes, pinned so it cannot come back:
// json.Unmarshal turns every JSON number into a float64, which cannot
// represent an integer above 2^53 -- a 64-bit id came back altered,
// with no error to notice.
func TestReadTaskDatasetOutput_LargeIntegersSurviveExactly(t *testing.T) {
	const id = 9007199254740993 // 2^53 + 1: unrepresentable as float64
	dir, size, checksum := stageNDJSON(t, "result.ndjson", `{"id":9007199254740993}`+"\n")

	ds, err := (&stagedDataset{dir, "result.ndjson", CodecNDJSON, size, checksum}).inMemory()
	if err != nil {
		t.Fatalf("readTaskDatasetOutput: %v", err)
	}
	got, ok := ds.Rows[0]["id"].(int64)
	if !ok {
		t.Fatalf("id decoded as %T, want int64 -- a float64 cannot hold this value exactly", ds.Rows[0]["id"])
	}
	if got != id {
		t.Errorf("id = %d, want %d (the value was altered in decoding)", got, id)
	}
}
