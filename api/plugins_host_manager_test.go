package api

import (
	"net/http"
	"testing"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/pkg/plugins"
)

// A host may embed the plugin manager in a type of its own, to run plugins in
// a sandbox. The API has to change that one, or what it installs is unknown to
// the executor that runs plugins.
func TestPluginRoutesUseTheManagerOfAHost(t *testing.T) {
	b := newAgentBed(t)
	mgr, err := plugins.NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	type boxed struct{ *plugins.Manager }
	b.eng.Executors = []extensions.NodeExecutor{boxed{mgr}}
	srv := NewServer(0, b.s, b.eng, nil, nil, b.users, nil, nil)
	t.Cleanup(func() { close(srv.evictDone) })

	if _, err := plugins.InstallDirectory("../pkg/plugins/testdata/hello-plugin", mgr.Dir()); err != nil {
		t.Fatal(err)
	}
	if err := mgr.LoadAll(); err != nil {
		t.Fatal(err)
	}
	u, err := b.users.CreateUser("root", "Str0ng!Passw0rd", RoleSuperAdmin)
	if err != nil {
		t.Fatal(err)
	}
	token, err := GenerateToken(u)
	if err != nil {
		t.Fatal(err)
	}
	if rec := serve(srv, http.MethodDelete, "/api/plugins/hello", token, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("removing the plugin: %d %s", rec.Code, rec.Body.String())
	}
	if mgr.CanHandle("source_hello") {
		t.Error("the host still runs a plugin that was removed")
	}
}
