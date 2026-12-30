package api

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/store"
)

// The preview of a step that names its outputs has the first of them where
// every other step has its rows, and the others beside it.
func TestThePreviewHasEveryOutput(t *testing.T) {
	s := newOrgCheckStore(t)
	h := NewRunHandler(s, nil)
	now := time.Now().UTC()
	p := &models.Pipeline{ID: "p", Name: "p", WorkspaceID: models.DefaultWorkspaceID, CreatedAt: now, UpdatedAt: now}
	if err := s.CreatePipeline(p); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateRun(&models.Run{ID: "r", PipelineID: "p", Status: models.RunStatusSuccess, StartedAt: &now}); err != nil {
		t.Fatal(err)
	}
	many := int64(70)
	one := store.NodePreview{Columns: []string{"id"}, Rows: []common.DataRow{{"id": int64(1)}}}
	several := one
	several.Output, several.More = "orders", []store.NodePreview{{Output: "refunds", Columns: []string{"id"}, Rows: []common.DataRow{{"id": int64(2)}}, TotalRows: &many}}
	for step, tc := range map[string]struct {
		preview store.NodePreview
		want    string
	}{
		"one":     {one, `{"columns":["id"],"rows":[{"id":1}],"truncated":false}`},
		"several": {several, `{"columns":["id"],"more":[{"columns":["id"],"output":"refunds","rows":[{"id":2}],"total_rows":70,"truncated":true}],"output":"orders","rows":[{"id":1}],"truncated":false}`},
	} {
		if err := s.SaveNodePreview("r", step, tc.preview); err != nil {
			t.Fatal(err)
		}
		rec := servePipelineHandler(t, http.MethodGet, "/runs/{id}/nodes/{nodeId}/preview", "/runs/r/nodes/"+step+"/preview", nil, h.GetNodePreview)
		if got := strings.TrimSpace(rec.Body.String()); rec.Code != http.StatusOK || got != tc.want {
			t.Errorf("%s: %d %s, want %s", step, rec.Code, got, tc.want)
		}
	}
}
