package engine

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/loaders"
)

func csvFile(t *testing.T, records ...[]string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "in.csv")
	f, err := os.Create(path) //nolint:gosec // test temp file
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(csv.NewWriter(f).WriteAll(records), f.Close()); err != nil {
		t.Fatal(err)
	}
	return path
}

// What is stored must be the rows that loading the file gives, in either
// format, with the first of them returned.
func TestACSVFileIsStoredAsItsRows(t *testing.T) {
	many := [][]string{{"id", " name ", "empty", "late", "name"}}
	for i := range 2*arrowRecordRows + 1 {
		late := ""
		if i > arrowRecordRows {
			late = "x"
		}
		many = append(many, []string{fmt.Sprint(i), "unused", "", late, strings.Repeat("é\n", i%3)})
	}
	for name, records := range map[string][][]string{
		"many rows":   many,
		"one batch":   many[:arrowRecordRows+1],
		"one row":     many[:2],
		"only header": many[:1],
	} {
		for _, codec := range []string{"auto", "arrow", "ndjson"} {
			t.Run(name+" "+codec, func(t *testing.T) {
				t.Setenv(streamCodecEnv, codec)
				path := csvFile(t, records...)
				want, err := (&loaders.CSVLoader{}).Load(path)
				if err != nil {
					t.Fatal(err)
				}
				outputs := streamOutputs(t)
				ref, first, err := outputs.PutCSV(t.Context(), path)
				if err != nil {
					t.Fatal(err)
				}
				format := artifact.FormatArrowIPC
				if codec == "ndjson" {
					format = artifact.FormatNDJSON
				}
				if ref.Format != format || ref.RowCount != int64(len(want.Rows)) || !reflect.DeepEqual(ref.Columns, want.Columns) {
					t.Errorf("stored as %s, %d rows, columns %q", ref.Format, ref.RowCount, ref.Columns)
				}
				var got []common.DataRow
				batches, closer, err := outputs.OpenBatches(ref)
				if err != nil {
					t.Fatal(err)
				}
				defer closer.Close()
				for {
					batch, err := batches.Next()
					if err == io.EOF {
						break
					}
					if err != nil {
						t.Fatal(err)
					}
					got = append(got, batch.Rows...)
				}
				if len(got) != len(want.Rows) {
					t.Fatalf("read %d rows back, want %d", len(got), len(want.Rows))
				}
				for i, row := range want.Rows {
					if !reflect.DeepEqual(got[i], row) {
						t.Fatalf("row %d is %v, want %v", i, got[i], row)
					}
				}
				if len(got) > 0 && !reflect.DeepEqual(first, want.Rows[0]) || len(got) == 0 && first != nil {
					t.Errorf("the first row is %v", first)
				}
			})
		}
	}
}

func TestACSVFileThatCannotBeStored(t *testing.T) {
	broken := csvFile(t, []string{"a", "b"}, []string{"1", "2"})
	if err := os.WriteFile(broken, []byte("a,b\n1,2\n3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(t.TempDir(), "empty.csv")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	stopped, cancel := context.WithCancel(t.Context())
	cancel()
	for name, c := range map[string]struct {
		ctx  context.Context
		path string
		is   error
		want string
	}{
		"a row that was cut": {t.Context(), broken, csv.ErrFieldCount, "failed to read CSV data"},
		"no header":          {t.Context(), empty, io.EOF, "failed to read CSV headers"},
		"no file":            {t.Context(), "/data/nothing.csv", os.ErrNotExist, "failed to open CSV file"},
		"a run that ended":   {stopped, broken, context.Canceled, "context canceled"},
	} {
		if _, _, err := streamOutputs(t).PutCSV(c.ctx, c.path); !errors.Is(err, c.is) || !strings.HasPrefix(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	outputs := streamOutputs(t)
	outputs.blobs = fullStore{outputs.blobs}
	if _, _, err := outputs.PutCSV(t.Context(), csvFile(t, []string{"a"}, []string{"1"})); err == nil || err.Error() != errFullDisk.Error() {
		t.Errorf("a full store: %v", err)
	}
	if _, _, err := (&nodeOutputs{}).PutCSV(t.Context(), broken); err == nil {
		t.Error("stored without a store")
	}
}

// fullStore reads a little and then has no room.
type fullStore struct{ artifact.Store }

func (fullStore) Put(_ context.Context, _ string, r io.Reader, _ artifact.PutOptions) (*artifact.ArtifactRef, error) {
	_, _ = r.Read(make([]byte, 10))
	return nil, errFullDisk
}
