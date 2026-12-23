package engine

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/netguard"
	"github.com/Tnsor-Labs/brokoli/pkg/secrets"
	"github.com/Tnsor-Labs/brokoli/pkg/secretstore"
	"github.com/Tnsor-Labs/brokoli/pkg/secretstore/secretstoretest"
	"github.com/Tnsor-Labs/brokoli/store/storetest"
)

// A run reads a header's value from a real Infisical server, and its logs
// do not carry the value. See secretstoretest.NeedInfisical.
func TestRunResolvesInfisicalSecretStoreReference(t *testing.T) {
	inf := secretstoretest.NeedInfisical(t)
	t.Cleanup(netguard.SetOutboundForTesting(netguard.Policy{AllowLoopback: true}))
	const value = "infisical-api-token-0123456789"
	inf.Folder("partner")
	inf.Create("/partner", "API_TOKEN", value)

	st, err := storetest.NewSQLiteStore(filepath.Join(t.TempDir(), "infisical.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	key := testKey(9)
	enc := secrets.NewEncryptedResolver(key)
	chain := secrets.NewChain(enc, enc)
	chain.Register(NewSecretStoreResolver(st, secretstore.NewRegistry(secretstore.Builtin()...), chain))

	now := time.Now().UTC()
	credential, _ := key.Encrypt(inf.ClientSecret)
	if err := st.CreateSecretStore(&models.SecretStore{ID: "st-inf", Name: "infisical", WorkspaceID: "ws-i", Provider: "infisical",
		Settings:   map[string]string{"address": inf.Addr, "project_id": inf.ProjectID, "environment": "prod"},
		AuthMethod: "token", AuthSettings: map[string]string{"client_id": inf.ClientID},
		CredentialRef: "encrypted://" + credential, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	extra, _ := key.Encrypt(`{"headers":{"X-Api-Token":"secret://infisical/partner/API_TOKEN"}}`)
	if err := st.CreateConnection(&models.Connection{ID: "c-inf", ConnID: "partner-api", Type: models.ConnTypeHTTP, Host: "unused",
		WorkspaceID: "ws-i", Extra: extra, ExtraRef: "encrypted://" + extra, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}

	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("X-Api-Token")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"id":1}]`))
	}))
	t.Cleanup(srv.Close)
	pipe := &models.Pipeline{ID: "inf-run", Name: "inf-run", Enabled: true, WorkspaceID: "ws-i",
		Nodes: []models.Node{{ID: "api", Type: models.NodeTypeSourceAPI, Name: "API",
			Config: map[string]any{"conn_id": "partner-api", "url": srv.URL, "method": "GET"}}},
		CreatedAt: now, UpdatedAt: now}
	if err := st.CreatePipeline(pipe); err != nil {
		t.Fatal(err)
	}

	eng := drainEngineOnCleanup(t, NewEngine(st))
	eng.ConnResolver = NewConnectionResolver(st, chain)
	run, err := eng.RunPipeline(pipe.ID)
	if err != nil || run.Status != models.RunStatusSuccess {
		t.Fatalf("run: %v %+v", err, run)
	}
	if got != value {
		t.Fatalf("the API received %q, want the value stored in Infisical", got)
	}
	logs, err := st.GetLogs(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range logs {
		if strings.Contains(l.Message, value) || strings.Contains(l.Message, inf.ClientSecret) {
			t.Fatalf("a run log carries a secret: %s", l.Message)
		}
	}
}
