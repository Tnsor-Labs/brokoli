package engine

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// A database gives a time as a time.Time. What the next node reads must not
// depend on the format it was stored in.
func TestATimeIsTheSameTextInBothFormats(t *testing.T) {
	east := time.FixedZone("", 5*3600+30*60)
	ds := &common.DataSet{Columns: []string{"id", "at"}}
	for i, at := range []any{
		time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), nil,
		time.Date(2026, 1, 2, 3, 4, 5, 123456789, time.UTC),
		time.Date(2026, 1, 2, 3, 4, 5, 120000000, east), "a text among them",
		time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(9999, 12, 31, 23, 59, 59, 999999000, east),
	} {
		ds.Rows = append(ds.Rows, common.DataRow{"id": int64(i), "at": at})
	}
	rows := map[string][]common.DataRow{}
	for _, codec := range []string{artifact.FormatArrowIPC, artifact.FormatNDJSON} {
		t.Setenv(streamCodecEnv, codec)
		outputs := streamOutputs(t)
		ref, err := outputs.PutStream(emitBatches(ds, ds), func() []string { return ds.Columns })
		if err != nil {
			t.Fatal(err)
		}
		if ref.Format != codec {
			t.Fatalf("stored as %s, want %s", ref.Format, codec)
		}
		rows[codec] = readBack(t, outputs, ref)
	}
	if arrow, ndjson := rows[artifact.FormatArrowIPC], rows[artifact.FormatNDJSON]; !reflect.DeepEqual(arrow, ndjson) {
		t.Errorf("from arrow: %v\nfrom ndjson: %v", arrow, ndjson)
	}
	if got := rows[artifact.FormatArrowIPC][3]["at"]; got != "2026-01-02T03:04:05.12+05:30" {
		t.Errorf("a time became %v", got)
	}

	for _, codec := range []string{artifact.FormatArrowIPC, artifact.FormatNDJSON} {
		t.Setenv(streamCodecEnv, codec)
		late := &common.DataSet{Columns: []string{"at"}, Rows: []common.DataRow{{"at": time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)}}}
		_, err := streamOutputs(t).PutStream(emitBatches(late), func() []string { return late.Columns })
		if err == nil || !strings.Contains(err.Error(), "year outside of range") {
			t.Errorf("%s: a year with five digits: %v", codec, err)
		}
	}
}
