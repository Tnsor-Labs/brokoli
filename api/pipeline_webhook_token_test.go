package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

// #128: Pipeline(webhook=True) sends webhook_token present and empty, as a
// request for the server to mint the secret. engine.GenerateWebhookToken
// had no caller, so the flag was a silent no-op; and every redeploy, whose
// IR carries no secret, wiped a configured token. These go through the
// Create/Update handlers so neither can regress.

func webhookTestHandler(t *testing.T) *PipelineHandler {
	t.Helper()
	orig := OrgResolverFunc
	OrgResolverFunc = nil // community mode: no org required
	t.Cleanup(func() { OrgResolverFunc = orig })
	h := NewPipelineHandler(newOrgCheckStore(t), nil)
	h.maySeeToken = func(*http.Request) bool { return true }
	return h
}

func webhookBody(name string, withToken *string) []byte {
	m := map[string]any{
		"name":    name,
		"enabled": true,
		"nodes": []map[string]any{
			{"id": "src", "type": "source_api", "name": "Users",
				"config": map[string]any{"url": "https://example.com/users"}},
		},
		"edges": []any{},
	}
	if withToken != nil {
		m["webhook_token"] = *withToken
	}
	b, _ := json.Marshal(m)
	return b
}

func createWebhookPipeline(t *testing.T, h *PipelineHandler, body []byte) map[string]any {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/pipelines", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	h.Create(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d, want 201; body=%s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode create response: %v", err)
	}
	return out
}

func updateWebhookPipeline(t *testing.T, h *PipelineHandler, id string, body []byte) map[string]any {
	t.Helper()
	req := httptest.NewRequest(http.MethodPut, "/api/pipelines/"+id, bytes.NewReader(body))
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", id)
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
	rec := httptest.NewRecorder()
	h.Update(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("update status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode update response: %v", err)
	}
	return out
}

func TestWebhookToken_CreateMintsWhenRequested(t *testing.T) {
	h := webhookTestHandler(t)
	empty := ""
	out := createWebhookPipeline(t, h, webhookBody("arm-on-create", &empty))
	tok, _ := out["webhook_token"].(string)
	if !strings.HasPrefix(tok, "whk_") {
		t.Fatalf("webhook_token = %q, want a minted whk_ token", tok)
	}
}

func TestWebhookToken_CreateDoesNotMintWhenAbsent(t *testing.T) {
	h := webhookTestHandler(t)
	out := createWebhookPipeline(t, h, webhookBody("no-webhook", nil))
	if tok, _ := out["webhook_token"].(string); tok != "" {
		t.Fatalf("webhook_token = %q, want empty for a pipeline that did not ask for one", tok)
	}
}

func TestWebhookToken_CreateKeepsExplicitToken(t *testing.T) {
	h := webhookTestHandler(t)
	explicit := "whk_caller_set_this"
	out := createWebhookPipeline(t, h, webhookBody("explicit", &explicit))
	if tok, _ := out["webhook_token"].(string); tok != explicit {
		t.Fatalf("webhook_token = %q, want the caller's %q kept as-is", tok, explicit)
	}
}

func TestWebhookToken_UpdatePreservesAcrossRedeploy(t *testing.T) {
	h := webhookTestHandler(t)
	empty := ""
	created := createWebhookPipeline(t, h, webhookBody("preserve", &empty))
	id, _ := created["id"].(string)
	minted, _ := created["webhook_token"].(string)
	if !strings.HasPrefix(minted, "whk_") {
		t.Fatalf("precondition: create did not mint a token, got %q", minted)
	}
	// A redeploy carries no secret (webhook_token absent). The stored token
	// must survive rather than be wiped to "".
	out := updateWebhookPipeline(t, h, id, webhookBody("preserve", nil))
	if tok, _ := out["webhook_token"].(string); tok != minted {
		t.Fatalf("webhook_token after redeploy = %q, want the preserved %q", tok, minted)
	}
}

func TestWebhookToken_UpdateArmsTokenlessPipeline(t *testing.T) {
	h := webhookTestHandler(t)
	created := createWebhookPipeline(t, h, webhookBody("arm-later", nil))
	id, _ := created["id"].(string)
	if tok, _ := created["webhook_token"].(string); tok != "" {
		t.Fatalf("precondition: created pipeline already has a token %q", tok)
	}
	// Turning webhook on via a later deploy (webhook_token present, empty)
	// arms it, just as it would have at create time.
	empty := ""
	out := updateWebhookPipeline(t, h, id, webhookBody("arm-later", &empty))
	if tok, _ := out["webhook_token"].(string); !strings.HasPrefix(tok, "whk_") {
		t.Fatalf("webhook_token after arming update = %q, want a minted whk_ token", tok)
	}
}

// An explicit null is the one save that removes a token, and the old token
// stops working with it.
func TestWebhookToken_NullRevokes(t *testing.T) {
	h := webhookTestHandler(t)
	empty := ""
	created := createWebhookPipeline(t, h, webhookBody("revoked", &empty))
	id, _ := created["id"].(string)
	body := bytes.Replace(webhookBody("revoke", nil), []byte("{"), []byte(`{"webhook_token":null,`), 1)
	if tok := updateWebhookPipeline(t, h, id, body)["webhook_token"]; tok != nil {
		t.Fatalf("webhook_token after null = %v, want none", tok)
	}
	stored, err := h.store.GetPipeline(id)
	if err != nil || stored.WebhookToken != "" {
		t.Fatalf("stored token = %q, %v; want none", stored.WebhookToken, err)
	}
	if tok := createWebhookPipeline(t, h, body)["webhook_token"]; tok != nil {
		t.Errorf("a new pipeline with null got a token: %v", tok)
	}
}
