package engine

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
)

// Every upsert applies the dedup policy, or fails and says that it cannot.
func TestDedupPolicyOnEveryUpsert(t *testing.T) {
	pg, mysql := bothBackends(t)
	lite := "sqlite://" + filepath.Join(t.TempDir(), "source.db")
	for _, uri := range []string{pg, lite} {
		db := openFor(t, uri)
		mustExec(t, db, "DROP TABLE IF EXISTS brk_dedup_src")
		mustExec(t, db, "CREATE TABLE brk_dedup_src (id INTEGER, v VARCHAR(9))")
		mustExec(t, db, "INSERT INTO brk_dedup_src VALUES (1, 'a'), (2, 'x'), (NULL, 'n'), (1, 'b'), (1, 'c')")
	}
	t.Cleanup(func() { _, _ = openFor(t, pg).Exec("DROP TABLE brk_dedup_src") })

	for name, c := range map[string]struct {
		kind, from, to string
		create, refuse bool
	}{
		"migrate inside PostgreSQL":        {kind: "migrate", from: pg, to: pg},
		"migrate inside PostgreSQL, new":   {kind: "migrate", from: pg, to: pg, create: true},
		"migrate to PostgreSQL":            {kind: "migrate", from: lite, to: pg},
		"migrate to PostgreSQL, new":       {kind: "migrate", from: lite, to: pg, create: true},
		"sink to PostgreSQL":               {kind: "sink_db", from: lite, to: pg},
		"sink to PostgreSQL, new":          {kind: "sink_db", from: lite, to: pg, create: true},
		"migrate to MySQL":                 {kind: "migrate", from: lite, to: mysql},
		"migrate to MySQL, new":            {kind: "migrate", from: lite, to: mysql, create: true},
		"sink to MySQL":                    {kind: "sink_db", from: lite, to: mysql},
		"sink to MySQL, new":               {kind: "sink_db", from: lite, to: mysql, create: true},
		"migrate to SQLite":                {kind: "migrate", from: lite, to: lite, refuse: true},
		"sink to SQLite, which may stream": {kind: "sink_db", from: lite, to: lite, refuse: true},
	} {
		for policy, want := range map[string]string{"": "c", " Latest": "c", "first": "a", "fail": "3 row(s) sharing a key", "last": "expected latest, first or fail"} {
			t.Run(name+"/"+policy, func(t *testing.T) {
				if c.refuse && (policy == "first" || policy == "fail") {
					want = "cannot apply dedup_policy"
				}
				db := openFor(t, c.to)
				mustExec(t, db, "DROP TABLE IF EXISTS brk_dedup_dst")
				t.Cleanup(func() { _, _ = db.Exec("DROP TABLE IF EXISTS brk_dedup_dst") })
				if !c.create {
					mustExec(t, db, "CREATE TABLE brk_dedup_dst (id INTEGER UNIQUE, v VARCHAR(9))")
				}
				query := "SELECT id, v FROM brk_dedup_src"
				if c.create { // the key becomes the primary key
					query += " WHERE id IS NOT NULL"
				}
				run := runCreate(t, c.kind, c.from, query, c.to, "brk_dedup_dst", map[string]any{
					"mode": "upsert", "key_columns": []any{"id"}, "dedup_policy": policy, "create_table": c.create,
				})
				if len(want) > 1 {
					if run.Status != models.RunStatusFailed || !strings.Contains(run.Error, want) {
						t.Fatalf("the run is %s: %s", run.Status, run.Error)
					}
					if c.create {
						return
					}
				} else if run.Status != models.RunStatusSuccess {
					t.Fatalf("the run is %s: %s", run.Status, run.Error)
				}
				rows, err := db.Query("SELECT v FROM brk_dedup_dst ORDER BY v")
				if err != nil {
					t.Fatal(err)
				}
				defer rows.Close()
				var got strings.Builder
				for rows.Next() {
					var v string
					if err := rows.Scan(&v); err != nil {
						t.Fatal(err)
					}
					got.WriteString(v)
				}
				if err := rows.Err(); err != nil {
					t.Fatal(err)
				}
				expected := want + "nx"
				switch {
				case len(want) > 1:
					expected = ""
				case c.create:
					expected = want + "x"
				}
				if got.String() != expected {
					t.Errorf("the table has %q, want %q", got.String(), expected)
				}
			})
		}
	}
}

// Setting a bad row aside means a write row by row, where the last row of a key
// wins. So the row fails the run, with its own error.
func TestDedupPolicyIsNotLostWhenRowsAreSetAside(t *testing.T) {
	pg, _ := bothBackends(t)
	lite := "sqlite://" + filepath.Join(t.TempDir(), "source.db")
	mustExec(t, openFor(t, lite), "CREATE TABLE src (id INTEGER, v TEXT)")
	mustExec(t, openFor(t, lite), "INSERT INTO src VALUES (1, '1'), (1, '2'), (2, 'no number')")
	db := openFor(t, pg)
	for _, policy := range []string{"first", "fail"} {
		mustExec(t, db, "DROP TABLE IF EXISTS brk_dedup_dst")
		mustExec(t, db, "CREATE TABLE brk_dedup_dst (id INTEGER PRIMARY KEY, v INTEGER)")
		run := runCreate(t, "migrate", lite, "SELECT * FROM src", pg, "brk_dedup_dst", map[string]any{
			"mode": "upsert", "key_columns": []any{"id"}, "dedup_policy": policy, "create_table": false, "route_rejects": true, "rejects_table": "brk_dedup_rejects",
		})
		var n int
		if err := db.QueryRow("SELECT COUNT(*) FROM brk_dedup_dst").Scan(&n); err != nil {
			t.Fatal(err)
		}
		if run.Status != models.RunStatusFailed || n != 0 || !strings.Contains(run.Error, "invalid input syntax") {
			t.Errorf("%s: the run is %s (%s), and the table has %d rows", policy, run.Status, run.Error, n)
		}
	}
	mustExec(t, db, "DROP TABLE brk_dedup_dst")
}

// A key with a NULL equals no other, also when one of its columns has a value.
func TestDedupPolicyFailAllowsRowsWithoutAKey(t *testing.T) {
	pg, mysql := bothBackends(t)
	lite := "sqlite://" + filepath.Join(t.TempDir(), "source.db")
	mustExec(t, openFor(t, lite), "CREATE TABLE src (id INTEGER, area INTEGER)")
	mustExec(t, openFor(t, lite), "INSERT INTO src VALUES (1, NULL), (1, NULL), (NULL, 2), (NULL, 2), (NULL, NULL), (NULL, NULL), (1, 2)")
	for _, uri := range []string{pg, mysql} {
		db := openFor(t, uri)
		mustExec(t, db, "DROP TABLE IF EXISTS brk_dedup_null")
		mustExec(t, db, "CREATE TABLE brk_dedup_null (id INTEGER, area INTEGER, UNIQUE (id, area))")
		run := runCreate(t, "migrate", lite, "SELECT * FROM src", uri, "brk_dedup_null", map[string]any{
			"mode": "upsert", "key_columns": []any{"id", "area"}, "dedup_policy": "fail", "create_table": false,
		})
		var n int
		if err := db.QueryRow("SELECT COUNT(*) FROM brk_dedup_null").Scan(&n); err != nil {
			t.Fatal(err)
		}
		if run.Status != models.RunStatusSuccess || n != 7 {
			t.Errorf("%.5s: the run is %s (%s), and the table has %d rows, want 7", uri, run.Status, run.Error, n)
		}
		mustExec(t, db, "DROP TABLE brk_dedup_null")
	}
}
