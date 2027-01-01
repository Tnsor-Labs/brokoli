package cmd

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/pkg/plugins"
)

// boxed is the manager of a host that runs plugins its own way.
type boxed struct{ *plugins.Manager }

func TestThePluginManagerOfAHostIsTheOnlyOne(t *testing.T) {
	t.Setenv("BROKOLI_PLUGIN_DIR", t.TempDir())
	own := withPluginManager(nil)
	if len(own) != 1 || plugins.ManagerOf(own) == nil {
		t.Fatalf("a server without a host has the executors %v, want one plugin manager", own)
	}

	mgr, err := plugins.NewManager(plugins.DefaultDir())
	if err != nil {
		t.Fatal(err)
	}
	mgr.Launch = func(context.Context, plugins.Call) (*plugins.RunResult, error) {
		return nil, errors.New("only in the sandbox")
	}
	executors := withPluginManager([]extensions.NodeExecutor{boxed{mgr}})
	if len(executors) != 1 || plugins.ManagerOf(executors) != mgr {
		t.Fatalf("the executors are %v, want only the host's", executors)
	}

	// Installed while the server runs, as the API does it: into the manager it
	// finds, whose calls all go through the host.
	if _, err := plugins.InstallDirectory("../pkg/plugins/testdata/hello-plugin", mgr.Dir()); err != nil {
		t.Fatal(err)
	}
	if err := plugins.ManagerOf(executors).LoadAll(); err != nil {
		t.Fatal(err)
	}
	if !executors[0].CanHandle("source_hello") {
		t.Fatal("the host's manager does not know the plugin")
	}
	_, err = executors[0].Execute(extensions.ExecutionContext{NodeType: "source_hello", Config: map[string]any{"stream": "greetings"}})
	if err == nil || !strings.Contains(err.Error(), "only in the sandbox") {
		t.Errorf("the plugin ran around the host: %v", err)
	}
}
