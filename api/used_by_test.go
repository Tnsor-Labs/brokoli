package api

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/store/storetest"
)

func TestUsedBy(t *testing.T) {
	s, err := storetest.NewSQLiteStore(filepath.Join(t.TempDir(), "used.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.CreatePipeline(&models.Pipeline{ID: "p", Name: "Copy", WorkspaceID: models.DefaultWorkspaceID, Nodes: []models.Node{{
		ID: "copy", Name: "Copy rows", Type: models.NodeTypeMigrate, Config: map[string]any{"source_conn_id": "crm", "source_query": "select ${var.cols|upper}"},
	}}}); err != nil {
		t.Fatal(err)
	}
	get := func(h http.HandlerFunc, param, name string) (int, string) {
		rec := httptest.NewRecorder()
		h(rec, withURLParam(httptest.NewRequest(http.MethodGet, "/used-by", nil), param, name))
		return rec.Code, strings.TrimSpace(rec.Body.String())
	}
	const used = `[{"node_id":"copy","node_name":"Copy rows","pipeline_id":"p","pipeline_name":"Copy"}]`
	if code, body := get(connectionUsedByHandler(s), "connId", "crm"); code != http.StatusOK || body != used {
		t.Errorf("connection: %d %s", code, body)
	}
	if code, body := get(variableUsedByHandler(s), "key", "cols"); code != http.StatusOK || body != used {
		t.Errorf("variable: %d %s", code, body)
	}
	if code, body := get(connectionUsedByHandler(s), "connId", "warehouse"); code != http.StatusOK || body != "[]" {
		t.Errorf("unused: %d %s", code, body)
	}
	_ = s.Close()
	if code, body := get(connectionUsedByHandler(s), "connId", "crm"); code != http.StatusInternalServerError {
		t.Errorf("unreadable: %d %s, want 500", code, body)
	}
}
