package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/Tnsor-Labs/brokoli/models"
)

// A create that names its workspace in the body writes only into the
// workspace the request was authorized for. The permission check runs
// against the request's workspace; a body workspace_id honoured as given
// let a caller write a variable or a connection into anyone's workspace
// whose id it knew.

func TestVariableSetRefusesAnotherWorkspace(t *testing.T) {
	multiTenant(t, map[string][]string{"alice": {wsAlpha}, "bob": {wsBeta}})
	h, _, s := secretHandler(t)

	set := func(body map[string]string) int {
		raw, _ := json.Marshal(body)
		rec := httptest.NewRecorder()
		h.Set(rec, request("POST", "/api/variables", "", "alice", wsAlpha, raw))
		return rec.Code
	}

	if code := set(map[string]string{"key": "api_host", "value": "evil.example", "workspace_id": wsBeta}); code != http.StatusForbidden {
		t.Errorf("writing into another workspace: status %d, want 403", code)
	}
	if v, err := s.GetVariable(wsBeta, "api_host"); err == nil && v != nil {
		t.Errorf("refused write still stored a variable in %s: %+v", wsBeta, v)
	}

	// Controls: the caller's own workspace, named or not, still works.
	for _, ws := range []string{wsAlpha, "", "default"} {
		if code := set(map[string]string{"key": "k_" + ws, "value": "v", "workspace_id": ws}); code != http.StatusOK && code != http.StatusCreated {
			t.Errorf("workspace_id %q: status %d, want success", ws, code)
		}
		if v, err := s.GetVariable(wsAlpha, "k_"+ws); err != nil || v == nil {
			t.Errorf("workspace_id %q: variable not stored in %s (%v)", ws, wsAlpha, err)
		}
	}
}

// Without organizations the body may name any workspace. Saving a secret there
// unchanged, as its mask, keeps its value, and does not take that of a secret
// with the same key elsewhere.
func TestAMaskedVariableKeepsTheValueOfItsWorkspace(t *testing.T) {
	h, _, s := secretHandler(t)
	save := func(workspace, value string) *models.Variable {
		t.Helper()
		raw, err := json.Marshal(map[string]string{"key": "token", "type": "secret", "value": value, "workspace_id": workspace})
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		h.Set(rec, httptest.NewRequest("POST", "/api/variables", bytes.NewReader(raw)))
		if rec.Code >= 300 {
			t.Fatalf("save in %q: %d %s", workspace, rec.Code, rec.Body)
		}
		v, err := s.GetVariable(workspace, "token")
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	save("default", "the default one")
	before := save("other", "the other one")
	if after := save("other", "********"); after.Value != before.Value {
		t.Error("the secret changed although its mask was saved")
	}
}

func TestVariablePutKeyMustMatchPath(t *testing.T) {
	multiTenant(t, map[string][]string{"alice": {wsAlpha}})
	h, _, s := secretHandler(t)
	put := func(pathKey string, body map[string]string) int {
		raw, _ := json.Marshal(body)
		r := request("PUT", "/api/variables/"+pathKey, "", "alice", wsAlpha, raw)
		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("key", pathKey)
		rec := httptest.NewRecorder()
		h.Set(rec, r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, rctx)))
		return rec.Code
	}
	if code := put("allowed", map[string]string{"key": "other", "value": "x"}); code != http.StatusBadRequest {
		t.Errorf("body key differing from the path: status %d, want 400", code)
	}
	if v, err := s.GetVariable(wsAlpha, "other"); err == nil && v != nil {
		t.Errorf("mismatched PUT still wrote %q", "other")
	}
	if code := put("allowed", map[string]string{"value": "x"}); code != http.StatusOK && code != http.StatusCreated {
		t.Errorf("PUT with the key only in the path: status %d, want success", code)
	}
	if v, err := s.GetVariable(wsAlpha, "allowed"); err != nil || v == nil {
		t.Errorf("PUT with the key only in the path stored nothing (%v)", err)
	}
}

func TestConnectionCreateRefusesAnotherWorkspace(t *testing.T) {
	multiTenant(t, map[string][]string{"alice": {wsAlpha}, "bob": {wsBeta}})
	h, s := connRoundTripEnv(t)

	create := func(connID, ws string) int {
		raw, _ := json.Marshal(map[string]any{"conn_id": connID, "type": "postgres", "host": "db.internal", "port": 5432, "workspace_id": ws})
		rec := httptest.NewRecorder()
		h.Create(rec, request("POST", "/api/connections", "", "alice", wsAlpha, raw))
		return rec.Code
	}

	if code := create("planted", wsBeta); code != http.StatusForbidden {
		t.Errorf("creating in another workspace: status %d, want 403", code)
	}
	if c, err := s.GetConnection("planted"); err == nil && c != nil {
		t.Errorf("refused create still stored a connection: workspace %s", c.WorkspaceID)
	}
	for _, ws := range []string{wsAlpha, ""} {
		id := "own-" + ws
		if code := create(id, ws); code != http.StatusCreated {
			t.Errorf("workspace_id %q: status %d, want 201", ws, code)
		}
		if c, err := s.GetConnection(id); err != nil || c == nil || c.WorkspaceID != wsAlpha {
			t.Errorf("workspace_id %q: stored %+v (%v), want workspace %s", ws, c, err, wsAlpha)
		}
	}
}

// A member of an organization who belongs to none of its workspaces has
// nowhere to write. The fallback used to be "default", which is some
// organization's workspace.
func TestCreateWithNoWorkspaceIsRefused(t *testing.T) {
	multiTenant(t, map[string][]string{"alice": {wsAlpha}})
	h, _, s := secretHandler(t)
	raw, _ := json.Marshal(map[string]string{"key": "stray", "value": "v"})
	rec := httptest.NewRecorder()
	h.Set(rec, request("POST", "/api/variables", "", "nobody", "", raw))
	if rec.Code != http.StatusForbidden {
		t.Errorf("a member with no workspace: status %d, want 403", rec.Code)
	}
	if v, err := s.GetVariable("default", "stray"); err == nil && v != nil {
		t.Errorf("the write landed in the default workspace")
	}

	ch, cs := connRoundTripEnv(t)
	raw, _ = json.Marshal(map[string]any{"conn_id": "stray", "type": "postgres", "host": "h", "port": 5432})
	rec = httptest.NewRecorder()
	ch.Create(rec, request("POST", "/api/connections", "", "nobody", "", raw))
	if rec.Code != http.StatusForbidden {
		t.Errorf("connection by a member with no workspace: status %d, want 403", rec.Code)
	}
	if c, err := cs.GetConnection("stray"); err == nil && c != nil {
		t.Errorf("the connection landed in workspace %q", c.WorkspaceID)
	}
}
