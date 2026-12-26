package engine

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

func TestADatasetIsReadAsItWasStored(t *testing.T) {
	blobs := NewLocalDiskArtifactStore(t.TempDir()).Blobs()
	for name, tc := range map[string]struct {
		rows   []common.DataRow
		format string
	}{
		"one type per column":     {[]common.DataRow{{"n": int64(1<<53 + 1), "v": "a"}, {"n": int64(2), "v": nil}}, artifact.FormatArrowIPC},
		"bytes":                   {[]common.DataRow{{"n": int64(1), "v": common.Binary("\x00\xff")}, {"n": int64(2), "v": nil}}, artifact.FormatArrowIPC},
		"bytes in a mix of types": {[]common.DataRow{{"n": int64(1), "v": common.Binary("\x00\xff")}, {"n": "two", "v": nil}}, artifact.FormatNDJSONBytes},
		"a mix of types":          {[]common.DataRow{{"n": int64(1), "v": "a"}, {"n": "two", "v": true}}, artifact.FormatNDJSON},
		"no rows":                 {[]common.DataRow{}, artifact.FormatNDJSON},
	} {
		want := &common.DataSet{Columns: []string{"v", "n"}, Rows: tc.rows}
		ref, err := PutDataset(t.Context(), blobs, "run", want)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if ref.Format != tc.format || ref.RowCount != int64(len(tc.rows)) {
			t.Errorf("%s: stored as %s with %d rows, want %s", name, ref.Format, ref.RowCount, tc.format)
		}
		if got, err := ReadDataset(t.Context(), blobs, ref); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: read %v, %v", name, got, err)
		}
	}
}

func TestADatasetThatCannotBeReadIsAnError(t *testing.T) {
	blobs := NewLocalDiskArtifactStore(t.TempDir()).Blobs()
	ref, err := PutDataset(t.Context(), blobs, "run", &common.DataSet{Columns: []string{"n"}, Rows: []common.DataRow{{"n": int64(1)}}})
	if err != nil {
		t.Fatal(err)
	}
	unknown := *ref
	unknown.Format = "parquet"
	if ds, err := ReadDataset(t.Context(), blobs, &unknown); err == nil || !strings.Contains(err.Error(), `format "parquet"`) {
		t.Errorf("a format of a newer server: %v, %v", ds, err)
	}
	if err := blobs.DeleteNamespace(t.Context(), "run"); err != nil {
		t.Fatal(err)
	}
	if ds, err := ReadDataset(t.Context(), blobs, ref); !errors.Is(err, artifact.ErrNotFound) {
		t.Errorf("a blob that is gone: %v, %v", ds, err)
	}
}
