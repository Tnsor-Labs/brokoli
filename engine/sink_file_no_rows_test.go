package engine

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// A step that found nothing hands on no list of rows, or one without any.
func TestAJSONFileWithoutRowsIsAnEmptyList(t *testing.T) {
	for name, rows := range map[string][]common.DataRow{"no list": nil, "an empty list": {}} {
		path := filepath.Join(t.TempDir(), "out.json")
		node := models.Node{ID: "out", Name: "out", Type: models.NodeTypeSinkFile, Config: map[string]any{"path": path, "format": "json"}}
		if _, err := runnerForOneNode(t, node).runSinkFile(t.Context(), node, &common.DataSet{Rows: rows}); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(path); err != nil || string(got) != "[]" {
			t.Errorf("%s: the file has %q, %v", name, got, err)
		}
	}
}
