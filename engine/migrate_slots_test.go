package engine

import (
	"context"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/store/storetest"
)

// A migrate node takes a slot of both its connections, and two that copy in
// opposite directions do not wait for each other for ever.
func TestMigrateTakesASlotOfBothConnections(t *testing.T) {
	st, err := storetest.NewSQLiteStore(filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	for _, id := range []string{"crm", "warehouse"} {
		if err := st.CreateConnection(&models.Connection{ID: id, ConnID: id, Type: models.ConnTypePostgres, Host: "db.example.com", MaxConcurrent: 1,
			CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
	}
	eng := drainEngineOnCleanup(t, NewEngine(st))
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	r := &Runner{ctx: ctx, store: st, connResolver: eng.ConnResolver, run: &models.Run{ID: "r"}, pipe: &models.Pipeline{}}
	t.Cleanup(r.flushLogs)
	migrate := func(from, to string) preparedNode {
		node, err := r.prepareNode(models.Node{ID: from, Type: models.NodeTypeMigrate, Config: map[string]any{
			"source_conn_id": from, "dest_conn_id": to, "source_query": "select 1", "dest_table": "t",
		}})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(node.pools, []string{"crm", "warehouse"}) {
			t.Fatalf("%s to %s uses %v", from, to, node.pools)
		}
		return node
	}

	var inUse atomic.Int32
	var wg sync.WaitGroup
	for _, node := range []preparedNode{migrate("crm", "warehouse"), migrate("warehouse", "crm")} {
		wg.Go(func() {
			for range 25 {
				release, err := r.acquireConnectionSlots(ctx, node)
				if err != nil {
					t.Error(err)
					return
				}
				if n := inUse.Add(1); n > 1 {
					t.Errorf("%d nodes use connections that allow one", n)
				}
				inUse.Add(-1)
				release()
			}
		})
	}
	wg.Wait()
}
