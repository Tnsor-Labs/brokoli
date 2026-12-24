package engine

import (
	"slices"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
)

func TestSinkFileRefusesAFormatItDoesNotWrite(t *testing.T) {
	for format, ok := range map[string]bool{"": true, "csv": true, "json": true, "sql": true, "parquet": false, "CSV": false} {
		pipe := &models.Pipeline{ID: "p", Name: "P", Nodes: []models.Node{
			{ID: "in", Type: models.NodeTypeSourceFile, Name: "In", Config: map[string]any{"path": "in.csv"}},
			{ID: "out", Type: models.NodeTypeSinkFile, Name: "Out", Config: map[string]any{"path": "out", "format": format}},
		}, Edges: []models.Edge{{From: "in", To: "out"}}}
		saved := !ValidatePipeline(pipe).HasErrors()
		inEditor := !slices.ContainsFunc(ValidateNodes(pipe.Nodes), func(r NodeValidationResult) bool {
			return strings.Contains(strings.Join(r.Errors, " "), "cannot write the format")
		})
		if saved != ok || inEditor != ok {
			t.Errorf("format %q: saving accepts it %v, the editor %v, want %v", format, saved, inEditor, ok)
		}
	}
}
