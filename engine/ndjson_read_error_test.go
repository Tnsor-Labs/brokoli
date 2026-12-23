package engine

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// failsOnce reports its error to one Read and io.EOF to every later one.
type failsOnce struct{ err error }

func (f *failsOnce) Read([]byte) (int, error) {
	err := f.err
	f.err = io.EOF
	return 0, err
}

// A store reports a broken connection, or content that does not match its
// checksum, as an error from Read. The last place it can come is after a
// whole dataset, where it must not pass for the end.
func TestAReadErrorIsNotTheEndOfADataset(t *testing.T) {
	var arrow bytes.Buffer
	if err := EncodeArrowIPC(&arrow, smallTypedDataset()); err != nil {
		t.Fatal(err)
	}
	broken := errors.New("checksum mismatch")
	for name, tc := range map[string]struct {
		format  string
		content string
	}{
		"ndjson":                {artifact.FormatNDJSON, "{\"id\":1}\n{\"id\":2}\n"},
		"ndjson without rows":   {artifact.FormatNDJSON, "[]"},
		"ndjson cut to nothing": {artifact.FormatNDJSON, ""},
		"arrow":                 {artifact.FormatArrowIPC, arrow.String()},
		"arrow without its end": {artifact.FormatArrowIPC, strings.TrimSuffix(arrow.String(), "\xff\xff\xff\xff\x00\x00\x00\x00")},
	} {
		t.Run(name, func(t *testing.T) {
			source := func() io.Reader {
				return io.MultiReader(strings.NewReader(tc.content), &failsOnce{broken})
			}
			ref := &artifact.DatasetRef{Format: tc.format, Columns: []string{"id", "name"}}
			if ds, err := decodeDatasetRef(source(), ref); !errors.Is(err, broken) {
				t.Errorf("the whole dataset: %+v, %v; want the read error", ds, err)
			}

			var r DatasetBatchReader = NewNDJSONBatchReader(source(), ref.Columns, 2)
			if tc.format == artifact.FormatArrowIPC {
				var err error
				if r, err = NewArrowBatchReader(source(), ref.Columns); err != nil {
					t.Fatal(err)
				}
			}
			var err error
			for err == nil {
				_, err = r.Next()
			}
			if !errors.Is(err, broken) {
				t.Errorf("in batches: %v, want the read error", err)
			}
			if _, again := r.Next(); !errors.Is(again, broken) {
				t.Errorf("asked again: %v, want the same error", again)
			}
		})
	}
	if _, _, err := decodeArrowIPCRows(io.MultiReader(bytes.NewReader(arrow.Bytes()), &failsOnce{broken})); !errors.Is(err, broken) {
		t.Errorf("a task's arrow output: %v, want the read error", err)
	}
}

func TestNDJSONBatchReaderStopsAtARowThatIsNotAnObject(t *testing.T) {
	r := NewNDJSONBatchReader(strings.NewReader("{\"a\":1}\n5\n{\"a\":2}\n"), nil, 10)
	for range 2 {
		if ds, err := r.Next(); err == nil || !strings.Contains(err.Error(), "row 2") {
			t.Errorf("%+v, %v; want an error naming row 2", ds, err)
		}
	}
}

func TestSpilledTaskInputWithoutRowsIsEmpty(t *testing.T) {
	digest, err := spillTaskInput(t.Context(), artifact.NewLocalDiskStore(t.TempDir()), "run-1", &common.DataSet{})
	const none = "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	if err != nil || digest != none {
		t.Errorf("digest %s, %v; want that of no bytes", digest, err)
	}
}
