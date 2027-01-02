package engine

import "testing"

// PostgreSQL reads a name without quotes in lower case. An ORM often makes
// tables and columns that have capitals.
func TestMigrateReadsNamesWithCapitals(t *testing.T) {
	setup := func(t *testing.T, config map[string]any) *cdcBed {
		b := newCDCBed(t, map[string]string{"n": "cdc_caps"})
		mustExec(t, b.db, `DROP TABLE IF EXISTS "cdcInvoices"`)
		mustExec(t, b.db, `CREATE TABLE "cdcInvoices" ("invoiceId" bigint PRIMARY KEY, "updatedAt" bigint NOT NULL, amount int)`)
		mustExec(t, b.db, `INSERT INTO "cdcInvoices" VALUES (1, 10, 100), (2, 20, 200)`)
		t.Cleanup(func() { mustExec(t, b.db, `DROP TABLE IF EXISTS "cdcInvoices"`) })
		c := b.pipe.Nodes[0].Config
		c["source_table"], c["source_query"] = `public."cdcInvoices"`, `SELECT * FROM public."cdcInvoices"`
		for k, v := range config {
			c[k] = v
		}
		if err := b.store.UpdatePipeline(b.pipe); err != nil {
			t.Fatal(err)
		}
		return b
	}
	change := func(b *cdcBed) {
		b.run()
		mustExec(t, b.db, `UPDATE "cdcInvoices" SET amount = 201, "updatedAt" = 30 WHERE "invoiceId" = 2`)
		b.run()
		if n := b.count(`SELECT count(*) FROM cdc_caps_dst WHERE "invoiceId" = 2 AND amount = 201`); n != 1 {
			t.Error("the change did not arrive")
		}
	}
	t.Run("from the change log", func(t *testing.T) {
		b := setup(t, map[string]any{"key_columns": []any{"invoiceId"}})
		change(b)
		if slots, pubs := b.captures(); slots != 1 || pubs != 1 {
			t.Errorf("%d slots and %d publications, want one of each", slots, pubs)
		}
	})
	incremental := map[string]any{"cdc": false, "incremental": true, "mode": "upsert", "cursor_column": "updatedAt", "cursor_null_policy": "stop", "key_columns": []any{"invoiceId"}}
	t.Run("by a cursor", func(t *testing.T) { change(setup(t, incremental)) })
	t.Run("by a cursor whose case does not matter", func(t *testing.T) {
		b := setup(t, incremental)
		mustExec(t, b.db, `ALTER TABLE "cdcInvoices" RENAME COLUMN "updatedAt" TO updatedat`)
		b.run()
		if r := b.count(`SELECT count(*) FROM cdc_caps_dst`); r != 2 {
			t.Errorf("%d rows, want 2", r)
		}
	})
}

func TestPgTableName(t *testing.T) {
	for in, want := range map[string][2]string{
		"orders": {"", "orders"}, "public.orders": {"public", "orders"}, "public.Orders": {"public", "Orders"},
		`"Orders"`: {"", "Orders"}, `"Sales"."Orders"`: {"Sales", "Orders"}, `public."say ""hi"""`: {"public", `say "hi"`}, `"`: {"", `"`},
	} {
		if schema, name := pgTableName(in); [2]string{schema, name} != want {
			t.Errorf("%s: %q.%q, want %q", in, schema, name, want)
		}
	}
}
