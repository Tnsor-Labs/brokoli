package engine

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// A PostgreSQL table with a text key and a numeric without a precision is
// created and filled in each destination, by migrate and by sink_db, as an
// append and as an upsert that runs twice.
func TestCreateTableInEveryDestination(t *testing.T) {
	pg, my := bothBackends(t)
	source := openFor(t, pg)
	table := "ct_" + strings.ReplaceAll(common.NewID(), "-", "")
	partitionExec(t, source, "CREATE TABLE "+table+" (code TEXT, amount NUMERIC, n BIGINT)")
	t.Cleanup(func() { _, _ = source.Exec("DROP TABLE " + table) })
	partitionExec(t, source, "INSERT INTO "+table+" VALUES ('a', 12345678901.25, 1), ('b', 0.5, 9007199254740993)")
	query := "SELECT code, amount, n FROM " + table

	for name, uri := range map[string]string{"postgres": pg, "mysql": my, "sqlite": "sqlite://" + filepath.Join(t.TempDir(), "dest.db")} {
		for _, mode := range []string{ModeAppend, ModeUpsert} {
			for _, by := range []string{"migrate", "sink_db"} {
				t.Run(fmt.Sprintf("%s %s with %s", mode, name, by), func(t *testing.T) {
					dest := openFor(t, uri)
					to := "to_" + strings.ReplaceAll(common.NewID(), "-", "")
					t.Cleanup(func() { _, _ = dest.Exec("DROP TABLE " + to) })
					nodes := []models.Node{{ID: "m", Name: "Copy", Type: models.NodeTypeMigrate, Config: map[string]any{
						"source_uri": pg, "source_query": query, "dest_uri": uri, "dest_table": to,
						"create_table": true, "mode": mode, "key_columns": []any{"code"},
					}}}
					var edges []models.Edge
					if by == "sink_db" {
						nodes = []models.Node{
							{ID: "in", Name: "In", Type: models.NodeTypeSourceDB, Config: map[string]any{"uri": pg, "query": query}},
							{ID: "out", Name: "Out", Type: models.NodeTypeSinkDB, Config: map[string]any{
								"uri": uri, "table": to, "create_table": true, "mode": mode, "key_columns": []any{"code"},
							}},
						}
						edges = []models.Edge{{From: "in", To: "out"}}
					}
					runs := 1
					if mode == ModeUpsert {
						runs = 2
					}
					for range runs {
						if run, _ := runSQLRecordPipeline(t, nodes, edges); run.Status != models.RunStatusSuccess {
							t.Fatal(run.Error)
						}
					}
					var rows int
					var total float64
					var biggest int64
					if err := dest.QueryRow("SELECT COUNT(*), SUM(amount), MAX(n) FROM "+to).Scan(&rows, &total, &biggest); err != nil {
						t.Fatal(err)
					}
					if rows != 2 || total != 12345678901.75 || biggest != 9007199254740993 {
						t.Errorf("%d rows, sum %v, max %d", rows, total, biggest)
					}
				})
			}
		}
	}
}

// Without create_table, an upsert into a MySQL table that is not there says so.
func TestMySQLUpsertNamesAMissingTable(t *testing.T) {
	_, my := bothBackends(t)
	_, err := validateMySQLUpsertKey(t.Context(), my, "nobody_made_this", []string{"id"})
	if err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Errorf("error = %v, want one that says the table does not exist", err)
	}
}
