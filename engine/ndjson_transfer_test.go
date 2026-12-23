package engine

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

func TestWriteReadNDJSON(t *testing.T) {
	ds := &common.DataSet{
		Columns: []string{"id", "name", "value"},
		Rows: []common.DataRow{
			{"id": 1.0, "name": "Alice", "value": 100.5},
			{"id": 2.0, "name": "Bob", "value": 200.0},
			{"id": 3.0, "name": "Charlie", "value": nil},
		},
	}

	tmpFile := filepath.Join(os.TempDir(), "test_ndjson.ndjson")
	defer os.Remove(tmpFile)

	if err := WriteNDJSON(tmpFile, ds); err != nil {
		t.Fatalf("write error: %v", err)
	}

	result, err := ReadNDJSON(tmpFile)
	if err != nil {
		t.Fatalf("read error: %v", err)
	}

	if len(result.Rows) != 3 {
		t.Errorf("expected 3 rows, got %d", len(result.Rows))
	}
	if result.Rows[0]["name"] != "Alice" {
		t.Errorf("expected Alice, got %v", result.Rows[0]["name"])
	}
}

func TestWriteReadNDJSON_Empty(t *testing.T) {
	ds := &common.DataSet{Columns: []string{}, Rows: []common.DataRow{}}

	tmpFile := filepath.Join(os.TempDir(), "test_ndjson_empty.ndjson")
	defer os.Remove(tmpFile)

	if err := WriteNDJSON(tmpFile, ds); err != nil {
		t.Fatalf("write error: %v", err)
	}

	result, err := ReadNDJSON(tmpFile)
	if err != nil {
		t.Fatalf("read error: %v", err)
	}

	if len(result.Rows) != 0 {
		t.Errorf("expected 0 rows, got %d", len(result.Rows))
	}
}

func TestWriteReadNDJSON_Nil(t *testing.T) {
	tmpFile := filepath.Join(os.TempDir(), "nil.ndjson")
	defer os.Remove(tmpFile)

	if err := WriteNDJSON(tmpFile, nil); err != nil {
		t.Fatalf("write nil error: %v", err)
	}
}

func TestWriteReadNDJSON_LargeDataset(t *testing.T) {
	// Generate 10K rows
	rows := make([]common.DataRow, 10000)
	for i := range rows {
		rows[i] = common.DataRow{
			"id":    float64(i),
			"name":  "user_" + string(rune('a'+i%26)),
			"score": float64(i) * 1.5,
		}
	}
	ds := &common.DataSet{
		Columns: []string{"id", "name", "score"},
		Rows:    rows,
	}

	tmpFile := filepath.Join(os.TempDir(), "test_ndjson_large.ndjson")
	defer os.Remove(tmpFile)

	if err := WriteNDJSON(tmpFile, ds); err != nil {
		t.Fatalf("write error: %v", err)
	}

	result, err := ReadNDJSON(tmpFile)
	if err != nil {
		t.Fatalf("read error: %v", err)
	}

	if len(result.Rows) != 10000 {
		t.Errorf("expected 10000 rows, got %d", len(result.Rows))
	}
}
