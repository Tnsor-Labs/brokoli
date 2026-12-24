package engine

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// A partitioned migrate between two connections, with parameters in its query,
// copies the same rows in the server as on a worker.
func TestPartitionedMigrateBetweenConnections(t *testing.T) {
	const big = int64(9007199254740993) // 2^53 + 1: no float64 holds it
	for _, where := range []string{"server", "worker"} {
		for _, from := range []string{"sqlite", "postgres"} {
			t.Run("from "+from+" on the "+where, func(t *testing.T) {
				dir := t.TempDir()
				eng, st := newResumeTestEngine(t)
				table := "orders_" + strings.ReplaceAll(common.NewID(), "-", "")
				sourceConn := &models.Connection{Type: models.ConnTypeSQLite, Host: filepath.Join(dir, "source.db")}
				driver, dsn := "sqlite", sourceConn.Host
				if from == "postgres" {
					sourceConn = pgConnRecord(t)
					sourceConn.Extra = `{"sslmode":"disable"}`
					driver, dsn = "pgx", os.Getenv("BROKOLI_TEST_POSTGRES_URL")
				}
				destConn := &models.Connection{Type: models.ConnTypeSQLite, Host: filepath.Join(dir, "dest.db")}
				now := time.Now().UTC()
				for id, c := range map[string]*models.Connection{"from": sourceConn, "to": destConn} {
					c.ID, c.ConnID, c.CreatedAt, c.UpdatedAt = id, id, now, now
					if err := st.CreateConnection(c); err != nil {
						t.Fatal(err)
					}
				}

				source := openPartitionDB(t, driver, dsn)
				dest := openPartitionDB(t, "sqlite", destConn.Host)
				for _, db := range []*sql.DB{source, dest} {
					partitionExec(t, db, "CREATE TABLE "+table+" (id BIGINT PRIMARY KEY, region TEXT, ref BIGINT)")
				}
				t.Cleanup(func() { _, _ = source.Exec("DROP TABLE " + table) })
				for id := range 40 {
					region, ref := "eu", big
					if id%4 == 1 {
						region = "us"
					}
					if id%4 == 2 {
						ref = big - 1
					}
					partitionExec(t, source, fmt.Sprintf("INSERT INTO %s VALUES (%d, '%s', %d)", table, id, region, ref))
				}

				if err := st.CreatePipeline(&models.Pipeline{
					ID: "p", Name: "p", Enabled: true, CreatedAt: now, UpdatedAt: now,
					Params: map[string]string{"region": "eu", "ref": fmt.Sprint(big)},
					Nodes: []models.Node{{ID: "m", Name: "Copy", Type: models.NodeTypeMigrate, Config: map[string]any{
						"source_conn_id": "from", "dest_conn_id": "to", "dest_table": table, "mode": "upsert", "key_columns": []any{"id"},
						"source_query": "SELECT * FROM " + table + " WHERE region = '${param.region}' AND ref = ${param.ref}",
						"partition":    map[string]any{"column": "id", "strategy": "numeric", "boundaries": []any{0.0, 10.0, 25.0, 40.0}},
					}}},
				}); err != nil {
					t.Fatal(err)
				}
				queue := &recordingPageQueue{store: st, artifacts: eng.ArtifactStore, resolver: eng.ConnResolver}
				if where == "worker" {
					eng.InstanceJobQueue = queue
				}
				run, err := eng.RunPipeline("p")
				if err != nil || run.Status != models.RunStatusSuccess {
					t.Fatalf("run = %+v, %v", run, err)
				}
				var rows, regions, refs int
				if err := dest.QueryRow("SELECT COUNT(*), COUNT(DISTINCT region), COUNT(DISTINCT ref) FROM "+table).Scan(&rows, &regions, &refs); err != nil {
					t.Fatal(err)
				}
				if rows != 20 || regions != 1 || refs != 1 {
					t.Errorf("copied %d rows with %d regions and %d refs, want 20, 1 and 1", rows, regions, refs)
				}
				if sent := len(queue.wire()); where == "worker" && sent != 3 {
					t.Errorf("%d partitions went to workers, want 3", sent)
				}
			})
		}
	}
}

func openPartitionDB(t *testing.T, driver, dsn string) *sql.DB {
	t.Helper()
	db, err := sql.Open(driver, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func partitionExec(t *testing.T, db *sql.DB, query string) {
	t.Helper()
	if _, err := db.Exec(query); err != nil {
		t.Fatal(err)
	}
}
