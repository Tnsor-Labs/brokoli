package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/plugins"
	"github.com/go-chi/chi/v5"
)

// auditedRoutes has every route that can change something: "action resource"
// of the entry it leaves in the audit log, or "none: " and why it leaves none.
// A new route fails the test below until it is listed.
var auditedRoutes = map[string]string{
	"POST /api/agents":                                "create agent",
	"PATCH /api/agents/{id}":                          "update agent",
	"DELETE /api/agents/{id}":                         "disable agent",
	"POST /api/agents/{id}/tokens":                    "create_token agent",
	"DELETE /api/agents/{id}/tokens/{tokenId}":        "revoke_token agent",
	"POST /api/agents/{id}/triggers":                  "create_trigger agent",
	"PATCH /api/agents/{id}/triggers/{triggerId}":     "update_trigger agent",
	"DELETE /api/agents/{id}/triggers/{triggerId}":    "delete_trigger agent",
	"POST /api/agents/{id}/triggers/{triggerId}/test": "test_trigger agent",

	"POST /api/agents/{id}/triggers/{triggerId}/secret":                            "rotate_trigger_secret agent",
	"POST /api/agents/{id}/triggers/{triggerId}/deliveries/{deliveryId}/redeliver": "redeliver_trigger_event agent",

	"POST /api/agents/{id}/conversation":             "none: opens a conversation, its messages are recorded",
	"POST /api/agents/me/messages":                   "send_message agent",
	"POST /api/agents/me/messages/read":              "none: what the caller has read",
	"POST /api/messages/read":                        "none: what the caller has read",
	"POST /api/messages/conversations/{id}/messages": "write_to_agent agent",
	"POST /api/messages/conversations/{id}/mute":     "mute_agent agent",

	"POST /api/alerts/{id}/acknowledge": "acknowledge_alert alert",
	"POST /api/alerts/{id}/assign":      "assign_alert alert",
	"POST /api/alerts/{id}/resolve":     "resolve_alert alert",
	"DELETE /api/alerts/{id}":           "dismiss_alert alert",
	"POST /api/alerts/{id}/read":        "none: what the caller has read",
	"POST /api/alerts/read-all":         "none: what the caller has read",

	"POST /api/auth/login":                   "auth.login auth",
	"POST /api/auth/logout":                  "auth.logout auth",
	"POST /api/auth/session":                 "none: puts the caller's own token in a cookie",
	"POST /api/auth/users":                   "create user",
	"POST /api/auth/users/{id}/end-sessions": "auth.sessions_ended auth",
	"POST /api/auth/admin-reset-password":    "auth.password_reset auth",
	"POST /api/auth/change-password":         "auth.password_change auth",
	"PUT /api/auth/me/profile":               "update user",
	"POST /api/oauth/authorize":              "oauth_approve oauth_client",
	"DELETE /api/oauth/connections/{id}":     "oauth_disconnect oauth_grant",
	"POST /oauth/register":                   "none: no caller, and a client can do nothing until a person approves it",
	"POST /oauth/token":                      "none: no caller, the approval is recorded",
	"POST /oauth/revoke":                     "none: no caller, an app gives up its own token",

	"POST /api/connections":               "create connection",
	"PUT /api/connections/{connId}":       "update connection",
	"DELETE /api/connections/{connId}":    "delete connection",
	"POST /api/connections/{connId}/test": "none: changes nothing",
	"POST /api/test-connection":           "none: changes nothing",

	"POST /api/secret-stores":                "create secret_store",
	"PUT /api/secret-stores/{storeId}":       "update secret_store",
	"DELETE /api/secret-stores/{storeId}":    "delete secret_store",
	"POST /api/secret-stores/{storeId}/test": "secret.store_read secret_store",

	"POST /api/variables":         "set variable",
	"PUT /api/variables/{key}":    "set variable",
	"DELETE /api/variables/{key}": "delete variable",

	"POST /api/drivers/catalog/{name}/install": "install driver",
	"DELETE /api/drivers/{name}":               "delete driver",
	"POST /api/plugins":                        "install plugin",
	"POST /api/plugins/index/{name}":           "install plugin",
	"POST /api/plugins/{name}/rollback":        "rollback plugin",
	"DELETE /api/plugins/{name}":               "delete plugin",

	"POST /api/pipelines":                                                      "create pipeline",
	"POST /api/pipelines/import":                                               "create pipeline",
	"POST /api/pipelines/{id}/clone":                                           "create pipeline",
	"PUT /api/pipelines/{id}":                                                  "update pipeline",
	"PUT /api/pipelines/by-pipeline-id/{pipeline_id}":                          "update pipeline",
	"POST /api/pipelines/bulk":                                                 "update pipeline",
	"DELETE /api/pipelines/{id}":                                               "delete pipeline",
	"POST /api/pipelines/{id}/rollback":                                        "rollback pipeline",
	"POST /api/pipelines/{id}/changes":                                         "propose pipeline",
	"POST /api/pipelines/{id}/changes/{changeId}/apply":                        "apply_change pipeline",
	"POST /api/pipelines/{id}/changes/{changeId}/decline":                      "decline_change pipeline",
	"POST /api/pipelines/{id}/changes/{changeId}/test":                         "test_change pipeline",
	"POST /api/pipelines/{id}/run":                                             "run pipeline",
	"POST /api/pipelines/{id}/dry-run":                                         "dry_run pipeline",
	"POST /api/pipelines/{id}/backfill":                                        "backfill pipeline",
	"POST /api/pipelines/{id}/dlq/{dlqId}/resolve":                             "resolve dlq_entry",
	"POST /api/pipelines/{id}/webhook":                                         "none: no caller, the run says a webhook started it",
	"POST /api/pipelines/{id}/validate-nodes":                                  "none: changes nothing",
	"POST /api/pipelines/validate":                                             "none: changes nothing",
	"POST /api/pipelines/validate-nodes":                                       "none: changes nothing",
	"POST /api/schedule/preview":                                               "none: changes nothing",
	"POST /api/task-bundles/{digest}":                                          "none: code runs only once a pipeline names it",
	"POST /api/task-bundles-v2/{digest}":                                       "none: code runs only once a pipeline names it",
	"POST /api/runs/{id}/cancel":                                               "cancel run",
	"POST /api/runs/{id}/resume":                                               "resume run",
	"POST /api/runs/{runID}/nodes/{nodeID}/attempts/{attempt}/blobs":           "none: a running step writes its output",
	"PUT /api/runs/{runID}/nodes/{nodeID}/attempts/{attempt}/blobs/{objectID}": "none: a running step writes its output",

	"PUT /api/settings/notifications":       "update notification_settings",
	"DELETE /api/settings/notifications":    "delete notification_settings",
	"POST /api/settings/notifications/test": "none: sends a test message",
	"POST /api/system/purge":                "purge run",
	"POST /api/templates":                   "create template",
	"PUT /api/templates/{id}":               "update template",
	"DELETE /api/templates/{id}":            "delete template",
}

// A route that can change something says what it leaves in the audit log. The
// entries themselves are in the tests below and in those of each handler.
func TestEveryChangingRouteIsInTheAuditTable(t *testing.T) {
	b := newAgentBed(t)
	seen := map[string]bool{}
	if err := chi.Walk(b.srv.router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		switch method {
		case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		default:
			return nil
		}
		if route == "/api/mcp" {
			return nil // its tools call the routes here
		}
		key := method + " " + route
		if seen[key] = true; auditedRoutes[key] == "" {
			t.Errorf("%s is not in auditedRoutes: have it call AuditLog, or say why it leaves no entry", key)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(seen) < 60 {
		t.Fatalf("only %d routes seen, so this proves little", len(seen))
	}

	written := map[string]bool{"auth.login auth": true} // its action is a variable
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	call := regexp.MustCompile(`AuditLog\(r, "([^"]+)", "([^"]+)"`)
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range call.FindAllStringSubmatch(string(src), -1) {
			written[m[1]+" "+m[2]] = true
		}
	}
	for route, entry := range auditedRoutes {
		if !seen[route] {
			t.Errorf("%s is in auditedRoutes and no longer a route", route)
		}
		if !strings.HasPrefix(entry, "none: ") && !written[entry] {
			t.Errorf("%s should leave %q, which nothing writes", route, entry)
		}
	}
}

// last returns the newest entry for action and resource.
func (c *captureAuditLogger) last(t *testing.T, action, resource string) extensions.AuditEntry {
	t.Helper()
	for i := len(c.entries) - 1; i >= 0; i-- {
		if e := c.entries[i]; e.Action == action && e.Resource == resource {
			return e
		}
	}
	t.Errorf("no %q entry for a %s", action, resource)
	return extensions.AuditEntry{}
}

func TestServerChangesAreAudited(t *testing.T) {
	b := newAgentBed(t)
	log := installCaptureLogger(t)
	do := func(method, path, body string, want int) map[string]any {
		t.Helper()
		code, out, raw := b.do(method, path, b.tokens["ada"], body)
		if code != want {
			t.Fatalf("%s %s: %d %s", method, path, code, raw)
		}
		return out
	}
	// check looks at the newest such entry: who, what, and what changed.
	check := func(action, resource, id string, after map[string]any) {
		t.Helper()
		e := log.last(t, action, resource)
		if e.Username != "ada" || e.ResourceID != id {
			t.Errorf("%s %s: by %q on %q, want ada on %q", action, resource, e.Username, e.ResourceID, id)
		}
		if fmt.Sprint(e.After) != fmt.Sprint(after) {
			t.Errorf("%s %s: after %v, want %v", action, resource, e.After, after)
		}
	}

	const secret = "https://hooks.example.com/T0/very-secret"
	do(http.MethodPut, "/api/settings/notifications", `{"webhook":"`+secret+`","channel":"#ops"}`, http.StatusOK)
	check("update", "notification_settings", "", map[string]any{"channel": "#ops", "webhook_changed": true, "teams_webhook_changed": false})
	do(http.MethodDelete, "/api/settings/notifications", "", http.StatusOK)
	check("delete", "notification_settings", "", nil)

	u := do(http.MethodPost, "/api/auth/users", `{"username":"new","password":"An0ther!Passw0rd","role":"editor"}`, http.StatusCreated)
	check("create", "user", fmt.Sprint(u["id"]), map[string]any{"username": "new", "role": "editor", "first": false})
	do(http.MethodPut, "/api/auth/me/profile", `{"email":"ada@example.com"}`, http.StatusOK)
	check("update", "user", b.ids["ada"], map[string]any{"name_set": false, "email_set": true, "picture_set": false})
	do(http.MethodPost, "/api/auth/admin-reset-password", `{"user_id":"`+b.ids["vic"]+`","new_password":"Br4nd!NewPassw0rd"}`, http.StatusOK)
	check("auth.password_reset", "auth", b.ids["vic"], map[string]any{"success": true})

	do(http.MethodPost, "/api/templates", `{"id":"tpl","name":"first"}`, http.StatusCreated)
	check("create", "template", "tpl", map[string]any{"name": "first", "nodes": 0})
	do(http.MethodPut, "/api/templates/tpl", `{"name":"second"}`, http.StatusOK)
	check("update", "template", "tpl", map[string]any{"name": "second", "nodes": 0})
	if before := log.last(t, "update", "template").Before; before["name"] != "first" {
		t.Errorf("the template was %v before, want first", before)
	}
	do(http.MethodDelete, "/api/templates/tpl", "", http.StatusNoContent)
	check("delete", "template", "tpl", nil)

	p := do(http.MethodPost, "/api/pipelines", `{"name":"one","nodes":[{"id":"n","type":"code","name":"n","config":{"script":"output_data = {'columns': ['a'], 'rows': []}"}}],"edges":[]}`, http.StatusCreated)
	id := fmt.Sprint(p["id"])
	do(http.MethodPut, "/api/pipelines/"+id, `{"name":"two","nodes":[{"id":"n","type":"code","name":"n","config":{"script":"output_data = {'columns': ['a'], 'rows': []}"}}],"edges":[]}`, http.StatusOK)
	do(http.MethodPost, "/api/pipelines/"+id+"/rollback", `{"version":1}`, http.StatusOK)
	check("rollback", "pipeline", id, map[string]any{"name": "one", "nodes": 1, "version": 1})
	do(http.MethodPost, "/api/pipelines/"+id+"/dry-run", "", http.StatusOK)
	check("dry_run", "pipeline", id, nil)

	now := time.Now().UTC()
	alert := &models.Alert{ID: common.NewID(), PipelineID: id, Kind: "run.failed", Severity: "error", Title: "x", CreatedAt: now}
	if err := b.s.CreateAlert(alert); err != nil {
		t.Fatal(err)
	}
	do(http.MethodDelete, "/api/alerts/"+alert.ID, "", http.StatusNoContent)
	check("dismiss_alert", "alert", alert.ID, nil)

	do(http.MethodPost, "/api/system/purge", `{"days":400}`, http.StatusOK)
	if e := log.last(t, "purge", "run"); fmt.Sprint(e.After["days"]) != "400" || e.After["deleted"] == nil {
		t.Errorf("the purge says %v, want its days and how many runs it deleted", e.After)
	}

	if all := fmt.Sprint(log.entries); strings.Contains(all, "very-secret") || strings.Contains(all, "Passw0rd") || strings.Contains(all, "ada@example.com") {
		t.Errorf("an entry has a secret or an address in it: %s", all)
	}

	// What was refused, or failed, did not happen.
	n := len(log.entries)
	b.do(http.MethodPost, "/api/auth/users", b.tokens["ada"], `{"username":"new","password":"An0ther!Passw0rd"}`)
	b.do(http.MethodDelete, "/api/templates/none", b.tokens["ada"], "")
	for _, e := range log.entries[n:] {
		t.Errorf("a request that changed nothing left %s %s", e.Action, e.Resource)
	}
}

// The digest says which code was there, so it has to be the right one on both
// sides of an upgrade and of a rollback.
func TestPluginChangesAreAudited(t *testing.T) {
	if !pythonAvailable() {
		t.Skip("python3 not on PATH")
	}
	h, _ := newPluginHandler(t)
	log := installCaptureLogger(t)
	const name = "hello-py"
	first, second := helloPyArchive(t), helloPyArchiveDescribed(t, "second")
	version := func(archive []byte) map[string]any {
		if archive == nil {
			return nil
		}
		sum := sha256.Sum256(archive)
		return map[string]any{"version": "0.1.0", "archive_sha256": hex.EncodeToString(sum[:])}
	}
	step := func(handler http.HandlerFunc, body []byte, want int, action, source string, before, after []byte) {
		t.Helper()
		rec := httptest.NewRecorder()
		handler(rec, withURLParam(httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body)), "name", name))
		if rec.Code != want {
			t.Fatalf("%s answered %d, want %d: %s", action, rec.Code, want, rec.Body.String())
		}
		now := version(after)
		if source != "" {
			now["source"] = source
		}
		e := log.last(t, action, "plugin")
		if e.ResourceID != name || !maps.Equal(e.Before, version(before)) || !maps.Equal(e.After, now) {
			t.Errorf("%s left %q from %v to %v, want from %v to %v", action, e.ResourceID, e.Before, e.After, version(before), now)
		}
	}
	step(h.Install, first, http.StatusCreated, "install", "upload", nil, first)
	step(h.Install, second, http.StatusOK, "install", "upload", first, second)
	step(h.Rollback, nil, http.StatusOK, "rollback", "", second, first)

	// An index may be private, with its token in the address.
	third := helloPyArchiveDescribed(t, "third")
	serveIndexAndArchive(t, name, third, version(third)["archive_sha256"].(string))
	index := os.Getenv(plugins.IndexEnvVar)
	t.Setenv(plugins.IndexEnvVar, strings.Replace(index, "://", "://reader:s3cret@", 1)+"?token=s3cret#s3cret")
	step(h.InstallByName, nil, http.StatusOK, "install", index, first, third)

	plugins.Admission = func(string, *plugins.Manifest) error { return errors.New("nobody reviewed it") }
	t.Cleanup(func() { plugins.Admission = nil })
	rec := httptest.NewRecorder()
	h.InstallByName(rec, withURLParam(httptest.NewRequest(http.MethodPost, "/", nil), "name", name))
	refused := log.last(t, "install_refused", "plugin")
	if reason := fmt.Sprint(refused.After["reason"]); rec.Code != http.StatusForbidden || refused.ResourceID != name ||
		refused.After["source"] != index || !strings.Contains(reason, "nobody reviewed it") || !strings.Contains(reason, "0.1.0") {
		t.Errorf("a refusal answered %d and left %q %v", rec.Code, refused.ResourceID, refused.After)
	}
	plugins.Admission = nil

	n := len(log.entries)
	rec = httptest.NewRecorder()
	h.Install(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader("not an archive")))
	if rec.Code != http.StatusBadRequest || len(log.entries) != n {
		t.Errorf("a broken archive answered %d and left %d entries, want 400 and none", rec.Code, len(log.entries)-n)
	}
	step(h.Remove, nil, http.StatusNoContent, "delete", "", third, nil)
}
