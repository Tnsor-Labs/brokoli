package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

// A credential is encrypted for the workspace of its connection. A change named
// the one in its body instead, or none, so the new value was not bound to the
// connection's tenant, or was bound to another one and could not be read again.
func TestAChangedCredentialIsSealedForItsOwnWorkspace(t *testing.T) {
	multiTenant(t, map[string][]string{"alice": {wsAlpha}, "bob": {wsBeta}})
	h, s := connRoundTripEnv(t)
	var sealedFor []string
	h.crypto.UseTenantBinder(func(_ context.Context, workspace string) (string, []byte, error) {
		sealedFor = append(sealedFor, workspace)
		return "default", nil, nil
	})
	send := func(handle http.HandlerFunc, method string, body map[string]any) {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		route := chi.NewRouteContext()
		route.URLParams.Add("connId", "warehouse")
		r := request(method, "/api/connections/warehouse", "", "alice", wsAlpha, raw)
		answer := httptest.NewRecorder()
		handle(answer, r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, route)))
		if answer.Code >= 300 {
			t.Fatalf("%s: %d %s", method, answer.Code, answer.Body)
		}
	}
	connection := map[string]any{"conn_id": "warehouse", "type": "postgres", "host": "db", "port": 5432, "password": "first-password", "extra": `{"sslmode":"disable"}`}
	send(h.Create, "POST", connection)

	connection["password"], connection["extra"] = "second-password", `{"sslmode":"require"}`
	for _, named := range []string{"", wsBeta} {
		sealedFor = nil
		connection["workspace_id"] = named
		send(h.Update, "PUT", connection)
		if got := strings.Join(sealedFor, " "); got != wsAlpha+" "+wsAlpha {
			t.Errorf("with workspace %q in the body, the password and the settings are sealed for %q, want %s twice", named, got, wsAlpha)
		}
	}
	if c, err := s.GetConnectionIn(wsAlpha, "warehouse"); err != nil || c.WorkspaceID != wsAlpha {
		t.Errorf("stored: %+v (%v), want it in its own workspace", c, err)
	}
}
