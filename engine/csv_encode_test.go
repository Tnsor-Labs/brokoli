package engine

import (
	"bytes"
	"encoding/csv"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/loaders"
)

// encodingCSV is the file that encoding/csv writes for ds.
func encodingCSV(t *testing.T, ds *common.DataSet) []byte {
	t.Helper()
	var file bytes.Buffer
	w := csv.NewWriter(&file)
	records := [][]string{ds.Columns}
	for _, row := range ds.Rows {
		record := make([]string, len(ds.Columns))
		for i, column := range ds.Columns {
			switch v := row[column].(type) {
			case nil:
			case float64:
				if whole := int64(v); float64(whole) == v {
					record[i] = strconv.FormatInt(whole, 10)
				} else {
					record[i] = strconv.FormatFloat(v, 'f', -1, 64)
				}
			default:
				record[i] = valueText(v)
			}
		}
		records = append(records, record)
	}
	if err := w.WriteAll(records); err != nil {
		t.Fatal(err)
	}
	return file.Bytes()
}

// The file must be the one that encoding/csv writes for the rows, with the
// columns in any order and with one that the data does not have.
func TestArrowBecomesTheCSVOfItsRows(t *testing.T) {
	randomArrowStreams(t, func(round int, stream []byte) {
		ds := arrowRows(t, stream)
		ds.Columns = append(slices.Clone(ds.Columns), "not there")
		slices.Reverse(ds.Columns)
		want := encodingCSV(t, ds)
		sameLines(t, round, string(marshalCSV(ds)), string(want))
		columns, err := NewArrowBatchReader(bytes.NewReader(stream), nil)
		if err != nil {
			t.Fatal(err)
		}
		for name, batches := range map[string]DatasetBatchReader{"columns": columns, "rows": batchesOf(ds, 7)} {
			var got bytes.Buffer
			rows, err := encodeSinkFile(&got, "csv", ds.Columns, batches)
			if err != nil || rows != int64(len(ds.Rows)) {
				t.Fatalf("round %d, from %s: %d rows, want %d: %v", round, name, rows, len(ds.Rows), err)
			}
			sameLines(t, round, got.String(), string(want))
		}
	})
}

// A reader skips a blank line, so a row whose only field is empty needs
// something on its line.
func TestAOneColumnCSVKeepsItsEmptyRows(t *testing.T) {
	ds := &common.DataSet{Columns: []string{"v"}, Rows: []common.DataRow{{"v": "a"}, {"v": nil}, {"v": ""}, {"v": "b"}, {"v": nil}}}
	const want = "v\na\n\"\"\n\"\"\nb\n\"\"\n"
	var stream bytes.Buffer
	if err := EncodeArrowIPC(&stream, ds); err != nil {
		t.Fatal(err)
	}
	columns, err := NewArrowBatchReader(&stream, nil)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{"whole": string(marshalCSV(ds))}
	for name, batches := range map[string]DatasetBatchReader{"columns": columns, "rows": batchesOf(ds, 2)} {
		var file bytes.Buffer
		if _, err := encodeSinkFile(&file, "csv", ds.Columns, batches); err != nil {
			t.Fatal(err)
		}
		files[name] = file.String()
	}
	for name, file := range files {
		if file != want {
			t.Errorf("%s: wrote %q, want %q", name, file, want)
		}
		path := filepath.Join(t.TempDir(), "v.csv")
		if err := os.WriteFile(path, []byte(file), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, err := new(loaders.CSVLoader).Load(path); err != nil || len(got.Rows) != len(ds.Rows) {
			t.Errorf("%s: read %+v, want %d rows: %v", name, got, len(ds.Rows), err)
		}
	}
}

func TestACSVThatCannotBeWrittenIsAnError(t *testing.T) {
	ds := &common.DataSet{Columns: []string{"v"}}
	for i := range 20_000 {
		ds.Rows = append(ds.Rows, common.DataRow{"v": int64(i)})
	}
	var stream bytes.Buffer
	if err := EncodeArrowIPC(&stream, ds); err != nil {
		t.Fatal(err)
	}
	open := func(stream []byte) DatasetBatchReader {
		r, err := NewArrowBatchReader(bytes.NewReader(stream), nil)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	whole := stream.Bytes()
	if _, err := encodeSinkFile(io.Discard, "csv", ds.Columns, open(whole[:len(whole)/2])); err == nil || !strings.Contains(err.Error(), "arrow batch decode") {
		t.Errorf("a stream that was cut: %v", err)
	}
	for name, batches := range map[string]DatasetBatchReader{"columns": open(whole), "rows": batchesOf(ds, 100)} {
		if _, err := encodeSinkFile(fullDisk{}, "csv", ds.Columns, batches); !errors.Is(err, errFullDisk) {
			t.Errorf("a full disk, from %s: %v", name, err)
		}
	}
}

var errFullDisk = errors.New("no space left")

type fullDisk struct{}

func (fullDisk) Write([]byte) (int, error) { return 0, errFullDisk }
