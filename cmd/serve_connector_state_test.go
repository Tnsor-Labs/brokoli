package cmd

import (
	"path/filepath"
	"testing"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/pkg/plugins"
	"github.com/Tnsor-Labs/brokoli/store"
)

type registeredEarlier struct{ *plugins.Manager }

type keepsNoCursors struct{ extensions.NodeExecutor }

// An executor a host registered before serve started runs plugin sources
// too, and wins over the built-in one, so it needs the store as well.
func TestEveryPluginExecutorGetsTheConnectorStateStore(t *testing.T) {
	st, err := store.NewStore(filepath.Join(t.TempDir(), "b.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var managers []*plugins.Manager
	for range 2 {
		m, err := plugins.NewManager(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		managers = append(managers, m)
	}
	keepConnectorState([]extensions.NodeExecutor{keepsNoCursors{}, registeredEarlier{managers[0]}, managers[1]}, st.(plugins.ConnectorStateStore))
	for i, m := range managers {
		if m.StateStore == nil {
			t.Errorf("executor %d has no store", i)
		}
	}
}
